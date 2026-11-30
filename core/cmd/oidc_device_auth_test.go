package cmd_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink/v2/core/cmd"
	"github.com/smartcontractkit/chainlink/v2/core/logger"
	"github.com/smartcontractkit/chainlink/v2/core/sessions"
)

// mockNode stands in for an OIDC-enabled chainlink node, serving the three
// endpoints the CLI device flow touches.
type mockNode struct {
	oidcEnabled  bool
	pollsPending int32 // number of "pending" polls to return before "complete"
	denyAfter    bool  // if true, return "denied" instead of completing
	denyReason   string
	// verificationURI overrides the URI the start endpoint returns.
	verificationURI string
	// startStatus, when set, is returned by the start endpoint instead of 200.
	startStatus int
	// userCode overrides the user code the start endpoint returns.
	userCode string
}

func (m *mockNode) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/oidc-enabled", func(w http.ResponseWriter, r *http.Request) {
		if !m.oidcEnabled {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"enabled": true})
	})
	mux.HandleFunc("/oidc-device/start", func(w http.ResponseWriter, r *http.Request) {
		// assert (not require) inside handler goroutines: require calls Goexit
		// on the wrong goroutine.
		assert.Equal(t, http.MethodPost, r.Method)
		if m.startStatus != 0 {
			w.WriteHeader(m.startStatus)
			_, _ = w.Write([]byte(`{"error":"node text"}`))
			return
		}
		uri := "https://sso.example.com/activate"
		if m.verificationURI != "" {
			uri = m.verificationURI
		}
		code := "WDJB-MJHT"
		if m.userCode != "" {
			code = m.userCode
		}
		// An older node may still send verification_uri_complete. The CLI
		// must ignore it.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"device_handle":             "test-handle",
			"user_code":                 code,
			"verification_uri":          uri,
			"verification_uri_complete": uri + "?user_code=WDJB-MJHT",
			"expires_in":                300,
			"interval":                  1,
		})
	})
	mux.HandleFunc("/oidc-device/poll", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]string
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, "test-handle", req["device_handle"], "CLI must echo back the opaque handle")

		if atomic.AddInt32(&m.pollsPending, -1) >= 0 {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "pending"})
			return
		}
		if m.denyAfter {
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "denied", "reason": m.denyReason, "message": "node text"})
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     "clsession",
			Value:    "abc123",
			Path:     "/",
			Secure:   true,
			HttpOnly: true,
			SameSite: http.SameSiteStrictMode,
		})
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "complete"})
	})
	return mux
}

func newClientOpts(t *testing.T, srv *httptest.Server) cmd.ClientOpts {
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)
	return cmd.ClientOpts{RemoteNodeURL: *u}
}

func TestProbeNodeOIDC(t *testing.T) {
	t.Parallel()
	lggr := logger.TestLogger(t)
	probe := func(h http.Handler) (bool, error) {
		srv := httptest.NewServer(h)
		defer srv.Close()
		return cmd.ProbeNodeOIDC(context.Background(), newClientOpts(t, srv), lggr)
	}

	enabled, err := probe((&mockNode{oidcEnabled: true}).handler(t))
	require.NoError(t, err)
	assert.True(t, enabled)

	// A node without OIDC: no route, 404.
	enabled, err = probe((&mockNode{oidcEnabled: false}).handler(t))
	require.NoError(t, err)
	assert.False(t, enabled)

	// A node without OIDC behind its web UI fallback: 200 with index.html.
	enabled, err = probe(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<!doctype html><html></html>"))
	}))
	require.NoError(t, err)
	assert.False(t, enabled)

	enabled, err = probe(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"enabled":false}`))
	}))
	require.NoError(t, err)
	assert.False(t, enabled)

	// No usable answer: the caller must stop, not fall back to a password prompt.
	for _, status := range []int{http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusForbidden, http.StatusTooManyRequests} {
		_, err = probe(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) }))
		require.Error(t, err, "status %d", status)
	}
	down := httptest.NewServer(http.NotFoundHandler())
	opts := newClientOpts(t, down)
	down.Close()
	_, err = cmd.ProbeNodeOIDC(context.Background(), opts, lggr)
	require.Error(t, err, "unreachable node")
}

func TestProbeNodeOIDC_DoesNotFollowRedirect(t *testing.T) {
	t.Parallel()
	var hit atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit.Add(1)
		_, _ = w.Write([]byte(`{"enabled":true}`))
	}))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/oidc-enabled", http.StatusFound)
	}))
	defer srv.Close()

	_, err := cmd.ProbeNodeOIDC(context.Background(), newClientOpts(t, srv), logger.TestLogger(t))
	require.Error(t, err)
	assert.Zero(t, hit.Load(), "the redirect target must not be contacted")
}

// redirectingNode answers every device and login request with a 307 to
// target, which would make a redirect-following client resend the body there.
func redirectingNode(target string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oidc-enabled" {
			_, _ = w.Write([]byte(`{"enabled":true}`))
			return
		}
		http.Redirect(w, r, target+r.URL.Path, http.StatusTemporaryRedirect) //nolint:gosec // G710: this test server redirects on purpose
	})
}

func TestOIDCDeviceLogin_DoesNotReplayToRedirect(t *testing.T) {
	t.Parallel()
	var bodies atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodies.Add(1)
	}))
	defer target.Close()
	srv := httptest.NewServer(redirectingNode(target.URL))
	defer srv.Close()

	auth := cmd.NewOIDCDeviceCookieAuthenticator(newClientOpts(t, srv), &cmd.MemoryCookieStore{}, &bytes.Buffer{}, logger.TestLogger(t))
	err := auth.Login(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "status 307")
	assert.Zero(t, bodies.Load(), "the device request must not be resent to the redirect target")
}

func TestPasswordLogin_DoesNotReplayToRedirect(t *testing.T) {
	t.Parallel()
	var bodies atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodies.Add(1)
	}))
	defer target.Close()
	srv := httptest.NewServer(redirectingNode(target.URL))
	defer srv.Close()

	auth := cmd.NewSessionCookieAuthenticator(newClientOpts(t, srv), &cmd.MemoryCookieStore{}, logger.TestLogger(t))
	_, err := auth.Authenticate(context.Background(), sessions.SessionRequest{Email: "admin@example.com", Password: "not-a-real-password"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "redirect")
	assert.Zero(t, bodies.Load(), "the password must not be resent to the redirect target")
}

func TestOIDCDeviceLogin_RefusesUnsafeNodeStrings(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		userCode, uri, want string
	}{
		"escape in user code":        {userCode: "\x1b[2J\x1b[31mFAKE\r", want: "user code"},
		"long user code":             {userCode: strings.Repeat("A", 64), want: "user code"},
		"userinfo in URI":            {userCode: "WDJB-MJHT", uri: "https://sso.example.com@evil.example/activate", want: "user name"},
		"plain http to non-loopback": {userCode: "WDJB-MJHT", uri: "http://sso.example.com/activate", want: "not https"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			node := &mockNode{oidcEnabled: true, userCode: tc.userCode, verificationURI: tc.uri}
			srv := httptest.NewServer(node.handler(t))
			defer srv.Close()
			var out bytes.Buffer
			auth := cmd.NewOIDCDeviceCookieAuthenticator(newClientOpts(t, srv), &cmd.MemoryCookieStore{}, &out, logger.TestLogger(t))
			err := auth.Login(context.Background())
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, out.String(), "\x1b", "nothing from the node may reach the terminal unescaped")
		})
	}
}

func TestOIDCDeviceLogin_QuotesNodeErrorBody(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/oidc-device/start" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("\x1b[2Jboom"))
		}
	}))
	defer srv.Close()
	auth := cmd.NewOIDCDeviceCookieAuthenticator(newClientOpts(t, srv), &cmd.MemoryCookieStore{}, &bytes.Buffer{}, logger.TestLogger(t))
	err := auth.Login(context.Background())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "\x1b")
	assert.Contains(t, err.Error(), `\x1b[2Jboom`)
}

func TestOIDCDeviceLogin_Success(t *testing.T) {
	t.Parallel()
	node := &mockNode{oidcEnabled: true, pollsPending: 2}
	srv := httptest.NewServer(node.handler(t))
	defer srv.Close()

	store := &cmd.MemoryCookieStore{}
	var out bytes.Buffer
	auth := cmd.NewOIDCDeviceCookieAuthenticator(newClientOpts(t, srv), store, &out, logger.TestLogger(t))

	require.NoError(t, auth.Login(context.Background()))

	// The session cookie produced by the node must land in the cookie jar.
	cookie, err := store.Retrieve()
	require.NoError(t, err)
	require.NotNil(t, cookie)
	assert.Equal(t, "clsession", cookie.Name)
	assert.Equal(t, "abc123", cookie.Value)

	// The operator must be shown the verification URI, the code, and a warning
	// to confirm the host before approving.
	assert.Contains(t, out.String(), "https://sso.example.com/activate")
	assert.Contains(t, out.String(), "WDJB-MJHT")
	assert.Contains(t, out.String(), "An approval you did not start is an attack.")
	// The pre-filled one-click link must never be shown.
	assert.NotContains(t, out.String(), "user_code=")
	assert.Contains(t, out.String(), "When prompted, enter the code: WDJB-MJHT")
}

func TestOIDCDeviceLogin_RefusesPlaintextNode(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"http://node.internal:6688", "http://10.0.0.5:6688", "ftp://node.internal", "https://"} {
		t.Run(raw, func(t *testing.T) {
			t.Parallel()
			u, err := url.Parse(raw)
			require.NoError(t, err)
			auth := cmd.NewOIDCDeviceCookieAuthenticator(cmd.ClientOpts{RemoteNodeURL: *u}, &cmd.MemoryCookieStore{}, &bytes.Buffer{}, logger.TestLogger(t))
			err = auth.Login(context.Background())
			require.ErrorContains(t, err, "requires an https remote-node-url")
		})
	}
}

func TestOIDCDeviceLogin_AllowsLoopbackHTTP(t *testing.T) {
	t.Parallel()
	// httptest serves http://127.0.0.1, so the success test covers 127.0.0.1.
	// localhost and [::1] are covered by rejecting at a later step instead of
	// the scheme check.
	for _, raw := range []string{"http://localhost:1", "http://[::1]:1"} {
		u, err := url.Parse(raw)
		require.NoError(t, err)
		auth := cmd.NewOIDCDeviceCookieAuthenticator(cmd.ClientOpts{RemoteNodeURL: *u}, &cmd.MemoryCookieStore{}, &bytes.Buffer{}, logger.TestLogger(t))
		err = auth.Login(context.Background())
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "requires an https remote-node-url", raw)
	}
}

func TestOIDCDeviceLogin_RefusesPlaintextVerificationURI(t *testing.T) {
	t.Parallel()
	for _, uri := range []string{"http://sso.example.com/activate", "javascript:alert(1)", "sso.example.com/activate"} {
		t.Run(uri, func(t *testing.T) {
			t.Parallel()
			node := &mockNode{oidcEnabled: true, verificationURI: uri}
			srv := httptest.NewServer(node.handler(t))
			defer srv.Close()
			var out bytes.Buffer
			auth := cmd.NewOIDCDeviceCookieAuthenticator(newClientOpts(t, srv), &cmd.MemoryCookieStore{}, &out, logger.TestLogger(t))
			err := auth.Login(context.Background())
			require.ErrorContains(t, err, "verification URI that is not https")
			assert.NotContains(t, out.String(), "sso.example.com", "a rejected URI must not be printed")
		})
	}
}

func TestOIDCDeviceLogin_NetworkRefused(t *testing.T) {
	t.Parallel()
	node := &mockNode{oidcEnabled: true, startStatus: http.StatusForbidden}
	srv := httptest.NewServer(node.handler(t))
	defer srv.Close()
	auth := cmd.NewOIDCDeviceCookieAuthenticator(newClientOpts(t, srv), &cmd.MemoryCookieStore{}, &bytes.Buffer{}, logger.TestLogger(t))
	err := auth.Login(context.Background())
	require.ErrorContains(t, err, "does not allow device login from your network")
	assert.NotContains(t, err.Error(), "node text")
}

func TestOIDCDeviceLogin_RefusesInsecureSkipVerify(t *testing.T) {
	t.Parallel()
	opts := cmd.ClientOpts{InsecureSkipVerify: true}
	auth := cmd.NewOIDCDeviceCookieAuthenticator(opts, &cmd.MemoryCookieStore{}, &bytes.Buffer{}, logger.TestLogger(t))
	err := auth.Login(context.Background())
	require.EqualError(t, err, "device login requires TLS verification; do not set insecure-skip-verify")
}

func TestOIDCDeviceLogin_Denied(t *testing.T) {
	t.Parallel()
	cases := []struct {
		reason string
		want   string
	}{
		{"denied", "denied at the identity provider"},
		{"no_role", "none of your identity provider groups map to a node role"},
		{"expired", "expired before it was approved"},
		{"", "was not completed"},
		{"something-new", "was not completed"},
	}
	for _, tc := range cases {
		t.Run(tc.reason, func(t *testing.T) {
			t.Parallel()
			node := &mockNode{oidcEnabled: true, pollsPending: 1, denyAfter: true, denyReason: tc.reason}
			srv := httptest.NewServer(node.handler(t))
			defer srv.Close()

			store := &cmd.MemoryCookieStore{}
			var out bytes.Buffer
			auth := cmd.NewOIDCDeviceCookieAuthenticator(newClientOpts(t, srv), store, &out, logger.TestLogger(t))

			err := auth.Login(context.Background())
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, err.Error(), "node text", "CLI must not print the node's message")

			// On denial nothing must be written to the cookie jar.
			cookie, _ := store.Retrieve()
			assert.Nil(t, cookie)
		})
	}
}
