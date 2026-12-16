package sharding

import (
	"context"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/smartcontractkit/chainlink-common/pkg/beholder"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	ringpb "github.com/smartcontractkit/chainlink-protos/ring/go"
	p2ptypes "github.com/smartcontractkit/chainlink/v2/core/capabilities/remote/p2p/types"
	remotetypes "github.com/smartcontractkit/chainlink/v2/core/capabilities/remote/types"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/monitoring"
)

// communicatorMetricsReader receives every metric emitted through
// beholder.GetMeter() for the duration of the test binary. TestMain installs
// it before any test runs, so the GlobalShardFailoverMetrics singleton binds
// to it regardless of which test emits first. The metrics tests below are
// non-parallel and assert before/after deltas because the counters are
// process-global; the rest of the package runs in parallel, but only after
// all non-parallel tests complete.
var communicatorMetricsReader *sdkmetric.ManualReader

func TestMain(m *testing.M) {
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	client := beholder.NoopClientConfig{}.New()
	client.Meter = mp.Meter("shard-failover-communicator-test")
	client.MeterProvider = mp
	beholder.SetClient(client)
	communicatorMetricsReader = reader
	code := m.Run()
	_ = mp.Shutdown(context.Background())
	os.Exit(code)
}

// statusUpdateCounts holds the failover status-update counters, keyed by each
// instrument's single label value (outcome, status or reason).
type statusUpdateCounts struct {
	sent     map[string]int64
	received map[string]int64
	rejected map[string]int64
	quorum   map[string]int64
}

func collectStatusUpdateCounts(t *testing.T) statusUpdateCounts {
	t.Helper()
	counts := statusUpdateCounts{
		sent:     map[string]int64{},
		received: map[string]int64{},
		rejected: map[string]int64{},
		quorum:   map[string]int64{},
	}
	var rm metricdata.ResourceMetrics
	require.NoError(t, communicatorMetricsReader.Collect(t.Context(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			var dst map[string]int64
			switch m.Name {
			case "platform_shard_failover_status_update_sent":
				dst = counts.sent
			case "platform_shard_failover_status_update_received":
				dst = counts.received
			case "platform_shard_failover_status_update_rejected":
				dst = counts.rejected
			case "platform_shard_failover_quorum":
				dst = counts.quorum
			default:
				continue
			}
			for _, dp := range sum.DataPoints {
				dst[singleLabel(dp.Attributes)] += dp.Value
			}
		}
	}
	return counts
}

// singleLabel returns the value of the only label these single-label
// instruments carry (outcome, status or reason).
func singleLabel(attrs attribute.Set) string {
	for _, kv := range attrs.ToSlice() {
		return kv.Value.AsString()
	}
	return ""
}

// erroringDispatcher fails every member send, unlike the in-memory dispatcher.
type erroringDispatcher struct {
	*inMemDispatcher
}

func (d *erroringDispatcher) Send(p2ptypes.PeerID, *remotetypes.MessageBody) error {
	return errors.New("send failed")
}

// TestShardFailoverCommunicator_QuorumDeliveredAtThreshold proves a quorum is
// counted as delivered exactly when the 2F+1 threshold is reached: two
// matching reports are only received, the third delivers, and a second update
// with a different status is counted under its own status label.
//
//nolint:paralleltest // asserts deltas on process-global failover metrics
func TestShardFailoverCommunicator_QuorumDeliveredAtThreshold(t *testing.T) {
	ctx := t.Context()
	localDON := makeTestDON(2, 1, makeTestPeerID(20), makeTestPeerID(21), makeTestPeerID(22), makeTestPeerID(23))
	// N=4, F=1: quorum = 2F+1 = 3 matching reports.
	primaryDON := makeTestDON(1, 1, makeTestPeerID(10), makeTestPeerID(11), makeTestPeerID(12), makeTestPeerID(13))

	comm := NewShardFailoverCommunicator(newInMemDispatcher(), localDON.ID, logger.Test(t))
	require.NoError(t, comm.Start(ctx))
	t.Cleanup(func() { _ = comm.Close() })

	var calls atomic.Int32
	comm.RegisterHandler("wf-1", primaryDON, func(*ringpb.ExecutionStatusUpdate) { calls.Add(1) })

	before := collectStatusUpdateCounts(t)

	// Two matching reports: below the 2F+1 threshold, so the update is
	// received but not delivered.
	success := makeStatusMsg("wf-1", "evt-1", "exec-1", ringpb.ExecutionStatus_EXECUTION_STATUS_SUCCESS, primaryDON.ID)
	for _, sender := range primaryDON.Members[:2] {
		comm.Receive(ctx, statusBody(t, localDON, primaryDON, sender, success))
	}
	mid := collectStatusUpdateCounts(t)
	assert.Equal(t, int64(2), mid.received[monitoring.ShardFailoverStatusUpdateSuccess]-before.received[monitoring.ShardFailoverStatusUpdateSuccess])
	assert.Equal(t, int64(0), mid.quorum[monitoring.ShardFailoverQuorumDelivered]-before.quorum[monitoring.ShardFailoverQuorumDelivered], "no delivery below 2F+1")
	assert.Zero(t, calls.Load(), "handler must not fire below quorum")

	// The third matching report reaches quorum exactly at the threshold.
	comm.Receive(ctx, statusBody(t, localDON, primaryDON, primaryDON.Members[2], success))
	after := collectStatusUpdateCounts(t)
	assert.Equal(t, int64(3), after.received[monitoring.ShardFailoverStatusUpdateSuccess]-before.received[monitoring.ShardFailoverStatusUpdateSuccess])
	assert.Equal(t, int64(1), after.quorum[monitoring.ShardFailoverQuorumDelivered]-before.quorum[monitoring.ShardFailoverQuorumDelivered], "delivery counted once at 2F+1")
	assert.Equal(t, int32(1), calls.Load())

	// A second update with a different status delivers under its own label.
	systemErr := makeStatusMsg("wf-1", "evt-2", "exec-2", ringpb.ExecutionStatus_EXECUTION_STATUS_SYSTEM_ERROR, primaryDON.ID)
	for _, sender := range primaryDON.Members[:3] {
		comm.Receive(ctx, statusBody(t, localDON, primaryDON, sender, systemErr))
	}
	final := collectStatusUpdateCounts(t)
	assert.Equal(t, int64(3), final.received[monitoring.ShardFailoverStatusUpdateSystemError]-before.received[monitoring.ShardFailoverStatusUpdateSystemError])
	assert.Equal(t, int64(2), final.quorum[monitoring.ShardFailoverQuorumDelivered]-before.quorum[monitoring.ShardFailoverQuorumDelivered])
	assert.Equal(t, int32(2), calls.Load())
}

// TestShardFailoverCommunicator_PartialVotesExpireWithoutQuorum proves a
// pending report set that never reaches 2F+1 is counted as expired when the
// prune loop drops it, while a delivered update's later removal from the
// delivered set is not an expiry.
//
//nolint:paralleltest // asserts deltas on process-global failover metrics
func TestShardFailoverCommunicator_PartialVotesExpireWithoutQuorum(t *testing.T) {
	ctx := t.Context()
	localDON := makeTestDON(2, 1, makeTestPeerID(20), makeTestPeerID(21), makeTestPeerID(22), makeTestPeerID(23))
	// N=4, F=1: quorum = 2F+1 = 3 matching reports.
	primaryDON := makeTestDON(1, 1, makeTestPeerID(10), makeTestPeerID(11), makeTestPeerID(12), makeTestPeerID(13))

	comm := NewShardFailoverCommunicator(newInMemDispatcher(), localDON.ID, logger.Test(t))
	comm.expiryDuration = 50 * time.Millisecond
	require.NoError(t, comm.Start(ctx))
	t.Cleanup(func() { _ = comm.Close() })

	var calls atomic.Int32
	comm.RegisterHandler("wf-1", primaryDON, func(*ringpb.ExecutionStatusUpdate) { calls.Add(1) })

	before := collectStatusUpdateCounts(t)

	// One report for an update that never reaches quorum, ...
	partial := makeStatusMsg("wf-1", "evt-partial", "exec-1", ringpb.ExecutionStatus_EXECUTION_STATUS_SUCCESS, primaryDON.ID)
	comm.Receive(ctx, statusBody(t, localDON, primaryDON, primaryDON.Members[0], partial))
	// ... and one that delivers its full 2F+1.
	delivered := makeStatusMsg("wf-1", "evt-delivered", "exec-2", ringpb.ExecutionStatus_EXECUTION_STATUS_SUCCESS, primaryDON.ID)
	for _, sender := range primaryDON.Members[:3] {
		comm.Receive(ctx, statusBody(t, localDON, primaryDON, sender, delivered))
	}
	require.Equal(t, int32(1), calls.Load())

	// Waiting on the counter (not on the communicator's maps) because the
	// prune loop emits after releasing its lock.
	require.Eventually(t, func() bool {
		now := collectStatusUpdateCounts(t)
		return now.quorum[monitoring.ShardFailoverQuorumExpired]-before.quorum[monitoring.ShardFailoverQuorumExpired] == 1
	}, 2*time.Second, 10*time.Millisecond, "the pruned partial report must be counted as expired")

	after := collectStatusUpdateCounts(t)
	assert.Equal(t, int64(1), after.quorum[monitoring.ShardFailoverQuorumExpired]-before.quorum[monitoring.ShardFailoverQuorumExpired], "only the never-delivered partial counts as expired")
	assert.Equal(t, int64(1), after.quorum[monitoring.ShardFailoverQuorumDelivered]-before.quorum[monitoring.ShardFailoverQuorumDelivered], "the delivered update's own prune is not an expiry")
	assert.Equal(t, int64(4), after.received[monitoring.ShardFailoverStatusUpdateSuccess]-before.received[monitoring.ShardFailoverStatusUpdateSuccess])
	assert.Equal(t, int32(1), calls.Load(), "the partial update was never delivered")
}

// TestShardFailoverCommunicator_RejectedReasons covers every early return in
// Receive: each rejection reason is counted, and a rejected message is never
// received or delivered.
//
//nolint:paralleltest // asserts deltas on process-global failover metrics
func TestShardFailoverCommunicator_RejectedReasons(t *testing.T) {
	ctx := t.Context()
	localDON := makeTestDON(2, 0, makeTestPeerID(20))
	primaryDON := makeTestDON(1, 1, makeTestPeerID(10), makeTestPeerID(11), makeTestPeerID(12), makeTestPeerID(13))

	comm := NewShardFailoverCommunicator(newInMemDispatcher(), localDON.ID, logger.Test(t))
	require.NoError(t, comm.Start(ctx))
	t.Cleanup(func() { _ = comm.Close() })

	var calls atomic.Int32
	comm.RegisterHandler("wf-1", primaryDON, func(*ringpb.ExecutionStatusUpdate) { calls.Add(1) })
	// A workflow whose primary DON was never resolved registers an empty DON.
	comm.RegisterHandler("wf-no-primary", makeTestDON(3, 0), func(*ringpb.ExecutionStatusUpdate) { calls.Add(1) })

	before := collectStatusUpdateCounts(t)

	// A message for a workflow with no registered handler.
	msg := makeStatusMsg("wf-unknown", "evt-1", "exec-1", ringpb.ExecutionStatus_EXECUTION_STATUS_SUCCESS, primaryDON.ID)
	comm.Receive(ctx, statusBody(t, localDON, primaryDON, primaryDON.Members[0], msg))

	// A message for a workflow whose primary DON has no members.
	msg = makeStatusMsg("wf-no-primary", "evt-2", "exec-2", ringpb.ExecutionStatus_EXECUTION_STATUS_SUCCESS, primaryDON.ID)
	comm.Receive(ctx, statusBody(t, localDON, primaryDON, primaryDON.Members[0], msg))

	// A payload that is not a valid ExecutionStatusUpdate.
	comm.Receive(ctx, &remotetypes.MessageBody{
		CapabilityId:     ShardExecutionStatusUpdateCapabilityID,
		CapabilityMethod: remotetypes.MethodExecutionStatusUpdate,
		Payload:          []byte("not a protobuf payload"),
		Sender:           primaryDON.Members[0][:],
	})

	// A valid payload whose sender is not a parseable peer ID.
	valid := makeStatusMsg("wf-1", "evt-3", "exec-3", ringpb.ExecutionStatus_EXECUTION_STATUS_SUCCESS, primaryDON.ID)
	body := statusBody(t, localDON, primaryDON, primaryDON.Members[0], valid)
	body.Sender = []byte{1, 2, 3} // not a valid peer ID length
	comm.Receive(ctx, body)

	// A peer from outside the primary DON.
	comm.Receive(ctx, statusBody(t, localDON, primaryDON, makeTestPeerID(99), valid))

	after := collectStatusUpdateCounts(t)

	assert.Equal(t, int64(1), after.rejected[monitoring.ShardFailoverStatusUpdateRejectedNoHandler]-before.rejected[monitoring.ShardFailoverStatusUpdateRejectedNoHandler])
	assert.Equal(t, int64(1), after.rejected[monitoring.ShardFailoverStatusUpdateRejectedNoPrimaryDON]-before.rejected[monitoring.ShardFailoverStatusUpdateRejectedNoPrimaryDON])
	assert.Equal(t, int64(2), after.rejected[monitoring.ShardFailoverStatusUpdateRejectedUnmarshal]-before.rejected[monitoring.ShardFailoverStatusUpdateRejectedUnmarshal], "bad payload and unparseable sender both count as unmarshal")
	assert.Equal(t, int64(1), after.rejected[monitoring.ShardFailoverStatusUpdateRejectedPeerNotInPrimary]-before.rejected[monitoring.ShardFailoverStatusUpdateRejectedPeerNotInPrimary])

	for status, n := range before.received {
		assert.Equal(t, n, after.received[status], "no rejected message may count as received (status %s)", status)
	}
	for outcome, n := range before.quorum {
		assert.Equal(t, n, after.quorum[outcome], "no rejected message may deliver (outcome %s)", outcome)
	}
	assert.Zero(t, calls.Load())
}

// TestShardFailoverCommunicator_SendOutcomes covers the outcome funnel of
// Send: a full fan-out counts as sent, any failing member send makes the
// whole update a send_error, and an empty target DON counts as no_secondary —
// every forwarded update lands in exactly one outcome bucket.
//
//nolint:paralleltest // asserts deltas on process-global failover metrics
func TestShardFailoverCommunicator_SendOutcomes(t *testing.T) {
	ctx := t.Context()
	localDON := makeTestDON(1, 0, makeTestPeerID(10))
	secondaryDON := makeTestDON(2, 1, makeTestPeerID(20), makeTestPeerID(21), makeTestPeerID(22), makeTestPeerID(23))

	msg := makeStatusMsg("wf-1", "evt-1", "exec-1", ringpb.ExecutionStatus_EXECUTION_STATUS_SUCCESS, localDON.ID)

	before := collectStatusUpdateCounts(t)

	NewShardFailoverCommunicator(newInMemDispatcher(), localDON.ID, logger.Test(t)).Send(ctx, msg, secondaryDON)
	NewShardFailoverCommunicator(&erroringDispatcher{newInMemDispatcher()}, localDON.ID, logger.Test(t)).Send(ctx, msg, secondaryDON)
	NewShardFailoverCommunicator(newInMemDispatcher(), localDON.ID, logger.Test(t)).Send(ctx, msg, makeTestDON(2, 1))

	after := collectStatusUpdateCounts(t)

	sent := after.sent[monitoring.ShardFailoverStatusUpdateSent] - before.sent[monitoring.ShardFailoverStatusUpdateSent]
	sendErr := after.sent[monitoring.ShardFailoverStatusUpdateSendError] - before.sent[monitoring.ShardFailoverStatusUpdateSendError]
	noSecondary := after.sent[monitoring.ShardFailoverStatusUpdateNoSecondary] - before.sent[monitoring.ShardFailoverStatusUpdateNoSecondary]
	assert.Equal(t, int64(1), sent, "a fan-out where every member send succeeds counts as sent")
	assert.Equal(t, int64(1), sendErr, "a fan-out with a failing member send counts as send_error")
	assert.Equal(t, int64(1), noSecondary, "a target DON with no members counts as no_secondary")
	assert.Equal(t, int64(3), sent+sendErr+noSecondary, "every forwarded update produced exactly one outcome")
}
