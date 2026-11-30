package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/errors"

	"github.com/smartcontractkit/chainlink/v2/core/logger"
	"github.com/smartcontractkit/chainlink/v2/core/web"
)

// OIDC device authorization grant client for the CLI.
//
// When a node is configured with AuthenticationMethod = 'oidc', the local
// users table only holds break-glass admins; interactive operators authenticate
// through the identity provider. The CLI cannot drive a browser redirect, so it
// uses the RFC 8628 device flow the node brokers at /oidc-device/start and
// /oidc-device/poll. The CLI never talks to the identity provider directly and
// never holds any token; it receives only an opaque handle and, on success, the
// same session cookie the browser flow produces.

// oidcDeviceStartResponse mirrors oidcauth.DeviceStartResponse. There is no
// verification_uri_complete: the operator always types the code, and a
// pre-filled link from an older node is ignored.
type oidcDeviceStartResponse struct {
	DeviceHandle    string `json:"device_handle"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int64  `json:"expires_in"`
	Interval        int64  `json:"interval"`
}

// oidcDevicePollResponse mirrors oidcauth.DevicePollResponse.
type oidcDevicePollResponse struct {
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// deviceDeniedMessages maps a node failure reason to CLI text. The CLI uses
// its own text per reason rather than printing the node's message.
var deviceDeniedMessages = map[string]string{
	"no_role":   "signed in, but none of your identity provider groups map to a node role; ask your IdP admin to add you to one of the node's configured role groups",
	"denied":    "device authorization was denied at the identity provider",
	"expired":   "device authorization expired before it was approved",
	"abandoned": "device authorization was abandoned by the node; start the login again",
	"unknown":   "the node does not know this device login; it may have expired, start the login again",
}

func deviceDeniedError(reason string) error {
	if msg, ok := deviceDeniedMessages[reason]; ok {
		return errors.New(msg)
	}
	return errors.New("device authorization was not completed; check the node log for the reason")
}

// OIDCDeviceCookieAuthenticator obtains a session cookie via the node-brokered
// device authorization flow and persists it to the same cookie store the
// password authenticator uses.
type OIDCDeviceCookieAuthenticator struct {
	config ClientOpts
	store  CookieStore
	lggr   logger.SugaredLogger
	// out is where user-facing prompts are written. Defaults to os.Stdout in
	// production; overridable in tests.
	out io.Writer
}

func NewOIDCDeviceCookieAuthenticator(config ClientOpts, store CookieStore, out io.Writer, lggr logger.Logger) *OIDCDeviceCookieAuthenticator {
	return &OIDCDeviceCookieAuthenticator{
		config: config,
		store:  store,
		lggr:   logger.Sugared(lggr),
		out:    out,
	}
}

// ProbeNodeOIDC asks the node's unauthenticated /oidc-enabled endpoint whether
// it uses OIDC login, and reports one of three outcomes:
//
//   - (true, nil): the node answered 200 with JSON enabled=true.
//   - (false, nil): the node does not offer OIDC. It answered 404, JSON
//     enabled=false, or a 200 that is not that JSON: a node without OIDC has
//     no such route and its web UI fallback serves index.html there.
//   - (false, err): no usable answer. A network, TLS or timeout error, a
//     redirect, or any other status.
//
// On an error the caller must stop. Falling back to the password prompt would
// let anyone who can break the probe (a network fault, a proxy error page, a
// hostile first hop) turn an OIDC login into a password prompt.
func ProbeNodeOIDC(ctx context.Context, config ClientOpts, lggr logger.Logger) (bool, error) {
	client := newAuthHTTPClient(lggr, config.InsecureSkipVerify)
	u := config.RemoteNodeURL.String() + "/oidc-enabled"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return false, nil
	case resp.StatusCode != http.StatusOK:
		return false, errors.Errorf("unexpected status %d from %s", resp.StatusCode, "/oidc-enabled")
	}
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDeviceResponseBytes)).Decode(&body); err != nil {
		return false, nil
	}
	return body.Enabled, nil
}

// Login runs the full device flow: start, prompt the operator, poll until the
// node reports completion, then save the returned session cookie.
func (o *OIDCDeviceCookieAuthenticator) Login(ctx context.Context) error {
	if o.config.InsecureSkipVerify {
		return errors.New("device login requires TLS verification; do not set insecure-skip-verify")
	}
	if !secureOrLoopback(&o.config.RemoteNodeURL) {
		return errors.New("device login requires an https remote-node-url (plain http is allowed only for localhost)")
	}
	start, err := o.start(ctx)
	if err != nil {
		return err
	}
	if err := checkVerificationURI(start.VerificationURI); err != nil {
		return err
	}
	if !userCodePattern.MatchString(start.UserCode) {
		return errors.New("node returned a user code that is not a plain device code; refusing to show it")
	}

	o.promptUser(start)

	interval := time.Duration(start.Interval) * time.Second
	if interval <= 0 {
		interval = 5 * time.Second
	}
	deadline := time.Now().Add(deviceFlowLifetime(start.ExpiresIn))

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if time.Now().After(deadline) {
				return errors.New("device authorization timed out before approval")
			}
			cookie, status, reason, perr := o.poll(ctx, start.DeviceHandle)
			if perr != nil {
				return perr
			}
			switch status {
			case "complete":
				if cookie == nil {
					return errors.New("node reported login complete but returned no session cookie")
				}
				return o.store.Save(cookie)
			case "denied":
				return deviceDeniedError(reason)
			default: // "pending"
				continue
			}
		}
	}
}

func (o *OIDCDeviceCookieAuthenticator) start(ctx context.Context) (*oidcDeviceStartResponse, error) {
	u := o.config.RemoteNodeURL.String() + "/oidc-device/start"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, nil)
	if err != nil {
		return nil, err
	}
	client := newAuthHTTPClient(o.lggr, o.config.InsecureSkipVerify)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxDeviceResponseBytes))
	if resp.StatusCode == http.StatusForbidden {
		return nil, errors.New("this node does not allow device login from your network; connect through the operator VPN or bastion, or log in with a credentials file (-f)")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, errors.Errorf("failed to start device authorization (status %d): %s", resp.StatusCode, quoteNodeText(body))
	}
	var sr oidcDeviceStartResponse
	if err := json.Unmarshal(body, &sr); err != nil {
		return nil, errors.Wrap(err, "failed to parse device authorization response")
	}
	return &sr, nil
}

// poll asks the node for the flow status and, on "denied", the failure
// reason. On "complete" the node sets the session cookie on the response,
// which is extracted and returned.
func (o *OIDCDeviceCookieAuthenticator) poll(ctx context.Context, handle string) (*http.Cookie, string, string, error) {
	b, err := json.Marshal(map[string]string{"device_handle": handle})
	if err != nil {
		return nil, "", "", err
	}
	u := o.config.RemoteNodeURL.String() + "/oidc-device/poll"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return nil, "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	client := newAuthHTTPClient(o.lggr, o.config.InsecureSkipVerify)
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", "", err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxDeviceResponseBytes))
	if resp.StatusCode == http.StatusNotFound {
		return nil, "denied", "unknown", nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", "", errors.Errorf("device poll failed (status %d): %s", resp.StatusCode, quoteNodeText(body))
	}
	var pr oidcDevicePollResponse
	if err := json.Unmarshal(body, &pr); err != nil {
		return nil, "", "", errors.Wrap(err, "failed to parse device poll response")
	}
	if pr.Status == "complete" {
		return web.FindSessionCookie(resp.Cookies()), "complete", "", nil
	}
	return nil, pr.Status, pr.Reason, nil
}

func (o *OIDCDeviceCookieAuthenticator) promptUser(start *oidcDeviceStartResponse) {
	fmt.Fprintln(o.out, "To log in, open the following URL in a browser and sign in with your identity provider.")
	fmt.Fprintln(o.out, "Confirm the host is your identity provider before you approve. An approval you did not start is an attack.")
	fmt.Fprintf(o.out, "\n    %s\n\n", start.VerificationURI)
	fmt.Fprintf(o.out, "When prompted, enter the code: %s\n\n", start.UserCode)
	fmt.Fprintln(o.out, "Never enter a code someone else sent you.")
	fmt.Fprintln(o.out, "Waiting for approval...")
}

// maxDeviceResponseBytes bounds what the CLI reads from a device endpoint.
const maxDeviceResponseBytes = 64 << 10

// userCodePattern is what the CLI will print as a device user code: the
// RFC 8628 style of letters, digits and dashes. Anything else (escape
// sequences, carriage returns, long text) is refused, because the node is not
// trusted to write to the operator's terminal.
var userCodePattern = regexp.MustCompile(`^[A-Za-z0-9-]{4,32}$`)

// maxDeviceFlowLifetime caps a node-supplied expires_in, and
// defaultDeviceFlowLifetime replaces a missing one, so a node cannot keep the
// CLI polling indefinitely.
const (
	maxDeviceFlowLifetime     = 30 * time.Minute
	defaultDeviceFlowLifetime = 10 * time.Minute
)

func deviceFlowLifetime(expiresIn int64) time.Duration {
	d := time.Duration(expiresIn) * time.Second
	switch {
	case expiresIn <= 0:
		return defaultDeviceFlowLifetime
	case d > maxDeviceFlowLifetime:
		return maxDeviceFlowLifetime
	default:
		return d
	}
}

// checkVerificationURI accepts the URI the operator is told to open only if
// it is https (or http to loopback) and has no userinfo: in
// https://trusted.example@attacker.example/ the browser goes to the second
// host while the first is what the operator reads.
func checkVerificationURI(raw string) error {
	if !secureOrLoopbackString(raw) {
		return errors.New("node returned a verification URI that is not https; refusing to show it")
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil {
		return errors.New("node returned a verification URI with a user name in it; refusing to show it")
	}
	return nil
}

// maxQuotedNodeText bounds how much of a node error body the CLI repeats.
const maxQuotedNodeText = 200

// quoteNodeText renders a node-supplied body for an error message: truncated,
// and Go-quoted so control characters and escape sequences are shown escaped
// rather than written to the operator's terminal.
func quoteNodeText(body []byte) string {
	if len(body) > maxQuotedNodeText {
		body = body[:maxQuotedNodeText]
	}
	return strconv.Quote(string(body))
}

// secureOrLoopback reports whether u is https, or http to a loopback host.
func secureOrLoopback(u *url.URL) bool {
	switch u.Scheme {
	case "https":
		return u.Hostname() != ""
	case "http":
		host := u.Hostname()
		if strings.EqualFold(host, "localhost") {
			return true
		}
		ip := net.ParseIP(host)
		return ip != nil && ip.IsLoopback()
	default:
		return false
	}
}

func secureOrLoopbackString(raw string) bool {
	if raw == "" {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return secureOrLoopback(u)
}
