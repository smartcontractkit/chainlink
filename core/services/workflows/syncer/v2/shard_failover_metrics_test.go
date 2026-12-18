package v2

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/smartcontractkit/chainlink-common/pkg/beholder"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	ringpb "github.com/smartcontractkit/chainlink-protos/ring/go"
	"github.com/smartcontractkit/chainlink/v2/core/logger"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/monitoring"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/shardownership"
	wfTypes "github.com/smartcontractkit/chainlink/v2/core/services/workflows/types"
	v2 "github.com/smartcontractkit/chainlink/v2/core/services/workflows/v2"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/v2/triggers"
)

// shardFailoverReader receives every metric emitted through beholder.GetMeter()
// for the duration of the test binary. TestMain installs it before any test
// runs, so the GlobalShardFailoverMetrics singleton binds to it regardless of
// which test emits first, and these tests assert on before/after deltas
// because the counters are process-global.
var shardFailoverReader *sdkmetric.ManualReader

func TestMain(m *testing.M) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	client := beholder.NoopClientConfig{}.New()
	client.Meter = mp.Meter("shard-failover-test")
	client.MeterProvider = mp
	beholder.SetClient(client)
	shardFailoverReader = reader
	code := m.Run()
	_ = mp.Shutdown(context.Background())
	os.Exit(code)
}

type failoverTotals struct {
	triggerCached int64
	cacheExit     map[string]int64
	replay        map[string]int64
	replayCount   map[string]uint64
	autoDeferred  map[string]int64
}

func collectFailoverTotals(t *testing.T) failoverTotals {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, shardFailoverReader.Collect(t.Context(), &rm))
	totals := failoverTotals{cacheExit: map[string]int64{}, replay: map[string]int64{}, replayCount: map[string]uint64{}, autoDeferred: map[string]int64{}}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case "platform_shard_failover_trigger_cached":
				if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
					for _, dp := range sum.DataPoints {
						totals.triggerCached += dp.Value
					}
				}
			case "platform_shard_failover_cache_exit":
				if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
					for _, dp := range sum.DataPoints {
						totals.cacheExit[failoverOutcome(dp.Attributes)] += dp.Value
					}
				}
			case "platform_shard_failover_replay":
				if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
					for _, dp := range sum.DataPoints {
						totals.replay[failoverOutcome(dp.Attributes)] += dp.Value
					}
				}
			case "platform_shard_failover_deferred_events":
				if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
					for _, dp := range sum.DataPoints {
						totals.autoDeferred[failoverOutcome(dp.Attributes)] += dp.Value
					}
				}
			case "platform_shard_failover_replay_duration_seconds":
				if h, ok := m.Data.(metricdata.Histogram[float64]); ok {
					for _, dp := range h.DataPoints {
						totals.replayCount[failoverOutcome(dp.Attributes)] += dp.Count
					}
				}
			}
		}
	}
	return totals
}

// failoverGauge returns the current value of a failover gauge or up/down
// counter (the cached-events instrument reports as a non-monotonic sum).
func failoverGauge(t *testing.T, name string) (int64, bool) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, shardFailoverReader.Collect(t.Context(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			switch data := m.Data.(type) {
			case metricdata.Gauge[int64]:
				for _, dp := range data.DataPoints {
					return dp.Value, true
				}
			case metricdata.Sum[int64]:
				for _, dp := range data.DataPoints {
					return dp.Value, true
				}
			}
		}
	}
	return 0, false
}

// syncerHistogramCounts returns the samples recorded so far by a syncer
// histogram, keyed by its "success" label ("" when it has none).
func syncerHistogramCounts(t *testing.T, name string) map[string]uint64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, shardFailoverReader.Collect(t.Context(), &rm))
	counts := map[string]uint64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if h, ok := m.Data.(metricdata.Histogram[int64]); ok && m.Name == name {
				for _, dp := range h.DataPoints {
					success, _ := dp.Attributes.Value(attribute.Key("success"))
					counts[success.AsString()] += dp.Count
				}
			}
		}
	}
	return counts
}

func failoverOutcome(attrs attribute.Set) string {
	if v, ok := attrs.Value(attribute.Key("outcome")); ok {
		return v.AsString()
	}
	return ""
}

// newFailoverTestManager wraps a recording engine in a secondary-shard manager
// whose failover gate is open, so trigger events are cached.
func newFailoverTestManager(t *testing.T, engine *recordingEngine) *ShardFailoverManager {
	t.Helper()
	return newAdmissionTestManager(t, engine, ShardFailoverManagerConfig{
		ShardingEnabled: true,
		ShardResolver:   secondaryResolver,
		Failover:        FailoverConfig{ShardingFailoverGate: limits.NewGateLimiter(true)},
	})
}

// TestShardFailoverManager_CacheExitFunnel proves the cache-exit funnel
// invariant: cached = drained + replayed + expired + closed + still-cached.
// Every cached event leaves exactly one counted exit, a verdict for an event
// that was never cached is not an exit, and replays record their outcome and
// duration. The cached-events metric is a node-wide total across all managers,
// so it is asserted as a delta from its pre-test value (the singleton
// accumulates across tests in this package).
//
//nolint:paralleltest // asserts deltas on process-global failover metrics
func TestShardFailoverManager_CacheExitFunnel(t *testing.T) {
	ctx := t.Context()
	m := newFailoverTestManager(t, &recordingEngine{})
	failing := newFailoverTestManager(t, &recordingEngine{execErr: errors.New("engine boom")})

	before := collectFailoverTotals(t)
	cachedBaseline, _ := failoverGauge(t, "platform_shard_failover_cached_events")

	for _, id := range []string{"evt-drain", "evt-replay", "evt-expire", "evt-keep"} {
		require.ErrorIs(t, m.Admit(ctx, testCoordinatedEvent(id)), triggers.ErrAdmissionCached)
	}
	require.ErrorIs(t, failing.Admit(ctx, testCoordinatedEvent("evt-fail")), triggers.ErrAdmissionCached)

	// A SUCCESS verdict drains one cached event; a verdict for an event that was
	// never cached must not count as an exit.
	m.HandleExecutionStatusUpdate(&ringpb.ExecutionStatusUpdate{TriggerEventId: "evt-drain", Status: ringpb.ExecutionStatus_EXECUTION_STATUS_SUCCESS})
	m.HandleExecutionStatusUpdate(&ringpb.ExecutionStatusUpdate{TriggerEventId: "evt-uncached", Status: ringpb.ExecutionStatus_EXECUTION_STATUS_USER_ERROR})

	// A SYSTEM_ERROR verdict replays the cached event, succeeding on one manager
	// and failing on the other.
	m.HandleExecutionStatusUpdate(&ringpb.ExecutionStatusUpdate{TriggerEventId: "evt-replay", Status: ringpb.ExecutionStatus_EXECUTION_STATUS_SYSTEM_ERROR})
	failing.HandleExecutionStatusUpdate(&ringpb.ExecutionStatusUpdate{TriggerEventId: "evt-fail", Status: ringpb.ExecutionStatus_EXECUTION_STATUS_SYSTEM_ERROR})
	m.replayWG.Wait()
	failing.replayWG.Wait()

	// The 10-minute prune expires the event whose verdict never arrived.
	m.mu.Lock()
	ce := m.cache["evt-expire"]
	ce.cachedAt = time.Now().Add(-cachedExpiry - time.Minute)
	m.cache["evt-expire"] = ce
	m.mu.Unlock()
	m.pruneExpiredCachedEvents(ctx)

	after := collectFailoverTotals(t)

	cached := after.triggerCached - before.triggerCached
	drained := after.cacheExit[monitoring.ShardFailoverCacheExitDrained] - before.cacheExit[monitoring.ShardFailoverCacheExitDrained]
	replayed := after.cacheExit[monitoring.ShardFailoverCacheExitReplayed] - before.cacheExit[monitoring.ShardFailoverCacheExitReplayed]
	expired := after.cacheExit[monitoring.ShardFailoverCacheExitExpired] - before.cacheExit[monitoring.ShardFailoverCacheExitExpired]
	closed := after.cacheExit[monitoring.ShardFailoverCacheExitClosed] - before.cacheExit[monitoring.ShardFailoverCacheExitClosed]
	stillCached := int64(len(m.cacheIDs()) + len(failing.cacheIDs()))

	assert.Equal(t, int64(5), cached, "events cached across both managers")
	assert.Equal(t, int64(1), drained, "drained exits")
	assert.Equal(t, int64(2), replayed, "replayed exits")
	assert.Equal(t, int64(1), expired, "expired exits")
	assert.Equal(t, int64(0), closed, "closed exits")
	assert.Equal(t, int64(1), stillCached, "events still cached")
	assert.Equal(t, cached, drained+replayed+expired+closed+stillCached, "cache funnel invariant")

	assert.Equal(t, int64(1), after.replay[monitoring.ShardFailoverReplaySucceeded]-before.replay[monitoring.ShardFailoverReplaySucceeded])
	assert.Equal(t, int64(1), after.replay[monitoring.ShardFailoverReplayFailed]-before.replay[monitoring.ShardFailoverReplayFailed])
	assert.Equal(t, uint64(1), after.replayCount[monitoring.ShardFailoverReplaySucceeded]-before.replayCount[monitoring.ShardFailoverReplaySucceeded])
	assert.Equal(t, uint64(1), after.replayCount[monitoring.ShardFailoverReplayFailed]-before.replayCount[monitoring.ShardFailoverReplayFailed])

	cachedGauge, ok := failoverGauge(t, "platform_shard_failover_cached_events")
	require.True(t, ok, "cached_events metric recorded")
	assert.Equal(t, cachedBaseline+stillCached, cachedGauge, "cached_events metric tracks the node-wide total across managers")
}

// TestShardFailoverManager_ReplayMiss covers the miss replay outcome: a
// SYSTEM_ERROR verdict for a trigger event that was never cached counts as a
// miss and leaves the cache funnel untouched.
//
//nolint:paralleltest // asserts deltas on process-global failover metrics
func TestShardFailoverManager_ReplayMiss(t *testing.T) {
	m := newFailoverTestManager(t, &recordingEngine{})

	before := collectFailoverTotals(t)

	m.HandleExecutionStatusUpdate(&ringpb.ExecutionStatusUpdate{
		TriggerEventId: "evt-never-cached",
		Status:         ringpb.ExecutionStatus_EXECUTION_STATUS_SYSTEM_ERROR,
	})

	after := collectFailoverTotals(t)

	assert.Equal(t, int64(1), after.replay[monitoring.ShardFailoverReplayMiss]-before.replay[monitoring.ShardFailoverReplayMiss], "miss replays")
	assert.Equal(t, int64(0), after.triggerCached-before.triggerCached, "nothing was cached")
	for _, outcome := range []string{
		monitoring.ShardFailoverCacheExitDrained,
		monitoring.ShardFailoverCacheExitReplayed,
		monitoring.ShardFailoverCacheExitExpired,
	} {
		assert.Equal(t, int64(0), after.cacheExit[outcome]-before.cacheExit[outcome], "no cache exit for outcome %s", outcome)
	}
	assert.Empty(t, m.cacheIDs(), "the cache stays empty")
}

// TestShardFailoverManager_PruneExpiresCachedEvents covers the expired exit:
// events older than the 10-minute expiry are pruned with no verdict ever
// arriving, and the cached_events metric returns to its pre-test value (the
// node-wide total drops by the pruned batch; 0 when nothing else is cached).
//
//nolint:paralleltest // asserts deltas on process-global failover metrics
func TestShardFailoverManager_PruneExpiresCachedEvents(t *testing.T) {
	ctx := t.Context()
	m := newFailoverTestManager(t, &recordingEngine{})

	before := collectFailoverTotals(t)
	cachedBaseline, _ := failoverGauge(t, "platform_shard_failover_cached_events")

	require.ErrorIs(t, m.Admit(ctx, testCoordinatedEvent("evt-1")), triggers.ErrAdmissionCached)
	require.ErrorIs(t, m.Admit(ctx, testCoordinatedEvent("evt-2")), triggers.ErrAdmissionCached)

	m.mu.Lock()
	for id, ce := range m.cache {
		ce.cachedAt = time.Now().Add(-cachedExpiry - time.Minute)
		m.cache[id] = ce
	}
	m.mu.Unlock()
	m.pruneExpiredCachedEvents(ctx)

	after := collectFailoverTotals(t)

	assert.Equal(t, int64(2), after.cacheExit[monitoring.ShardFailoverCacheExitExpired]-before.cacheExit[monitoring.ShardFailoverCacheExitExpired], "expired exits")
	assert.Empty(t, m.cacheIDs(), "cache emptied by the prune")
	cachedGauge, ok := failoverGauge(t, "platform_shard_failover_cached_events")
	require.True(t, ok, "cached_events metric recorded")
	assert.Equal(t, cachedBaseline, cachedGauge, "cached_events metric back to its pre-test value after the prune")
}

// TestShardFailoverManager_CloseExitsCachedEvents covers the closed exit: a
// manager shut down with events still in its cache (workflow paused or
// deleted) counts them all as one exit batch, so the node-wide cached-events
// total returns to its pre-test value instead of drifting up for the life of
// the process.
//
//nolint:paralleltest // asserts deltas on process-global failover metrics
func TestShardFailoverManager_CloseExitsCachedEvents(t *testing.T) {
	ctx := t.Context()
	m := newFailoverTestManager(t, &recordingEngine{})

	before := collectFailoverTotals(t)
	cachedBaseline, _ := failoverGauge(t, "platform_shard_failover_cached_events")

	require.ErrorIs(t, m.Admit(ctx, testCoordinatedEvent("evt-close-1")), triggers.ErrAdmissionCached)
	require.ErrorIs(t, m.Admit(ctx, testCoordinatedEvent("evt-close-2")), triggers.ErrAdmissionCached)

	require.NoError(t, m.close())

	after := collectFailoverTotals(t)

	assert.Equal(t, int64(2), after.cacheExit[monitoring.ShardFailoverCacheExitClosed]-before.cacheExit[monitoring.ShardFailoverCacheExitClosed], "closed exits")
	assert.Empty(t, m.cacheIDs(), "cache cleared by close")
	cachedNow, ok := failoverGauge(t, "platform_shard_failover_cached_events")
	require.True(t, ok, "cached_events metric recorded")
	assert.Equal(t, cachedBaseline, cachedNow, "cached_events metric back to its pre-test value after close")
}

// TestShardFailoverManager_RedeliveredEventIDNotRecounted covers a redelivered
// trigger event: it overwrites its own cache entry without recounting, so
// trigger_cached and the node-wide cached-events total each gain exactly one.
//
//nolint:paralleltest // asserts deltas on process-global failover metrics
func TestShardFailoverManager_RedeliveredEventIDNotRecounted(t *testing.T) {
	ctx := t.Context()
	m := newFailoverTestManager(t, &recordingEngine{})

	before := collectFailoverTotals(t)
	cachedBaseline, _ := failoverGauge(t, "platform_shard_failover_cached_events")

	require.ErrorIs(t, m.Admit(ctx, testCoordinatedEvent("evt-redeliver")), triggers.ErrAdmissionCached)
	require.ErrorIs(t, m.Admit(ctx, testCoordinatedEvent("evt-redeliver")), triggers.ErrAdmissionCached)

	after := collectFailoverTotals(t)
	cachedNow, ok := failoverGauge(t, "platform_shard_failover_cached_events")
	require.True(t, ok, "cached_events metric recorded")

	assert.Equal(t, int64(1), after.triggerCached-before.triggerCached, "redelivery recounted as a new cached event")
	assert.Equal(t, cachedBaseline+1, cachedNow, "node-wide cached-events total counts the redelivered event once")
	assert.Len(t, m.cacheIDs(), 1, "redelivery overwrote its own cache entry")
}

// TestShardFailoverManager_TimeoutBasedFailoverCacheExits covers the two
// timeout-based pop paths: a due event dropped because this shard owns the
// workflow again exits as drained, while a due event auto-executed by this
// shard exits as replayed.
//
//nolint:paralleltest // asserts deltas on process-global failover metrics
func TestShardFailoverManager_TimeoutBasedFailoverCacheExits(t *testing.T) {
	ctx := t.Context()
	eng := &recordingEngine{}
	resolver := &switchableShardResolver{ownerDON: 1, found: true}
	m := newTimeoutBasedFailoverManager(t, eng, &fakeGateLimiter{open: true}, &fakeWindowLimiter{window: 10 * time.Millisecond}, resolver)

	before := collectFailoverTotals(t)

	// The event is due while this shard owns the workflow again: dropped, not executed.
	require.ErrorIs(t, m.admissionCheck(ctx, timeoutBasedFailoverTestEvent("evt-owner-again")), v2.ErrAdmissionCache)
	time.Sleep(15 * time.Millisecond)
	resolver.setOwner(2)
	m.executeDueTimeoutBasedFailovers(ctx)
	assert.Empty(t, eng.executedIDs(), "cached event executed although this shard became the owner again")
	assert.Empty(t, m.cacheIDs(), "owner-again event left the cache without a replayed exit")

	// The event is due while this shard is still the secondary: auto-executed.
	resolver.setOwner(1)
	require.ErrorIs(t, m.admissionCheck(ctx, timeoutBasedFailoverTestEvent("evt-auto")), v2.ErrAdmissionCache)
	time.Sleep(15 * time.Millisecond)
	m.executeDueTimeoutBasedFailovers(ctx)
	assert.Eventually(t, func() bool {
		ids := eng.executedIDs()
		return len(ids) == 1 && ids[0] == "evt-auto"
	}, 5*time.Second, 10*time.Millisecond, "cached event was not auto-executed after the failover window elapsed")

	after := collectFailoverTotals(t)

	assert.Equal(t, int64(1), after.cacheExit[monitoring.ShardFailoverCacheExitDrained]-before.cacheExit[monitoring.ShardFailoverCacheExitDrained], "owner-again drop exits as drained")
	assert.Equal(t, int64(1), after.cacheExit[monitoring.ShardFailoverCacheExitReplayed]-before.cacheExit[monitoring.ShardFailoverCacheExitReplayed], "auto-execution exits as replayed")
	assert.Empty(t, m.cacheIDs())
}

// TestWorkflowRegistry_ShardFailoverEnabledGauge covers the failover gate
// evaluation in the shard filter: the enabled gauge follows the gate per sync
// tick.
//
//nolint:paralleltest // asserts on process-global failover metrics
func TestWorkflowRegistry_ShardFailoverEnabledGauge(t *testing.T) {
	ctx := t.Context()
	wf := wfTypes.WorkflowID([32]byte{1})
	workflows := []WorkflowMetadataView{{WorkflowID: wf, WorkflowName: "wf1"}}
	client := &mockShardMappingClient{mappings: map[string]uint32{wf.Hex(): 0}}

	newReg := func(gate limits.GateLimiter) *workflowRegistry {
		return &workflowRegistry{
			shardResolver:        shardownership.NewRingOCRShardResolver(client, logger.TestLogger(t)),
			myDonID:              1,
			shardingEnabled:      true,
			shardingFailoverGate: gate,
		}
	}

	wr := newReg(limits.NewGateLimiter(true))
	_, err := wr.filterWorkflowsByShard(ctx, workflows)
	require.NoError(t, err)
	enabled, ok := failoverGauge(t, "platform_shard_failover_enabled")
	require.True(t, ok, "enabled gauge recorded")
	assert.Equal(t, int64(1), enabled, "failover enabled")

	wr = newReg(limits.NewGateLimiter(false))
	_, err = wr.filterWorkflowsByShard(ctx, workflows)
	require.NoError(t, err)
	enabled, ok = failoverGauge(t, "platform_shard_failover_enabled")
	require.True(t, ok, "enabled gauge recorded")
	assert.Equal(t, int64(0), enabled, "failover disabled")
}

//nolint:paralleltest // asserts deltas on process-global failover metrics
func TestShardFailoverMetrics_DeferredEventsTracksEventsWaitingForSlot(t *testing.T) {
	cl, le := monitoring.ShardFailoverAutoDeferredConcurrencyLimit, monitoring.ShardFailoverAutoDeferredLimiterError
	start := collectFailoverTotals(t)
	delta := func(outcome string) int64 {
		return collectFailoverTotals(t).autoDeferred[outcome] - start.autoDeferred[outcome]
	}

	eng := &releasableEngine{release: make(chan struct{})}
	t.Cleanup(func() { close(eng.release) })
	m := newConcurrencyTestManager(t, &eng.recordingEngine, limits.GlobalResourcePoolLimiter(2), "evt-1", "evt-2", "evt-3", "evt-4", "evt-5")
	m.SetEngine(eng)

	m.executeDueTimeoutBasedFailovers(t.Context())
	assert.Equal(t, int64(3), delta(cl), "deferred_events must equal the due events left cached")

	m.executeDueTimeoutBasedFailovers(t.Context())
	assert.Equal(t, int64(3), delta(cl), "a later pass must not count the same waiting events again")

	eng.release <- struct{}{}
	require.Eventually(t, func() bool {
		m.executeDueTimeoutBasedFailovers(t.Context())
		return len(eng.executedIDs()) == 3
	}, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, int64(2), delta(cl), "deferred_events must drop when a waiting event runs")

	require.NoError(t, m.close())
	assert.Equal(t, int64(0), delta(cl), "close must remove this manager's deferred events")

	m2 := newConcurrencyTestManager(t, &recordingEngine{}, &countingLimiter{useErr: errors.New("limiter stopped")}, "evt-1", "evt-2")
	m2.executeDueTimeoutBasedFailovers(t.Context())
	assert.Equal(t, int64(2), delta(le))
	require.NoError(t, m2.close())
	assert.Equal(t, int64(0), delta(le))
}

//nolint:paralleltest // asserts deltas on process-global failover metrics
func TestShardFailoverMetrics_DeferredEventsTracksEventsHeldByClosedGate(t *testing.T) {
	gc := monitoring.ShardFailoverAutoDeferredGateClosed
	start := collectFailoverTotals(t)
	delta := func() int64 {
		return collectFailoverTotals(t).autoDeferred[gc] - start.autoDeferred[gc]
	}

	eng := &recordingEngine{}
	gate := &fakeGateLimiter{open: true}
	m := newTimeoutBasedFailoverManager(t, eng, gate, &fakeWindowLimiter{window: 10 * time.Millisecond}, &switchableShardResolver{ownerDON: 1, found: true})
	require.ErrorIs(t, m.admissionCheck(t.Context(), timeoutBasedFailoverTestEvent("evt-1")), v2.ErrAdmissionCache)
	require.ErrorIs(t, m.admissionCheck(t.Context(), timeoutBasedFailoverTestEvent("evt-2")), v2.ErrAdmissionCache)
	time.Sleep(15 * time.Millisecond)

	gate.setOpen(false)
	m.executeDueTimeoutBasedFailovers(t.Context())
	assert.Equal(t, int64(2), delta(), "deferred_events must count due events held by a closed gate")
	assert.Len(t, m.cacheIDs(), 2)

	gate.setOpen(true)
	m.executeDueTimeoutBasedFailovers(t.Context())
	require.Eventually(t, func() bool {
		return len(eng.executedIDs()) == 2
	}, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, int64(0), delta(), "deferred_events must drop once the gate opens and the events run")
}

//nolint:paralleltest // asserts deltas on process-global failover metrics
func TestShardFailoverManager_CacheLimitEvictsOldest(t *testing.T) {
	start := collectFailoverTotals(t)
	m := newFailoverTestManager(t, &recordingEngine{})
	m.cfg.Failover.CacheLimit = limits.NewUpperBoundLimiter(2)

	for _, id := range []string{"evt-1", "evt-2", "evt-3"} {
		require.ErrorIs(t, m.admissionCheck(t.Context(), testCoordinatedEvent(id)), v2.ErrAdmissionCache)
		time.Sleep(time.Millisecond)
	}
	assert.ElementsMatch(t, []string{"evt-2", "evt-3"}, m.cacheIDs(), "the oldest event must be evicted when the cache is full")

	require.ErrorIs(t, m.admissionCheck(t.Context(), testCoordinatedEvent("evt-3")), v2.ErrAdmissionCache)
	assert.ElementsMatch(t, []string{"evt-2", "evt-3"}, m.cacheIDs(), "a redelivered event must not evict another")

	after := collectFailoverTotals(t)
	assert.Equal(t, int64(1), after.cacheExit[monitoring.ShardFailoverCacheExitEvicted]-start.cacheExit[monitoring.ShardFailoverCacheExitEvicted])
}

//nolint:paralleltest // asserts deltas on process-global failover metrics
func TestShardFailoverMetrics_DeferredEventsTracksEventsHeldByOrchestratorError(t *testing.T) {
	oe := monitoring.ShardFailoverAutoDeferredOrchestratorError
	start := collectFailoverTotals(t)
	delta := func() int64 {
		return collectFailoverTotals(t).autoDeferred[oe] - start.autoDeferred[oe]
	}

	eng := &recordingEngine{}
	m := newConcurrencyTestManager(t, eng, &countingLimiter{}, "evt-1", "evt-2")
	resolver := m.cfg.ShardResolver
	m.cfg.ShardResolver = erroringShardResolver{}

	m.executeDueTimeoutBasedFailovers(t.Context())
	assert.Equal(t, int64(2), delta(), "deferred_events must count due events held by a failed ownership lookup")
	assert.Len(t, m.cacheIDs(), 2)

	m.cfg.ShardResolver = resolver
	m.executeDueTimeoutBasedFailovers(t.Context())
	require.Eventually(t, func() bool {
		return len(eng.executedIDs()) == 2
	}, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, int64(0), delta(), "deferred_events must drop once the lookup succeeds and the events run")
}
