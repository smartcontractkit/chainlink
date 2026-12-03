package oidcauth

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink/v2/core/internal/testutils/pgtest"
	clsessions "github.com/smartcontractkit/chainlink/v2/core/sessions"
)

const testClientID = "test-client-id"

// countOIDCSessions returns the number of rows for an email in oidc_sessions.
func countOIDCSessions(t *testing.T, oi *oidcAuthenticator, email string) int {
	t.Helper()
	var n int
	require.NoError(t, oi.ds.GetContext(context.Background(), &n,
		"SELECT count(*) FROM oidc_sessions WHERE lower(user_email) = lower($1)", email))
	return n
}

// TestIssueSessionFromIDToken_Valid runs a correctly signed, correctly
// audienced token through the real verifier and asserts a session row lands.
func TestIssueSessionFromIDToken_Valid(t *testing.T) {
	t.Parallel()
	db := pgtest.NewSqlxDB(t)
	idp := newMockIDP(t, testClientID)
	idp.email = "valid-user@example.com"
	idp.groups = []string{AdminClaim}
	oi := newAuthenticatorForIDP(t, idp, db)

	raw := idp.signIDToken(t)
	sessionID, email, _, err := oi.issueSessionFromIDToken(context.Background(), raw, "")
	require.NoError(t, err)
	assert.NotEmpty(t, sessionID)
	assert.Equal(t, "valid-user@example.com", email)
	assert.Equal(t, 1, countOIDCSessions(t, oi, "valid-user@example.com"))
}

// TestIssueSessionFromIDToken_WrongAudience is the critical auth-bypass guard:
// a token minted for a different client must be rejected and create no session.
func TestIssueSessionFromIDToken_WrongAudience(t *testing.T) {
	t.Parallel()
	db := pgtest.NewSqlxDB(t)
	idp := newMockIDP(t, testClientID)
	idp.email = "attacker@example.com"
	idp.audience = "some-other-client" // token for a different app
	oi := newAuthenticatorForIDP(t, idp, db)

	raw := idp.signIDToken(t)
	_, _, _, err := oi.issueSessionFromIDToken(context.Background(), raw, "")
	require.Error(t, err, "token with mismatched audience must be rejected")
	assert.Contains(t, err.Error(), "verify")
	assert.Equal(t, 0, countOIDCSessions(t, oi, "attacker@example.com"))
}

// TestIssueSessionFromIDToken_Expired asserts the verifier enforces expiry.
func TestIssueSessionFromIDToken_Expired(t *testing.T) {
	t.Parallel()
	db := pgtest.NewSqlxDB(t)
	idp := newMockIDP(t, testClientID)
	idp.email = "expired-user@example.com"
	idp.lifetime = -time.Hour // already expired
	oi := newAuthenticatorForIDP(t, idp, db)

	raw := idp.signIDToken(t)
	_, _, _, err := oi.issueSessionFromIDToken(context.Background(), raw, "")
	require.Error(t, err, "expired token must be rejected")
	assert.Equal(t, 0, countOIDCSessions(t, oi, "expired-user@example.com"))
}

// TestIssueSessionFromIDToken_ExtraGroups accepts a token that carries a
// configured role group alongside groups the node does not know. Real IdP
// users belong to many groups; only the configured ones pick the role.
func TestIssueSessionFromIDToken_ExtraGroups(t *testing.T) {
	t.Parallel()
	db := pgtest.NewSqlxDB(t)
	idp := newMockIDP(t, testClientID)
	idp.email = "extra-group@example.com"
	idp.groups = []string{"Contractors", RunnerClaim, "Everyone"}
	oi := newAuthenticatorForIDP(t, idp, db)

	_, _, role, err := oi.issueSessionFromIDToken(t.Context(), idp.signIDToken(t), "")
	require.NoError(t, err)
	assert.Equal(t, clsessions.UserRoleRun, role)
	assert.Equal(t, 1, countOIDCSessions(t, oi, "extra-group@example.com"))
}

// TestIssueSessionFromIDToken_NoMatchingGroup asserts a validly signed token
// whose groups map to no RBAC role is rejected with errNoMatchingRole and
// creates no session.
func TestIssueSessionFromIDToken_NoMatchingGroup(t *testing.T) {
	t.Parallel()
	db := pgtest.NewSqlxDB(t)
	idp := newMockIDP(t, testClientID)
	idp.email = "nogroup-user@example.com"
	idp.groups = []string{"SomeUnrelatedGroup"}
	oi := newAuthenticatorForIDP(t, idp, db)

	raw := idp.signIDToken(t)
	_, _, _, err := oi.issueSessionFromIDToken(context.Background(), raw, "")
	require.ErrorIs(t, err, errNoMatchingRole)
	assert.Equal(t, 0, countOIDCSessions(t, oi, "nogroup-user@example.com"))
}

// TestIssueSessionFromIDToken_RoleMapping asserts each group claim maps to the
// expected RBAC role on the stored session.
func TestIssueSessionFromIDToken_RoleMapping(t *testing.T) {
	t.Parallel()
	cases := []struct {
		group    string
		wantRole string
	}{
		{AdminClaim, "admin"},
		{EditorClaim, "edit"},
		{RunnerClaim, "run"},
		{ReadClaim, "view"},
	}
	for _, tc := range cases {
		t.Run(tc.group, func(t *testing.T) {
			t.Parallel()
			db := pgtest.NewSqlxDB(t)
			idp := newMockIDP(t, testClientID)
			email := tc.group + "@example.com"
			idp.email = email
			idp.groups = []string{tc.group}
			oi := newAuthenticatorForIDP(t, idp, db)

			_, _, _, err := oi.issueSessionFromIDToken(context.Background(), idp.signIDToken(t), "")
			require.NoError(t, err)

			var role string
			require.NoError(t, oi.ds.GetContext(context.Background(), &role,
				"SELECT user_role FROM oidc_sessions WHERE lower(user_email) = lower($1)", email))
			assert.Equal(t, tc.wantRole, role)
		})
	}
}

// TestDeviceFlow_EndToEnd drives the full device flow against the mock IdP: the
// node polls the mock token endpoint, verifies the returned id_token, and
// records a completed flow with a real oidc_sessions row.
func TestDeviceFlow_EndToEnd(t *testing.T) {
	t.Parallel()
	db := pgtest.NewSqlxDB(t)
	idp := newMockIDP(t, testClientID)
	idp.email = "device-user@example.com"
	idp.groups = []string{EditorClaim}
	oi := newAuthenticatorForIDP(t, idp, db)

	// Kick off a device authorization at the provider, then run the same
	// blocking poll the node uses in production. Register the handle in the
	// store first — pollDeviceToken refuses to mint a session if the handle
	// was swept/expired (orphan-session guard).
	da, err := oi.oauth2Config.DeviceAuth(context.Background())
	require.NoError(t, err)

	const handle = "e2e-handle"
	state := &deviceFlowState{expiresAt: time.Now().Add(time.Minute), clientIP: "127.0.0.1"}
	require.NoError(t, reserveDeviceFlow(t.Context(), oi.ds, testReservation(handle, state.clientIP, state.expiresAt)))
	require.NoError(t, oi.deviceFlows.add(handle, state))
	oi.pollDeviceToken(handle, state, da)

	state.mu.Lock()
	defer state.mu.Unlock()
	require.True(t, state.done)
	require.NoError(t, state.err, "device flow should complete and issue a session")
	assert.NotEmpty(t, state.sessionID)
	assert.Equal(t, "device-user@example.com", state.email)
	assert.Equal(t, 1, countOIDCSessions(t, oi, "device-user@example.com"))
}

// TestIssueSessionFromIDToken_EmptyEmail rejects blank or missing email claims.
func TestIssueSessionFromIDToken_EmptyEmail(t *testing.T) {
	t.Parallel()
	db := pgtest.NewSqlxDB(t)
	idp := newMockIDP(t, testClientID)
	idp.email = "   "
	idp.groups = []string{AdminClaim}
	oi := newAuthenticatorForIDP(t, idp, db)

	_, _, _, err := oi.issueSessionFromIDToken(context.Background(), idp.signIDToken(t), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "email")
	assert.Equal(t, 0, countOIDCSessions(t, oi, ""))
}

// TestIssueSessionFromIDToken_NonceMismatch rejects a browser-path token whose
// nonce does not match the value stored at sign-in.
func TestIssueSessionFromIDToken_NonceMismatch(t *testing.T) {
	t.Parallel()
	db := pgtest.NewSqlxDB(t)
	idp := newMockIDP(t, testClientID)
	idp.email = "nonce-user@example.com"
	idp.groups = []string{AdminClaim}
	idp.nonce = "token-nonce"
	oi := newAuthenticatorForIDP(t, idp, db)

	_, _, _, err := oi.issueSessionFromIDToken(context.Background(), idp.signIDToken(t), "expected-nonce")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "nonce")
	assert.Equal(t, 0, countOIDCSessions(t, oi, "nonce-user@example.com"))
}

// TestIssueSessionFromIDToken_NonceMatch accepts a matching nonce.
func TestIssueSessionFromIDToken_NonceMatch(t *testing.T) {
	t.Parallel()
	db := pgtest.NewSqlxDB(t)
	idp := newMockIDP(t, testClientID)
	idp.email = "nonce-ok@example.com"
	idp.groups = []string{AdminClaim}
	idp.nonce = "good-nonce"
	oi := newAuthenticatorForIDP(t, idp, db)

	sessionID, email, _, err := oi.issueSessionFromIDToken(context.Background(), idp.signIDToken(t), "good-nonce")
	require.NoError(t, err)
	assert.NotEmpty(t, sessionID)
	assert.Equal(t, "nonce-ok@example.com", email)
}

// TestDeviceFlow_WrongAudienceRejected asserts the device path uses the same
// verifier: a token for the wrong client fails the flow and creates no session.
func TestDeviceFlow_WrongAudienceRejected(t *testing.T) {
	t.Parallel()
	db := pgtest.NewSqlxDB(t)
	idp := newMockIDP(t, testClientID)
	idp.email = "device-attacker@example.com"
	idp.audience = "other-client"
	oi := newAuthenticatorForIDP(t, idp, db)

	da, err := oi.oauth2Config.DeviceAuth(context.Background())
	require.NoError(t, err)

	const handle = "e2e-handle-2"
	state := &deviceFlowState{expiresAt: time.Now().Add(time.Minute), clientIP: "127.0.0.1"}
	require.NoError(t, reserveDeviceFlow(t.Context(), oi.ds, testReservation(handle, state.clientIP, state.expiresAt)))
	require.NoError(t, oi.deviceFlows.add(handle, state))
	oi.pollDeviceToken(handle, state, da)

	state.mu.Lock()
	defer state.mu.Unlock()
	require.True(t, state.done)
	require.Error(t, state.err)
	assert.Empty(t, state.sessionID)
	assert.Equal(t, 0, countOIDCSessions(t, oi, "device-attacker@example.com"))
}

func TestNormalizeEmailClaim_VerifiedAndPlain(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		claims map[string]any
		ok     bool
	}{
		"plain":                {claims: map[string]any{"email": "a@example.com"}, ok: true},
		"verified true":        {claims: map[string]any{"email": "a@example.com", "email_verified": true}, ok: true},
		"verified string true": {claims: map[string]any{"email": "a@example.com", "email_verified": "true"}, ok: true},
		"unverified":           {claims: map[string]any{"email": "a@example.com", "email_verified": false}},
		"unverified string":    {claims: map[string]any{"email": "a@example.com", "email_verified": "false"}},
		"verified wrong type":  {claims: map[string]any{"email": "a@example.com", "email_verified": 1}},
		"display name":         {claims: map[string]any{"email": "Admin <a@example.com>"}},
		"angle brackets":       {claims: map[string]any{"email": "<a@example.com>"}},
		"comment":              {claims: map[string]any{"email": "a@example.com (admin)"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := normalizeEmailClaim(tc.claims)
			if !tc.ok {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "a@example.com", got)
		})
	}
}

func TestCheckAuthorizedParty(t *testing.T) {
	t.Parallel()
	single := []string{testClientID}
	multi := []string{"other-client", testClientID}
	require.NoError(t, checkAuthorizedParty(single, map[string]any{}, testClientID))
	require.NoError(t, checkAuthorizedParty(single, map[string]any{"azp": testClientID}, testClientID))
	require.NoError(t, checkAuthorizedParty(multi, map[string]any{"azp": testClientID}, testClientID))
	require.Error(t, checkAuthorizedParty(multi, map[string]any{}, testClientID))
	require.Error(t, checkAuthorizedParty(multi, map[string]any{"azp": "other-client"}, testClientID))
	require.Error(t, checkAuthorizedParty(single, map[string]any{"azp": "other-client"}, testClientID))
	require.Error(t, checkAuthorizedParty(single, map[string]any{"azp": 7}, testClientID))
}

// TestIssueSessionFromIDToken_MultiAudienceForeignAZP is a token minted for
// another client that lists this one as an extra audience: the verifier's
// audience check passes, the azp check must not.
func TestIssueSessionFromIDToken_MultiAudienceForeignAZP(t *testing.T) {
	t.Parallel()
	db := pgtest.NewSqlxDB(t)
	idp := newMockIDP(t, testClientID)
	idp.email = "mixup@example.com"
	idp.groups = []string{AdminClaim}
	idp.audiences = []string{"other-client", testClientID}
	idp.extraClaims = map[string]any{"azp": "other-client"}
	oi := newAuthenticatorForIDP(t, idp, db)

	_, _, _, err := oi.issueSessionFromIDToken(context.Background(), idp.signIDToken(t), "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "azp")
	assert.Equal(t, 0, countOIDCSessions(t, oi, "mixup@example.com"))
}

func TestIssueSessionFromIDToken_UnverifiedEmail(t *testing.T) {
	t.Parallel()
	db := pgtest.NewSqlxDB(t)
	idp := newMockIDP(t, testClientID)
	idp.email = "unverified@example.com"
	idp.groups = []string{AdminClaim}
	idp.extraClaims = map[string]any{"email_verified": false}
	oi := newAuthenticatorForIDP(t, idp, db)

	_, _, _, err := oi.issueSessionFromIDToken(context.Background(), idp.signIDToken(t), "")
	require.Error(t, err)
	assert.Equal(t, 0, countOIDCSessions(t, oi, "unverified@example.com"))
}

// TestIssueSessionFromIDToken_LocalAccountEmail is an identity provider
// account whose email matches a local (break-glass) user, in a different case:
// it must not get an OIDC session under that identity.
func TestIssueSessionFromIDToken_LocalAccountEmail(t *testing.T) {
	t.Parallel()
	db := pgtest.NewSqlxDB(t)
	_, err := db.ExecContext(context.Background(),
		`INSERT INTO users (email, hashed_password, role, created_at, updated_at) VALUES ($1, 'x', 'admin', now(), now())`,
		"breakglass@example.com")
	require.NoError(t, err)
	idp := newMockIDP(t, testClientID)
	idp.email = "BreakGlass@example.com"
	idp.groups = []string{"NodeReadOnly", ReadClaim}
	oi := newAuthenticatorForIDP(t, idp, db)

	_, _, _, err = oi.issueSessionFromIDToken(context.Background(), idp.signIDToken(t), "")
	require.ErrorIs(t, err, errIdentityRejected)
	assert.Equal(t, 0, countOIDCSessions(t, oi, "breakglass@example.com"))
}
