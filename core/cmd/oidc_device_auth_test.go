package cmd_test

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
	// interval and expiresIn, when non-zero, override the start response's
	// poll interval (default 1) and lifetime (default 300), in seconds.
	interval, expiresIn int64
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
		interval, expiresIn := int64(1), int64(300)
		if m.interval != 0 {
			interval = m.interval
		}
		if m.expiresIn != 0 {
			expiresIn = m.expiresIn
		}
		// An older node may still send verification_uri_complete. The CLI
		// must ignore it.
		_ = json.NewEncoder(w).Encode(map[string]any{
			"device_handle":             "test-handle",
			"user_code":                 code,
			"verification_uri":          uri,
			"verification_uri_complete": uri + "?user_code=WDJB-MJHT",
			"expires_in":                expiresIn,
			"interval":                  interval,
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
		return cmd.ProbeNodeOIDC(t.Context(), newClientOpts(t, srv), lggr)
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
	_, err = cmd.ProbeNodeOIDC(t.Context(), opts, lggr)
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

	_, err := cmd.ProbeNodeOIDC(t.Context(), newClientOpts(t, srv), logger.TestLogger(t))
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
	err := auth.Login(t.Context())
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
	_, err := auth.Authenticate(t.Context(), sessions.SessionRequest{Email: "admin@example.com", Password: "not-a-real-password"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "redirect")
	assert.Zero(t, bodies.Load(), "the password must not be resent to the redirect target")
}

// After login, every command goes through the authenticated client. A redirect
// must not carry the session cookie (copied by Go to a same-host target, even
// plain http) or the request body (resent on 307/308 to any target).
func TestAuthenticatedClient_DoesNotFollowRedirect(t *testing.T) {
	t.Parallel()
	for name, status := range map[string]int{"302": http.StatusFound, "307": http.StatusTemporaryRedirect, "308": http.StatusPermanentRedirect} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var hits atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
			}))
			defer target.Close()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL+r.URL.Path, status) //nolint:gosec // G710: this test server redirects on purpose
			}))
			defer srv.Close()

			opts := newClientOpts(t, srv)
			store := &cmd.MemoryCookieStore{Cookie: &http.Cookie{Name: "clsession", Value: "session-value", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode}}
			auth := cmd.NewSessionCookieAuthenticator(opts, store, logger.TestLogger(t))
			client := cmd.NewAuthenticatedHTTPClient(logger.TestLogger(t), opts, auth, sessions.SessionRequest{})

			resp, err := client.Patch(t.Context(), "/v2/user/password", bytes.NewBufferString(`{"oldPassword":"a","newPassword":"b"}`))
			if resp != nil {
				_ = resp.Body.Close()
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "redirect")
			assert.Zero(t, hits.Load(), "neither the cookie nor the body may reach the redirect target")
		})
	}
}

// A node-chosen interval longer than the flow lifetime must not keep the CLI
// waiting past the lifetime.
func TestOIDCDeviceLogin_LifetimeBeatsLongInterval(t *testing.T) {
	t.Parallel()
	node := &mockNode{oidcEnabled: true, pollsPending: 1 << 20, interval: 3600, expiresIn: 1}
	srv := httptest.NewServer(node.handler(t))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	began := time.Now()
	err := cmd.NewOIDCDeviceCookieAuthenticator(newClientOpts(t, srv), &cmd.MemoryCookieStore{}, &bytes.Buffer{}, logger.TestLogger(t)).Login(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "timed out")
	assert.Less(t, time.Since(began), 10*time.Second, "the lifetime, not the interval, ends the wait")
}

// An expires_in so large that seconds-to-nanoseconds overflows is capped, not
// wrapped into an already-expired deadline.
func TestOIDCDeviceLogin_HugeExpiresInIsCapped(t *testing.T) {
	t.Parallel()
	node := &mockNode{oidcEnabled: true, expiresIn: math.MaxInt64 / 1000}
	srv := httptest.NewServer(node.handler(t))
	defer srv.Close()
	store := &cmd.MemoryCookieStore{}
	err := cmd.NewOIDCDeviceCookieAuthenticator(newClientOpts(t, srv), store, &bytes.Buffer{}, logger.TestLogger(t)).Login(t.Context())
	require.NoError(t, err)
	assert.NotNil(t, store.Cookie)
}

// A probe body that breaks off is a failed probe, not "this node has no OIDC".
func TestProbeNodeOIDC_TruncatedBodyIsAnError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"ena")
		_ = buf.Flush()
		_ = conn.Close()
	}))
	defer srv.Close()
	_, err := cmd.ProbeNodeOIDC(t.Context(), newClientOpts(t, srv), logger.TestLogger(t))
	require.Error(t, err)
}

// A start or poll body that breaks off is reported as a read failure, not
// parsed as whatever arrived.
func TestOIDCDeviceLogin_TruncatedBodyIsAnError(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/oidc-device/start", "/oidc-device/poll"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			next := (&mockNode{oidcEnabled: true}).handler(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != path {
					next.ServeHTTP(w, r)
					return
				}
				conn, buf, err := w.(http.Hijacker).Hijack()
				if !assert.NoError(t, err) {
					return
				}
				_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"sta")
				_ = buf.Flush()
				_ = conn.Close()
			}))
			defer srv.Close()
			err := cmd.NewOIDCDeviceCookieAuthenticator(newClientOpts(t, srv), &cmd.MemoryCookieStore{}, &bytes.Buffer{}, logger.TestLogger(t)).Login(t.Context())
			require.ErrorContains(t, err, "failed to read device")
		})
	}
}

// A same-host, same-port redirect from https to http is a different origin:
// following it would send the cookie in clear text.
func TestAuthenticatedClient_DoesNotFollowSchemeDowngrade(t *testing.T) {
	t.Parallel()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://"+r.Host+"/v2/jobs", http.StatusFound) //nolint:gosec // G710: this test server redirects on purpose
	}))
	defer srv.Close()

	opts := newClientOpts(t, srv)
	opts.InsecureSkipVerify = true // the test server's own certificate
	store := &cmd.MemoryCookieStore{Cookie: &http.Cookie{Name: "clsession", Value: "session-value", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode}}
	client := cmd.NewAuthenticatedHTTPClient(logger.TestLogger(t), opts, cmd.NewSessionCookieAuthenticator(opts, store, logger.TestLogger(t)), sessions.SessionRequest{})
	resp, err := client.Get(t.Context(), "/v2/jobs")
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
	assert.Contains(t, err.Error(), "redirect")
}

// A redirect that stays on the node's origin (gin's trailing-slash redirect)
// is still followed, cookie and all.
func TestAuthenticatedClient_FollowsSameOriginRedirect(t *testing.T) {
	t.Parallel()
	var cookie string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if trimmed, ok := strings.CutSuffix(r.URL.Path, "/"); ok {
			http.Redirect(w, r, trimmed, http.StatusTemporaryRedirect) //nolint:gosec // G710: this test server redirects on purpose
			return
		}
		cookie = r.Header.Get("Cookie")
	}))
	defer srv.Close()

	opts := newClientOpts(t, srv)
	store := &cmd.MemoryCookieStore{Cookie: &http.Cookie{Name: "clsession", Value: "session-value", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode}}
	client := cmd.NewAuthenticatedHTTPClient(logger.TestLogger(t), opts, cmd.NewSessionCookieAuthenticator(opts, store, logger.TestLogger(t)), sessions.SessionRequest{})
	resp, err := client.Post(t.Context(), "/v2/bridge_types/", bytes.NewBufferString(`{}`))
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, cookie, "clsession=session-value")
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
		"bidi control in URI":        {userCode: "WDJB-MJHT", uri: "https://sso.example.com/\u202eetavitca", want: "characters or a length"},
		"space in URI":               {userCode: "WDJB-MJHT", uri: "https://sso.example.com/activate now", want: "characters or a length"},
		"very long URI":              {userCode: "WDJB-MJHT", uri: "https://sso.example.com/" + strings.Repeat("a", 3000), want: "characters or a length"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			node := &mockNode{oidcEnabled: true, userCode: tc.userCode, verificationURI: tc.uri}
			srv := httptest.NewServer(node.handler(t))
			defer srv.Close()
			var out bytes.Buffer
			auth := cmd.NewOIDCDeviceCookieAuthenticator(newClientOpts(t, srv), &cmd.MemoryCookieStore{}, &out, logger.TestLogger(t))
			err := auth.Login(t.Context())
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
	err := auth.Login(t.Context())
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

	require.NoError(t, auth.Login(t.Context()))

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
			err = auth.Login(t.Context())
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
		err = auth.Login(t.Context())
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
			err := auth.Login(t.Context())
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
	err := auth.Login(t.Context())
	require.ErrorContains(t, err, "does not allow device login from your network")
	assert.NotContains(t, err.Error(), "node text")
}

func TestOIDCDeviceLogin_RefusesInsecureSkipVerify(t *testing.T) {
	t.Parallel()
	opts := cmd.ClientOpts{InsecureSkipVerify: true}
	auth := cmd.NewOIDCDeviceCookieAuthenticator(opts, &cmd.MemoryCookieStore{}, &bytes.Buffer{}, logger.TestLogger(t))
	err := auth.Login(t.Context())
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

			err := auth.Login(t.Context())
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.NotContains(t, err.Error(), "node text", "CLI must not print the node's message")

			// On denial nothing must be written to the cookie jar.
			cookie, _ := store.Retrieve()
			assert.Nil(t, cookie)
		})
	}
}
