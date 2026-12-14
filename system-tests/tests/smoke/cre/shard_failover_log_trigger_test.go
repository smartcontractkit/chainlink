package cre

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-testing-framework/framework"
	stvault "github.com/smartcontractkit/chainlink/system-tests/lib/cre/vault"
	t_helpers "github.com/smartcontractkit/chainlink/system-tests/tests/test-helpers"
	ttypes "github.com/smartcontractkit/chainlink/system-tests/tests/test-helpers/configuration"
)

var (
	eventIDLogField        = regexp.MustCompile(`"eventID":"([^"]+)"`)
	triggerEventIDLogField = regexp.MustCompile(`"triggerEventID":"([^"]+)"`)
	tsLogField             = regexp.MustCompile(`"ts":"([^"]+)"`)
)

const (
	// The workflow-side trigger subscriber passes an event to the engine once per
	// messageExpiry (2 x registrationExpiry = 120s here, cleaned up on a 120s ticker,
	// so 120-240s). The capability resends must outlast that to reach the secondary
	// engine again: 10s x 27 = 270s.
	shardLogTriggerFailoverTOML = `ShardingFailoverEnabled = 'true'
TimeoutBasedFailover = 'true'
TimeoutBasedFailoverWindow = '30s'
BaseTriggerRetryInterval = '10s'
BaseTriggerMaxRetries = '27'
PropagateOrgIDInRequestMetadata = 'true'`

	// Resend span + failover window + margin, counted from the deploy.
	shardLogTriggerObserveWindow = 330 * time.Second

	baseTriggerPersistedLogNeedle = "base trigger persisted pending event for ACK tracking"
	statusQuorumReachedLogNeedle  = "ExecutionStatusUpdate quorum reached"

	// Capabilities resend only for events of a known org, so the owner is linked
	// to one and the org ID is sent with trigger registrations.
	shardLogTriggerFailoverOrg = "org_test_failover_log_trigger"
)

// ExecuteShardFailoverLogTriggerRedeliveryTest covers a healthy primary with
// timeout-based failover on and a log trigger served by one capability DON per
// shard, as on staging. The secondary caches each event without ACKing it, so its
// capability DON keeps resending it. The primary's execution status must stop the
// secondary from ever running the event itself, resends included.
func ExecuteShardFailoverLogTriggerRedeliveryTest(t *testing.T, testEnv *ttypes.TestEnvironment) {
	testLogger := framework.L

	topo := mustShardedCapabilitiesTopology(t, testEnv)

	linkingService, err := stvault.EnsureSharedTestLinkingServiceStarted()
	require.NoError(t, err, "failed to start linking service")
	linkingService.SetOwnerOrg(topo.workflowOwner, shardLogTriggerFailoverOrg)

	t_helpers.ApplyCRESettings(t, testEnv, t_helpers.Global(shardLogTriggerFailoverTOML))

	proposeSharedVaultAssignment(t, testEnv, fmt.Sprintf(`
static_default_assignment = [%d,%d]
hashed_default_assignment = false

[per_org_assignment]
  %s = [%d,%d]

[per_owner_assignment]
  %q = [%d,%d]

# proposed %s
`, topo.shardZeroIdx, topo.shardOneIdx, shardLogTriggerFailoverOrg, topo.shardZeroIdx, topo.shardOneIdx, topo.workflowOwner, topo.shardZeroIdx, topo.shardOneIdx, time.Now().Format(time.RFC3339Nano)))

	chainID := topo.chain.CtfOutput().ChainID
	workflowConfig, msgEmitter := configureEVMLogTriggerWorkflow(t, testLogger, topo.chain)
	expectedUserLog := "Data for log trigger failover redelivery chain " + chainID

	emitCtx, emitCancelFn := context.WithCancel(t.Context())
	defer emitCancelFn()
	startEVMLogTriggerEventEmitter(emitCtx, t, testLogger, chainID, topo.chain, msgEmitter, expectedUserLog)

	deployedAt := time.Now()
	workflowID := t_helpers.CompileAndDeployWorkflow(t, testEnv, testLogger,
		t_helpers.UniqueWorkflowName(testEnv, "failover-log-trigger"), &workflowConfig, "./evm/logtrigger/main.go")

	awaitShardedWorkflowExecution(t, testEnv, []string{workflowID}, topo.shardZeroDON, expectedUserLog, 3*time.Minute)
	requireCachedEventForWorkflow(t, testEnv, topo.shardOneDON.Name, workflowID)
	t_helpers.RequireContainerLogsForNodesetEventually(t, testEnv, topo.capForShardOne.Name, baseTriggerPersistedLogNeedle, time.Minute, 5*time.Second)
	testLogger.Info().Msg("Primary executes, secondary caches, its capability DON tracks the events for resend")

	observeFor := time.Until(deployedAt.Add(shardLogTriggerObserveWindow))
	require.Greaterf(t, observeFor, time.Minute, "setup took too long to observe a full resend span")
	select {
	case <-time.After(observeFor):
	case <-t.Context().Done():
		t.Fatal("test context done before the observe window ended")
	}

	// Auto failover is legit when the primary's status reaches a node after the
	// window, e.g. while Don2Don peers are still connecting. A duplicate is an
	// event the node ran after it already had the primary's final status for it.
	var duplicates []string
	for _, node := range t_helpers.NodesetContainerNames(t, testEnv, topo.shardOneDON.Name) {
		statusLines := slices.DeleteFunc(t_helpers.ContainerLogLines(t, node, statusQuorumReachedLogNeedle), func(line string) bool {
			return strings.Contains(line, "EXECUTION_STATUS_SYSTEM_ERROR")
		})
		finishedAt := firstLogTimes(t, statusLines, workflowID, triggerEventIDLogField)
		for eventID, executedAt := range firstLogTimes(t, t_helpers.ContainerLogLines(t, node, shardAutoFailoverExecutedLogNeedle), workflowID, eventIDLogField) {
			if doneAt, ok := finishedAt[eventID]; ok && doneAt.Before(executedAt) {
				duplicates = append(duplicates, node+" "+eventID)
			}
		}
	}
	require.Emptyf(t, duplicates,
		"secondary %s auto-executed log trigger events of workflow %s after the primary reported them finished", topo.shardOneDON.Name, workflowID)
	testLogger.Info().Msg("No auto failover on the secondary while the primary is healthy")
}

// firstLogTimes maps each event ID found by field to the earliest ts of the lines that mention workflowID.
func firstLogTimes(t *testing.T, lines []string, workflowID string, field *regexp.Regexp) map[string]time.Time {
	t.Helper()
	times := make(map[string]time.Time)
	for _, line := range lines {
		if !strings.Contains(line, workflowID) {
			continue
		}
		id, ts := field.FindStringSubmatch(line), tsLogField.FindStringSubmatch(line)
		if id == nil || ts == nil {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, ts[1])
		require.NoError(t, err)
		if prev, ok := times[id[1]]; !ok || at.Before(prev) {
			times[id[1]] = at
		}
	}
	return times
}
