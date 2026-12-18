package ring

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	ringpb "github.com/smartcontractkit/chainlink-protos/ring/go"
)

// TestPlugin_OracleRoundMetricsPerPhase verifies the ring oracle round counter
// fires once per plugin phase: observation, outcome and report.
//
//nolint:paralleltest // swaps the global beholder client behind the metrics singleton
func TestPlugin_OracleRoundMetricsPerPhase(t *testing.T) {
	reader := newTestRingMetricsReader(t)
	lggr := logger.Test(t)
	store := NewStore()
	plugin, err := NewPlugin(store, &mockArbiter{}, ocr3types.ReportingPluginConfig{N: 4, F: 1}, lggr, nil)
	require.NoError(t, err)

	ctx := t.Context()

	_, err = plugin.Observation(ctx, ocr3types.OutcomeContext{}, nil)
	require.NoError(t, err)

	aos := makeObservationsWithWantShards(t, twoHealthyShards, []string{"wf-1"}, time.Now(), 2)
	outcome, err := plugin.Outcome(ctx, ocr3types.OutcomeContext{SeqNr: 1}, nil, aos)
	require.NoError(t, err)

	_, err = plugin.Reports(ctx, 1, outcome)
	require.NoError(t, err)

	assert.Equal(t, map[string]int64{
		RingOraclePhaseObservation: 1,
		RingOraclePhaseOutcome:     1,
		RingOraclePhaseReport:      1,
	}, counterTotalsByLabel(t, reader, "platform_ring_oracle_rounds", "phase"))
}

// TestPlugin_ShardHealthMetrics verifies the health gauges from the
// healthy-shards computation: 1 for shards with more than F healthy votes, 0
// for observed shards that did not reach quorum, and the healthy count.
//
//nolint:paralleltest // swaps the global beholder client behind the metrics singleton
func TestPlugin_ShardHealthMetrics(t *testing.T) {
	reader := newTestRingMetricsReader(t)
	lggr := logger.Test(t)
	store := NewStore()
	plugin, err := NewPlugin(store, &mockArbiter{}, ocr3types.ReportingPluginConfig{N: 4, F: 1}, lggr, nil)
	require.NoError(t, err)

	// Shard 2 is healthy in a single observation: one vote does not beat
	// F=1, so it is observed but unhealthy; shards 0 and 1 are healthy.
	aos := makeObservationsWithWantShards(t, []map[uint32]*ringpb.ShardStatus{
		{0: {IsHealthy: true}, 1: {IsHealthy: true}, 2: {IsHealthy: true}},
		{0: {IsHealthy: true}, 1: {IsHealthy: true}, 2: {IsHealthy: false}},
		{0: {IsHealthy: true}, 1: {IsHealthy: true}},
		{0: {IsHealthy: true}, 1: {IsHealthy: true}},
	}, []string{"wf-1"}, time.Now(), 2)

	_, err = plugin.Outcome(t.Context(), ocr3types.OutcomeContext{SeqNr: 1}, nil, aos)
	require.NoError(t, err)

	assert.Equal(t, map[string]int64{"0": 1, "1": 1, "2": 0},
		gaugeValuesByLabel(t, reader, "platform_shard_health", KeyTargetShard))
	assert.Equal(t, map[string]int64{"": 2},
		gaugeValuesByLabel(t, reader, "platform_shard_healthy_count", ""))

	// The shard being described is target_shard, never shardIndex.
	requireOnlyTargetShardLabel(t, reader, "platform_shard_health")
}

// TestPlugin_RoundMetricsEndToEnd runs a full oracle round (observation,
// outcome, report, transmit) and verifies the shard-0 ring stack emits the
// routing state, mapping epoch and round counters from the wired path.
//
//nolint:paralleltest // swaps the global beholder client behind the metrics singleton
func TestPlugin_RoundMetricsEndToEnd(t *testing.T) {
	reader := newTestRingMetricsReader(t)
	lggr := logger.Test(t)
	store := NewStore()
	plugin, err := NewPlugin(store, &mockArbiter{}, ocr3types.ReportingPluginConfig{N: 4, F: 1}, lggr,
		&ConsensusConfig{BatchSize: 100, TimeToSync: time.Second})
	require.NoError(t, err)
	transmitter := NewTransmitter(lggr, store, &mockArbiter{}, "test-account")

	ctx := t.Context()

	_, err = plugin.Observation(ctx, ocr3types.OutcomeContext{}, nil)
	require.NoError(t, err)

	aos := makeObservationsWithWantShards(t, twoHealthyShards, []string{"wf-A", "wf-B"}, time.Now(), 2)
	outcome, err := plugin.Outcome(ctx, ocr3types.OutcomeContext{SeqNr: 1}, nil, aos)
	require.NoError(t, err)

	reports, err := plugin.Reports(ctx, 1, outcome)
	require.NoError(t, err)
	require.Len(t, reports, 1)

	err = transmitter.Transmit(ctx, types.ConfigDigest{}, 1, reports[0].ReportWithInfo, nil)
	require.NoError(t, err)

	// The transmitter applies the steady outcome: the store routes to the
	// two healthy shards and the synced routes bump the mapping once.
	assert.Equal(t, map[string]int64{"0": RoutingStateSteady, "1": RoutingStateSteady},
		gaugeValuesByLabel(t, reader, "platform_shard_routing_state", KeyTargetShard))
	assert.Equal(t, map[string]int64{"": 1},
		counterTotalsByLabel(t, reader, "platform_shard_routing_mapping_updates", ""))
	assert.Equal(t, map[string]int64{"": 1},
		gaugeValuesByLabel(t, reader, "platform_shard_routing_mapping_version", ""))
	assert.Equal(t, map[string]int64{
		RingOraclePhaseObservation: 1,
		RingOraclePhaseOutcome:     1,
		RingOraclePhaseReport:      1,
	}, counterTotalsByLabel(t, reader, "platform_ring_oracle_rounds", "phase"))
}
