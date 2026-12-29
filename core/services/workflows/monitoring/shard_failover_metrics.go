package monitoring

import (
	"context"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/smartcontractkit/chainlink-common/pkg/beholder"
)

// Outcome values for platform_shard_failover_cache_exit (low cardinality).
const (
	ShardFailoverCacheExitDrained  = "drained"
	ShardFailoverCacheExitReplayed = "replayed"
	ShardFailoverCacheExitExpired  = "expired"
	ShardFailoverCacheExitClosed   = "closed"
	ShardFailoverCacheExitEvicted  = "evicted"
)

// Outcome values for platform_shard_failover_replay (low cardinality).
const (
	ShardFailoverReplaySucceeded = "succeeded"
	ShardFailoverReplayFailed    = "failed"
	ShardFailoverReplayMiss      = "miss"
)

// Outcome values for platform_shard_failover_deferred_events (low cardinality).
const (
	ShardFailoverAutoDeferredConcurrencyLimit  = "concurrency_limit"
	ShardFailoverAutoDeferredLimiterError      = "limiter_error"
	ShardFailoverAutoDeferredGateClosed        = "gate_closed"
	ShardFailoverAutoDeferredOrchestratorError = "orchestrator_error"
)

// Outcome values for platform_shard_failover_status_update_sent (low cardinality).
const (
	ShardFailoverStatusUpdateSent        = "sent"
	ShardFailoverStatusUpdateSendError   = "send_error"
	ShardFailoverStatusUpdateNoSecondary = "no_secondary"
)

// Status values for platform_shard_failover_status_update_received (low cardinality).
const (
	ShardFailoverStatusUpdateSuccess     = "success"
	ShardFailoverStatusUpdateUserError   = "user_error"
	ShardFailoverStatusUpdateSystemError = "system_error"
	ShardFailoverStatusUpdateUnspecified = "unspecified"
)

// Reason values for platform_shard_failover_status_update_rejected (low cardinality).
const (
	ShardFailoverStatusUpdateRejectedNoHandler        = "no_handler"
	ShardFailoverStatusUpdateRejectedNoPrimaryDON     = "no_primary_don"
	ShardFailoverStatusUpdateRejectedPeerNotInPrimary = "peer_not_in_primary"
	ShardFailoverStatusUpdateRejectedUnmarshal        = "unmarshal"
)

// Outcome values for platform_shard_failover_quorum (low cardinality).
const (
	ShardFailoverQuorumDelivered = "delivered"
	ShardFailoverQuorumExpired   = "expired"
)

// ShardFailoverMetrics are the process-global failover instruments, emitted by
// the per-workflow ShardFailoverManager instances, the syncer and the shard
// failover communicator through the shared unlabeled meter. The instruments
// are per-node aggregates with no per-workflow labels, so all managers on this node emit through this one
// singleton: cachedEvents is an up/down counter whose value is the node-wide
// number of currently cached events (OTel translates it to a Prometheus
// gauge) — every manager's +1 on cache and -n on exit sums into it, whereas a
// plain gauge would be last-writer-wins and hide the other managers' events.
type ShardFailoverMetrics struct {
	enabledGauge          metric.Int64Gauge
	triggerCachedCounter  metric.Int64Counter
	cachedEvents          metric.Int64UpDownCounter
	cacheExitCounter      metric.Int64Counter
	replayCounter         metric.Int64Counter
	deferredEvents        metric.Int64UpDownCounter
	replayDurationSeconds metric.Float64Histogram

	statusUpdateSentCounter     metric.Int64Counter
	statusUpdateReceivedCounter metric.Int64Counter
	statusUpdateRejectedCounter metric.Int64Counter
	quorumCounter               metric.Int64Counter
}

var (
	globalShardFailoverMetricsMu     sync.Mutex
	globalShardFailoverMetrics       *ShardFailoverMetrics
	globalShardFailoverMetricsClient *beholder.Client
)

// GlobalShardFailoverMetrics binds the shard failover instruments to the meter
// of the current global beholder client. beholder starts out with a noop
// client and only receives the real one via SetClient during boot, so a
// binding made too early must not be cached for the life of the process
// (every metric would be silently dropped). The binding is therefore retried
// whenever the global client changes, mirroring how the rest of the codebase
// reads beholder.GetMeter() at call time instead of caching it. Failures are
// not cached either: a later call retries the registration.
func GlobalShardFailoverMetrics() (*ShardFailoverMetrics, error) {
	client := beholder.GetClient()
	globalShardFailoverMetricsMu.Lock()
	defer globalShardFailoverMetricsMu.Unlock()
	if globalShardFailoverMetrics != nil && globalShardFailoverMetricsClient == client {
		return globalShardFailoverMetrics, nil
	}
	m, err := newShardFailoverMetricsWithMeter(client.Meter)
	if err != nil {
		return nil, err
	}
	globalShardFailoverMetrics, globalShardFailoverMetricsClient = m, client
	return m, nil
}

func newShardFailoverMetrics() (*ShardFailoverMetrics, error) {
	return newShardFailoverMetricsWithMeter(beholder.GetMeter())
}

// newShardFailoverMetricsWithMeter registers the shard failover instruments on
// the given meter instead of the global beholder meter.
func newShardFailoverMetricsWithMeter(meter metric.Meter) (*ShardFailoverMetrics, error) {
	m := &ShardFailoverMetrics{}
	var err error
	m.enabledGauge, err = meter.Int64Gauge("platform_shard_failover_enabled",
		metric.WithDescription("Whether sharding failover is enabled on this node (1) or not (0)"))
	if err != nil {
		return nil, err
	}
	m.triggerCachedCounter, err = meter.Int64Counter("platform_shard_failover_trigger_cached",
		metric.WithDescription("Trigger events cached on a secondary shard for potential failover replay"))
	if err != nil {
		return nil, err
	}
	m.cachedEvents, err = meter.Int64UpDownCounter("platform_shard_failover_cached_events",
		metric.WithDescription("Trigger events currently cached for failover replay, node-wide across all failover managers on this node"))
	if err != nil {
		return nil, err
	}
	m.cacheExitCounter, err = meter.Int64Counter("platform_shard_failover_cache_exit",
		metric.WithDescription("Cached failover trigger events leaving the cache, by outcome: drained (verdict arrived), replayed (popped for replay), expired (pruned without a verdict), closed (manager shut down with events still cached), evicted (oldest event dropped because the cache was full)"))
	if err != nil {
		return nil, err
	}
	m.replayCounter, err = meter.Int64Counter("platform_shard_failover_replay",
		metric.WithDescription("Failover replays of cached trigger events, by outcome: succeeded, failed, miss (no cached event for the triggerEventID)"))
	if err != nil {
		return nil, err
	}
	m.deferredEvents, err = meter.Int64UpDownCounter("platform_shard_failover_deferred_events",
		metric.WithDescription("Due trigger events currently left cached because the last timeout-based failover pass stopped early, node-wide across all failover managers on this node, by outcome: concurrency_limit (execution concurrency limit reached), limiter_error (limiter failed for another reason), gate_closed (timeout-based failover gate closed), orchestrator_error (shard ownership lookup failed)"))
	if err != nil {
		return nil, err
	}
	m.replayDurationSeconds, err = meter.Float64Histogram("platform_shard_failover_replay_duration_seconds",
		metric.WithDescription("Duration of failover replays of cached trigger events"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(0.25, 0.5, 1, 2, 5, 10, 30, 120, 300))
	if err != nil {
		return nil, err
	}
	m.statusUpdateSentCounter, err = meter.Int64Counter("platform_shard_failover_status_update_sent",
		metric.WithDescription("ExecutionStatusUpdate sends from the primary shard towards the secondary shard, by outcome: sent (every member send succeeded), send_error (marshal or a member send failed), no_secondary (no secondary DON to send to)"))
	if err != nil {
		return nil, err
	}
	m.statusUpdateReceivedCounter, err = meter.Int64Counter("platform_shard_failover_status_update_received",
		metric.WithDescription("ExecutionStatusUpdate messages accepted by the failover communicator after validation, by status of the update: success, user_error, system_error, unspecified"))
	if err != nil {
		return nil, err
	}
	m.statusUpdateRejectedCounter, err = meter.Int64Counter("platform_shard_failover_status_update_rejected",
		metric.WithDescription("ExecutionStatusUpdate messages rejected by the failover communicator before quorum tracking, by reason: no_handler, no_primary_don, peer_not_in_primary, unmarshal"))
	if err != nil {
		return nil, err
	}
	m.quorumCounter, err = meter.Int64Counter("platform_shard_failover_quorum",
		metric.WithDescription("ExecutionStatusUpdate quorum outcomes on the failover communicator: delivered (2F+1 matching reports from the primary DON), expired (pending reports pruned without ever reaching quorum)"))
	if err != nil {
		return nil, err
	}
	return m, nil
}

// SetFailoverEnabled records whether the sharding failover gate is open.
func (m *ShardFailoverMetrics) SetFailoverEnabled(ctx context.Context, enabled bool) {
	if m == nil {
		return
	}
	enabledVal := int64(0)
	if enabled {
		enabledVal = 1
	}
	m.enabledGauge.Record(ctx, enabledVal)
}

// RecordTriggerCached counts one trigger event cached for failover and bumps
// the node-wide cached-events total.
func (m *ShardFailoverMetrics) RecordTriggerCached(ctx context.Context) {
	if m == nil {
		return
	}
	m.triggerCachedCounter.Add(ctx, 1)
	m.cachedEvents.Add(ctx, 1)
}

// RecordCacheExit counts n cached events leaving the cache and lowers the
// node-wide cached-events total by n. outcome must be a
// ShardFailoverCacheExit* constant.
func (m *ShardFailoverMetrics) RecordCacheExit(ctx context.Context, outcome string, n int64) {
	if m == nil {
		return
	}
	m.cacheExitCounter.Add(ctx, n, metric.WithAttributes(attribute.String("outcome", outcome)))
	m.cachedEvents.Add(ctx, -n)
}

// RecordReplay counts one failover replay attempt. outcome must be a
// ShardFailoverReplay* constant.
func (m *ShardFailoverMetrics) RecordReplay(ctx context.Context, outcome string) {
	if m == nil {
		return
	}
	m.replayCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
}

// AddDeferredEvents moves the node-wide deferred-events total for outcome by
// delta. outcome must be a ShardFailoverAutoDeferred* constant.
func (m *ShardFailoverMetrics) AddDeferredEvents(ctx context.Context, outcome string, delta int64) {
	if m == nil {
		return
	}
	m.deferredEvents.Add(ctx, delta, metric.WithAttributes(attribute.String("outcome", outcome)))
}

// RecordReplayDuration records the duration of one failover replay, in
// fractional seconds. outcome must be a ShardFailoverReplay* constant.
func (m *ShardFailoverMetrics) RecordReplayDuration(ctx context.Context, outcome string, d time.Duration) {
	if m == nil {
		return
	}
	m.replayDurationSeconds.Record(ctx, d.Seconds(), metric.WithAttributes(attribute.String("outcome", outcome)))
}

// RecordStatusUpdateSent counts one forwarded ExecutionStatusUpdate. outcome
// must be a ShardFailoverStatusUpdate{Sent,SendError,NoSecondary} constant.
func (m *ShardFailoverMetrics) RecordStatusUpdateSent(ctx context.Context, outcome string) {
	if m == nil {
		return
	}
	m.statusUpdateSentCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
}

// RecordStatusUpdateReceived counts one validated ExecutionStatusUpdate
// message. status must be a ShardFailoverStatusUpdate{Success,UserError,
// SystemError,Unspecified} constant.
func (m *ShardFailoverMetrics) RecordStatusUpdateReceived(ctx context.Context, status string) {
	if m == nil {
		return
	}
	m.statusUpdateReceivedCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("status", status)))
}

// RecordStatusUpdateRejected counts one ExecutionStatusUpdate message dropped
// before quorum tracking. reason must be a
// ShardFailoverStatusUpdateRejected* constant.
func (m *ShardFailoverMetrics) RecordStatusUpdateRejected(ctx context.Context, reason string) {
	if m == nil {
		return
	}
	m.statusUpdateRejectedCounter.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", reason)))
}

// RecordQuorum counts n quorum outcomes (a prune can expire a batch of pending
// reports at once). outcome must be a ShardFailoverQuorum* constant.
func (m *ShardFailoverMetrics) RecordQuorum(ctx context.Context, outcome string, n int64) {
	if m == nil {
		return
	}
	m.quorumCounter.Add(ctx, n, metric.WithAttributes(attribute.String("outcome", outcome)))
}
