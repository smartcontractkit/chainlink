package scheduler

import (
	"context"
	"strings"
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
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/v2/scheduler/workflowscheduled"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/v2/scheduler/workflowscheduler"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/scheduler/state"
)

var testMetadata = capabilities.RequestMetadata{
	WorkflowID:          "workflow-id",
	WorkflowOwner:       "owner",
	WorkflowName:        "workflow",
	DecodedWorkflowName: "my-workflow",
	OrgID:               "org",
	WorkflowExecutionID: "execution-id",
	ReferenceID:         "ref-1",
}

type eventCh = <-chan capabilities.TriggerAndId[*workflowscheduled.ScheduledExecutionContext]

type testEnv struct {
	cap   *Capability
	clock *clockwork.FakeClock
}

type envOption func(*Options, *state.Config)

func withMaxActivePerOrg(n int) envOption {
	return func(_ *Options, cfg *state.Config) { cfg.MaxActivePerOrg = n }
}

func newTestEnv(t *testing.T, opts ...envOption) testEnv {
	t.Helper()
	return newTestEnvWithLogger(t, logger.Test(t), opts...)
}

// newTestEnvWithLogger starts a capability with a fake clock and the minimum
// interval lowered to 30 s, so tests can step through several firings.
func newTestEnvWithLogger(t *testing.T, lggr logger.Logger, opts ...envOption) testEnv {
	t.Helper()
	clock := clockwork.NewFakeClockAt(time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	o := Options{MinInterval: 30 * time.Second, Clock: clock}
	cfg := DefaultStateConfig()
	for _, opt := range opts {
		opt(&o, &cfg)
	}
	cap := New(lggr, NewLocalBackend(lggr, clock, time.Second, cfg), o)
	require.NoError(t, cap.Start(context.Background()))
	t.Cleanup(func() { _ = cap.Close() })
	return testEnv{cap: cap, clock: clock}
}

// metadata returns testMetadata with the execution timestamp set to now.
func (e testEnv) metadata() capabilities.RequestMetadata {
	md := testMetadata
	md.ExecutionTimestamp = e.clock.Now()
	return md
}

func (e testEnv) register(t *testing.T, triggerID string, md capabilities.RequestMetadata, callback string) eventCh {
	t.Helper()
	ch, err := e.cap.RegisterTrigger(context.Background(), triggerID, md, &workflowscheduled.TriggerConfig{Callback: callback})
	require.NoError(t, err)
	return ch
}

func cronRequest(callback string, start time.Time, interval time.Duration) *workflowscheduler.ScheduleRequest {
	cron := &workflowscheduler.CronTriggerConfig{Interval: durationpb.New(interval)}
	if !start.IsZero() {
		cron.StartDatetime = timestamppb.New(start)
	}
	return &workflowscheduler.ScheduleRequest{
		Callback: &workflowscheduler.Callback{Callback: callback},
		Trigger:  &workflowscheduler.ScheduleRequest_Cron{Cron: cron},
		Params:   []byte("params"),
	}
}

func oneTimeRequest(callback string, at time.Time) *workflowscheduler.ScheduleRequest {
	return &workflowscheduler.ScheduleRequest{
		Callback: &workflowscheduler.Callback{Callback: callback},
		Trigger: &workflowscheduler.ScheduleRequest_OneTime{OneTime: &workflowscheduler.OneTimeTriggerConfig{
			ScheduledFor: timestamppb.New(at),
		}},
		Params: []byte("params"),
	}
}

// requireRejection checks err is a capability error with the given code whose
// message starts with the detail prefix.
func requireRejection(t *testing.T, err error, detail string, code caperrors.ErrorCode) {
	t.Helper()
	require.Error(t, err)
	var capErr caperrors.Error
	require.ErrorAs(t, err, &capErr)
	assert.Equal(t, code, capErr.Code(), err.Error())
	msg := strings.TrimPrefix(err.Error(), "["+itoa(uint64(code))+"]"+code.String()+": ")
	assert.True(t, strings.HasPrefix(msg, detail), "message %q does not start with %q", msg, detail)
}

// advance moves the fake clock once the backend's ticker is waiting on it,
// then gives the round and the firing forwarding a moment to run.
func advance(t *testing.T, clk *clockwork.FakeClock, d time.Duration) {
	t.Helper()
	require.NoError(t, clk.BlockUntilContext(t.Context(), 1))
	clk.Advance(d)
	time.Sleep(20 * time.Millisecond)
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

type callResult struct {
	id  string
	err error
}

func (e testEnv) schedule(t *testing.T, md capabilities.RequestMetadata, req *workflowscheduler.ScheduleRequest) callResult {
	t.Helper()
	return untilCommitted(t, e.clock, func() callResult {
		resp, err := e.cap.Schedule(context.Background(), md, req)
		if err != nil {
			return callResult{err: err}
		}
		assert.Equal(t, workflowscheduler.ScheduleStatus_SCHEDULE_ACCEPTED, resp.Response.Status)
		return callResult{id: resp.Response.ScheduleId}
	})
}

func (e testEnv) mustSchedule(t *testing.T, md capabilities.RequestMetadata, req *workflowscheduler.ScheduleRequest) string {
	t.Helper()
	r := e.schedule(t, md, req)
	require.NoError(t, r.err)
	require.NotEmpty(t, r.id)
	return r.id
}

func (e testEnv) stop(t *testing.T, md capabilities.RequestMetadata, id string, kind state.RequestKind) error {
	t.Helper()
	return untilCommitted(t, e.clock, func() error {
		if kind == state.MarkSuccess {
			_, err := e.cap.MarkSuccess(context.Background(), md, &workflowscheduler.MarkSuccessRequest{ScheduleId: id})
			if err != nil {
				return err
			}
			return nil
		}
		_, err := e.cap.Cancel(context.Background(), md, &workflowscheduler.CancelRequest{ScheduleId: id})
		if err != nil {
			return err
		}
		return nil
	})
}

func nextEvent(t *testing.T, ch eventCh) capabilities.TriggerAndId[*workflowscheduled.ScheduledExecutionContext] {
	t.Helper()
	select {
	case ev, ok := <-ch:
		require.True(t, ok, "channel closed")
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
	return capabilities.TriggerAndId[*workflowscheduled.ScheduledExecutionContext]{}
}

func noEvent(t *testing.T, ch eventCh) {
	t.Helper()
	select {
	case ev := <-ch:
		t.Fatalf("unexpected event %s", ev.Id)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestScheduleID(t *testing.T) {
	id := scheduleID(testMetadata, "")
	assert.Equal(t, id, scheduleID(testMetadata, ""), "stable for equal metadata")

	for _, mutate := range []func(*capabilities.RequestMetadata){
		func(md *capabilities.RequestMetadata) { md.WorkflowID = "other" },
		func(md *capabilities.RequestMetadata) { md.WorkflowExecutionID = "other" },
		func(md *capabilities.RequestMetadata) { md.ReferenceID = "other" },
	} {
		md := testMetadata
		mutate(&md)
		assert.NotEqual(t, id, scheduleID(md, ""), "differs when a field differs")
	}

	// With a key, the ID follows the owner, name and key across executions and deploys.
	keyed := scheduleID(testMetadata, "key")
	assert.NotEqual(t, id, keyed)
	md := testMetadata
	md.WorkflowID, md.WorkflowExecutionID, md.ReferenceID = "other", "other", "other"
	assert.Equal(t, keyed, scheduleID(md, "key"))
	md.WorkflowName = "other"
	assert.NotEqual(t, keyed, scheduleID(md, "key"))
	assert.NotEqual(t, keyed, scheduleID(testMetadata, "other-key"))
}

func TestCapability_Validation(t *testing.T) {
	env := newTestEnv(t)
	env.register(t, "trigger-1", testMetadata, "tick")
	start := env.clock.Now().Add(time.Minute)

	tests := []struct {
		name   string
		req    func() *workflowscheduler.ScheduleRequest
		md     func(capabilities.RequestMetadata) capabilities.RequestMetadata
		detail string
	}{
		{"nil request", func() *workflowscheduler.ScheduleRequest { return nil }, nil, detailRequestInvalid},
		{"no callback", func() *workflowscheduler.ScheduleRequest {
			r := cronRequest("tick", start, time.Minute)
			r.Callback = nil
			return r
		}, nil, detailRequestInvalid},
		{"empty callback", func() *workflowscheduler.ScheduleRequest { return cronRequest("", start, time.Minute) }, nil, detailRequestInvalid},
		{"callback not registered", func() *workflowscheduler.ScheduleRequest { return cronRequest("nope", start, time.Minute) }, nil, detailCallbackNotRegistered},
		{"no trigger", func() *workflowscheduler.ScheduleRequest {
			r := cronRequest("tick", start, time.Minute)
			r.Trigger = nil
			return r
		}, nil, detailRequestInvalid},
		{"no interval", func() *workflowscheduler.ScheduleRequest {
			r := cronRequest("tick", start, time.Minute)
			r.GetCron().Interval = nil
			return r
		}, nil, detailRequestInvalid},
		{"interval under the minimum", func() *workflowscheduler.ScheduleRequest { return cronRequest("tick", start, 29*time.Second) }, nil, detailRequestInvalid},
		{"end not after start", func() *workflowscheduler.ScheduleRequest {
			r := cronRequest("tick", start, time.Minute)
			r.GetCron().EndDatetime = timestamppb.New(start)
			return r
		}, nil, detailRequestInvalid},
		{"no start and no execution timestamp", func() *workflowscheduler.ScheduleRequest {
			return cronRequest("tick", time.Time{}, time.Minute)
		}, func(md capabilities.RequestMetadata) capabilities.RequestMetadata {
			md.ExecutionTimestamp = time.Time{}
			return md
		}, detailRequestInvalid},
		{"start more than 7 days ahead", func() *workflowscheduler.ScheduleRequest {
			return oneTimeRequest("tick", env.clock.Now().Add(7*24*time.Hour+time.Second))
		}, nil, detailDelayRange},
		{"params over 10 KiB", func() *workflowscheduler.ScheduleRequest {
			r := cronRequest("tick", start, time.Minute)
			r.Params = make([]byte, 10*1024+1)
			return r
		}, nil, detailPayloadSize},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			md := env.metadata()
			if tt.md != nil {
				md = tt.md(md)
			}
			// Validation fails before anything is submitted, so no round is needed.
			_, err := env.cap.Schedule(context.Background(), md, tt.req())
			requireRejection(t, err, tt.detail, caperrors.InvalidArgument)
		})
	}

	// The 7-day limit counts from the execution timestamp, not the node clock.
	md := env.metadata()
	md.ExecutionTimestamp = env.clock.Now().Add(24 * time.Hour)
	env.mustSchedule(t, md, oneTimeRequest("tick", env.clock.Now().Add(7*24*time.Hour+time.Second)))
}

func TestCapability_StopValidation(t *testing.T) {
	env := newTestEnv(t)
	_, err := env.cap.Cancel(context.Background(), testMetadata, &workflowscheduler.CancelRequest{})
	requireRejection(t, err, detailRequestInvalid, caperrors.InvalidArgument)
	_, err = env.cap.MarkSuccess(context.Background(), testMetadata, &workflowscheduler.MarkSuccessRequest{})
	requireRejection(t, err, detailRequestInvalid, caperrors.InvalidArgument)
	_, err = env.cap.RegisterTrigger(context.Background(), "t", testMetadata, &workflowscheduled.TriggerConfig{})
	requireRejection(t, err, detailRequestInvalid, caperrors.InvalidArgument)
}

func TestCapability_CallbackRegistration(t *testing.T) {
	env := newTestEnv(t)
	req := cronRequest("tick", env.clock.Now().Add(time.Minute), time.Minute)

	_, err := env.cap.Schedule(context.Background(), env.metadata(), req)
	requireRejection(t, err, detailCallbackNotRegistered, caperrors.InvalidArgument)

	// A registration of another workflow for the same callback does not count.
	other := testMetadata
	other.WorkflowName = "other-workflow"
	env.register(t, "trigger-other", other, "tick")
	_, err = env.cap.Schedule(context.Background(), env.metadata(), req)
	requireRejection(t, err, detailCallbackNotRegistered, caperrors.InvalidArgument)

	env.register(t, "trigger-1", testMetadata, "tick")
	env.mustSchedule(t, env.metadata(), req)
}

func TestCapability_StartDefaultsToExecutionTimestamp(t *testing.T) {
	env := newTestEnv(t)
	ch := env.register(t, "trigger-1", testMetadata, "tick")

	// The execution timestamp is 10 s ahead of the node clock, as DON time can be.
	md := env.metadata()
	md.ExecutionTimestamp = env.clock.Now().Add(10 * time.Second)
	env.mustSchedule(t, md, cronRequest("tick", time.Time{}, 30*time.Second))

	advance(t, env.clock, 10*time.Second)
	ev := nextEvent(t, ch)
	assert.Equal(t, uint64(1), ev.Trigger.FireNumber)
	assert.True(t, md.ExecutionTimestamp.Equal(ev.Trigger.ScheduledFor.AsTime()),
		"first due time %s, want the execution timestamp %s", ev.Trigger.ScheduledFor.AsTime(), md.ExecutionTimestamp)
}

func TestCapability_IdempotencyKey(t *testing.T) {
	env := newTestEnv(t)
	env.register(t, "trigger-1", testMetadata, "tick")
	start := env.clock.Now().Add(time.Hour)

	first, second := env.metadata(), env.metadata()
	second.WorkflowExecutionID = "execution-2"

	keyed := cronRequest("tick", start, time.Minute)
	keyed.IdempotencyKey = "kyc-42"
	id1 := env.mustSchedule(t, first, keyed)
	id2 := env.mustSchedule(t, second, keyed)
	assert.Equal(t, id1, id2)

	plain := cronRequest("tick", start, time.Minute)
	id3 := env.mustSchedule(t, first, plain)
	id4 := env.mustSchedule(t, second, plain)
	assert.NotEqual(t, id3, id4)

	// Three schedules in the org, not four.
	n, err := state.ActiveInOrg(env.cap.backend.(*localBackend).kv, "org")
	require.NoError(t, err)
	assert.Equal(t, 3, n)
}

func TestCapability_EndToEnd(t *testing.T) {
	for _, mode := range []state.RequestKind{state.MarkSuccess, state.Cancel} {
		t.Run(mode.String(), func(t *testing.T) {
			lggr, logs := logger.TestObserved(t, zapcore.InfoLevel)
			env := newTestEnvWithLogger(t, lggr)
			ch := env.register(t, "trigger-1", testMetadata, "tick")

			req := cronRequest("tick", env.clock.Now().Add(30*time.Second), 30*time.Second)
			req.GetCron().TerminateOnSuccess = true
			id := env.mustSchedule(t, env.metadata(), req)

			for i := uint64(1); i <= 3; i++ {
				advance(t, env.clock, 30*time.Second)
				ev := nextEvent(t, ch)
				assert.Equal(t, id+"/"+itoa(i), ev.Id)
				assert.Equal(t, i, ev.Trigger.FireNumber)
				assert.Equal(t, id, ev.Trigger.ScheduleId)
				assert.Equal(t, workflowscheduled.ScheduledFireStatus_SCHEDULED_FIRE_STATUS_FIRED, ev.Trigger.Status)
				assert.Equal(t, workflowscheduled.TriggerType_TRIGGER_TYPE_CRON, ev.Trigger.TriggerType)
				assert.Equal(t, []byte("params"), ev.Trigger.Params)
				assert.Equal(t, testMetadata.WorkflowID, ev.Trigger.ParentWorkflowId)
				assert.Equal(t, testMetadata.DecodedWorkflowName, ev.Trigger.ParentWorkflowName)
				assert.Equal(t, testMetadata.WorkflowExecutionID, ev.Trigger.ParentExecutionId)
			}

			// The owning workflow stops it from a later execution.
			later := env.metadata()
			later.WorkflowExecutionID = "later-execution"
			require.NoError(t, env.stop(t, later, id, mode))

			// A second stop of either kind is invalid_state.
			requireRejection(t, env.stop(t, later, id, mode), detailInvalidState, caperrors.FailedPrecondition)
			requireRejection(t, env.stop(t, later, id, state.Cancel), detailInvalidState, caperrors.FailedPrecondition)

			// A stop of an unknown ID is not_found.
			requireRejection(t, env.stop(t, later, "unknown", mode), detailNotFound, caperrors.NotFound)

			advance(t, env.clock, 2*time.Minute)
			noEvent(t, ch)

			wantReason := map[state.RequestKind]string{state.MarkSuccess: "marked_success", state.Cancel: "cancelled"}[mode]
			entries := logs.FilterMessage("schedule stopped").All()
			require.Len(t, entries, 1)
			assert.Equal(t, wantReason, entries[0].ContextMap()["reason"])
		})
	}
}

func TestCapability_ConditionNeverMet(t *testing.T) {
	env := newTestEnv(t)
	ch := env.register(t, "trigger-1", testMetadata, "tick")

	start := env.clock.Now().Add(30 * time.Second)
	req := cronRequest("tick", start, 30*time.Second)
	req.GetCron().TerminateOnSuccess = true
	req.GetCron().EndDatetime = timestamppb.New(start.Add(70 * time.Second)) // regular at +0, +30, +60
	id := env.mustSchedule(t, env.metadata(), req)

	var events []capabilities.TriggerAndId[*workflowscheduled.ScheduledExecutionContext]
	for i := 0; i < 4; i++ {
		advance(t, env.clock, 30*time.Second)
		events = append(events, nextEvent(t, ch))
	}
	for _, ev := range events[:3] {
		assert.Equal(t, workflowscheduled.ScheduledFireStatus_SCHEDULED_FIRE_STATUS_FIRED, ev.Trigger.Status)
	}
	last := events[3]
	assert.Equal(t, id+"/4", last.Id)
	assert.Equal(t, workflowscheduled.ScheduledFireStatus_SCHEDULED_FIRE_STATUS_CONDITION_NEVER_MET, last.Trigger.Status)
	assert.True(t, start.Add(70*time.Second).Equal(last.Trigger.ScheduledFor.AsTime()))

	advance(t, env.clock, 2*time.Minute)
	noEvent(t, ch)
	requireRejection(t, env.stop(t, testMetadata, id, state.MarkSuccess), detailInvalidState, caperrors.FailedPrecondition)
}

func TestCapability_OneTime(t *testing.T) {
	env := newTestEnv(t)
	ch := env.register(t, "trigger-1", testMetadata, "tick")

	id := env.mustSchedule(t, env.metadata(), oneTimeRequest("tick", env.clock.Now().Add(30*time.Second)))
	advance(t, env.clock, 30*time.Second)
	ev := nextEvent(t, ch)
	assert.Equal(t, id+"/1", ev.Id)
	assert.Equal(t, workflowscheduled.TriggerType_TRIGGER_TYPE_ONE_TIME, ev.Trigger.TriggerType)
	assert.Equal(t, workflowscheduled.ScheduledFireStatus_SCHEDULED_FIRE_STATUS_FIRED, ev.Trigger.Status)

	advance(t, env.clock, 2*time.Minute)
	noEvent(t, ch)

	// A one-time schedule cannot be marked successful, before or after it fires.
	requireRejection(t, env.stop(t, testMetadata, id, state.MarkSuccess), detailInvalidState, caperrors.FailedPrecondition)
}

func TestCapability_OrgLimit(t *testing.T) {
	env := newTestEnv(t, withMaxActivePerOrg(1))
	env.register(t, "trigger-1", testMetadata, "tick")
	start := env.clock.Now().Add(time.Hour)

	env.mustSchedule(t, env.metadata(), cronRequest("tick", start, time.Minute))

	md := env.metadata()
	md.ReferenceID = "ref-2"
	r := env.schedule(t, md, cronRequest("tick", start, time.Minute))
	requireRejection(t, r.err, detailLimitReached, caperrors.ResourceExhausted)
	assert.Contains(t, r.err.Error(), "limit=1 active=1")

	// The org falls back to the owner when OrgID is empty, so another owner
	// without an org has its own count.
	other := env.metadata()
	other.OrgID = ""
	other.WorkflowOwner = "other-owner"
	env.register(t, "trigger-2", other, "tick")
	env.mustSchedule(t, other, cronRequest("tick", start, time.Minute))
}

func TestCapability_UnknownCallbackDropped(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	env.register(t, "trigger-1", testMetadata, "tick")

	id := env.mustSchedule(t, env.metadata(), cronRequest("tick", env.clock.Now().Add(30*time.Second), 30*time.Second))

	// The handler goes away. The firing is dropped with a warning, the schedule stays.
	require.NoError(t, env.cap.UnregisterTrigger(ctx, "trigger-1", testMetadata, &workflowscheduled.TriggerConfig{Callback: "tick"}))
	advance(t, env.clock, 30*time.Second)

	// Register again. The next firing is delivered.
	ch := env.register(t, "trigger-2", testMetadata, "tick")
	advance(t, env.clock, 30*time.Second)
	assert.Equal(t, id+"/2", nextEvent(t, ch).Id)
}

func TestCapability_CallbackIsolation(t *testing.T) {
	env := newTestEnv(t)

	chA := env.register(t, "trigger-a", testMetadata, "a")
	chB := env.register(t, "trigger-b", testMetadata, "b")

	// A second workflow with a registration for the same callback name.
	otherMetadata := testMetadata
	otherMetadata.WorkflowOwner = "other-owner"
	otherMetadata.WorkflowName = "other-workflow"
	chOther := env.register(t, "trigger-other", otherMetadata, "a")

	idA := env.mustSchedule(t, env.metadata(), cronRequest("a", env.clock.Now().Add(30*time.Second), 30*time.Second))
	advance(t, env.clock, 30*time.Second)

	assert.Equal(t, idA+"/1", nextEvent(t, chA).Id)
	noEvent(t, chB)
	noEvent(t, chOther)
}

func TestCapability_TwoHandlersSameCallback(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	ch1 := env.register(t, "trigger-1", testMetadata, "tick")
	ch2 := env.register(t, "trigger-2", testMetadata, "tick")

	id := env.mustSchedule(t, env.metadata(), cronRequest("tick", env.clock.Now().Add(30*time.Second), 30*time.Second))
	advance(t, env.clock, 30*time.Second)

	for _, ch := range []eventCh{ch1, ch2} {
		assert.Equal(t, id+"/1", nextEvent(t, ch).Id)
	}

	// Unregistering one handler leaves the other subscribed.
	require.NoError(t, env.cap.UnregisterTrigger(ctx, "trigger-1", testMetadata, &workflowscheduled.TriggerConfig{Callback: "tick"}))
	advance(t, env.clock, 30*time.Second)
	assert.Equal(t, id+"/2", nextEvent(t, ch2).Id)
}

// Registering and unregistering while firings are delivered must not send on
// a closed channel. Run with -race.
func TestCapability_RegisterUnregisterWhileFiring(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	cfg := &workflowscheduled.TriggerConfig{Callback: "tick"}

	env.register(t, "trigger-1", testMetadata, "tick")
	env.register(t, "trigger-keep", testMetadata, "tick")
	env.mustSchedule(t, env.metadata(), cronRequest("tick", env.clock.Now().Add(30*time.Second), 30*time.Second))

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
			_, _ = env.cap.RegisterTrigger(ctx, "trigger-1", testMetadata, cfg)
			_ = env.cap.UnregisterTrigger(ctx, "trigger-1", testMetadata, cfg)
		}
	}()
	for i := 0; i < 20; i++ {
		advance(t, env.clock, 30*time.Second)
	}
	close(stop)
	<-churned
}

func TestCapability_StopOnlyOwnSchedule(t *testing.T) {
	for _, mode := range []state.RequestKind{state.MarkSuccess, state.Cancel} {
		t.Run(mode.String(), func(t *testing.T) {
			env := newTestEnv(t)
			ch := env.register(t, "trigger-1", testMetadata, "tick")
			req := cronRequest("tick", env.clock.Now().Add(30*time.Second), 30*time.Second)
			req.GetCron().TerminateOnSuccess = true
			id := env.mustSchedule(t, env.metadata(), req)
			advance(t, env.clock, 30*time.Second)
			nextEvent(t, ch)

			// Another workflow of the same owner, and the same name under
			// another owner, both get not_found.
			other := testMetadata
			other.WorkflowName = "other-workflow"
			requireRejection(t, env.stop(t, other, id, mode), detailNotFound, caperrors.NotFound)
			other = testMetadata
			other.WorkflowOwner = "other-owner"
			requireRejection(t, env.stop(t, other, id, mode), detailNotFound, caperrors.NotFound)

			require.NoError(t, env.stop(t, testMetadata, id, mode))
		})
	}
}

func TestCapability_CloseWithoutStart(t *testing.T) {
	lggr := logger.Test(t)
	clock := clockwork.NewFakeClock()
	cap := New(lggr, NewLocalBackend(lggr, clock, time.Second, DefaultStateConfig()), Options{Clock: clock})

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
