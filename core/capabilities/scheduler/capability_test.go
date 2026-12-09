package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	caperrors "github.com/smartcontractkit/chainlink-common/pkg/capabilities/errors"
	schedulertypes "github.com/smartcontractkit/chainlink-common/pkg/capabilities/v2/scheduler/workflow"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
)

var testMetadata = capabilities.RequestMetadata{
	WorkflowID:          "workflow-id",
	WorkflowOwner:       "owner",
	WorkflowName:        "workflow",
	WorkflowExecutionID: "execution-id",
	ReferenceID:         "ref-1",
}

func newTestCapability(t *testing.T) (*Capability, *localBackend, *clockwork.FakeClock) {
	t.Helper()
	return newTestCapabilityWithLogger(t, logger.Test(t))
}

func newTestCapabilityWithLogger(t *testing.T, lggr logger.Logger) (*Capability, *localBackend, *clockwork.FakeClock) {
	t.Helper()
	clock := clockwork.NewFakeClock()
	backend := NewLocalBackend(lggr, clock, time.Second)
	cap := New(lggr, backend)
	require.NoError(t, cap.Start(context.Background()))
	t.Cleanup(func() { _ = cap.Close() })
	return cap, backend.(*localBackend), clock
}

func validRequest(start time.Time) *schedulertypes.ScheduleRequest {
	return &schedulertypes.ScheduleRequest{
		Target:    "tick",
		StartTime: timestamppb.New(start),
		Interval:  durationpb.New(30 * time.Second),
		Payload:   []byte("payload"),
	}
}

func TestScheduleID(t *testing.T) {
	id := scheduleID(testMetadata)
	assert.Equal(t, id, scheduleID(testMetadata), "stable for equal metadata")

	for _, mutate := range []func(*capabilities.RequestMetadata){
		func(md *capabilities.RequestMetadata) { md.WorkflowID = "other" },
		func(md *capabilities.RequestMetadata) { md.WorkflowExecutionID = "other" },
		func(md *capabilities.RequestMetadata) { md.ReferenceID = "other" },
	} {
		md := testMetadata
		mutate(&md)
		assert.NotEqual(t, id, scheduleID(md), "differs when a field differs")
	}
}

func TestCapability_Validation(t *testing.T) {
	cap, _, _ := newTestCapability(t)
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name   string
		mutate func(*schedulertypes.ScheduleRequest)
	}{
		{"empty target", func(r *schedulertypes.ScheduleRequest) { r.Target = "" }},
		{"no start time", func(r *schedulertypes.ScheduleRequest) { r.StartTime = nil }},
		{"interval under 30 s", func(r *schedulertypes.ScheduleRequest) { r.Interval = durationpb.New(29 * time.Second) }},
		{"end before start", func(r *schedulertypes.ScheduleRequest) {
			r.EndTime = timestamppb.New(start.Add(-time.Second))
		}},
		{"payload over 4 KiB", func(r *schedulertypes.ScheduleRequest) { r.Payload = make([]byte, 4*1024+1) }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := validRequest(start)
			tt.mutate(req)
			_, err := cap.Schedule(context.Background(), testMetadata, req)
			require.Error(t, err)
			var capErr caperrors.Error
			require.ErrorAs(t, err, &capErr)
			assert.Equal(t, caperrors.InvalidArgument, capErr.Code())
		})
	}

	// A nil request is invalid too.
	_, err := cap.Schedule(context.Background(), testMetadata, nil)
	require.Error(t, err)
}

// advance moves the fake clock once the backend's ticker is waiting on it,
// then gives the round and the firing forwarding a moment to run.
func advance(t *testing.T, clk *clockwork.FakeClock, d time.Duration) {
	t.Helper()
	require.NoError(t, clk.BlockUntilContext(t.Context(), 1))
	clk.Advance(d)
	time.Sleep(20 * time.Millisecond)
}

// scheduleAndGetID submits a Schedule and advances the clock until the create
// commits, returning the schedule ID.
func scheduleAndGetID(t *testing.T, cap *Capability, clk *clockwork.FakeClock, md capabilities.RequestMetadata, req *schedulertypes.ScheduleRequest) string {
	t.Helper()
	scheduled := make(chan string, 1)
	go func() {
		resp, cerr := cap.Schedule(context.Background(), md, req)
		if cerr == nil {
			scheduled <- resp.Response.ScheduleId
		}
	}()
	for i := 0; i < 20; i++ {
		advance(t, clk, time.Second)
		select {
		case id := <-scheduled:
			require.NotEmpty(t, id)
			return id
		default:
		}
	}
	t.Fatal("schedule was not created")
	return ""
}

func TestCapability_EndToEnd(t *testing.T) {
	for _, mode := range []string{"complete", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			cap, _, clk := newTestCapability(t)
			ctx := context.Background()

			ch, err := cap.RegisterOnSchedule(ctx, "trigger-1", testMetadata, &schedulertypes.Config{Target: "tick"})
			require.NoError(t, err)

			start := clk.Now().Add(30 * time.Second)
			req := validRequest(start)
			var stopAfter uint64 = 3
			if mode == "cancel" {
				stopAfter = 2
			}

			// Schedule. The create commits on a round.
			id := scheduleAndGetID(t, cap, clk, testMetadata, req)

			// Advance through the due times and collect events.
			var events []capabilities.TriggerAndId[*schedulertypes.Payload]
			for i := uint64(1); i <= stopAfter; i++ {
				advance(t, clk, 30*time.Second) // reach the due time and run the round that fires it
				select {
				case ev := <-ch:
					events = append(events, ev)
				case <-time.After(5 * time.Second):
					t.Fatalf("no event for fire %d", i)
				}
			}

			for i, ev := range events {
				assert.Equal(t, id+"/"+itoa(uint64(i+1)), ev.Id)
				assert.Equal(t, uint64(i+1), ev.Trigger.FireNumber)
				assert.Equal(t, []byte("payload"), ev.Trigger.Payload)
				assert.Equal(t, testMetadata.WorkflowID, ev.Trigger.ParentWorkflowId)
				assert.Equal(t, testMetadata.WorkflowExecutionID, ev.Trigger.ParentExecutionId)
			}

			// Stop the schedule. The stop commits on a round, so keep advancing
			// until it lands.
			stopped := make(chan bool, 1)
			go func() {
				if mode == "complete" {
					resp, cerr := cap.Complete(ctx, testMetadata, &schedulertypes.CompleteRequest{ScheduleId: id})
					if cerr == nil {
						stopped <- resp.Response.Found
					}
				} else {
					resp, cerr := cap.Cancel(ctx, testMetadata, &schedulertypes.CancelRequest{ScheduleId: id})
					if cerr == nil {
						stopped <- resp.Response.Found
					}
				}
			}()
			for i := 0; i < 10; i++ {
				advance(t, clk, time.Second)
				select {
				case found := <-stopped:
					assert.True(t, found)
					goto stoppedDone
				default:
				}
			}
			t.Fatal("schedule was not stopped")
		stoppedDone:

			// No further events after the stop commits.
			advance(t, clk, 2*time.Minute)
			select {
			case ev := <-ch:
				t.Fatalf("got event after %s: %s", mode, ev.Id)
			case <-time.After(100 * time.Millisecond):
			}
		})
	}
}

func TestCapability_UnknownTargetDropped(t *testing.T) {
	cap, _, clk := newTestCapability(t)
	ctx := context.Background()

	// Schedule for a target with no registration.
	start := clk.Now().Add(30 * time.Second)
	id := scheduleAndGetID(t, cap, clk, testMetadata, validRequest(start))

	// The firing is dropped with a warning, the schedule stays.
	advance(t, clk, 31*time.Second)

	// Register now. The next firing is delivered.
	ch, err := cap.RegisterOnSchedule(ctx, "trigger-1", testMetadata, &schedulertypes.Config{Target: "tick"})
	require.NoError(t, err)

	advance(t, clk, 30*time.Second) // next due time and the round that fires it
	select {
	case ev := <-ch:
		assert.Equal(t, id+"/2", ev.Id)
	case <-time.After(5 * time.Second):
		t.Fatal("no event after registration")
	}
}

func TestCapability_TargetIsolation(t *testing.T) {
	cap, _, clk := newTestCapability(t)
	ctx := context.Background()

	chA, err := cap.RegisterOnSchedule(ctx, "trigger-a", testMetadata, &schedulertypes.Config{Target: "a"})
	require.NoError(t, err)
	chB, err := cap.RegisterOnSchedule(ctx, "trigger-b", testMetadata, &schedulertypes.Config{Target: "b"})
	require.NoError(t, err)

	// A second workflow with a registration for the same target name.
	otherMetadata := testMetadata
	otherMetadata.WorkflowOwner = "other-owner"
	otherMetadata.WorkflowName = "other-workflow"
	chOther, err := cap.RegisterOnSchedule(ctx, "trigger-other", otherMetadata, &schedulertypes.Config{Target: "a"})
	require.NoError(t, err)

	// Schedule target "a" from the first workflow.
	start := clk.Now().Add(30 * time.Second)
	reqA := validRequest(start)
	reqA.Target = "a"
	idA := scheduleAndGetID(t, cap, clk, testMetadata, reqA)

	advance(t, clk, 30*time.Second)

	select {
	case ev := <-chA:
		assert.Equal(t, idA+"/1", ev.Id)
	case <-time.After(5 * time.Second):
		t.Fatal("target a got no event")
	}
	select {
	case ev := <-chB:
		t.Fatalf("target b got target a's event: %s", ev.Id)
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case ev := <-chOther:
		t.Fatalf("other workflow got workflow A's event: %s", ev.Id)
	case <-time.After(100 * time.Millisecond):
	}
}

func itoa(n uint64) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// untilCommitted runs call in the background and advances the clock one round
// at a time until it returns, as requests only commit on a round.
func untilCommitted[T any](t *testing.T, clk *clockwork.FakeClock, call func() T) T {
	t.Helper()
	done := make(chan T, 1)
	go func() { done <- call() }()
	for i := 0; i < 20; i++ {
		advance(t, clk, time.Second)
		select {
		case v := <-done:
			return v
		default:
		}
	}
	t.Fatal("request did not commit")
	var zero T
	return zero
}

func TestCapability_TwoHandlersSameTarget(t *testing.T) {
	cap, _, clk := newTestCapability(t)
	ctx := context.Background()

	ch1, err := cap.RegisterOnSchedule(ctx, "trigger-1", testMetadata, &schedulertypes.Config{Target: "tick"})
	require.NoError(t, err)
	ch2, err := cap.RegisterOnSchedule(ctx, "trigger-2", testMetadata, &schedulertypes.Config{Target: "tick"})
	require.NoError(t, err)

	id := scheduleAndGetID(t, cap, clk, testMetadata, validRequest(clk.Now().Add(30*time.Second)))
	advance(t, clk, 30*time.Second)

	for i, ch := range []<-chan capabilities.TriggerAndId[*schedulertypes.Payload]{ch1, ch2} {
		select {
		case ev, ok := <-ch:
			require.True(t, ok, "handler %d channel was closed", i+1)
			assert.Equal(t, id+"/1", ev.Id)
		case <-time.After(5 * time.Second):
			t.Fatalf("handler %d got no event", i+1)
		}
	}

	// Unregistering one handler leaves the other subscribed.
	require.NoError(t, cap.UnregisterOnSchedule(ctx, "trigger-1", testMetadata, &schedulertypes.Config{Target: "tick"}))
	advance(t, clk, 30*time.Second)
	select {
	case ev := <-ch2:
		assert.Equal(t, id+"/2", ev.Id)
	case <-time.After(5 * time.Second):
		t.Fatal("remaining handler got no event")
	}
}

// Registering and unregistering while firings are delivered must not send on
// a closed channel. Run with -race.
func TestCapability_RegisterUnregisterWhileFiring(t *testing.T) {
	cap, _, clk := newTestCapability(t)
	ctx := context.Background()

	_, err := cap.RegisterOnSchedule(ctx, "trigger-1", testMetadata, &schedulertypes.Config{Target: "tick"})
	require.NoError(t, err)
	scheduleAndGetID(t, cap, clk, testMetadata, validRequest(clk.Now().Add(30*time.Second)))

	stop := make(chan struct{})
	churned := make(chan struct{})
	go func() {
		defer close(churned)
		for {
			select {
			case <-stop:
				return
			default:
			}
			_, _ = cap.RegisterOnSchedule(ctx, "trigger-1", testMetadata, &schedulertypes.Config{Target: "tick"})
			_ = cap.UnregisterOnSchedule(ctx, "trigger-1", testMetadata, &schedulertypes.Config{Target: "tick"})
		}
	}()
	for i := 0; i < 20; i++ {
		advance(t, clk, 30*time.Second)
	}
	close(stop)
	<-churned
}

func TestCapability_StopOnlyOwnSchedule(t *testing.T) {
	for _, mode := range []string{"complete", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			lggr, logs := logger.TestObserved(t, zapcore.InfoLevel)
			cap, _, clk := newTestCapabilityWithLogger(t, lggr)
			ctx := context.Background()

			id := scheduleAndGetID(t, cap, clk, testMetadata, validRequest(clk.Now().Add(30*time.Second)))
			stop := func(md capabilities.RequestMetadata) bool {
				return untilCommitted(t, clk, func() bool {
					if mode == "complete" {
						resp, err := cap.Complete(ctx, md, &schedulertypes.CompleteRequest{ScheduleId: id})
						require.NoError(t, err)
						return resp.Response.Found
					}
					resp, err := cap.Cancel(ctx, md, &schedulertypes.CancelRequest{ScheduleId: id})
					require.NoError(t, err)
					return resp.Response.Found
				})
			}

			// Another workflow of the same owner, and the same name under another
			// owner, both get found=false.
			other := testMetadata
			other.WorkflowName = "other-workflow"
			assert.False(t, stop(other))
			other = testMetadata
			other.WorkflowOwner = "other-owner"
			assert.False(t, stop(other))

			// The owning workflow stops it, even from a later execution.
			own := testMetadata
			own.WorkflowExecutionID = "later-execution"
			assert.True(t, stop(own))

			wantReason := map[string]string{"complete": "completed", "cancel": "cancelled"}[mode]
			entries := logs.FilterMessage("schedule stopped").All()
			require.NotEmpty(t, entries)
			last := entries[len(entries)-1].ContextMap()
			assert.Equal(t, wantReason, last["reason"])
			assert.Equal(t, true, last["found"])
		})
	}
}

func TestCapability_CloseWithoutStart(t *testing.T) {
	lggr := logger.Test(t)
	clock := clockwork.NewFakeClock()
	cap := New(lggr, NewLocalBackend(lggr, clock, time.Second))

	closed := make(chan struct{})
	go func() {
		_ = cap.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close hung on a capability that was never started")
	}
}
