package v2

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	commoncap "github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/remote/sharding"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/events"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/monitoring"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/store"
)

// statusUpdateSentTotals reads the process-global status-update-sent counter,
// keyed by outcome. The test-binary-wide reader is installed by TestMain in
// shard_failover_metrics_test.go.
func statusUpdateSentTotals(t *testing.T) map[string]int64 {
	t.Helper()
	counts := map[string]int64{}
	var rm metricdata.ResourceMetrics
	require.NoError(t, shardFailoverReader.Collect(t.Context(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "platform_shard_failover_status_update_sent" {
				continue
			}
			if sum, ok := m.Data.(metricdata.Sum[int64]); ok {
				for _, dp := range sum.DataPoints {
					counts[failoverOutcome(dp.Attributes)] += dp.Value
				}
			}
		}
	}
	return counts
}

// TestShardFailoverManager_ForwardStatusUpdateOutcomes covers the manager side
// of the status-update-sent counter through forwardExecutionStatus: a primary
// that cannot resolve the secondary DON counts no_secondary, a resolvable
// secondary counts sent, and every forwarded update lands in exactly one
// outcome bucket.
//
//nolint:paralleltest // asserts deltas on process-global failover metrics
func TestShardFailoverManager_ForwardStatusUpdateOutcomes(t *testing.T) {
	secondaryDON := makeDON(testOtherDONID, 1, makePeerID(20), makePeerID(21), makePeerID(22), makePeerID(23))
	// Both managers sit on the primary shard (ownerResolver); the first
	// cannot resolve the secondary DON, the second can.
	noSecondary := newAdmissionTestManager(t, &recordingEngine{}, ShardFailoverManagerConfig{
		ShardingEnabled: true,
		ShardResolver:   ownerResolver,
		ShardDonLookup:  shardDonLookup(map[uint32]commoncap.DON{}),
		Failover:        FailoverConfig{Communicator: sharding.NewShardFailoverCommunicator(newFakeDispatcher(), testMyDONID, logger.Test(t))},
	})
	sent := newAdmissionTestManager(t, &recordingEngine{}, ShardFailoverManagerConfig{
		ShardingEnabled: true,
		ShardResolver:   ownerResolver,
		ShardDonLookup:  shardDonLookup(map[uint32]commoncap.DON{testOtherDONID: secondaryDON}),
		Failover:        FailoverConfig{Communicator: sharding.NewShardFailoverCommunicator(newFakeDispatcher(), testMyDONID, logger.Test(t))},
	})

	before := statusUpdateSentTotals(t)

	noSecondary.forwardExecutionStatus("wf-1", "exec-1", "evt-1", 0, store.StatusErrored, events.ErrorClassificationSystem)
	sent.forwardExecutionStatus("wf-1", "exec-2", "evt-2", 0, store.StatusCompleted, events.ErrorClassificationUnspecified)

	after := statusUpdateSentTotals(t)

	delta := func(outcome string) int64 {
		return after[outcome] - before[outcome]
	}
	assert.Equal(t, int64(1), delta(monitoring.ShardFailoverStatusUpdateNoSecondary), "primary that cannot resolve the secondary DON counts no_secondary")
	assert.Equal(t, int64(1), delta(monitoring.ShardFailoverStatusUpdateSent), "fan-out to a resolvable secondary counts sent")
	assert.Equal(t, int64(0), delta(monitoring.ShardFailoverStatusUpdateSendError))
	assert.Equal(t, int64(2),
		delta(monitoring.ShardFailoverStatusUpdateSent)+delta(monitoring.ShardFailoverStatusUpdateSendError)+delta(monitoring.ShardFailoverStatusUpdateNoSecondary),
		"every forwarded status update produced exactly one outcome")
}
