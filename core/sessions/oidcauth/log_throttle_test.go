package oidcauth

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLogThrottle(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_000_000, 0)
	lt := newLogThrottle(time.Minute)
	lt.now = func() time.Time { return now }

	ok, n := lt.allow("a")
	assert.True(t, ok)
	assert.Zero(t, n)
	for range 5 {
		ok, _ = lt.allow("a")
		assert.False(t, ok)
	}
	ok, _ = lt.allow("b")
	assert.True(t, ok, "keys are independent")

	now = now.Add(time.Minute)
	ok, n = lt.allow("a")
	assert.True(t, ok)
	assert.Equal(t, 5, n, "reports what it suppressed")
	ok, _ = lt.allow("a")
	assert.False(t, ok)
}

// TestTokenExchange_RateLimited: /oidc-exchange has the sign-in limit, so
// stockpiled pending-auth rows cannot be spent in a burst from one client.
func TestTokenExchange_RateLimited(t *testing.T) {
	t.Parallel()
	h := newRouterHarness(t)
	body := map[string]string{"code": "c", "state": "s"}
	for i := range signInRateLimit {
		w := h.do(http.MethodPost, "/oidc-exchange", "10.8.1.1", body)
		require.NotEqual(t, http.StatusTooManyRequests, w.Code, "request %d", i+1)
	}
	assert.Equal(t, http.StatusTooManyRequests, h.do(http.MethodPost, "/oidc-exchange", "10.8.1.1", body).Code)
	assert.NotEqual(t, http.StatusTooManyRequests, h.do(http.MethodPost, "/oidc-exchange", "10.8.1.2", body).Code, "another client has its own budget")
}
