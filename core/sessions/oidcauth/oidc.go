/*
The OIDC module handles authentication by redirecting to a
Open ID Connect Identity Provider.
*/
package oidcauth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/mail"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/gin-contrib/sessions"
	"github.com/gin-gonic/gin"
	"golang.org/x/oauth2"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	"github.com/smartcontractkit/chainlink-common/pkg/sqlutil"
	"github.com/smartcontractkit/chainlink-common/pkg/utils/mathutil"
	"github.com/smartcontractkit/chainlink/v2/core/auth"
	"github.com/smartcontractkit/chainlink/v2/core/bridges"
	"github.com/smartcontractkit/chainlink/v2/core/config"
	"github.com/smartcontractkit/chainlink/v2/core/logger/audit"
	clsessions "github.com/smartcontractkit/chainlink/v2/core/sessions"
	"github.com/smartcontractkit/chainlink/v2/core/utils"
	webauth "github.com/smartcontractkit/chainlink/v2/core/web/auth"
)

const (
	SQLSelectUserbyEmail = "SELECT * FROM users WHERE lower(email) = lower($1)"
)

var ErrUserNoOIDCGroups = errors.New("user claims response from identity server received, but no matching role group names in claim")

type oidcAuthenticator struct {
	ds           sqlutil.DataSource
	config       config.OIDC
	provider     *oidc.Provider
	oidcConfig   *oidc.Config
	oauth2Config *oauth2.Config
	lggr         logger.SugaredLogger
	auditLogger  audit.Logger
	deviceFlows  *deviceFlowStore
	// clients resolves the client address on the pre-authentication routes.
	clients clientResolver
	// deviceAllowed lists the networks that may use the device login. Empty
	// turns the device login off.
	deviceAllowed []netip.Prefix
	// liveCheckEvery overrides deviceLiveCheckEvery in tests.
	liveCheckEvery time.Duration
	// warnUntrustedForward logs the missing-TrustedProxyCIDRs hint once, so
	// an internet caller cannot flood the log at Warn.
	warnUntrustedForward sync.Once
	// warnPlainHTTP logs the plain-http login hint once.
	warnPlainHTTP sync.Once
	// devWebServer is Insecure.DevWebServer (dev builds only): login over
	// plain http is accepted from any peer.
	devWebServer bool
	// refusalLog throttles warnings for refused pre-auth requests. The zero
	// value is ready to use.
	refusalLog logThrottle
	// stopCh cancels the device-flow pollers, and wg waits for them on Close.
	stopCh    services.StopChan
	wg        services.WaitGroup
	closeOnce sync.Once
}

// Close stops the device-flow pollers and waits for them to return.
func (oi *oidcAuthenticator) Close() error {
	oi.closeOnce.Do(func() {
		close(oi.stopCh)
		oi.wg.Wait()
	})
	return nil
}

// ExchangeTokenRequest represents the expected JSON payload from the frontend
type ExchangeTokenRequest struct {
	Code  string `json:"code" binding:"required"`
	State string `json:"state"`
}

// ExchangeTokenResponse represents the response sent to the frontend
type ExchangeTokenResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message,omitempty"`
}

// oidcAuthenticator implements sessions.AuthenticationProvider interface
var _ clsessions.AuthenticationProvider = (*oidcAuthenticator)(nil)

// validateOIDCConfig checks the required OIDC fields at startup. ClientSecret is
// intentionally NOT required: confidential clients (Okta "Web" apps) set it and
// it is sent on the token exchange, while public clients (Okta "Native" apps,
// which the CLI device flow needs) leave it empty and rely on PKCE instead.
// checkProviderURL returns why an OIDC ProviderURL is unsafe, or "". The
// node fetches discovery and the signing keys from it and sends it the code,
// the PKCE verifier and the client secret, so it must be https. Plain http is
// allowed to a loopback host, and to any host when dev is set.
func checkProviderURL(raw string, dev bool) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "must be an absolute https URL"
	}
	switch u.Scheme {
	case "https":
		return ""
	case "http":
		if dev {
			return ""
		}
		host := u.Hostname()
		if strings.EqualFold(host, "localhost") {
			return ""
		}
		if ip, perr := netip.ParseAddr(host); perr == nil && ip.IsLoopback() {
			return ""
		}
		return "must use https; plain http is allowed only to localhost, or with Insecure.DevWebServer on a dev build"
	default:
		return "must be an absolute https URL"
	}
}

func validateOIDCConfig(oidcCfg config.OIDC) error {
	if oidcCfg.AdminClaim() == "" || oidcCfg.EditClaim() == "" ||
		oidcCfg.RunClaim() == "" || oidcCfg.ReadClaim() == "" {
		return errors.New("OIDC Group name mapping for callback group claims for all local RBAC role required. Set group names for `_Claim` fields")
	}
	if oidcCfg.ClientID() == "" {
		return errors.New("OIDC ClientID config required")
	}
	if oidcCfg.ProviderURL() == "" {
		return errors.New("OIDC ProviderURL config required")
	}
	if oidcCfg.RedirectURL() == "" {
		return errors.New("OIDC RedirectURL config required")
	}
	if oidcCfg.ClaimName() == "" {
		return errors.New("OIDC ClaimName config required")
	}
	for _, p := range oidcCfg.TrustedProxyCIDRs() {
		if p.Bits() == 0 {
			return fmt.Errorf("TrustedProxyCIDRs: %s trusts every address, so any caller could choose its own client address", p)
		}
	}
	return nil
}

// dev is Insecure.DevWebServer, which only takes effect on a dev build. As for
// the LDAP driver's TLS requirement, it relaxes the transport rules for local
// development: an http ProviderURL to any host, and OIDC login over the plain
// http listener from any peer.
func NewOIDCAuthenticator(
	ds sqlutil.DataSource,
	oidcCfg config.OIDC,
	dev bool,
	lggr logger.Logger,
	auditLogger audit.Logger,
) (*oidcAuthenticator, error) {
	// Ensure all RBAC role mappings to OIDC Id claims are defined, and required fields populated, or error on startup
	lggr.Debugf("OIDC CFG:\n %#v\n", oidcCfg)
	if err := validateOIDCConfig(oidcCfg); err != nil {
		return nil, err
	}
	if msg := checkProviderURL(oidcCfg.ProviderURL(), dev); msg != "" {
		return nil, errors.New("OIDC ProviderURL " + msg)
	}
	if dev {
		lggr.Warn("Insecure.DevWebServer is on: OIDC accepts an http ProviderURL and serves login over plain http to any peer. Never use this outside local development.")
	}

	var provider *oidc.Provider
	var oidcConfig *oidc.Config
	var oauth2Config *oauth2.Config

	ctx := context.Background()
	// Initialize provider based on config domain, this contains a blocking call to as part of the OpenID Connect discovery process
	provider, err := oidc.NewProvider(ctx, oidcCfg.ProviderURL())
	if err != nil {
		log.Fatalf("Failed to get provider: %v", err)
	}

	// Construct oidc and oath callback configs for oidcAuth struct
	oidcConfig = &oidc.Config{
		ClientID: oidcCfg.ClientID(),
	}
	oauth2Config = &oauth2.Config{
		ClientID:     oidcCfg.ClientID(),
		ClientSecret: oidcCfg.ClientSecret(),
		Endpoint:     provider.Endpoint(),
		RedirectURL:  oidcCfg.RedirectURL(),
		Scopes:       []string{oidc.ScopeOpenID, "profile", "email", oidcCfg.ClaimName()},
	}

	deviceAllowed := oidcCfg.DeviceFlowAllowedCIDRs()
	trustedProxies := oidcCfg.TrustedProxyCIDRs()

	// Create Authenticator struct, with internal HTTP handlers
	oidcAuth := oidcAuthenticator{
		devWebServer:  dev,
		ds:            ds,
		config:        oidcCfg,
		provider:      provider,
		oidcConfig:    oidcConfig,
		oauth2Config:  oauth2Config,
		lggr:          logger.Sugared(lggr).Named("OIDCAuthenticationProvider"),
		auditLogger:   auditLogger,
		deviceFlows:   newDeviceFlowStore(),
		clients:       clientResolver{trustedProxies: trustedProxies},
		deviceAllowed: deviceAllowed,
		stopCh:        make(services.StopChan),
	}
	if len(deviceAllowed) == 0 {
		oidcAuth.lggr.Infof("OIDC CLI device login is off: WebServer.OIDC.DeviceFlowAllowedCIDRs is empty")
	}

	// Browser login state and device-flow results live in Postgres, so any
	// replica can finish a login. The provider device code stays in the poller
	// process that called the identity provider.
	oidcAuth.lggr.Infof("OIDC authenticator ready (device flow + PKCE). Login state is shared across replicas; the provider device code stays on the replica that started the flow")

	return &oidcAuth, nil
}

func (oi *oidcAuthenticator) generateState() string {
	b := make([]byte, 32) // 256 bits of entropy
	_, err := io.ReadFull(rand.Reader, b)
	if err != nil {
		oi.lggr.Fatalf("failed to generate random bytes: %v", err)
	}
	return base64.URLEncoding.EncodeToString(b)[:43]
}

func (oi *oidcAuthenticator) handleCheckEnabled(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{"enabled": true})
}

func (oi *oidcAuthenticator) handleSignIn(c *gin.Context) {
	// Generate state (anti-CSRF, stored in the browser session cookie), plus a
	// PKCE verifier and OIDC nonce kept server-side only. PKCE (RFC 7636) is
	// sent unconditionally: additive hardening for confidential clients and the
	// sole proof-of-possession for public clients. The S256 challenge travels
	// to the provider; the verifier never leaves the node (not even in the
	// signed session cookie, which is not encrypted).
	state := oi.generateState()
	verifier := oauth2.GenerateVerifier()
	nonce := oi.generateState()
	bucket := signInBucket(oi.clients.clientAddr(c))
	if err := putPendingAuth(c.Request.Context(), oi.ds, state, verifier, nonce, bucket, time.Now().Add(pendingAuthTTL)); err != nil {
		if errors.Is(err, errTooManyPendingAuth) || errors.Is(err, errTooManyPendingAuthPerClient) {
			oi.warnRefusal("pending-auth-cap", "refusing sign-in client=%s: %v", bucket, err)
			c.Header("Retry-After", "60")
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Too many sign-ins in progress, try again shortly"})
			return
		}
		oi.lggr.Errorf("failed to store authorization state: %v", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to start login"})
		return
	}

	session := sessions.Default(c)
	session.Set("state", state)
	// Intentionally do NOT store pkce_verifier or nonce in the cookie.
	err := session.Save()
	if err != nil {
		_, _, _, _ = takePendingAuth(c.Request.Context(), oi.ds, state)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to save session"})
		return
	}

	url := oi.oauth2Config.AuthCodeURL(
		state,
		oauth2.AccessTypeOffline,
		oauth2.S256ChallengeOption(verifier),
		oidc.Nonce(nonce),
	)
	c.Redirect(http.StatusFound, url)
}

func (oi *oidcAuthenticator) handleTokenExchange(c *gin.Context) {
	// parse and validate the incoming JSON request
	var req ExchangeTokenRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, ExchangeTokenResponse{
			Success: false,
			Message: "Invalid request: " + err.Error(),
		})
		return
	}

	// check state matches stored value on the session (constant-time compare)
	ginSession := sessions.Default(c)
	storedState, _ := ginSession.Get("state").(string)
	ginSession.Delete("state")
	if storedState == "" || subtle.ConstantTimeCompare([]byte(req.State), []byte(storedState)) != 1 {
		c.JSON(http.StatusBadRequest, ExchangeTokenResponse{
			Success: false,
			Message: "Invalid state parameter",
		})
		return
	}

	// Recover PKCE verifier + nonce from the shared store (single-use).
	storedVerifier, expectedNonce, ok, err := takePendingAuth(c.Request.Context(), oi.ds, req.State)
	if err != nil {
		oi.lggr.Errorf("failed to load authorization state: %v", err)
		c.JSON(http.StatusInternalServerError, ExchangeTokenResponse{
			Success: false,
			Message: "Failed to load authorization state",
		})
		return
	}
	if !ok || storedVerifier == "" {
		c.JSON(http.StatusBadRequest, ExchangeTokenResponse{
			Success: false,
			Message: "Missing or expired authorization state",
		})
		return
	}

	// Begin token exchange to retrieve attested claims of authenticated user.
	// VerifierOption proves possession of the value whose challenge was sent at
	// sign-in; for public clients this replaces the client secret.
	// Bound the provider calls (token, then JWKS in verification). Not tied to
	// the client's request context, so a disconnecting caller cannot cancel a
	// half-done exchange, but never unbounded either.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), exchangeTimeout)
	defer cancel()
	oauth2Token, err := oi.oauth2Config.Exchange(ctx, req.Code, oauth2.VerifierOption(storedVerifier))
	if err != nil {
		oi.lggr.Errorf("Failed to exchange token: %v", err)
		c.JSON(http.StatusInternalServerError, ExchangeTokenResponse{
			Success: false,
			Message: "OIDC exchange failed",
		})
		return
	}

	// Request token from provider for claims lookup and verification
	rawIDToken, ok := oauth2Token.Extra("id_token").(string)
	if !ok {
		oi.lggr.Errorf("No id_token field in oauth2 token")
		c.String(http.StatusInternalServerError, "Missing id_token field in response")
		return
	}

	sessionID, email, role, err := oi.issueSessionFromIDToken(ctx, rawIDToken, expectedNonce)
	if err != nil {
		oi.handleIssueSessionError(c, err)
		return
	}

	// save session
	ginSession.Set(webauth.SessionIDKey, sessionID)
	err = ginSession.Save()
	if err != nil {
		oi.lggr.Errorf("failed to saved session %v", err)
		oi.deleteOIDCSession(ctx, sessionID)
		c.String(http.StatusInternalServerError, "Authentication failed")
		return
	}

	oi.auditLogger.Audit(audit.AuthLoginSuccessNo2FA, map[string]any{"email": email, "role": role, "method": "oidc_exchange"})

	c.JSON(http.StatusOK, ExchangeTokenResponse{
		Success: true,
	})
}

// errNoMatchingRole signals that a verified token carried no group claim that
// maps to a local RBAC role. Callers translate it to a 4xx (the token was
// valid, the user simply lacks an authorised group), distinct from a 5xx for
// genuine verification or storage failures.
var errNoMatchingRole = errors.New("no matching role within attested user group claims")

// issueSessionFromIDToken is the single trusted path that turns a raw OIDC
// id_token into an oidc_sessions row. Both the browser auth-code exchange and
// the CLI device flow funnel through here so verification, claim extraction,
// role mapping, and session creation never diverge between the two. It returns
// the new session ID, the authenticated email, and the resolved role. The
// caller emits the success audit event tagged with its login method so device
// and UI sessions are distinguishable; this function audits only failures.
//
// expectedNonce, when non-empty, must match the id_token nonce claim (browser
// auth-code flow). Pass "" for the device flow, which does not use a nonce.
func (oi *oidcAuthenticator) issueSessionFromIDToken(ctx context.Context, rawIDToken string, expectedNonce string) (string, string, clsessions.UserRole, error) {
	// Verify signature, issuer, expiry, and audience (pinned to ClientID).
	idToken, err := oi.provider.Verifier(oi.oidcConfig).Verify(ctx, rawIDToken)
	if err != nil {
		return "", "", "", fmt.Errorf("failed to verify ID token: %w", err)
	}

	if expectedNonce != "" {
		if subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(expectedNonce)) != 1 {
			return "", "", "", errors.New("id_token nonce mismatch")
		}
	}

	var claims map[string]any
	if err = idToken.Claims(&claims); err != nil {
		return "", "", "", fmt.Errorf("failed to parse OIDC return claims: %w", err)
	}
	if err = checkAuthorizedParty(idToken.Audience, claims, oi.oidcConfig.ClientID); err != nil {
		return "", "", "", err
	}

	idClaims, err := oi.ExtractIDClaimValues(claims, oi.config.ClaimName())
	if err != nil {
		return "", "", "", fmt.Errorf("failed to extract ID claims for claim name '%s': %w", oi.config.ClaimName(), err)
	}

	email, err := normalizeEmailClaim(claims)
	if err != nil {
		return "", "", "", err
	}
	// An OIDC identity may not share an email with a local account. Sessions
	// and lookups key on the email, so a colliding identity would act as the
	// local (usually break-glass admin) user.
	var localUsers int
	if err = oi.ds.GetContext(ctx, &localUsers, "SELECT count(*) FROM users WHERE lower(email) = lower($1)", email); err != nil {
		return "", "", "", fmt.Errorf("failed to check for a local account: %w", err)
	}
	if localUsers > 0 {
		oi.auditLogger.Audit(audit.AuthLoginFailedOIDC, map[string]any{"email": email, "reason": "local_account_email"})
		return "", "", "", errIdentityRejected
	}
	oi.lggr.Tracef("Received and validated ID claims: %v\n", idClaims)

	role, err := oi.IDClaimsToUserRole(
		idClaims,
		oi.config.AdminClaim(),
		oi.config.EditClaim(),
		oi.config.RunClaim(),
		oi.config.ReadClaim(),
	)
	if err != nil {
		// Audit the full claim set so an over-broad or unexpected group grant is
		// detectable after the fact.
		oi.auditLogger.Audit(audit.AuthLoginFailedOIDC, map[string]any{"email": email, "reason": deviceReasonNoRole, "groups": idClaims})
		return "", "", "", fmt.Errorf("%w: %w", errNoMatchingRole, err)
	}

	clSession := clsessions.NewSession()
	_, err = oi.ds.ExecContext(
		ctx,
		"INSERT INTO oidc_sessions (id, user_email, user_role, created_at) VALUES ($1, $2, $3, now())",
		clSession.ID,
		strings.ToLower(email),
		role,
	)
	if err != nil {
		return "", "", "", fmt.Errorf("unable to create new session in oidc_sessions table: %w", err)
	}

	return clSession.ID, email, role, nil
}

// errIdentityRejected is returned when a verified id_token names an identity
// this node will not sign in through OIDC, such as the email of a local
// account.
var errIdentityRejected = errors.New("this identity cannot sign in with OIDC on this node")

// normalizeEmailClaim extracts and validates the email claim from a verified
// id_token. It rejects a missing, empty, or invalid address, an address the
// identity provider marks unverified (email_verified false), and anything but
// a bare address: net/mail would otherwise accept display names, comments and
// angle brackets, so two different claim strings could name one identity.
func normalizeEmailClaim(claims map[string]any) (string, error) {
	raw, ok := claims["email"].(string)
	if !ok {
		return "", errors.New("failed to get email from claims")
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("email claim is empty")
	}
	if !emailVerified(claims) {
		return "", errors.New("email claim is not verified by the identity provider")
	}
	addr, err := mail.ParseAddress(raw)
	if err != nil || addr.Address == "" || addr.Name != "" || addr.Address != raw {
		return "", errors.New("email claim is not a plain address")
	}
	return addr.Address, nil
}

// emailVerified reports whether the id_token's email may be trusted. An absent
// email_verified claim is accepted (not every provider sends it); a present
// one must be true. Some providers send the string "true".
func emailVerified(claims map[string]any) bool {
	v, ok := claims["email_verified"]
	if !ok {
		return true
	}
	switch b := v.(type) {
	case bool:
		return b
	case string:
		return strings.EqualFold(b, "true")
	default:
		return false
	}
}

// checkAuthorizedParty applies OIDC Core 3.1.3.7 steps 4 and 5 on top of the
// verifier's audience check: a token with several audiences must carry azp,
// and a present azp must be this client. Without it, a token minted for
// another client that lists this one as an extra audience would be accepted.
func checkAuthorizedParty(audience []string, claims map[string]any, clientID string) error {
	azp, present := claims["azp"]
	if !present {
		if len(audience) > 1 {
			return errors.New("id_token has several audiences and no azp")
		}
		return nil
	}
	if s, ok := azp.(string); !ok || s != clientID {
		return errors.New("id_token azp is not this client")
	}
	return nil
}

// handleIssueSessionError maps an issueSessionFromIDToken error to the HTTP
// status the browser exchange returns: a missing/invalid role is a client-side
// 400, everything else is a 500.
func (oi *oidcAuthenticator) handleIssueSessionError(c *gin.Context, err error) {
	if errors.Is(err, errNoMatchingRole) {
		oi.lggr.Errorf("Failed to map configured RBAC role name against received list of group claims: %v", err)
		c.String(http.StatusBadRequest, "No matching role within attested user group claims")
		return
	}
	if errors.Is(err, errIdentityRejected) {
		oi.lggr.Warnf("Refused OIDC sign-in: %v", err)
		c.String(http.StatusForbidden, "This identity cannot sign in with OIDC on this node")
		return
	}
	oi.lggr.Errorf("Failed to establish OIDC session: %v", err)
	c.String(http.StatusInternalServerError, "Failed to establish OIDC session")
}

// FindUser in the context of the OIDC driver only supports local admin users
func (oi *oidcAuthenticator) FindUser(ctx context.Context, email string) (clsessions.User, error) {
	email = strings.ToLower(email)

	var foundUser clsessions.User

	if err := oi.ds.GetContext(ctx, &foundUser, SQLSelectUserbyEmail, email); err != nil {
		// If the error is not that no local user was found, log and exit
		if errors.Is(err, sql.ErrNoRows) {
			return clsessions.User{}, errors.New("user not found")
		}

		oi.lggr.Errorf("error searching users table: %v", err)
		return clsessions.User{}, errors.New("error finding user")
	}

	return foundUser, nil
}

// errOIDCAPITokensDisabled is returned for every OIDC API-token operation.
// The token row caches the role, nothing re-checks the identity provider when
// a group is revoked, and the session reaper does not touch that table. The
// config flag does not enable the path.
var errOIDCAPITokensDisabled = errors.New("OIDC API tokens are disabled")

// FindUserByAPIToken refuses OIDC API tokens. See errOIDCAPITokensDisabled.
func (oi *oidcAuthenticator) FindUserByAPIToken(context.Context, string) (clsessions.User, error) {
	return clsessions.User{}, errOIDCAPITokensDisabled
}

// ListUsers in the context of the OIDC driver only supports listing the local (admin) users, we don't have an identity server to query against
func (oi *oidcAuthenticator) ListUsers(ctx context.Context) ([]clsessions.User, error) {
	returnUsers := []clsessions.User{}
	if err := oi.ds.SelectContext(ctx, &returnUsers, "SELECT * FROM users ORDER BY email ASC;"); err != nil {
		oi.lggr.Errorf("error listing local users: %v", err)
	}
	return returnUsers, nil
}

// AuthorizedUserWithSession will return the API user associated with the Session ID if it
// exists and hasn't expired
func (oi *oidcAuthenticator) AuthorizedUserWithSession(ctx context.Context, sessionID string) (clsessions.User, error) {
	if len(sessionID) == 0 {
		return clsessions.User{}, errors.New("session ID cannot be empty")
	}
	var foundUser clsessions.User
	err := sqlutil.TransactDataSource(ctx, oi.ds, nil, func(tx sqlutil.DataSource) error {
		// Query the oidc_sessions table for given session ID, user role and email are saved after the id claims is provided and validated
		var foundSession struct {
			UserEmail string
			UserRole  clsessions.UserRole
			Valid     bool
		}
		if err := tx.GetContext(ctx, &foundSession,
			"SELECT user_email, user_role, created_at + $2 >= now() as valid FROM oidc_sessions WHERE id = $1",
			sessionID, oi.config.SessionTimeout().Duration(),
		); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return clsessions.ErrUserSessionExpired
			}
			return err
		}
		if !foundSession.Valid {
			// Sessions expired, purge
			return clsessions.ErrUserSessionExpired
		}
		foundUser = clsessions.User{
			Email: foundSession.UserEmail,
			Role:  foundSession.UserRole,
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, clsessions.ErrUserSessionExpired) {
			if _, execErr := oi.ds.ExecContext(ctx, "DELETE FROM oidc_sessions WHERE id = $1", sessionID); execErr != nil {
				oi.lggr.Errorf("error purging stale OIDC session: %v", execErr)
			}
		}
		return clsessions.User{}, err
	}
	return foundUser, nil
}

// DeleteUser is not supported for read only OIDC
func (oi *oidcAuthenticator) DeleteUser(ctx context.Context, email string) error {
	return clsessions.ErrNotSupported
}

// DeleteUserSession removes an oidcSession table entry by ID
func (oi *oidcAuthenticator) DeleteUserSession(ctx context.Context, sessionID string) error {
	_, err := oi.ds.ExecContext(ctx, "DELETE FROM oidc_sessions WHERE id = $1", sessionID)
	return err
}

// GetUserWebAuthn returns an empty stub, MFA is delegated to SAML provider
func (oi *oidcAuthenticator) GetUserWebAuthn(ctx context.Context, email string) ([]clsessions.WebAuthn, error) {
	return []clsessions.WebAuthn{}, nil
}

// CreateSession in the context of the OIDC driver handles only the local auth admin user, exposed by the default endpoint defined in the router. To initiate the SAML/OIDC
// flow, a separate /oidc-login route is defined which handles the redirect to the
// configured provider
func (oi *oidcAuthenticator) CreateSession(ctx context.Context, sr clsessions.SessionRequest) (string, error) {
	foundUser, err := oi.localLoginFallback(ctx, sr)
	if err != nil {
		return "", err
	}

	sanitizedEmail := strings.ReplaceAll(sr.Email, "\n", "")
	sanitizedEmail = strings.ReplaceAll(sanitizedEmail, "\r", "")
	oi.lggr.Infof("Successful local admin login request for user %s - %s", sanitizedEmail, foundUser.Role)

	// Save local admin session, user, and role to sessions table
	// Sessions are set to expire after the duration + creation date elapsed
	session := clsessions.NewSession()
	_, err = oi.ds.ExecContext(ctx,
		"INSERT INTO oidc_sessions (id, user_email, user_role, created_at) VALUES ($1, $2, $3, now())",
		session.ID,
		strings.ToLower(sr.Email),
		foundUser.Role,
	)
	if err != nil {
		oi.lggr.Errorf("unable to create new session in oidc_sessions table %v", err)
		return "", fmt.Errorf("error creating local OIDC session: %w", err)
	}

	oi.auditLogger.Audit(audit.AuthLoginSuccessNo2FA, map[string]any{"email": sr.Email, "role": foundUser.Role, "method": "local_admin"})

	return session.ID, nil
}

// ClearNonCurrentSessions removes other oidc_sessions for the user tied to sessionID.
func (oi *oidcAuthenticator) ClearNonCurrentSessions(ctx context.Context, sessionID string) error {
	var email string
	if err := oi.ds.GetContext(ctx, &email, "SELECT user_email FROM oidc_sessions WHERE id = $1", sessionID); err != nil {
		return err
	}
	_, err := oi.ds.ExecContext(ctx, "DELETE FROM oidc_sessions WHERE lower(user_email) = lower($1) AND id != $2", email, sessionID)
	return err
}

// CreateUser is not supported for read only OIDC
func (oi *oidcAuthenticator) CreateUser(ctx context.Context, user *clsessions.User) error {
	return clsessions.ErrNotSupported
}

// UpdateRole is not supported for read only OIDC
func (oi *oidcAuthenticator) UpdateRole(ctx context.Context, email, newRole string) (clsessions.User, error) {
	return clsessions.User{}, clsessions.ErrNotSupported
}

// SetPassword for remote users is not supported via the read only OIDC implementation, however change password
// in the context of updating a local admin user's password is required
func (oi *oidcAuthenticator) SetPassword(ctx context.Context, user *clsessions.User, newPassword string) error {
	// Ensure specified user is part of the local admins user table
	var localAdminUser clsessions.User
	if err := oi.ds.GetContext(ctx, &localAdminUser, SQLSelectUserbyEmail, user.Email); err != nil {
		oi.lggr.Infof("Can not change password, local user with email not found in users table: %s, err: %v", user.Email, err)
		return clsessions.ErrNotSupported
	}

	// User is local admin, save new password
	hashedPassword, err := utils.HashPassword(newPassword)
	if err != nil {
		oi.lggr.Errorf("Error hashing user password: err: %v", err)
		return errors.New("unable to hash password")
	}
	if err := oi.ds.GetContext(ctx, user,
		"UPDATE users SET hashed_password = $1, updated_at = now() WHERE email = $2 RETURNING *",
		hashedPassword, user.Email,
	); err != nil {
		oi.lggr.Errorf("unable to set password for user: %s, err: %v", user.Email, err)
		return errors.New("unable to save password")
	}
	return nil
}

// TestPassword only supports the potential local admin user, as there is no queryable identity server for the OIDC implementation
func (oi *oidcAuthenticator) TestPassword(ctx context.Context, email, password string) error {
	// Fall back to test local users table in case of supported local CLI users as well
	var hashedPassword string
	if err := oi.ds.GetContext(ctx, &hashedPassword, "SELECT hashed_password FROM users WHERE lower(email) = lower($1)", email); err != nil {
		return errors.New("invalid credentials")
	}
	if !utils.CheckPasswordHash(password, hashedPassword) {
		return errors.New("invalid credentials")
	}
	return nil
}

// CreateAndSetAuthToken refuses OIDC API tokens. See errOIDCAPITokensDisabled.
func (oi *oidcAuthenticator) CreateAndSetAuthToken(context.Context, *clsessions.User) (*auth.Token, error) {
	return nil, errOIDCAPITokensDisabled
}

// SetAuthToken refuses OIDC API tokens. See errOIDCAPITokensDisabled.
func (oi *oidcAuthenticator) SetAuthToken(context.Context, *clsessions.User, *auth.Token) error {
	return errOIDCAPITokensDisabled
}

// DeleteAuthToken clears and disables the users Authentication Token.
func (oi *oidcAuthenticator) DeleteAuthToken(ctx context.Context, user *clsessions.User) error {
	_, err := oi.ds.ExecContext(ctx, "DELETE FROM oidc_user_api_tokens WHERE user_email = $1", user.Email)
	return err
}

// SaveWebAuthn is not supported for read only OIDC
func (oi *oidcAuthenticator) SaveWebAuthn(ctx context.Context, token *clsessions.WebAuthn) error {
	return clsessions.ErrNotSupported
}

// Sessions returns all sessions limited by the parameters.
func (oi *oidcAuthenticator) Sessions(ctx context.Context, offset, limit int) ([]clsessions.Session, error) {
	var sessions []clsessions.Session
	sql := `SELECT * FROM oidc_sessions ORDER BY created_at, id LIMIT $1 OFFSET $2;`
	if err := oi.ds.SelectContext(ctx, &sessions, sql, limit, offset); err != nil {
		return nil, err
	}
	return sessions, nil
}

// FindExternalInitiator supports the 'Run' role external initiator header auth functionality
func (oi *oidcAuthenticator) FindExternalInitiator(ctx context.Context, eia *auth.Token) (*bridges.ExternalInitiator, error) {
	exi := &bridges.ExternalInitiator{}
	err := oi.ds.GetContext(ctx, exi, `SELECT * FROM external_initiators WHERE access_key = $1`, eia.AccessKey)
	return exi, err
}

// localLoginFallback tests the credentials provided against the 'local' authentication method
// This covers the case of local CLI API calls requiring local login separate from the OIDC server
func (oi *oidcAuthenticator) localLoginFallback(ctx context.Context, sr clsessions.SessionRequest) (clsessions.User, error) {
	var user clsessions.User
	err := oi.ds.GetContext(ctx, &user, SQLSelectUserbyEmail, sr.Email)
	if err != nil {
		return user, err
	}
	if !constantTimeEmailCompare(strings.ToLower(sr.Email), strings.ToLower(user.Email)) {
		oi.auditLogger.Audit(audit.AuthLoginFailedEmail, map[string]any{"email": sr.Email})
		return user, errors.New("invalid email")
	}

	if !utils.CheckPasswordHash(sr.Password, string(user.HashedPassword)) {
		oi.auditLogger.Audit(audit.AuthLoginFailedPassword, map[string]any{"email": sr.Email})
		return user, errors.New("invalid password")
	}

	return user, nil
}

func (oi *oidcAuthenticator) IDClaimsToUserRole(idClaims []string, adminClaim, editClaim, runClaim, readClaim string) (clsessions.UserRole, error) {
	// If defined Admin group name is present in id claims, return UserRoleAdmin
	if slices.Contains(idClaims, adminClaim) {
		return clsessions.UserRoleAdmin, nil
	}
	// Check edit role
	if slices.Contains(idClaims, editClaim) {
		return clsessions.UserRoleEdit, nil
	}
	// Check run role
	if slices.Contains(idClaims, runClaim) {
		return clsessions.UserRoleRun, nil
	}
	// Check view role
	if slices.Contains(idClaims, readClaim) {
		return clsessions.UserRoleView, nil
	}
	// No role group found, error
	return clsessions.UserRoleView, ErrUserNoOIDCGroups
}

// extractIDClaimValues extracts groups from the claims using the specified key
func (oi *oidcAuthenticator) ExtractIDClaimValues(claims map[string]any, key string) ([]string, error) {
	claimValues, ok := claims[key]
	if !ok {
		return nil, fmt.Errorf("claim '%s' not found in ID token", key)
	}

	// Handle different types of claim values
	switch v := claimValues.(type) {
	case []any:
		val := make([]string, 0, len(v))
		for _, item := range v {
			str, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("invalid type for item in '%s': expected string, got %T", key, item)
			}
			val = append(val, str)
		}
		return val, nil
	case []string:
		return v, nil
	case string:
		return []string{v}, nil
	default:
		return nil, fmt.Errorf("claim '%s' is not a string or array: got %T", key, v)
	}
}

func constantTimeEmailCompare(left, right string) bool {
	const constantTimeEmailLength = 256
	length := mathutil.Max(constantTimeEmailLength, len(left), len(right))
	leftBytes := make([]byte, length)
	rightBytes := make([]byte, length)
	copy(leftBytes, left)
	copy(rightBytes, right)
	return subtle.ConstantTimeCompare(leftBytes, rightBytes) == 1
}

func (oi *oidcAuthenticator) ExtendRouter(api *gin.RouterGroup) error {
	api.GET("/oidc-enabled", oi.handleCheckEnabled)
	// Sign-in writes a pending-auth row, so it gets its own pre-auth limiter
	// on top of the outer api limiter.
	api.GET("/oidc-login",
		oi.plainHTTPGuard(),
		oi.preAuthRateLimit(signInRatePeriod, signInRateLimit, signInBucket),
		oi.handleSignIn,
	)
	// A legitimate browser exchanges once per sign-in, so the sign-in limit is
	// ample. Each exchange spends a pending-auth row and makes provider calls.
	api.POST("/oidc-exchange",
		oi.plainHTTPGuard(),
		oi.preAuthRateLimit(signInRatePeriod, signInRateLimit, signInBucket),
		oi.handleTokenExchange,
	)

	// Device authorization grant for headless clients (the CLI).
	// Dedicated pre-auth rate limits: start is expensive (outbound IdP call +
	// background goroutine); poll is cheaper but still unauthenticated.
	// These nest under the outer api rate limiter so both apply. The network
	// allow-list runs first so callers outside it never reach the limiter,
	// the database, or the identity provider.
	api.POST("/oidc-device/start",
		oi.deviceNetworkGuard(),
		oi.preAuthRateLimit(deviceStartRatePeriod, deviceStartRateLimit, clientBucket),
		oi.handleDeviceStart,
	)
	api.POST("/oidc-device/poll",
		oi.deviceNetworkGuard(),
		oi.preAuthRateLimit(devicePollRatePeriod, devicePollRateLimit, clientBucket),
		oi.handleDevicePoll,
	)

	return nil
}
