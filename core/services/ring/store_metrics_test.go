package ring

import (
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	ringpb "github.com/smartcontractkit/chainlink-protos/ring/go"
)

// assertMappingMetrics asserts the exactly-once invariant after each mutator
// call: the updates counter total, the version gauge and the store's actual
// mapping version all agree on the number of bumps.
func assertMappingMetrics(t *testing.T, reader *sdkmetric.ManualReader, store *Store, wantBumps int64) {
	t.Helper()
	assert.Equal(t, map[string]int64{"": wantBumps},
		counterTotalsByLabel(t, reader, "platform_shard_routing_mapping_updates", ""),
		"the updates counter must increment exactly once per mappingVersion bump")
	assert.Equal(t, map[string]int64{"": wantBumps},
		gaugeValuesByLabel(t, reader, "platform_shard_routing_mapping_version", ""),
		"the version gauge must track the store's mapping version")
	assert.EqualValues(t, wantBumps, store.GetMappingVersion(),
		"the store's mapping version must equal the number of bumps")
}

// TestStore_MappingMetrics_ExactlyOncePerBump covers every mutator that bumps
// mappingVersion (SetShardForWorkflow, RegisterWorkflowsFromShard, SyncRoutes)
// and proves the updates counter increments exactly once per bump: once per
// call, not once per workflow or route.
//
//nolint:paralleltest // swaps the global beholder client behind the metrics singleton
func TestStore_MappingMetrics_ExactlyOncePerBump(t *testing.T) {
	reader := newTestRingMetricsReader(t)
	store := NewStore()
	require.Equal(t, uint64(0), store.GetMappingVersion())

	t.Run("SetShardForWorkflow bumps once per call", func(t *testing.T) {
		store.SetShardForWorkflow("wf-1", 0)
		assertMappingMetrics(t, reader, store, 1)

		// Re-setting the same workflow is still one call = one bump.
		store.SetShardForWorkflow("wf-1", 1)
		assertMappingMetrics(t, reader, store, 2)
	})

	t.Run("RegisterWorkflowsFromShard bumps once per call", func(t *testing.T) {
		// Two new workflows in one call: still a single bump.
		store.RegisterWorkflowsFromShard(2, []string{"wf-a", "wf-b"})
		assertMappingMetrics(t, reader, store, 3)

		// Registering only already-known workflows still bumps once: the
		// store bumps unconditionally, and the counter tracks bumps.
		store.RegisterWorkflowsFromShard(2, []string{"wf-a"})
		assertMappingMetrics(t, reader, store, 4)
	})

	t.Run("SyncRoutes bumps once per call", func(t *testing.T) {
		store.SyncRoutes(map[string]uint32{"wf-1": 0, "wf-a": 2, "wf-b": 2})
		assertMappingMetrics(t, reader, store, 5)

		// An empty sync still replaces the table and bumps once.
		store.SyncRoutes(map[string]uint32{})
		assertMappingMetrics(t, reader, store, 6)
	})
}

// TestStore_MappingMetrics_ConcurrentBumps proves the counter stays exactly
// aligned with the mapping version when mutators race (run with -race):
// every bump emits exactly one increment under the store lock.
//
//nolint:paralleltest // swaps the global beholder client behind the metrics singleton
func TestStore_MappingMetrics_ConcurrentBumps(t *testing.T) {
	reader := newTestRingMetricsReader(t)
	store := NewStore()

	const mutators = 4
	const perMutator = 25
	var wg sync.WaitGroup
	for g := range mutators {
		wg.Go(func() {
			for i := range perMutator {
				wfID := "wf-" + strconv.Itoa(g) + "-" + strconv.Itoa(i)
				switch g % 3 {
				case 0:
					store.SetShardForWorkflow(wfID, 0)
				case 1:
					store.RegisterWorkflowsFromShard(1, []string{wfID})
				default:
					store.SyncRoutes(map[string]uint32{wfID: 1})
				}
			}
		})
	}
	wg.Wait()

	total := int64(mutators * perMutator)
	assert.Equal(t, map[string]int64{"": total},
		counterTotalsByLabel(t, reader, "platform_shard_routing_mapping_updates", ""),
		"the counter must equal the number of version bumps even under concurrency")
	assert.EqualValues(t, total, store.GetMappingVersion())
	assert.Equal(t, map[string]int64{"": total},
		gaugeValuesByLabel(t, reader, "platform_shard_routing_mapping_version", ""))
}

// TestStore_RoutingStateMetrics verifies the routing-state gauge values
// (0=unobserved, 1=transition, 2=steady) emitted by SetRoutingState, labeled
// with target_shard for every shard the store currently routes to.
//
//nolint:paralleltest // swaps the global beholder client behind the metrics singleton
func TestStore_RoutingStateMetrics(t *testing.T) {
	reader := newTestRingMetricsReader(t)
	store := NewStore()

	// Shards 0 and 1 healthy: the state describes those two, not shard 2.
	store.SetAllShardHealth(map[uint32]bool{0: true, 1: true, 2: false})

	store.SetRoutingState(&ringpb.RoutingState{
		State: &ringpb.RoutingState_RoutableShards{RoutableShards: 2},
	})
	assert.Equal(t, map[string]int64{"0": RoutingStateSteady, "1": RoutingStateSteady},
		gaugeValuesByLabel(t, reader, "platform_shard_routing_state", KeyTargetShard))

	store.SetRoutingState(&ringpb.RoutingState{
		State: &ringpb.RoutingState_Transition{Transition: &ringpb.Transition{WantShards: 3}},
	})
	assert.Equal(t, map[string]int64{"0": RoutingStateTransition, "1": RoutingStateTransition},
		gaugeValuesByLabel(t, reader, "platform_shard_routing_state", KeyTargetShard))

	store.SetRoutingState(nil)
	assert.Equal(t, map[string]int64{"0": RoutingStateUnobserved, "1": RoutingStateUnobserved},
		gaugeValuesByLabel(t, reader, "platform_shard_routing_state", KeyTargetShard))

	// The shard described by the metric is target_shard, never shardIndex.
	requireOnlyTargetShardLabel(t, reader, "platform_shard_routing_state")
}
