package cre

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-testing-framework/framework"
	stvault "github.com/smartcontractkit/chainlink/system-tests/lib/cre/vault"
	t_helpers "github.com/smartcontractkit/chainlink/system-tests/tests/test-helpers"
	ttypes "github.com/smartcontractkit/chainlink/system-tests/tests/test-helpers/configuration"
)

var eventIDLogField = regexp.MustCompile(`"eventID":"([^"]+)"`)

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

	baseTriggerPersistedLogNeedle     = "base trigger persisted pending event for ACK tracking"
	primaryProcessingTriggerLogNeedle = "Processing trigger event"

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

	// An event only the secondary's capability DON delivered is a legit failover;
	// a duplicate is one the primary processed and the secondary ran again.
	processedByPrimary := workflowEventIDs(t_helpers.ContainerLogLinesForNodeset(t, testEnv, topo.shardZeroDON.Name, primaryProcessingTriggerLogNeedle), workflowID)
	var duplicates []string
	for eventID := range workflowEventIDs(t_helpers.ContainerLogLinesForNodeset(t, testEnv, topo.shardOneDON.Name, shardAutoFailoverExecutedLogNeedle), workflowID) {
		if _, ok := processedByPrimary[eventID]; ok {
			duplicates = append(duplicates, eventID)
		}
	}
	require.Emptyf(t, duplicates,
		"secondary %s auto-executed log trigger events of workflow %s that the primary already processed", topo.shardOneDON.Name, workflowID)
	testLogger.Info().Msg("No auto failover on the secondary while the primary is healthy")
}

func workflowEventIDs(lines []string, workflowID string) map[string]struct{} {
	ids := make(map[string]struct{})
	for _, line := range lines {
		if !strings.Contains(line, workflowID) {
			continue
		}
		if m := eventIDLogField.FindStringSubmatch(line); m != nil {
			ids[m[1]] = struct{}{}
		}
	}
	return ids
}
