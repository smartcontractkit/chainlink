package v2

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	commonconfig "github.com/smartcontractkit/chainlink-common/pkg/config"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/cresettings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink-common/pkg/types/gateway"
	"github.com/smartcontractkit/chainlink/v2/core/services/gateway/handlers/capabilities/v2/metrics"
)

// cacheEntryOverheadBytes approximates the fixed memory cost of one cache entry beyond its
// variable-length fields: the map slot, the eviction list element, the cachedResponse struct
// and the response struct headers. It keeps a flood of tiny entries from being free against
// the byte budget.
const cacheEntryOverheadBytes = 512

// responseCacheLimiters bound the response cache. Entries come from requests sent by workflow
// DON nodes, which the gateway does not trust to respect workflow quotas, so every dimension
// the nodes control (entry count, entry size, total size) has a hard cap. Each is read on use,
// so a settings change applies without a restart.
type responseCacheLimiters struct {
	// Size caps the summed estimated size of all entries (GatewayHTTPActionCacheSizeLimit).
	Size limits.BoundLimiter[commonconfig.Size]
	// EntrySize is the largest estimated size of a single entry (GatewayHTTPActionCacheEntrySizeLimit).
	// Larger responses are still returned to the caller, just not cached.
	EntrySize limits.BoundLimiter[commonconfig.Size]
	// Entries caps the number of entries (GatewayHTTPActionCacheEntryLimit).
	Entries limits.BoundLimiter[int]
}

func newResponseCacheLimiters(lf limits.Factory) (responseCacheLimiters, error) {
	var l responseCacheLimiters
	var err error
	if l.Size, err = limits.MakeUpperBoundLimiter(lf, cresettings.Default.GatewayHTTPActionCacheSizeLimit); err != nil {
		return l, err
	}
	if l.EntrySize, err = limits.MakeUpperBoundLimiter(lf, cresettings.Default.GatewayHTTPActionCacheEntrySizeLimit); err != nil {
		return l, errors.Join(err, l.Close())
	}
	if l.Entries, err = limits.MakeUpperBoundLimiter(lf, cresettings.Default.GatewayHTTPActionCacheEntryLimit); err != nil {
		return l, errors.Join(err, l.Close())
	}
	return l, nil
}

func (l responseCacheLimiters) Close() error {
	var err error
	for _, c := range []interface{ Close() error }{l.Size, l.EntrySize, l.Entries} {
		if c != nil {
			err = errors.Join(err, c.Close())
		}
	}
	return err
}

// cacheBounds are the limiters' values at one point in time.
type cacheBounds struct {
	maxBytes      int64
	maxEntryBytes int64
	maxEntries    int
}

// enabled reports whether anything may be cached. A zero or negative limit disables caching.
func (b cacheBounds) enabled() bool {
	return b.maxBytes > 0 && b.maxEntryBytes > 0 && b.maxEntries > 0
}

// responseCache is a thread-safe, size-bounded cache for storing HTTP responses.
// It uses a map to store responses keyed by a hash of the request (method, URL, headers, body, workflowOwner).
// Entries are also kept in insertion order so the oldest can be evicted when a bound is reached.
type responseCache struct {
	cacheMu    sync.RWMutex
	cache      map[string]*cachedResponse
	order      *list.List // cache keys, oldest at the front. MUST be accessed with cacheMu write-locked.
	totalBytes int64      // summed size of all entries. MUST be accessed with cacheMu held.
	flight     singleflight.Group
	lggr       logger.Logger
	ttl        time.Duration
	limiters   responseCacheLimiters
	metrics    *metrics.Metrics
}

type cachedResponse struct {
	response gateway.OutboundHTTPResponse
	storedAt time.Time
	size     int64
	elem     *list.Element // this entry's position in responseCache.order
}

func newResponseCache(lggr logger.Logger, ttlMs int, limiters responseCacheLimiters, metrics *metrics.Metrics) *responseCache {
	return &responseCache{
		cache:    make(map[string]*cachedResponse),
		order:    list.New(),
		lggr:     logger.Named(lggr, "ResponseCache"),
		ttl:      time.Duration(ttlMs) * time.Millisecond,
		limiters: limiters,
		metrics:  metrics,
	}
}

// limitOrDefault returns l's current value, or fallback if it cannot be read (e.g. once closed).
func limitOrDefault[N limits.Number](ctx context.Context, lggr logger.Logger, l limits.BoundLimiter[N], fallback N) N {
	v, err := l.Limit(ctx)
	if err != nil {
		lggr.Errorw("Failed to read limit, using its default", "default", fallback, "err", err)
		return fallback
	}
	return v
}

// bounds reads the current cache limits. It reads settings, so call it without holding cacheMu.
func (rc *responseCache) bounds(ctx context.Context) cacheBounds {
	maxBytes := int64(limitOrDefault(ctx, rc.lggr, rc.limiters.Size, cresettings.Default.GatewayHTTPActionCacheSizeLimit.DefaultValue))
	maxEntryBytes := int64(limitOrDefault(ctx, rc.lggr, rc.limiters.EntrySize, cresettings.Default.GatewayHTTPActionCacheEntrySizeLimit.DefaultValue))
	return cacheBounds{
		maxBytes:      maxBytes,
		maxEntryBytes: min(maxEntryBytes, maxBytes), // an entry larger than the whole cache could never fit
		maxEntries:    limitOrDefault(ctx, rc.lggr, rc.limiters.Entries, cresettings.Default.GatewayHTTPActionCacheEntryLimit.DefaultValue),
	}
}

// isCacheableStatusCode returns true if the HTTP status code indicates a cacheable response.
// This includes successful responses (2xx) and client errors (4xx)
func isCacheableStatusCode(statusCode int) bool {
	return (statusCode >= 200 && statusCode < 300) || (statusCode >= 400 && statusCode < 500)
}

// entrySize estimates the memory held by caching response under key. Every variable-length
// field the remote endpoint controls is counted, including both header representations.
func entrySize(key string, response gateway.OutboundHTTPResponse) int64 {
	size := cacheEntryOverheadBytes + len(key) + len(response.Body) + len(response.ErrorMessage)
	for k, v := range response.Headers { //nolint:staticcheck // SA1019: deprecated Headers is still populated and held in memory
		size += len(k) + len(v)
	}
	for k, values := range response.MultiHeaders {
		size += len(k)
		for _, v := range values {
			size += len(v)
		}
	}
	return int64(size)
}

// isExpiredOrNotCached returns true if the cached response is expired or not cached.
// IMPORTANT: this method does not lock the cache map. MUST be called with cacheMu write-locked.
func (rc *responseCache) isExpiredOrNotCached(req gateway.OutboundHTTPRequest) bool {
	cachedResp, exists := rc.cache[req.Hash()]
	if !exists || time.Now().After(cachedResp.storedAt.Add(rc.ttl)) {
		return true
	}
	return false
}

// Fetch fetches a response from the cache if it exists and
// the age of cached response is less than the max age of the request.
// If the cached response is expired or not cached, it fetches a new response from the fetchFn
// and caches the response if it is cacheable and storeOnFetch is true.
//
// The mutex is only held during cache map access (microseconds), not during fetchFn execution.
// Singleflight deduplicates concurrent requests to the same cache key so only one fetchFn
// runs per key, while requests to different keys execute in parallel.
// Cache read and write happen inside the singleflight callback to ensure the key remains
// in-flight until the result is stored, preventing duplicate fetches.
func (rc *responseCache) Fetch(ctx context.Context, req gateway.OutboundHTTPRequest, fetchFn func() gateway.OutboundHTTPResponse, storeOnFetch bool) gateway.OutboundHTTPResponse {
	cacheKey := req.Hash()
	cacheMaxAge := time.Duration(req.CacheSettings.MaxAgeMs) * time.Millisecond

	// Fast path: check cache without singleflight overhead.
	rc.cacheMu.RLock()
	cachedResp, exists := rc.cache[cacheKey]
	rc.cacheMu.RUnlock()
	if exists && cachedResp.storedAt.Add(cacheMaxAge).After(time.Now()) {
		rc.metrics.IncrementCacheHitCount(ctx, rc.lggr)
		return cachedResp.response
	}

	// Slow path: singleflight deduplicates concurrent fetches per key.
	// Cache check + store happen inside the flight so the key isn't released
	// until the result is cached, closing the race window between singleflight
	// completion and cache write.
	result, _, _ := rc.flight.Do(cacheKey, func() (any, error) {
		// Re-check cache: a previous flight may have just stored the result.
		rc.cacheMu.RLock()
		cachedResp, exists := rc.cache[cacheKey]
		rc.cacheMu.RUnlock()
		if exists && cachedResp.storedAt.Add(cacheMaxAge).After(time.Now()) {
			rc.metrics.IncrementCacheHitCount(ctx, rc.lggr)
			return cachedResp.response, nil
		}

		response := fetchFn()

		if storeOnFetch && isCacheableStatusCode(response.StatusCode) {
			bounds := rc.bounds(ctx)
			rc.cacheMu.Lock()
			stats := rc.storeLocked(cacheKey, response, time.Now(), bounds)
			rc.cacheMu.Unlock()
			rc.recordStore(ctx, stats)
		}

		return response, nil
	})

	return result.(gateway.OutboundHTTPResponse)
}

// Set caches a response if it is cacheable (2xx or 4xx and cache is empty or expired for the given request)
func (rc *responseCache) Set(ctx context.Context, req gateway.OutboundHTTPRequest, response gateway.OutboundHTTPResponse) {
	if !isCacheableStatusCode(response.StatusCode) {
		return
	}
	bounds := rc.bounds(ctx)
	rc.cacheMu.Lock()
	if !rc.isExpiredOrNotCached(req) {
		rc.cacheMu.Unlock()
		return
	}
	stats := rc.storeLocked(req.Hash(), response, time.Now(), bounds)
	rc.cacheMu.Unlock()
	rc.recordStore(ctx, stats)
}

// storeStats describes the outcome of one storeLocked call, for metrics recorded after the lock is released.
type storeStats struct {
	stored     bool
	tooLarge   bool
	evicted    int
	entries    int
	totalBytes int64
}

// storeLocked stores response under key, replacing any existing entry, and evicts the oldest
// entries until the cache is back within b. A response whose estimated size exceeds
// b.maxEntryBytes is not stored, and any existing entry for key is kept.
// IMPORTANT: MUST be called with cacheMu write-locked.
func (rc *responseCache) storeLocked(key string, response gateway.OutboundHTTPResponse, storedAt time.Time, b cacheBounds) storeStats {
	if !b.enabled() {
		return storeStats{entries: len(rc.cache), totalBytes: rc.totalBytes}
	}
	size := entrySize(key, response)
	if size > b.maxEntryBytes {
		rc.lggr.Debugw("Response too large to cache", "size", size, "maxEntryBytes", b.maxEntryBytes)
		return storeStats{tooLarge: true, entries: len(rc.cache), totalBytes: rc.totalBytes}
	}

	if existing, ok := rc.cache[key]; ok {
		rc.removeLocked(key, existing)
	}
	evicted := rc.evictLocked(b, 1, size)

	rc.cache[key] = &cachedResponse{
		response: response,
		storedAt: storedAt,
		size:     size,
		elem:     rc.order.PushBack(key),
	}
	rc.totalBytes += size
	return storeStats{stored: true, evicted: evicted, entries: len(rc.cache), totalBytes: rc.totalBytes}
}

// evictLocked removes the oldest entries until newEntries more entries totalling newBytes would
// fit within b, or every entry if b disables caching, and returns how many it removed.
// IMPORTANT: MUST be called with cacheMu write-locked.
func (rc *responseCache) evictLocked(b cacheBounds, newEntries int, newBytes int64) int {
	var evicted int
	for len(rc.cache) > 0 && (!b.enabled() || len(rc.cache)+newEntries > b.maxEntries || rc.totalBytes+newBytes > b.maxBytes) {
		oldestKey := rc.order.Front().Value.(string)
		rc.removeLocked(oldestKey, rc.cache[oldestKey])
		evicted++
	}
	return evicted
}

// removeLocked deletes the entry for key and releases its share of the byte budget.
// IMPORTANT: MUST be called with cacheMu write-locked.
func (rc *responseCache) removeLocked(key string, entry *cachedResponse) {
	delete(rc.cache, key)
	rc.order.Remove(entry.elem)
	rc.totalBytes -= entry.size
}

func (rc *responseCache) recordStore(ctx context.Context, stats storeStats) {
	if stats.tooLarge {
		rc.metrics.IncrementCacheOversizeCount(ctx, rc.lggr)
	}
	if stats.evicted > 0 {
		rc.lggr.Debugw("Evicted cached HTTP responses to stay within cache bounds", "count", stats.evicted, "remaining", stats.entries, "totalBytes", stats.totalBytes)
		rc.metrics.IncrementCacheEvictionCount(ctx, int64(stats.evicted), rc.lggr)
	}
	if stats.stored {
		rc.metrics.RecordCacheSize(ctx, int64(stats.entries), rc.lggr)
		rc.metrics.RecordCacheSizeBytes(ctx, stats.totalBytes, rc.lggr)
	}
}

// DeleteExpired removes entries older than the TTL, then evicts the oldest entries if the cache
// is still over its bounds, which happens when a limit has been lowered since they were stored.
func (rc *responseCache) DeleteExpired(ctx context.Context) int {
	bounds := rc.bounds(ctx)
	rc.cacheMu.Lock()
	defer rc.cacheMu.Unlock()
	now := time.Now()
	var expiredCount int
	for key, cachedResp := range rc.cache {
		if now.After(cachedResp.storedAt.Add(rc.ttl)) {
			rc.removeLocked(key, cachedResp)
			expiredCount++
		}
	}
	evicted := rc.evictLocked(bounds, 0, 0)
	rc.lggr.Debugw("Removed expired cached HTTP responses", "count", expiredCount, "evicted", evicted, "remaining", len(rc.cache), "totalBytes", rc.totalBytes)
	rc.metrics.IncrementCacheCleanUpCount(ctx, int64(expiredCount), rc.lggr)
	if evicted > 0 {
		rc.metrics.IncrementCacheEvictionCount(ctx, int64(evicted), rc.lggr)
	}
	rc.metrics.RecordCacheSize(ctx, int64(len(rc.cache)), rc.lggr)
	rc.metrics.RecordCacheSizeBytes(ctx, rc.totalBytes, rc.lggr)
	return expiredCount
}
