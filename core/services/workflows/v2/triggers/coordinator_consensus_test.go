package triggers

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	commonconfig "github.com/smartcontractkit/chainlink-common/pkg/config"
	"github.com/smartcontractkit/chainlink-common/pkg/contexts"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/settings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/cresettings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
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
