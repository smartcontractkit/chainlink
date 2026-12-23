package monitoring

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// TestShardFailoverMetrics_StatusUpdateEmissions covers the status-update
// transport instruments emitted by the failover communicator: each Record
// call lands on its instrument under the right label, the instruments are
// monotonic counters registered without the _total suffix (the pipeline
// appends it), and nil-receiver calls stay safe.
//
//nolint:paralleltest // swaps the global beholder client behind the metrics singleton
func TestShardFailoverMetrics_StatusUpdateEmissions(t *testing.T) {
	reader, fm := newTestShardFailoverMetrics(t)
	ctx := t.Context()

	fm.RecordStatusUpdateSent(ctx, ShardFailoverStatusUpdateSent)
	fm.RecordStatusUpdateSent(ctx, ShardFailoverStatusUpdateSent)
	fm.RecordStatusUpdateSent(ctx, ShardFailoverStatusUpdateSendError)
	fm.RecordStatusUpdateSent(ctx, ShardFailoverStatusUpdateNoSecondary)

	fm.RecordStatusUpdateReceived(ctx, ShardFailoverStatusUpdateSuccess)
	fm.RecordStatusUpdateReceived(ctx, ShardFailoverStatusUpdateUserError)
	fm.RecordStatusUpdateReceived(ctx, ShardFailoverStatusUpdateSystemError)
	fm.RecordStatusUpdateReceived(ctx, ShardFailoverStatusUpdateUnspecified)

	fm.RecordStatusUpdateRejected(ctx, ShardFailoverStatusUpdateRejectedNoHandler)
	fm.RecordStatusUpdateRejected(ctx, ShardFailoverStatusUpdateRejectedNoPrimaryDON)
	fm.RecordStatusUpdateRejected(ctx, ShardFailoverStatusUpdateRejectedPeerNotInPrimary)
	fm.RecordStatusUpdateRejected(ctx, ShardFailoverStatusUpdateRejectedUnmarshal)
	fm.RecordStatusUpdateRejected(ctx, ShardFailoverStatusUpdateRejectedUnmarshal)

	fm.RecordQuorum(ctx, ShardFailoverQuorumDelivered, 1)
	fm.RecordQuorum(ctx, ShardFailoverQuorumExpired, 3)

	var nilFM *ShardFailoverMetrics
	nilFM.RecordStatusUpdateSent(ctx, ShardFailoverStatusUpdateSent)
	nilFM.RecordStatusUpdateReceived(ctx, ShardFailoverStatusUpdateSuccess)
	nilFM.RecordStatusUpdateRejected(ctx, ShardFailoverStatusUpdateRejectedUnmarshal)
	nilFM.RecordQuorum(ctx, ShardFailoverQuorumDelivered, 1)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(ctx, &rm))

	sums := make(map[string]map[string]int64)
	monotonic := make(map[string]bool)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			monotonic[m.Name] = sum.IsMonotonic
			for _, dp := range sum.DataPoints {
				if sums[m.Name] == nil {
					sums[m.Name] = make(map[string]int64)
				}
				sums[m.Name][singleLabelValue(dp.Attributes)] += dp.Value
			}
		}
	}

	assert.Equal(t, map[string]int64{
		ShardFailoverStatusUpdateSent:        2,
		ShardFailoverStatusUpdateSendError:   1,
		ShardFailoverStatusUpdateNoSecondary: 1,
	}, sums["platform_shard_failover_status_update_sent"])
	assert.Equal(t, map[string]int64{
		ShardFailoverStatusUpdateSuccess:     1,
		ShardFailoverStatusUpdateUserError:   1,
		ShardFailoverStatusUpdateSystemError: 1,
		ShardFailoverStatusUpdateUnspecified: 1,
	}, sums["platform_shard_failover_status_update_received"])
	assert.Equal(t, map[string]int64{
		ShardFailoverStatusUpdateRejectedNoHandler:        1,
		ShardFailoverStatusUpdateRejectedNoPrimaryDON:     1,
		ShardFailoverStatusUpdateRejectedPeerNotInPrimary: 1,
		ShardFailoverStatusUpdateRejectedUnmarshal:        2,
	}, sums["platform_shard_failover_status_update_rejected"])
	assert.Equal(t, map[string]int64{
		ShardFailoverQuorumDelivered: 1,
		ShardFailoverQuorumExpired:   3,
	}, sums["platform_shard_failover_quorum"])

	for name := range sums {
		assert.True(t, monotonic[name], "%s must be a monotonic counter", name)
	}
}

// singleLabelValue returns the value of the only label these single-label
// instruments carry (outcome, status or reason).
func singleLabelValue(attrs attribute.Set) string {
	for _, kv := range attrs.ToSlice() {
		return kv.Value.AsString()
	}
	return ""
}
