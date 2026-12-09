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
// schedules its own tick handler every 30 s, the runs are seen, and the
// schedule is stopped once with Complete and once with Cancel. Each scheduled
// run's log line carries the parent execution ID.
//
// It uses the scheduler topology, which lists "scheduler" in the workflow
// DON's capabilities so its nodes start with [CRE.Scheduler] Enabled.
//
// Start local CRE with the scheduler topology first (the helpers reuse a
// running environment):
//
//	CTF_CONFIGS=configs/workflow-gateway-capabilities-don-scheduler.toml go run . env start --local-node
//
// Then, from system-tests/tests:
//
//	go test ./smoke/cre -run '^Test_CRE_V2_Scheduler$' -timeout 20m -v
//
//nolint:paralleltest // subtests share the environment; must run serially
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
		{"complete", "complete", 3},
		{"cancel", "cancel", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workflowConfig := scheduler_config.Config{
				CronSchedule: cronOnce(),
				Mode:         tc.mode,
				StopAfter:    tc.stopAfter,
			}
			workflowID := t_helpers.CompileAndDeployWorkflow(t, testEnv, testLogger,
				t_helpers.UniqueWorkflowName(testEnv, "scheduler"+tc.name), &workflowConfig, workflowFileLocation)

			// Wait for every fire up to the stop, then the stop line.
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
			seen := collectSchedulerLogs(ctx, userLogsCh, workflowID, func(s *schedulerLogs) bool {
				return s.stopped != "" && s.allFiresUpTo(tc.stopAfter)
			})
			cancel()

			require.True(t, seen.allFiresUpTo(tc.stopAfter), "expected fires 1..%d, got %v", tc.stopAfter, seen.fireNumbers())
			require.NotEmpty(t, seen.stopped, "expected a stopped log line")
			assert.Contains(t, seen.stopped, "via="+tc.mode)
			assert.Contains(t, seen.stopped, "found=true")
			// Every fire carries the ID of the run that called Schedule.
			parents := map[string]bool{}
			for n, parent := range seen.fires {
				assert.NotEmpty(t, parent, "fire %d must carry a parent execution ID", n)
				parents[parent] = true
			}
			assert.Len(t, parents, 1, "all fires must share one parent execution ID, got %v", parents)

			// After the stop, no later fire for this workflow. Each fire is 30 s
			// apart, so 75 s covers two more due times.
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
)

// schedulerLogs is what one workflow's user logs showed. Every node sends its
// own copy of each user log, so fires are keyed by fire number.
type schedulerLogs struct {
	fires   map[uint64]string // fire number to parent execution ID
	stopped string            // the stop line, empty until seen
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
	s := &schedulerLogs{fires: map[uint64]string{}}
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
				parent := ""
				if p := schedulerParentRe.FindStringSubmatch(l.Msg); p != nil {
					parent = p[1]
				}
				s.fires[n] = parent
			case strings.Contains(l.Msg, "msg=stopped"):
				s.stopped = l.Msg
			}
		}
	}
	return s
}
