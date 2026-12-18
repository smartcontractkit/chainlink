package v2

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	ringpb "github.com/smartcontractkit/chainlink-protos/ring/go"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/monitoring"
	v2 "github.com/smartcontractkit/chainlink/v2/core/services/workflows/v2"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/v2/triggers"
)

// originRecordingEngine records the execution origin on every ExecuteTrigger
// context, so tests can assert which executions the failover manager labeled
// as failover replays (the engine's started/finished counters read the same
// marker via monitoring.ExecutionOriginFromContext).
type originRecordingEngine struct {
	recordingEngine
	mu      sync.Mutex
	origins []string
}

func (e *originRecordingEngine) ExecuteTrigger(ctx context.Context, event triggers.CoordinatedEvent) error {
	err := e.recordingEngine.ExecuteTrigger(ctx, event)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.origins = append(e.origins, monitoring.ExecutionOriginFromContext(ctx))
	return err
}

func (e *originRecordingEngine) executionOrigins() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.origins...)
}

// newReplayOriginManager wraps eng in a secondary-shard manager (DON 2, owner
// DON 1), the same construction as newTimeoutBasedFailoverManager but for an
// engine that records execution origins.
func newReplayOriginManager(t *testing.T, eng v2.WorkflowEngine, gate *fakeGateLimiter, window *fakeWindowLimiter) *ShardFailoverManager {
	t.Helper()

	// Assign through the interface variables so an unconfigured gate or window
	// stays a nil interface, not a non-nil interface holding a nil pointer.
	var autoGate limits.GateLimiter
	if gate != nil {
		autoGate = gate
	}
	var autoWindow limits.TimeLimiter
	if window != nil {
		autoWindow = window
	}

	m := NewShardFailoverManager(ShardFailoverManagerConfig{
		ShardingEnabled: true,
		MyDONID:         2,
		MyShardIndex:    1,
		WorkflowID:      "wf-1",
		WorkflowOwner:   "0xowner",
		ShardResolver:   &switchableShardResolver{ownerDON: 1, found: true},
		Failover: FailoverConfig{
			ShardingFailoverGate:       &fakeGateLimiter{open: true},
			TimeoutBasedFailoverGate:   autoGate,
			TimeoutBasedFailoverWindow: autoWindow,
		},
		Logger: logger.Test(t),
	})
	m.SetEngine(eng)
	return m
}

// TestShardFailoverManager_SystemErrorReplay_OriginIsFailoverReplay asserts the
// SYSTEM_ERROR replay path stamps the failover-replay origin marker on the
// execution context, so the engine's started/finished counters attribute the
// execution to failover rather than a trigger.
func TestShardFailoverManager_SystemErrorReplay_OriginIsFailoverReplay(t *testing.T) {
	t.Parallel()

	eng := &originRecordingEngine{}
	// Timeout-based failover stays unconfigured so only the replay path runs.
	m := newReplayOriginManager(t, eng, nil, nil)

	require.ErrorIs(t, m.admissionCheck(t.Context(), timeoutBasedFailoverTestEvent("evt-1")), v2.ErrAdmissionCache)

	m.HandleExecutionStatusUpdate(&ringpb.ExecutionStatusUpdate{
		WorkflowId:     "wf-1",
		TriggerEventId: "evt-1",
		ExecutionId:    "exec-1",
		Status:         ringpb.ExecutionStatus_EXECUTION_STATUS_SYSTEM_ERROR,
	})
	m.replayWG.Wait()

	assert.Equal(t, []string{monitoring.ExecutionOriginFailoverReplay}, eng.executionOrigins(),
		"a SYSTEM_ERROR replay must carry the failover_replay origin")
}

// TestShardFailoverManager_TimeoutBasedFailover_OriginIsFailoverReplay asserts
// the timeout-based failover pass also stamps the failover-replay origin: it
// executes cached events through the same replayExecCtx helper.
func TestShardFailoverManager_TimeoutBasedFailover_OriginIsFailoverReplay(t *testing.T) {
	t.Parallel()

	eng := &originRecordingEngine{}
	// A window of one nanosecond makes the cached event due on the first pass.
	m := newReplayOriginManager(t, eng, &fakeGateLimiter{open: true}, &fakeWindowLimiter{window: time.Nanosecond})

	require.ErrorIs(t, m.admissionCheck(t.Context(), timeoutBasedFailoverTestEvent("evt-1")), v2.ErrAdmissionCache)

	m.executeDueTimeoutBasedFailovers(t.Context())
	require.Eventually(t, func() bool {
		return len(eng.executionOrigins()) == 1
	}, 10*time.Second, 50*time.Millisecond, "the due cached event was not executed")

	assert.Equal(t, []string{monitoring.ExecutionOriginFailoverReplay}, eng.executionOrigins(),
		"a timeout-based failover execution must carry the failover_replay origin")
}

// TestShardFailoverManager_ExecuteTrigger_OriginDefaultsToTrigger asserts the
// other direction: an event delivered straight through the manager (the
// assignment-driven path) keeps the default trigger origin.
func TestShardFailoverManager_ExecuteTrigger_OriginDefaultsToTrigger(t *testing.T) {
	t.Parallel()

	eng := &originRecordingEngine{}
	m := newReplayOriginManager(t, eng, nil, nil)

	require.NoError(t, m.ExecuteTrigger(t.Context(), testCoordinatedEvent("evt-1")))

	assert.Equal(t, []string{monitoring.ExecutionOriginTrigger}, eng.executionOrigins(),
		"a directly delivered execution must keep the default trigger origin")
}
