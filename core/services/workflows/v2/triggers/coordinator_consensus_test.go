package triggers

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	commonconfig "github.com/smartcontractkit/chainlink-common/pkg/config"
	"github.com/smartcontractkit/chainlink-common/pkg/contexts"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/settings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/cresettings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink/v2/core/platform"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/monitoring"
)

// newConsensusMode returns the consensus mode limiter for the real setting. settingsJSON uses the cresettings getter
// format. An empty string leaves the setting at its default.
func newConsensusMode(t *testing.T, settingsJSON string) limits.RangeLimiter[commonconfig.Timestamp] {
	t.Helper()
	if settingsJSON == "" {
		return newConsensusModeFrom(t, nil)
	}
	return newConsensusModeFrom(t, newJSONGetter(t, settingsJSON))
}

// newConsensusModeFrom returns the consensus mode limiter for the real setting, read from getter. A nil getter leaves
// the setting at its default.
func newConsensusModeFrom(t *testing.T, getter settings.Getter) limits.RangeLimiter[commonconfig.Timestamp] {
	t.Helper()
	l, err := limits.MakeRangeLimiter[commonconfig.Timestamp](limits.Factory{Logger: logger.Test(t), Settings: getter},
		cresettings.Default.PerWorkflow.FeatureTriggerConsensusEnabledActivePeriod)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, l.Close()) })
	return l
}

// globalConsensusWindow returns settings that set the consensus window for every workflow.
func globalConsensusWindow(from, to time.Time) string {
	return fmt.Sprintf(`{"global":{"PerWorkflow":{"FeatureTriggerConsensusEnabledActivePeriod":%q}}}`, window(from, to))
}

// TestCoordinator_TriggerMode asserts how an event is classified from the windows that contain its observed time.
// Consensus wins over shadow, a failed consensus read is unknown, and a failed shadow read is legacy.
func TestCoordinator_TriggerMode(t *testing.T) {
	t.Parallel()
	ctx := contexts.WithCRE(t.Context(), contexts.CRE{Org: testOrg, Owner: testOwner, Workflow: validWorkflowID})
	at := shadowStart.Add(time.Hour)
	covering := func() (time.Time, time.Time) { return at.Add(-time.Minute), at.Add(time.Minute) }
	before := func() (time.Time, time.Time) { return at.Add(-2 * time.Minute), at.Add(-time.Minute) }

	shadowOn := newShadowMode(t, globalWindow(covering()))
	shadowOff := newShadowMode(t, globalWindow(before()))
	consensusOn := newConsensusMode(t, globalConsensusWindow(covering()))
	consensusOff := newConsensusMode(t, globalConsensusWindow(before()))
	consensusDefault := newConsensusMode(t, "")

	tests := []struct {
		name      string
		noCentral bool
		shadow    limits.RangeLimiter[commonconfig.Timestamp]
		consensus limits.RangeLimiter[commonconfig.Timestamp]
		want      triggerMode
		wantErr   bool
	}{
		{name: "no central queue is legacy", noCentral: true, consensus: consensusOn, want: triggerModeLegacy},
		{name: "neither window", shadow: shadowOff, consensus: consensusOff, want: triggerModeLegacy},
		{name: "consensus off by default", shadow: shadowOff, consensus: consensusDefault, want: triggerModeLegacy},
		{name: "no consensus window configured", shadow: shadowOn, want: triggerModeShadow},
		{name: "shadow only", shadow: shadowOn, consensus: consensusOff, want: triggerModeShadow},
		{name: "consensus only", shadow: shadowOff, consensus: consensusOn, want: triggerModeConsensus},
		{name: "consensus wins over shadow", shadow: shadowOn, consensus: consensusOn, want: triggerModeConsensus},
		{name: "consensus read fails", shadow: shadowOn, consensus: failingWindow{}, want: triggerModeUnknown, wantErr: true},
		{name: "shadow read fails", shadow: failingWindow{}, consensus: consensusOff, want: triggerModeLegacy, wantErr: true},
		{name: "consensus does not need shadow", shadow: failingWindow{}, consensus: consensusOn, want: triggerModeConsensus},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := &coordinator{consensusWindow: tt.consensus}
			if !tt.noCentral {
				c.central = &centralRouting{queue: newTestCentralQueue(t, &fakeLimit{limit: 10}), shadow: tt.shadow}
			}
			got, err := c.triggerMode(ctx, CoordinatedEvent{ObservedAt: at})
			assert.Equal(t, tt.want, got, "triggerMode() mode")
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestTriggerMode_String asserts each mode has a readable name for logs.
func TestTriggerMode_String(t *testing.T) {
	t.Parallel()
	for mode, want := range map[triggerMode]string{
		triggerModeLegacy:    "legacy",
		triggerModeShadow:    "shadow",
		triggerModeConsensus: "consensus",
		triggerModeUnknown:   "unknown",
		triggerMode(0):       "triggerMode(0)",
	} {
		assert.Equal(t, want, mode.String())
	}
}

// routingWindows returns settings with a shadow and a consensus window for every workflow. A zero from leaves that
// window at its default, which is closed.
func routingWindows(shadowFrom, shadowTo, consensusFrom, consensusTo time.Time) string {
	perWorkflow := map[string]string{}
	if !shadowFrom.IsZero() {
		perWorkflow["FeatureShadowTriggerModeActivePeriod"] = window(shadowFrom, shadowTo)
	}
	if !consensusFrom.IsZero() {
		perWorkflow["FeatureTriggerConsensusEnabledActivePeriod"] = window(consensusFrom, consensusTo)
	}
	b, err := json.Marshal(map[string]any{"global": map[string]any{"PerWorkflow": perWorkflow}})
	if err != nil {
		panic(err)
	}
	return string(b)
}

// handled sends id and then a probe. The reader handles one event at a time, so once it takes the probe, id has
// been routed, whether or not it executes.
func handled(t *testing.T, eventCh chan<- capabilities.TriggerResponse, id string) {
	t.Helper()
	eventCh <- triggerEvent(id)
	eventCh <- capabilities.TriggerResponse{Err: errors.New("probe")}
}

// TestCoordinator_ConsensusRouting asserts where an event goes in each mode. A consensus event is only on the
// central queue and never executes from the workflow queue. A shadow event, or one whose consensus window cannot be
// read, is on both queues. A legacy event is only on the workflow queue.
func TestCoordinator_ConsensusRouting(t *testing.T) {
	t.Parallel()
	covering := func() (time.Time, time.Time) { return shadowStart.Add(-time.Hour), shadowStart.Add(time.Hour) }
	closed := func() (time.Time, time.Time) { return shadowStart.Add(time.Hour), shadowStart.Add(2 * time.Hour) }
	tests := []struct {
		name         string
		shadow       string
		consensus    func(t *testing.T) limits.RangeLimiter[commonconfig.Timestamp]
		wantCentral  []string
		wantExecuted []string
		wantRouted   int64
	}{
		{
			name:   "consensus",
			shadow: globalWindow(closed()),
			consensus: func(t *testing.T) limits.RangeLimiter[commonconfig.Timestamp] {
				return newConsensusMode(t, globalConsensusWindow(covering()))
			},
			wantCentral: []string{"evt-1"},
			wantRouted:  1,
		},
		{
			name:   "consensus and shadow",
			shadow: globalWindow(covering()),
			consensus: func(t *testing.T) limits.RangeLimiter[commonconfig.Timestamp] {
				return newConsensusMode(t, globalConsensusWindow(covering()))
			},
			wantCentral: []string{"evt-1"},
			wantRouted:  1,
		},
		{
			name:         "shadow",
			shadow:       globalWindow(covering()),
			consensus:    func(t *testing.T) limits.RangeLimiter[commonconfig.Timestamp] { return newConsensusMode(t, "") },
			wantCentral:  []string{"evt-1"},
			wantExecuted: []string{"evt-1"},
		},
		{
			name:         "consensus window unreadable",
			shadow:       globalWindow(closed()),
			consensus:    func(*testing.T) limits.RangeLimiter[commonconfig.Timestamp] { return failingWindow{} },
			wantCentral:  []string{"evt-1"},
			wantExecuted: []string{"evt-1"},
		},
		{
			name:   "legacy",
			shadow: globalWindow(closed()),
			consensus: func(t *testing.T) limits.RangeLimiter[commonconfig.Timestamp] {
				return newConsensusMode(t, globalConsensusWindow(closed()))
			},
			wantExecuted: []string{"evt-1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			q := newTestCentralQueue(t, &fakeLimit{limit: 10})
			wfMetrics, reader := newTestMeterMetrics(t)
			f := newCoordinatorFixture(t, withClock(clockwork.NewFakeClockAt(shadowStart)), withMetrics(wfMetrics),
				withCoordinatorOptions(WithShadowMode(q, newShadowMode(t, tt.shadow)), WithConsensusMode(tt.consensus(t))))
			eventCh := registerWorkflow(t, f, newTestSubscriber())

			handled(t, eventCh, "evt-1")
			require.Eventually(t, func() bool { return len(f.engine.executed()) == len(tt.wantExecuted) }, 5*time.Second, 5*time.Millisecond)
			assert.Never(t, func() bool { return len(f.engine.executed()) > len(tt.wantExecuted) }, 50*time.Millisecond, 5*time.Millisecond)

			central, err := q.Drain(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tt.wantCentral, eventIDs(central), "central queue")
			for _, e := range central {
				assert.Equal(t, tt.wantRouted > 0, e.ConsensusRouted, "only a consensus event is marked consensus routed")
			}
			assert.Equal(t, tt.wantExecuted, nilIfEmpty(f.engine.executedIDs()), "executed from the workflow queue")
			assert.Equal(t, tt.wantRouted, counterTotal(t, reader, "platform_engine_trigger_event_consensus_routed_total",
				map[string]string{platform.KeyWorkflowID: validWorkflowID}))
			assert.Equal(t, int64(len(tt.wantExecuted)), counterTotal(t, reader, "platform_engine_trigger_event_enqueued_total", nil),
				"only events for the workflow queue are counted as enqueued")
		})
	}
}

// TestCoordinator_ConsensusPutFails asserts a consensus event the central queue rejects is dropped and counted with
// its reason. It never falls back to the workflow queue.
func TestCoordinator_ConsensusPutFails(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		central    func(t *testing.T) Queue
		wantReason string
	}{
		{
			name:       "queue full",
			central:    func(t *testing.T) Queue { return newTestCentralQueue(t, &fakeLimit{limit: 0}) },
			wantReason: monitoring.TriggerDropReasonCentralQueueFull,
		},
		{
			name:       "put fails",
			central:    func(*testing.T) Queue { return &failingQueue{} },
			wantReason: monitoring.TriggerDropReasonCentralPutFailed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			wfMetrics, reader := newTestMeterMetrics(t)
			consensus := newConsensusMode(t, globalConsensusWindow(shadowStart.Add(-time.Hour), shadowStart.Add(time.Hour)))
			f := newCoordinatorFixture(t, withClock(clockwork.NewFakeClockAt(shadowStart)), withMetrics(wfMetrics),
				withCoordinatorOptions(WithShadowMode(tt.central(t), newShadowMode(t, "")), WithConsensusMode(consensus)))
			eventCh := registerWorkflow(t, f, newTestSubscriber())

			handled(t, eventCh, "evt-1")
			// The probe is counted as a trigger response error. Taking it off the channel happens before it is
			// counted, so wait for both drops rather than only evt-1's.
			wantDrops := map[string]int64{tt.wantReason: 1, monitoring.TriggerDropReasonTriggerResponseError: 1}
			assert.Eventually(t, func() bool { return maps.Equal(wantDrops, dropsByReason(t, reader)) }, 5*time.Second, 5*time.Millisecond)
			assert.Equal(t, wantDrops, dropsByReason(t, reader))
			assert.Equal(t, int64(0), counterTotal(t, reader, "platform_engine_trigger_event_consensus_routed_total", nil))
			assert.Never(t, func() bool { return len(f.engine.executed()) > 0 }, 50*time.Millisecond, 5*time.Millisecond,
				"a consensus event must not fall back to the workflow queue")
		})
	}
}

// TestCoordinator_StartExecutionByMode asserts only shadow mode skips an event chosen by consensus. A consensus event
// starts. A legacy event also starts and is counted, as routing should never have sent it. An event whose consensus
// window cannot be read starts and is not counted as legacy.
func TestCoordinator_StartExecutionByMode(t *testing.T) {
	t.Parallel()
	inside := shadowStart.Add(90 * time.Second)
	tests := []struct {
		name        string
		shadow      string
		consensus   func(t *testing.T) limits.RangeLimiter[commonconfig.Timestamp]
		wantStarted bool
		wantSkipped int64
		wantLegacy  int64
	}{
		{
			name:   "consensus",
			shadow: globalWindow(shadowStart.Add(time.Minute), shadowStart.Add(2*time.Minute)),
			consensus: func(t *testing.T) limits.RangeLimiter[commonconfig.Timestamp] {
				return newConsensusMode(t, globalConsensusWindow(shadowStart.Add(time.Minute), shadowStart.Add(2*time.Minute)))
			},
			wantStarted: true,
		},
		{
			name:        "shadow",
			shadow:      globalWindow(shadowStart.Add(time.Minute), shadowStart.Add(2*time.Minute)),
			consensus:   func(t *testing.T) limits.RangeLimiter[commonconfig.Timestamp] { return newConsensusMode(t, "") },
			wantSkipped: 1,
		},
		{
			name:        "legacy",
			consensus:   func(t *testing.T) limits.RangeLimiter[commonconfig.Timestamp] { return newConsensusMode(t, "") },
			wantStarted: true,
			wantLegacy:  1,
		},
		{
			name:        "consensus window unreadable",
			shadow:      globalWindow(shadowStart.Add(time.Minute), shadowStart.Add(2*time.Minute)),
			consensus:   func(*testing.T) limits.RangeLimiter[commonconfig.Timestamp] { return failingWindow{} },
			wantStarted: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			q := newTestCentralQueue(t, &fakeLimit{limit: 10})
			wfMetrics, reader := newTestMeterMetrics(t)
			f := newCoordinatorFixture(t, withClock(clockwork.NewFakeClockAt(shadowStart)), withMetrics(wfMetrics),
				withCoordinatorOptions(WithShadowMode(q, newShadowMode(t, tt.shadow)), WithConsensusMode(tt.consensus(t))))
			registerWorkflow(t, f, newTestSubscriber())

			require.NoError(t, f.c.StartExecution(t.Context(), CoordinatedEvent{
				WorkflowID: validWorkflowID, TriggerCapID: testTriggerCapID, ObservedAt: inside, Deadline: inside.Add(time.Hour),
				Event: capabilities.TriggerResponse{Event: capabilities.TriggerEvent{ID: "evt-1"}},
			}))
			if tt.wantStarted {
				require.Eventually(t, func() bool { return len(f.engine.executed()) == 1 }, 5*time.Second, 5*time.Millisecond)
			} else {
				assert.Never(t, func() bool { return len(f.engine.executed()) > 0 }, 50*time.Millisecond, 5*time.Millisecond)
			}
			assert.Equal(t, tt.wantSkipped, counterTotal(t, reader, "platform_engine_trigger_event_shadow_skipped_total", nil))
			assert.Equal(t, tt.wantLegacy, counterTotal(t, reader, "platform_engine_trigger_event_started_legacy_total",
				map[string]string{platform.KeyWorkflowID: validWorkflowID}))
		})
	}
}

// TestCoordinator_ConsensusCutover asserts the handover from shadow to consensus at T runs every event exactly once.
// The shadow window ends at T and the consensus window starts at T, so T itself is in both and consensus wins. An
// event observed at T-1s runs from the workflow queue and its central copy is skipped. Events at T and T+1s are
// only on the central queue and run when the plugin starts them.
func TestCoordinator_ConsensusCutover(t *testing.T) {
	t.Parallel()
	cutover := shadowStart.Add(time.Hour)
	windows := routingWindows(shadowStart, cutover, cutover, cutover.Add(time.Hour))
	q := newTestCentralQueue(t, &fakeLimit{limit: 10})
	wfMetrics, reader := newTestMeterMetrics(t)
	f := newCoordinatorFixture(t, withClock(clockwork.NewFakeClockAt(cutover.Add(-time.Second))), withMetrics(wfMetrics),
		withCoordinatorOptions(WithShadowMode(q, newShadowMode(t, windows)), WithConsensusMode(newConsensusMode(t, windows))))
	eventCh := registerWorkflow(t, f, newTestSubscriber())

	handled(t, eventCh, "t-minus-1s")
	f.clock.Advance(time.Second)
	handled(t, eventCh, "t")
	f.clock.Advance(time.Second)
	handled(t, eventCh, "t-plus-1s")
	require.Eventually(t, func() bool { return len(f.engine.executed()) == 1 }, 5*time.Second, 5*time.Millisecond)

	// Stand in for the consensus queue plugin: start everything it would choose from the central queue.
	central, err := q.Drain(t.Context())
	require.NoError(t, err)
	require.Equal(t, []string{"t-minus-1s", "t", "t-plus-1s"}, eventIDs(central))
	for _, e := range central {
		require.NoError(t, f.c.StartExecution(t.Context(), e))
	}

	require.Eventually(t, func() bool { return len(f.engine.executed()) == 3 }, 5*time.Second, 5*time.Millisecond)
	assert.Never(t, func() bool { return len(f.engine.executed()) > 3 }, 50*time.Millisecond, 5*time.Millisecond)
	assert.ElementsMatch(t, []string{"t-minus-1s", "t", "t-plus-1s"}, f.engine.executedIDs(), "each event runs exactly once")
	assert.Equal(t, int64(1), counterTotal(t, reader, "platform_engine_trigger_event_shadow_skipped_total", nil))
	assert.Equal(t, int64(2), counterTotal(t, reader, "platform_engine_trigger_event_consensus_routed_total", nil))
	assert.Equal(t, int64(0), counterTotal(t, reader, "platform_engine_trigger_event_started_legacy_total", nil))
}

// nilIfEmpty returns nil for an empty slice, so it compares equal to an unset want.
func nilIfEmpty(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	return s
}
