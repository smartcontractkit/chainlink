package ring

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/smartcontractkit/chainlink-common/pkg/beholder"
)

// newTestRingMetricsReader swaps the beholder client for a manual reader so
// store/plugin emission tests can assert against the metrics the
// process-global ring instruments produce. The code under test binds to the
// reader's meter through GlobalMetrics, which rebinds whenever the global
// client changes.
func newTestRingMetricsReader(t *testing.T) *sdkmetric.ManualReader {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	prev := beholder.GetClient() //nolint:staticcheck // process-global rebind requires reading the global beholder client; no non-deprecated accessor exists
	t.Cleanup(func() { beholder.SetClient(prev) })
	client := beholder.NoopClientConfig{}.New()
	client.Meter = mp.Meter("test")
	client.MeterProvider = mp
	beholder.SetClient(client)
	return reader
}

// metricLabelValue returns the value of the given label key from a datapoint
// attribute set, or "" when the label is absent.
func metricLabelValue(attrs attribute.Set, key string) string {
	if v, ok := attrs.Value(attribute.Key(key)); ok {
		return v.AsString()
	}
	return ""
}

// gaugeValuesByLabel returns the current value of an int64 gauge, keyed by
// the given label's value ("" for unlabeled instruments).
func gaugeValuesByLabel(t *testing.T, reader *sdkmetric.ManualReader, name, label string) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	out := make(map[string]int64)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			g, ok := m.Data.(metricdata.Gauge[int64])
			require.True(t, ok, "%s should be an int64 gauge, got %T", name, m.Data)
			for _, dp := range g.DataPoints {
				out[metricLabelValue(dp.Attributes, label)] = dp.Value
			}
		}
	}
	return out
}

// counterTotalsByLabel returns the cumulative total of an int64 counter,
// keyed by the given label's value ("" for unlabeled instruments).
func counterTotalsByLabel(t *testing.T, reader *sdkmetric.ManualReader, name, label string) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	out := make(map[string]int64)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			s, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok, "%s should be an int64 counter, got %T", name, m.Data)
			for _, dp := range s.DataPoints {
				out[metricLabelValue(dp.Attributes, label)] += dp.Value
			}
		}
	}
	return out
}

// requireOnlyTargetShardLabel enforces the naming rule for ring metrics that
// describe another shard: every series of the named metrics must be labeled
// target_shard, never shardIndex (the resource attribute meaning "who I am",
// not "whom I'm describing").
func requireOnlyTargetShardLabel(t *testing.T, reader *sdkmetric.ManualReader, names ...string) {
	t.Helper()
	wanted := make(map[string]struct{}, len(names))
	for _, n := range names {
		wanted[n] = struct{}{}
	}
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	series := 0
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if _, ok := wanted[m.Name]; !ok {
				continue
			}
			var dps []metricdata.DataPoint[int64]
			switch data := m.Data.(type) {
			case metricdata.Gauge[int64]:
				dps = data.DataPoints
			case metricdata.Sum[int64]:
				dps = data.DataPoints
			}
			for _, dp := range dps {
				series++
				require.NotEmpty(t, metricLabelValue(dp.Attributes, KeyTargetShard),
					"%s must label the shard it describes with %q", m.Name, KeyTargetShard)
				require.Empty(t, metricLabelValue(dp.Attributes, "shardIndex"),
					"%s must never use the shardIndex label", m.Name)
				require.Empty(t, metricLabelValue(dp.Attributes, "shard_index"),
					"%s must never use a shard_index label", m.Name)
			}
		}
	}
	require.Positive(t, series, "the metrics %v should have emitted shard-labeled series", names)
}

//nolint:paralleltest // swaps the global beholder client behind the metrics singleton
func TestRingMetrics_Emissions(t *testing.T) {
	reader := newTestRingMetricsReader(t)

	m, err := GlobalMetrics()
	require.NoError(t, err)
	require.NotNil(t, m)

	ctx := t.Context()
	m.RecordRoutingState(ctx, 0, RoutingStateSteady)
	m.RecordRoutingState(ctx, 1, RoutingStateTransition)
	m.RecordMappingUpdate(ctx, 7)
	m.RecordMappingUpdate(ctx, 8)
	m.RecordShardHealth(ctx, 0, true)
	m.RecordShardHealth(ctx, 2, false)
	m.RecordHealthyShardCount(ctx, 2)
	m.RecordOracleRound(ctx, RingOraclePhaseObservation)
	m.RecordOracleRound(ctx, RingOraclePhaseObservation)
	m.RecordOracleRound(ctx, RingOraclePhaseOutcome)
	m.RecordOracleRound(ctx, RingOraclePhaseReport)

	var nilMetrics *Metrics
	nilMetrics.RecordRoutingState(ctx, 0, RoutingStateSteady)
	nilMetrics.RecordMappingUpdate(ctx, 1)
	nilMetrics.RecordShardHealth(ctx, 0, true)
	nilMetrics.RecordHealthyShardCount(ctx, 1)
	nilMetrics.RecordOracleRound(ctx, RingOraclePhaseObservation)

	assert.Equal(t, map[string]int64{"0": RoutingStateSteady, "1": RoutingStateTransition},
		gaugeValuesByLabel(t, reader, "platform_shard_routing_state", KeyTargetShard))
	assert.Equal(t, map[string]int64{"": 8},
		gaugeValuesByLabel(t, reader, "platform_shard_routing_mapping_version", ""))
	assert.Equal(t, map[string]int64{"": 2},
		counterTotalsByLabel(t, reader, "platform_shard_routing_mapping_updates", ""))
	assert.Equal(t, map[string]int64{"0": 1, "2": 0},
		gaugeValuesByLabel(t, reader, "platform_shard_health", KeyTargetShard))
	assert.Equal(t, map[string]int64{"": 2},
		gaugeValuesByLabel(t, reader, "platform_shard_healthy_count", ""))
	assert.Equal(t, map[string]int64{
		RingOraclePhaseObservation: 2,
		RingOraclePhaseOutcome:     1,
		RingOraclePhaseReport:      1,
	}, counterTotalsByLabel(t, reader, "platform_ring_oracle_rounds", "phase"))

	requireOnlyTargetShardLabel(t, reader, "platform_shard_routing_state", "platform_shard_health")
}

// TestGlobalMetricsRebindsWhenClientChanges proves the global binding
// follows a beholder client installed after the first call: beholder starts
// with a noop client, and a binding made before the real one arrives must not
// be cached for the life of the process (every ring metric would be silently
// dropped).
//
//nolint:paralleltest // swaps the process-global beholder client
func TestGlobalMetricsRebindsWhenClientChanges(t *testing.T) {
	prevClient := beholder.GetClient() //nolint:staticcheck // process-global rebind requires reading the global beholder client; no non-deprecated accessor exists
	t.Cleanup(func() { beholder.SetClient(prevClient) })

	newClient := func(name string) (*beholder.Client, *sdkmetric.ManualReader) {
		reader := sdkmetric.NewManualReader()
		mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		t.Cleanup(func() { _ = mp.Shutdown(t.Context()) })
		return &beholder.Client{Meter: mp.Meter(name)}, reader
	}

	client1, reader1 := newClient("rebind-test-1")
	beholder.SetClient(client1)
	m1, err := GlobalMetrics()
	require.NoError(t, err)
	require.NotNil(t, m1)
	m1.RecordHealthyShardCount(t.Context(), 1)
	require.Equal(t, map[string]int64{"": 1},
		gaugeValuesByLabel(t, reader1, "platform_shard_healthy_count", ""),
		"the first binding records on the first client's meter")

	client2, reader2 := newClient("rebind-test-2")
	beholder.SetClient(client2)
	m2, err := GlobalMetrics()
	require.NoError(t, err)
	require.NotSame(t, m1, m2, "the binding must be re-created after the global client changes")

	m2.RecordHealthyShardCount(t.Context(), 2)
	require.Equal(t, map[string]int64{"": 2},
		gaugeValuesByLabel(t, reader2, "platform_shard_healthy_count", ""),
		"metrics recorded after the swap must land on the new client's meter")
	require.Equal(t, map[string]int64{"": 1},
		gaugeValuesByLabel(t, reader1, "platform_shard_healthy_count", ""),
		"the abandoned binding must not receive further recordings")
}
