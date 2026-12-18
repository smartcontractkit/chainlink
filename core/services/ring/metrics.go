package ring

import (
	"context"
	"strconv"
	"sync"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/smartcontractkit/chainlink-common/pkg/beholder"
	ringpb "github.com/smartcontractkit/chainlink-protos/ring/go"
)

// Values of the platform_shard_routing_state gauge.
const (
	RoutingStateUnobserved int64 = iota
	RoutingStateTransition
	RoutingStateSteady
)

// Values of the phase label on platform_ring_oracle_rounds (low cardinality).
const (
	RingOraclePhaseObservation = "observation"
	RingOraclePhaseOutcome     = "outcome"
	RingOraclePhaseReport      = "report"
)

// KeyTargetShard is the label on ring-authority metrics that describe another
// shard (the shard being routed to or voted on). It must never be `shardIndex`,
// which is the resource attribute identifying the emitting node's own shard.
const KeyTargetShard = "target_shard"

// Metrics are the process-global instruments for the shard-0 ring stack
// (store + oracle plugin), emitted through the shared unlabeled meter: the
// routing state per target shard, the routing-table mapping epoch (gauge) and
// its bumps (counter), consensus shard health, and oracle rounds by phase.
// Every shard-0 node shares one instrument set; per-node identity comes from
// the resource attributes, and metrics describing another shard are labeled
// with target_shard.
type Metrics struct {
	routingState   metric.Int64Gauge
	mappingVersion metric.Int64Gauge
	mappingUpdates metric.Int64Counter
	shardHealth    metric.Int64Gauge
	healthyCount   metric.Int64Gauge
	oracleRounds   metric.Int64Counter
}

var (
	globalMetricsMu     sync.Mutex
	globalMetrics       *Metrics
	globalMetricsClient *beholder.Client
)

// GlobalMetrics binds the ring store/oracle instruments to the meter of
// the current global beholder client. beholder starts out with a noop client
// and only receives the real one via SetClient during boot, so a binding made
// too early must not be cached for the life of the process (every metric
// would be silently dropped). The binding is therefore retried whenever the
// global client changes, mirroring how the rest of the codebase reads
// beholder.GetMeter() at call time instead of caching it. Failures are not
// cached either: a later call retries the registration.
func GlobalMetrics() (*Metrics, error) {
	client := beholder.GetClient() //nolint:staticcheck // process-global rebind requires reading the global beholder client; no non-deprecated accessor exists
	globalMetricsMu.Lock()
	defer globalMetricsMu.Unlock()
	if globalMetrics != nil && globalMetricsClient == client {
		return globalMetrics, nil
	}
	m, err := newMetricsWithMeter(client.Meter)
	if err != nil {
		return nil, err
	}
	globalMetrics, globalMetricsClient = m, client
	return m, nil
}

// newMetricsWithMeter registers the ring instruments on the given meter
// instead of the global beholder meter.
func newMetricsWithMeter(meter metric.Meter) (*Metrics, error) {
	m := &Metrics{}
	var err error
	m.routingState, err = meter.Int64Gauge("platform_shard_routing_state",
		metric.WithDescription("Routing state of this node's ring store per shard it routes to (target_shard): 0=unobserved, 1=transition, 2=steady"))
	if err != nil {
		return nil, err
	}
	m.mappingVersion, err = meter.Int64Gauge("platform_shard_routing_mapping_version",
		metric.WithDescription("Current mapping version (epoch) of this node's ring store routing table"))
	if err != nil {
		return nil, err
	}
	m.mappingUpdates, err = meter.Int64Counter("platform_shard_routing_mapping_updates",
		metric.WithDescription("Mapping version bumps of this node's ring store routing table, exactly one increment per bump"))
	if err != nil {
		return nil, err
	}
	m.shardHealth, err = meter.Int64Gauge("platform_shard_health",
		metric.WithDescription("Consensus health per shard (target_shard) from the ring oracle's healthy-shards computation: 1=healthy (votes > F), 0=observed but not healthy"))
	if err != nil {
		return nil, err
	}
	m.healthyCount, err = meter.Int64Gauge("platform_shard_healthy_count",
		metric.WithDescription("Number of healthy shards in the latest ring oracle outcome on this node"))
	if err != nil {
		return nil, err
	}
	m.oracleRounds, err = meter.Int64Counter("platform_ring_oracle_rounds",
		metric.WithDescription("Ring oracle rounds on this node by phase: observation, outcome, report"))
	if err != nil {
		return nil, err
	}
	return m, nil
}

// ringMetrics returns the process-global ring instruments, or nil when they
// failed to register (all methods are nil-receiver safe).
func ringMetrics() *Metrics {
	m, _ := GlobalMetrics()
	return m
}

// RecordRoutingState records the ring routing state for one target shard.
// state must be a RoutingState* constant.
func (m *Metrics) RecordRoutingState(ctx context.Context, targetShard uint32, state int64) {
	if m == nil {
		return
	}
	m.routingState.Record(ctx, state, metric.WithAttributes(targetShardAttr(targetShard)))
}

// RecordMappingUpdate records one mapping-version bump: the counter is the
// event intensity (exactly one increment per bump) and the gauge the epoch
// identity, so the two stay aligned by construction.
func (m *Metrics) RecordMappingUpdate(ctx context.Context, version uint64) {
	if m == nil {
		return
	}
	m.mappingUpdates.Add(ctx, 1)
	// mappingVersion is a monotonic bump count that cannot realistically
	// approach MaxInt64, so the truncating conversion is safe.
	m.mappingVersion.Record(ctx, int64(version)) //nolint:gosec // see comment above
}

// RecordShardHealth records the consensus verdict for one target shard from
// the oracle's healthy-shards computation (votes > F).
func (m *Metrics) RecordShardHealth(ctx context.Context, targetShard uint32, healthy bool) {
	if m == nil {
		return
	}
	v := int64(0)
	if healthy {
		v = 1
	}
	m.shardHealth.Record(ctx, v, metric.WithAttributes(targetShardAttr(targetShard)))
}

// RecordHealthyShardCount records the number of shards currently healthy.
func (m *Metrics) RecordHealthyShardCount(ctx context.Context, count int) {
	if m == nil {
		return
	}
	m.healthyCount.Record(ctx, int64(count))
}

// RecordOracleRound counts one ring oracle round phase. phase must be a
// RingOraclePhase* constant.
func (m *Metrics) RecordOracleRound(ctx context.Context, phase string) {
	if m == nil {
		return
	}
	m.oracleRounds.Add(ctx, 1, metric.WithAttributes(attribute.String("phase", phase)))
}

func targetShardAttr(targetShard uint32) attribute.KeyValue {
	return attribute.String(KeyTargetShard, strconv.FormatUint(uint64(targetShard), 10))
}

// routingStateMetricValue maps a routing state onto the
// platform_shard_routing_state gauge values; a nil or empty state means
// nothing has been observed yet.
func routingStateMetricValue(state *ringpb.RoutingState) int64 {
	if state == nil {
		return RoutingStateUnobserved
	}
	switch state.State.(type) {
	case *ringpb.RoutingState_RoutableShards:
		return RoutingStateSteady
	case *ringpb.RoutingState_Transition:
		return RoutingStateTransition
	default:
		return RoutingStateUnobserved
	}
}
