package cre

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	commonevents "github.com/smartcontractkit/chainlink-protos/workflows/go/common"
	workfloweventsv2 "github.com/smartcontractkit/chainlink-protos/workflows/go/v2"
	"github.com/smartcontractkit/chainlink-testing-framework/framework"
	crontypes "github.com/smartcontractkit/chainlink/core/scripts/cre/environment/examples/workflows/cron/types"
	t_helpers "github.com/smartcontractkit/chainlink/system-tests/tests/test-helpers"
)

const (
	// consensusStartedLogMessage is the line the coordinator logs when the consensus queue plugin starts an event. It
	// carries the event's trigger mode, so a consensus-mode start can be told apart from any other.
	consensusStartedLogMessage = "Starting the coordinated event chosen by consensus"
	// legacyStartedLogMessage is the line the coordinator logs when the plugin starts an event that no window
	// contains. Routing must never let that happen.
	legacyStartedLogMessage = "Starting a coordinated event outside the shadow and consensus windows"
	// consensusPutFailedLogMessage is the line the coordinator logs when it drops a consensus event the central queue
	// rejected.
	consensusPutFailedLogMessage = "Failed to put trigger event on the central queue in consensus mode, dropping it"
	// consensusModeField is how a consensus-mode start appears in the JSON log line.
	consensusModeField = `"mode":"consensus"`
	// cutoverDelay is how far ahead of applying the settings the cutover is set. Before it, the plugin must be seen
	// choosing shadow copies. It fits the test in CI's 7 minute test timeout.
	cutoverDelay = 2 * time.Minute
)

// Test_CRE_V2_ConsensusTriggerMode asserts the handover from shadow mode to consensus mode on a real DON.
//
// One settings change sets a shadow window that ends at T and a consensus window that starts at T, with T in the
// future. Before T, the consensus queue plugin chooses the workflow's copies and the coordinator skips them, which
// proves the plugin is running. After T the workflow keeps executing, and every start is the plugin's, in consensus
// mode. Nothing is started outside a window and no consensus event is dropped. A control workflow outside the
// windows is never affected. Closing the consensus window is covered by the coordinator's unit tests, as it is the
// same ObservedAt check; it does not fit in CI's test timeout here.
//
// The consensus window only affects coordinated engines, so CoordinatedEngineEnabled is on for the whole test. It is
// a global override on the shared environment, hence serial.
//
// Start Local CRE without the ChIP Ingress stack, which takes the test sink's port. Then, from system-tests/tests:
//
//	go test ./smoke/cre -run '^Test_CRE_V2_ConsensusTriggerMode$' -timeout 20m -v
//
//nolint:paralleltest // mutates settings on the shared environment; must run serially
func Test_CRE_V2_ConsensusTriggerMode(t *testing.T) {
	t_helpers.SkipIfMixedEnv(t, "enables FeatureTriggerConsensusEnabledActivePeriod, which nodes act on only from CRE-7469; "+
		"baseline nodes would keep running events on the legacy path and diverge. Remove once CRE-7469 is in the release baseline.")
	testLogger := framework.L
	testEnv := t_helpers.SetupTestEnvironmentWithPerTestKeys(t, t_helpers.GetDefaultTestConfig(t))

	coordinated := t_helpers.Global(`CoordinatedEngineEnabled = 'true'`)
	settings := t_helpers.ApplyCRESettings(t, testEnv, coordinated)

	userLogsCh := make(chan *workfloweventsv2.WorkflowUserLog, 1000)
	baseMessageCh := make(chan *commonevents.BaseMessage, 1000)
	server := t_helpers.StartChipTestSink(t, t_helpers.GetPublishFn(testLogger, userLogsCh, baseMessageCh))
	t.Cleanup(func() {
		// t.Context() is already cancelled when cleanups run.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		t_helpers.ShutdownChipSinkWithDrain(ctx, server, userLogsCh, baseMessageCh)
	})

	// executes waits for a user log of workflowID written after this call.
	executes := func(workflowID string) {
		t.Helper()
		discardPending(userLogsCh, baseMessageCh)
		t_helpers.WatchWorkflowLogs(t, testLogger, userLogsCh, baseMessageCh, t_helpers.WorkflowEngineInitErrorLog,
			"Amazing workflow user log", 2*time.Minute, t_helpers.WithUserLogWorkflowID(workflowID))
	}
	lines := func(message, workflowID string) []string {
		t.Helper()
		return logLinesForWorkflow(t, testEnv, coordinatedEngineDON, message, workflowID)
	}
	skipped := func(workflowID string) int { return len(lines(shadowSkippedLogMessage, workflowID)) }
	consensusStarts := func(workflowID string) int {
		started := lines(consensusStartedLogMessage, workflowID)
		return len(slices.DeleteFunc(started, func(line string) bool { return !strings.Contains(line, consensusModeField) }))
	}

	workflowFileLocation := "../../../../core/scripts/cre/environment/examples/workflows/cron/main.go"
	// 30s is the fastest schedule the cron trigger accepts.
	workflowConfig := crontypes.WorkflowConfig{Schedule: "*/30 * * * * *"}
	consensusID := t_helpers.CompileAndDeployWorkflow(t, testEnv, testLogger,
		t_helpers.UniqueWorkflowName(testEnv, "consensuscron"), &workflowConfig, workflowFileLocation)
	controlID := t_helpers.CompileAndDeployWorkflow(t, testEnv, testLogger,
		t_helpers.UniqueWorkflowName(testEnv, "controlcron"), &workflowConfig, workflowFileLocation)
	executes(consensusID)
	executes(controlID)
	require.Zero(t, consensusStarts(consensusID), "consensus mode must be off by default")

	// The whole schedule goes in one ApplyCRESettings call, with the cutover T set in the future, as an operator
	// would: shadow until T, consensus from T. Both windows are checked against each event's ObservedAt, so the
	// handover needs no further settings change. A Reset between phases costs minutes, as each revert waits for
	// the nodes to log the baseline settings again.
	now := time.Now().UTC()
	cutover := now.Add(cutoverDelay).Truncate(time.Second)
	settings.Reset(t)
	t_helpers.ApplyCRESettings(t, testEnv, coordinated,
		t_helpers.Workflow(consensusID, triggerWindows(now.Add(-time.Hour), cutover, cutover, cutover.Add(time.Hour))))

	// Before T, the plugin must be seen choosing the workflow's shadow copies, so the consensus window starts on a
	// running plugin.
	require.Eventually(t, func() bool { return skipped(consensusID) > 0 }, max(time.Until(cutover), 5*time.Second), 5*time.Second,
		"expected a %q line for workflow %s on nodeset %s before the cutover", shadowSkippedLogMessage, consensusID, coordinatedEngineDON)
	time.Sleep(time.Until(cutover))

	// After T, every start is the plugin's, in consensus mode, and the workflow keeps executing.
	require.Eventually(t, func() bool { return consensusStarts(consensusID) > 0 }, 2*time.Minute, 5*time.Second,
		"expected a %q line in consensus mode for workflow %s on nodeset %s", consensusStartedLogMessage, consensusID, coordinatedEngineDON)
	executes(consensusID)
	executes(controlID)
	require.Empty(t, lines(legacyStartedLogMessage, consensusID), "no event may be started outside a window")
	require.Empty(t, lines(consensusPutFailedLogMessage, consensusID), "no consensus event may be dropped")
	require.Zero(t, consensusStarts(controlID), "a workflow outside the window must not be in consensus mode")
}

// triggerWindows returns the PerWorkflow TOML that sets the shadow window to [shadowFrom, shadowTo] and the consensus
// window to [consensusFrom, consensusTo]. A zero from leaves that window at its default, which is closed.
func triggerWindows(shadowFrom, shadowTo, consensusFrom, consensusTo time.Time) string {
	toml := "[PerWorkflow]"
	if !shadowFrom.IsZero() {
		toml += fmt.Sprintf("\nFeatureShadowTriggerModeActivePeriod = '[%s,%s]'",
			shadowFrom.UTC().Format(shadowWindowLayout), shadowTo.UTC().Format(shadowWindowLayout))
	}
	if !consensusFrom.IsZero() {
		toml += fmt.Sprintf("\nFeatureTriggerConsensusEnabledActivePeriod = '[%s,%s]'",
			consensusFrom.UTC().Format(shadowWindowLayout), consensusTo.UTC().Format(shadowWindowLayout))
	}
	return toml
}
