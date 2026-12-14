package v2

// Tests for the bounds on outbound HTTP action response size and on the response cache. Nodes
// choose maxBytes, cache settings and URLs, so a single node must not be able to make the gateway
// read or retain more than these bounds allow.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	commonconfig "github.com/smartcontractkit/chainlink-common/pkg/config"
	jsonrpc "github.com/smartcontractkit/chainlink-common/pkg/jsonrpc2"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/settings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/cresettings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	gateway_common "github.com/smartcontractkit/chainlink-common/pkg/types/gateway"
	handlermocks "github.com/smartcontractkit/chainlink/v2/core/services/gateway/handlers/mocks"
	"github.com/smartcontractkit/chainlink/v2/core/services/gateway/network"
	httpmocks "github.com/smartcontractkit/chainlink/v2/core/services/gateway/network/mocks"
)

// requireCacheWithinBounds checks the cache's bookkeeping against its contents and its current bounds.
func requireCacheWithinBounds(t *testing.T, cache *responseCache) {
	t.Helper()
	bounds := cache.bounds(t.Context())
	cache.cacheMu.RLock()
	defer cache.cacheMu.RUnlock()

	var sum int64
	for key, entry := range cache.cache {
		require.Equal(t, entrySize(key, entry.response), entry.size, "recorded entry size must match its contents")
		require.Equal(t, key, entry.elem.Value, "entry must point at its own list element")
		sum += entry.size
	}
	require.Equal(t, sum, cache.totalBytes, "totalBytes must equal the sum of entry sizes")
	require.Equal(t, len(cache.cache), cache.order.Len(), "eviction list must track exactly the cached keys")
	require.LessOrEqual(t, cache.totalBytes, bounds.maxBytes)
	require.LessOrEqual(t, len(cache.cache), bounds.maxEntries)
}

// boundedTestCache returns a cache with a 10 minute TTL and the given bounds.
func boundedTestCache(t *testing.T, maxBytes, maxEntryBytes int64, maxEntries int) *responseCache {
	limiters := testCacheLimiters(commonconfig.Size(maxBytes), commonconfig.Size(maxEntryBytes), maxEntries)
	return newResponseCache(logger.Test(t), 10*60*1000, limiters, createCacheTestMetrics(t))
}

func responseOfSize(n int) gateway_common.OutboundHTTPResponse {
	return gateway_common.OutboundHTTPResponse{StatusCode: 200, Body: []byte(strings.Repeat("x", n))}
}

func cachedKeys(cache *responseCache) []string {
	cache.cacheMu.RLock()
	defer cache.cacheMu.RUnlock()
	var keys []string
	for e := cache.order.Front(); e != nil; e = e.Next() {
		keys = append(keys, e.Value.(string))
	}
	return keys
}

// storeN stores n small responses under fresh keys and returns their keys, oldest first.
func storeN(t *testing.T, cache *responseCache, n int) []string {
	keys := make([]string, 0, n)
	for i := range n {
		req := createTestRequest("GET", fmt.Sprintf("https://example.com/%d", i))
		keys = append(keys, req.Hash())
		cache.Set(t.Context(), req, responseOfSize(10))
	}
	return keys
}

func settingsGetter(t *testing.T, globalJSON string) settings.Getter {
	t.Helper()
	getter, err := settings.NewJSONGetter([]byte(`{"global": ` + globalJSON + `}`))
	require.NoError(t, err)
	return getter
}

func TestEntrySize_CountsBodyHeadersAndOverhead(t *testing.T) {
	t.Parallel()
	resp := gateway_common.OutboundHTTPResponse{
		StatusCode:   200,
		ErrorMessage: "err",
		Body:         []byte("body"),
		Headers:      map[string]string{"K": "v1,v2"}, //nolint:staticcheck // SA1019: deprecated Headers is still populated and must be counted
		MultiHeaders: map[string][]string{"K": {"v1", "v2"}},
	}
	want := cacheEntryOverheadBytes + len("key") + len("err") + len("body") + len("K") + len("v1,v2") + len("K") + len("v1") + len("v2")
	require.Equal(t, int64(want), entrySize("key", resp))
}

func TestResponseCache_DoesNotCacheOversizeEntry(t *testing.T) {
	t.Parallel()
	const maxEntryBytes = 4096
	newCache := func(t *testing.T) *responseCache { return boundedTestCache(t, 1<<20, maxEntryBytes, 100) }
	big := responseOfSize(maxEntryBytes) // body alone fills the bound, so the entry is over it

	t.Run("Set", func(t *testing.T) {
		t.Parallel()
		cache := newCache(t)
		req := createTestRequest("GET", "https://example.com/big-set")
		cache.Set(t.Context(), req, big)
		require.Empty(t, cachedKeys(cache), "entry above the entry size limit must not be cached")
		requireCacheWithinBounds(t, cache)
	})

	t.Run("Fetch still returns the response", func(t *testing.T) {
		t.Parallel()
		cache := newCache(t)
		req := createTestRequest("GET", "https://example.com/big-fetch")
		got := cache.Fetch(t.Context(), req, func() gateway_common.OutboundHTTPResponse { return big }, true)
		require.Equal(t, big, got)
		require.Empty(t, cachedKeys(cache), "entry above the entry size limit must not be cached")
		requireCacheWithinBounds(t, cache)
	})

	t.Run("Fetch keeps the existing entry when the refreshed response is oversize", func(t *testing.T) {
		t.Parallel()
		cache := newCache(t)
		req := createTestRequest("GET", "https://example.com/refresh")
		req.CacheSettings.MaxAgeMs = 1
		small := responseOfSize(10)
		putEntry(cache, req.Hash(), small, time.Now().Add(-time.Second))

		got := cache.Fetch(t.Context(), req, func() gateway_common.OutboundHTTPResponse { return big }, true)
		require.Equal(t, big, got)
		require.Equal(t, small, cache.cache[req.Hash()].response)
		requireCacheWithinBounds(t, cache)
	})
}

func TestResponseCache_EvictsOldestToStayWithinByteBudget(t *testing.T) {
	t.Parallel()
	const bodySize = 1000
	perEntry := entrySize(createTestRequest("GET", "https://example.com/0").Hash(), responseOfSize(bodySize))
	cache := boundedTestCache(t, 3*perEntry, perEntry, 100)

	keys := make([]string, 0, 5)
	for i := range 5 {
		req := createTestRequest("GET", fmt.Sprintf("https://example.com/%d", i))
		keys = append(keys, req.Hash())
		cache.Set(t.Context(), req, responseOfSize(bodySize))
		requireCacheWithinBounds(t, cache)
	}

	require.Equal(t, keys[2:], cachedKeys(cache), "the oldest entries must be evicted first")
}

func TestResponseCache_EvictsOldestToStayWithinEntryLimit(t *testing.T) {
	t.Parallel()
	cache := boundedTestCache(t, 1<<20, 1<<20, 2)

	keys := make([]string, 0, 4)
	for i := range 4 {
		req := createTestRequest("GET", fmt.Sprintf("https://example.com/%d", i))
		keys = append(keys, req.Hash())
		cache.Fetch(t.Context(), req, func() gateway_common.OutboundHTTPResponse { return responseOfSize(10) }, true)
		requireCacheWithinBounds(t, cache)
	}

	require.Equal(t, keys[2:], cachedKeys(cache))
}

func TestResponseCache_ReplacingEntryReleasesItsBytes(t *testing.T) {
	t.Parallel()
	cache := boundedTestCache(t, 1<<20, 1<<20, 100)
	req := createTestRequest("GET", "https://example.com/same")
	req.CacheSettings.MaxAgeMs = 1

	for i := range 10 {
		time.Sleep(2 * time.Millisecond) // let the previous entry age past MaxAgeMs so Fetch refetches
		cache.Fetch(t.Context(), req, func() gateway_common.OutboundHTTPResponse { return responseOfSize(100 * (i + 1)) }, true)
		requireCacheWithinBounds(t, cache)
	}

	require.Len(t, cache.cache, 1)
	require.Equal(t, entrySize(req.Hash(), responseOfSize(1000)), cache.totalBytes)
}

func TestResponseCache_DeleteExpiredReleasesBytes(t *testing.T) {
	t.Parallel()
	limiters := testCacheLimiters(1<<20, 1<<20, 100)
	cache := newResponseCache(logger.Test(t), 1000, limiters, createCacheTestMetrics(t))
	expired := createTestRequest("GET", "https://example.com/expired")
	fresh := createTestRequest("GET", "https://example.com/fresh")
	putEntry(cache, expired.Hash(), responseOfSize(500), time.Now().Add(-2*time.Second))
	putEntry(cache, fresh.Hash(), responseOfSize(50), time.Now())

	require.Equal(t, 1, cache.DeleteExpired(t.Context()))
	requireCacheWithinBounds(t, cache)
	require.Equal(t, []string{fresh.Hash()}, cachedKeys(cache))
	require.Equal(t, entrySize(fresh.Hash(), responseOfSize(50)), cache.totalBytes)
}

// Limits are read on use, so lowering one takes effect without a restart: at the next store, and
// at the next periodic cleanup even if nothing more is stored.
func TestResponseCache_LoweredLimitsApplyWithoutRestart(t *testing.T) {
	t.Parallel()
	cache := boundedTestCache(t, 1<<20, 1<<20, 100)
	keys := storeN(t, cache, 5)
	require.Len(t, cachedKeys(cache), 5)

	cache.limiters.Entries = limits.NewUpperBoundLimiter(2)
	require.Zero(t, cache.DeleteExpired(t.Context()), "nothing has expired")
	require.Equal(t, keys[3:], cachedKeys(cache), "cleanup must trim the oldest entries to the new limit")
	requireCacheWithinBounds(t, cache)

	cache.limiters.Entries = limits.NewUpperBoundLimiter(1)
	next := createTestRequest("GET", "https://example.com/next")
	cache.Set(t.Context(), next, responseOfSize(10))
	require.Equal(t, []string{next.Hash()}, cachedKeys(cache), "a store must evict down to the new limit")
	requireCacheWithinBounds(t, cache)
}

func TestResponseCache_ZeroLimitDisablesCaching(t *testing.T) {
	t.Parallel()
	for name, limiters := range map[string]responseCacheLimiters{
		"size":       testCacheLimiters(0, 1<<20, 100),
		"entry size": testCacheLimiters(1<<20, 0, 100),
		"entries":    testCacheLimiters(1<<20, 1<<20, 0),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cache := boundedTestCache(t, 1<<20, 1<<20, 100)
			storeN(t, cache, 3)

			cache.limiters = limiters
			cache.Set(t.Context(), createTestRequest("GET", "https://example.com/new"), responseOfSize(10))
			require.Len(t, cachedKeys(cache), 3, "nothing new may be cached")

			cache.DeleteExpired(t.Context())
			require.Empty(t, cachedKeys(cache), "cleanup must drop what was cached before")
			require.Zero(t, cache.totalBytes)
		})
	}
}

func TestResponseCache_EntryBoundNeverExceedsTotal(t *testing.T) {
	t.Parallel()
	cache := boundedTestCache(t, 1000, 5000, 100)
	bounds := cache.bounds(t.Context())
	require.Equal(t, int64(1000), bounds.maxEntryBytes)
}

func TestNewResponseCacheLimiters_ReadSettings(t *testing.T) {
	t.Parallel()

	t.Run("defaults", func(t *testing.T) {
		t.Parallel()
		limiters, err := newResponseCacheLimiters(limits.Factory{Logger: logger.Test(t)})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, limiters.Close()) })

		bounds := newResponseCache(logger.Test(t), 1000, limiters, createCacheTestMetrics(t)).bounds(t.Context())
		require.Equal(t, cacheBounds{
			maxBytes:      int64(cresettings.Default.GatewayHTTPActionCacheSizeLimit.DefaultValue),
			maxEntryBytes: int64(cresettings.Default.GatewayHTTPActionCacheEntrySizeLimit.DefaultValue),
			maxEntries:    cresettings.Default.GatewayHTTPActionCacheEntryLimit.DefaultValue,
		}, bounds)
	})

	t.Run("overrides", func(t *testing.T) {
		t.Parallel()
		getter := settingsGetter(t, `{
			"GatewayHTTPActionCacheSizeLimit": "64mb",
			"GatewayHTTPActionCacheEntrySizeLimit": "1mb",
			"GatewayHTTPActionCacheEntryLimit": "500"
		}`)
		limiters, err := newResponseCacheLimiters(limits.Factory{Logger: logger.Test(t), Settings: getter})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, limiters.Close()) })

		bounds := newResponseCache(logger.Test(t), 1000, limiters, createCacheTestMetrics(t)).bounds(t.Context())
		require.Equal(t, cacheBounds{maxBytes: 64_000_000, maxEntryBytes: 1_000_000, maxEntries: 500}, bounds)
	})
}

func httpActionMessage(t *testing.T, req gateway_common.OutboundHTTPRequest) *jsonrpc.Response[json.RawMessage] {
	t.Helper()
	reqBytes, err := json.Marshal(req)
	require.NoError(t, err)
	raw := json.RawMessage(reqBytes)
	return &jsonrpc.Response[json.RawMessage]{
		ID:     fmt.Sprintf("%s/%s", gateway_common.MethodHTTPAction, uuid.New().String()),
		Result: &raw,
	}
}

// The node's maxBytes is untrusted: the gateway must never ask the HTTP client to read more than
// GatewayHTTPActionResponseSizeLimit, including when the node leaves maxBytes unset.
func TestMakeOutgoingRequest_CapsResponseBytes(t *testing.T) {
	t.Parallel()
	const override = 200_000
	defaultLimit := uint32(cresettings.Default.GatewayHTTPActionResponseSizeLimit.DefaultValue) //nolint:gosec // G115: 5mb default fits uint32

	tests := []struct {
		name      string
		getter    settings.Getter
		requested uint32
		want      uint32
	}{
		{name: "above default limit is capped", requested: 50_000_000, want: defaultLimit},
		{name: "unset gets the default limit, not the client default", requested: 0, want: defaultLimit},
		{name: "above overridden limit is capped", getter: settingsGetter(t, `{"GatewayHTTPActionResponseSizeLimit": "200kb"}`), requested: 50_000_000, want: override},
		{name: "unset gets the overridden limit", getter: settingsGetter(t, `{"GatewayHTTPActionResponseSizeLimit": "200kb"}`), requested: 0, want: override},
		{name: "at limit is kept", getter: settingsGetter(t, `{"GatewayHTTPActionResponseSizeLimit": "200kb"}`), requested: override, want: override},
		{name: "below limit is kept", requested: 100_000, want: 100_000},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			handler, _ := createTestHandlerWithSettings(t, serviceCfg(), tc.getter)
			mockHTTPClient := handler.httpClient.(*httpmocks.HTTPClient)
			mockDon := handler.shards[0].ConnMgr.(*handlermocks.DON)

			var got uint32
			mockHTTPClient.EXPECT().Send(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, r network.HTTPRequest) (*network.HTTPResponse, error) {
				got = r.MaxResponseBytes
				return okHTTPResponse(), nil
			}).Once()
			mockDon.EXPECT().SendToNode(mock.Anything, "node1", mock.Anything).Return(nil)

			msg := httpActionMessage(t, gateway_common.OutboundHTTPRequest{
				Method:           "GET",
				URL:              "https://example.com/api",
				TimeoutMs:        5000,
				MaxResponseBytes: tc.requested,
			})
			require.NoError(t, handler.HandleNodeMessage(t.Context(), msg, "node1"))
			handler.wg.Wait()
			require.Equal(t, tc.want, got)
		})
	}
}

// Regression test for the reported attack: a node repeatedly asks the gateway to fetch and store
// large responses under fresh cache keys. The cache must stay within its byte budget throughout,
// on both the store-only path (MaxAgeMs == 0) and the fetch-and-store path (MaxAgeMs > 0).
func TestMakeOutgoingRequest_CacheStaysBoundedUnderRepeatedLargeStores(t *testing.T) {
	t.Parallel()
	const (
		bodySize = 3_000
		requests = 40
	)

	for _, maxAgeMs := range []int32{0, 60_000} {
		t.Run(fmt.Sprintf("maxAgeMs=%d", maxAgeMs), func(t *testing.T) {
			t.Parallel()
			getter := settingsGetter(t, `{"GatewayHTTPActionCacheSizeLimit": "10kb"}`)
			handler, _ := createTestHandlerWithSettings(t, serviceCfg(), getter)
			cache := handler.responseCache.(*responseCache)
			mockHTTPClient := handler.httpClient.(*httpmocks.HTTPClient)
			mockDon := handler.shards[0].ConnMgr.(*handlermocks.DON)

			mockHTTPClient.EXPECT().Send(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, network.HTTPRequest) (*network.HTTPResponse, error) {
				return &network.HTTPResponse{StatusCode: 200, Body: []byte(strings.Repeat("x", bodySize))}, nil
			}).Times(requests)
			mockDon.EXPECT().SendToNode(mock.Anything, "node1", mock.Anything).Return(nil)

			for i := range requests {
				msg := httpActionMessage(t, gateway_common.OutboundHTTPRequest{
					Method:           "GET",
					URL:              fmt.Sprintf("https://attacker.example.com/large?key=%d", i),
					TimeoutMs:        5000,
					MaxResponseBytes: 50_000_000,
					CacheSettings:    gateway_common.CacheSettings{Store: true, MaxAgeMs: maxAgeMs},
				})
				require.NoError(t, handler.HandleNodeMessage(t.Context(), msg, "node1"))
				handler.wg.Wait()
				requireCacheWithinBounds(t, cache)
			}

			require.LessOrEqual(t, cache.totalBytes, int64(10_000))
			require.NotEmpty(t, cache.cache, "small enough responses must still be cached")
			require.Less(t, len(cache.cache), requests, "older entries must have been evicted")
			mockHTTPClient.AssertExpectations(t)
		})
	}
}
