package cre

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	commonevents "github.com/smartcontractkit/chainlink-protos/workflows/go/common"
	workfloweventsv2 "github.com/smartcontractkit/chainlink-protos/workflows/go/v2"
	"github.com/smartcontractkit/chainlink-testing-framework/framework"
	scheduler_config "github.com/smartcontractkit/chainlink/system-tests/tests/smoke/cre/scheduler/config"
	t_helpers "github.com/smartcontractkit/chainlink/system-tests/tests/test-helpers"
)

// Test_CRE_V2_Scheduler checks workflow scheduling end to end. A workflow
// schedules its own tick callback every minute with terminate_on_success, the
// runs are seen, and the schedule is stopped once with MarkSuccess and once
// with Cancel. Each scheduled run's log line carries the parent execution ID.
// A repeated stop must be rejected as INVALID_STATE, and scheduling a callback
// with no handler as CALLBACK_NOT_REGISTERED.
//
// It uses the scheduler topology, which lists "scheduler" in the workflow
// DON's capabilities so its nodes start with [CRE.Scheduler] Enabled.
//
// The node image must contain the local scheduler code. Start local CRE with
// the scheduler topology first (the helpers reuse a running environment), from
// core/scripts/cre/environment:
//
//	CTF_CONFIGS=configs/workflow-gateway-capabilities-don-scheduler.toml go run . env start --local-node
//
// --local-node needs the cross-compiler in ~/clcross. Without it, build the
// node binary in a golang container, copy it over chainlink-tmp:latest into an
// image, and start with a copy of the topology that sets that image instead.
//
// Then, from system-tests/tests:
//
//	go test ./smoke/cre -run '^Test_CRE_V2_Scheduler$' -timeout 20m -v
//
// The subtests run serially because they read the same user log channel.
//
//nolint:paralleltest // subtests share the environment and the log channel
func Test_CRE_V2_Scheduler(t *testing.T) {
	testLogger := framework.L
	testEnv := t_helpers.SetupTestEnvironmentWithPerTestKeys(t,
		t_helpers.GetTestConfig(t, "/configs/workflow-gateway-capabilities-don-scheduler.toml"))

	userLogsCh := make(chan *workfloweventsv2.WorkflowUserLog, 1000)
	baseMessageCh := make(chan *commonevents.BaseMessage, 1000)
	server := t_helpers.StartChipTestSink(t, t_helpers.GetPublishFn(testLogger, userLogsCh, baseMessageCh))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		t_helpers.ShutdownChipSinkWithDrain(ctx, server, userLogsCh, baseMessageCh)
	})

	workflowFileLocation := "./scheduler/main.go"

	// cronOnce returns a cron expression that fires once, about a minute from
	// now, so the scheduling run creates a single schedule.
	cronOnce := func() string {
		at := time.Now().UTC().Add(time.Minute)
		return fmt.Sprintf("%d %d %d * * *", at.Second(), at.Minute(), at.Hour())
	}

	for _, tc := range []struct {
		name      string
		mode      string
		stopAfter uint64
	}{
		{"mark_success", "mark_success", 2},
		{"cancel", "cancel", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workflowConfig := scheduler_config.Config{
				CronSchedule: cronOnce(),
				Mode:         tc.mode,
				StopAfter:    tc.stopAfter,
			}
			workflowID := t_helpers.CompileAndDeployWorkflow(t, testEnv, testLogger,
				t_helpers.UniqueWorkflowName(testEnv, "scheduler"+tc.name), &workflowConfig, workflowFileLocation)

			// Wait for every fire up to the stop, the stop line, the repeated
			// stop and the rejected schedule.
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
			seen := collectSchedulerLogs(ctx, userLogsCh, workflowID, func(s *schedulerLogs) bool {
				return s.stopped != "" && s.secondStop != "" && s.rejected != "" && s.allFiresUpTo(tc.stopAfter)
			})
			cancel()

			require.True(t, seen.allFiresUpTo(tc.stopAfter), "expected fires 1..%d, got %v", tc.stopAfter, seen.fireNumbers())
			require.NotEmpty(t, seen.stopped, "expected a stopped log line")
			assert.Contains(t, seen.stopped, "via="+tc.mode)
			require.NotEmpty(t, seen.secondStop, "expected a second stop log line")
			assert.Contains(t, seen.secondStop, "kind=INVALID_STATE")
			require.NotEmpty(t, seen.rejected, "expected a rejected log line")
			assert.Contains(t, seen.rejected, "kind=CALLBACK_NOT_REGISTERED")
			// Every fire carries the ID of the run that called Schedule and the
			// FIRED status.
			parents := map[string]bool{}
			for n, f := range seen.fires {
				assert.NotEmpty(t, f.parent, "fire %d must carry a parent execution ID", n)
				assert.Equal(t, "SCHEDULED_FIRE_STATUS_FIRED", f.status, "fire %d status", n)
				parents[f.parent] = true
			}
			assert.Len(t, parents, 1, "all fires must share one parent execution ID, got %v", parents)

			// After the stop, no later fire for this workflow. Each fire is a
			// minute apart, so 75 s covers the next due time.
			ctx, cancel = context.WithTimeout(t.Context(), 75*time.Second)
			after := collectSchedulerLogs(ctx, userLogsCh, workflowID, func(*schedulerLogs) bool { return false })
			cancel()
			for n := range after.fires {
				assert.LessOrEqual(t, n, tc.stopAfter, "fire %d after %s", n, tc.mode)
			}
		})
	}
}

var (
	schedulerFireRe   = regexp.MustCompile(`\bfire=(\d+)`)
	schedulerParentRe = regexp.MustCompile(`\bparent=(\S*)`)
	schedulerStatusRe = regexp.MustCompile(`\bstatus=(\S*)`)
)

// schedulerFire is what one scheduled run logged.
type schedulerFire struct {
	parent string // parent execution ID
	status string // fire status
}

// schedulerLogs is what one workflow's user logs showed. Every node sends its
// own copy of each user log, so fires are keyed by fire number.
type schedulerLogs struct {
	fires      map[uint64]schedulerFire
	stopped    string // the stop line, empty until seen
	secondStop string // the repeated stop line, empty until seen
	rejected   string // the rejected schedule line, empty until seen
}

func (s *schedulerLogs) allFiresUpTo(n uint64) bool {
	for i := uint64(1); i <= n; i++ {
		if _, ok := s.fires[i]; !ok {
			return false
		}
	}
	return true
}

func (s *schedulerLogs) fireNumbers() []uint64 {
	out := make([]uint64, 0, len(s.fires))
	for n := range s.fires {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// collectSchedulerLogs reads user logs of workflowID until done returns true or
// ctx ends. Logs of other workflows are dropped.
func collectSchedulerLogs(ctx context.Context, ch <-chan *workfloweventsv2.WorkflowUserLog, workflowID string, done func(*schedulerLogs) bool) *schedulerLogs {
	want := strings.TrimPrefix(strings.ToLower(workflowID), "0x")
	s := &schedulerLogs{fires: map[uint64]schedulerFire{}}
	for !done(s) {
		select {
		case <-ctx.Done():
			return s
		case l := <-ch:
			if l == nil || strings.TrimPrefix(strings.ToLower(l.GetWorkflow().GetWorkflowID()), "0x") != want {
				continue
			}
			switch {
			case strings.Contains(l.Msg, `msg="scheduled run"`):
				m := schedulerFireRe.FindStringSubmatch(l.Msg)
				if m == nil {
					continue
				}
				n, err := strconv.ParseUint(m[1], 10, 64)
				if err != nil {
					continue
				}
				var f schedulerFire
				if p := schedulerParentRe.FindStringSubmatch(l.Msg); p != nil {
					f.parent = p[1]
				}
				if p := schedulerStatusRe.FindStringSubmatch(l.Msg); p != nil {
					f.status = p[1]
				}
				s.fires[n] = f
			case strings.Contains(l.Msg, "msg=stopped"):
				s.stopped = l.Msg
			case strings.Contains(l.Msg, `msg="second stop"`):
				s.secondStop = l.Msg
			case strings.Contains(l.Msg, "msg=rejected"):
				s.rejected = l.Msg
			}
		}
	}
	return s
}
