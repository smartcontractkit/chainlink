package scheduler

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jonboulle/clockwork"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	caperrors "github.com/smartcontractkit/chainlink-common/pkg/capabilities/errors"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/v2/scheduler/workflowscheduled"
	triggerserver "github.com/smartcontractkit/chainlink-common/pkg/capabilities/v2/scheduler/workflowscheduled/server"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/v2/scheduler/workflowscheduler"
	actionserver "github.com/smartcontractkit/chainlink-common/pkg/capabilities/v2/scheduler/workflowscheduler/server"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	"github.com/smartcontractkit/chainlink-common/pkg/types/core"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/scheduler/state"
)

const (
	// SchedulerID is the ID of the action capability with Schedule, Cancel and MarkSuccess.
	SchedulerID = actionserver.SchedulerID
	// ScheduledTriggerID is the ID of the trigger capability that runs a callback when a schedule fires.
	ScheduledTriggerID = triggerserver.ScheduledTriggerID

	DefaultMinInterval     = time.Minute
	DefaultMaxParamsBytes  = 10 * 1024
	DefaultMaxStartDelay   = 7 * 24 * time.Hour
	DefaultMaxActivePerOrg = 1000

	// registrationBuffer bounds the queued firings per trigger registration.
	registrationBuffer = 64
)

// Detail prefixes of the scheduler errors. Each error message starts with one,
// so the SDK can tell the kinds apart.
const (
	detailCallbackNotRegistered = "schedule.callback.not_registered"
	detailRequestInvalid        = "schedule.request.invalid"
	detailDelayRange            = "schedule.request.delay_range"
	detailPayloadSize           = "schedule.request.payload_size"
	detailLimitReached          = "schedule.limit.reached"
	detailInvalidState          = "schedule.invalid_state"
	detailNotFound              = "schedule.not_found"
	detailInternal              = "schedule.internal"
)

var (
	_ actionserver.SchedulerCapability         = (*Capability)(nil)
	_ triggerserver.ScheduledTriggerCapability = (*scheduledTrigger)(nil)
)

// Options holds the scheduler limits. Zero values fall back to the defaults.
type Options struct {
	MinInterval    time.Duration
	MaxParamsBytes int
	MaxStartDelay  time.Duration
	// Clock is the reference time for MaxStartDelay when a request has no
	// execution timestamp.
	Clock clockwork.Clock
}

func (o Options) withDefaults() Options {
	if o.MinInterval <= 0 {
		o.MinInterval = DefaultMinInterval
	}
	if o.MaxParamsBytes <= 0 {
		o.MaxParamsBytes = DefaultMaxParamsBytes
	}
	if o.MaxStartDelay <= 0 {
		o.MaxStartDelay = DefaultMaxStartDelay
	}
	if o.Clock == nil {
		o.Clock = clockwork.NewRealClock()
	}
	return o
}

// DefaultStateConfig returns the state limits the scheduler runs with.
func DefaultStateConfig() state.Config {
	return state.Config{MaxActivePerOrg: DefaultMaxActivePerOrg}
}

// Capability serves workflow-scheduler@1.0.0 and workflow-scheduled-trigger@1.0.0
// on top of a Backend. It owns the lifecycle of both.
type Capability struct {
	services.StateMachine

	lggr    logger.Logger
	backend Backend
	opts    Options

	// registry, when set, is where the capability adds both servers on Start.
	registry registry.CapabilitiesRegistryBase

	// registrations are keyed by trigger ID. Several can share an owner,
	// workflow name and callback, when a workflow has more than one handler for
	// the same callback. Each firing goes to all of them.
	mu            sync.Mutex
	registrations map[string]*registration

	stopCh chan struct{}
	doneCh chan struct{}
}

type registrationKey struct {
	owner, name, callback string
}

type registration struct {
	key registrationKey
	ch  chan capabilities.TriggerAndId[*workflowscheduled.ScheduledExecutionContext]
}

func New(lggr logger.Logger, backend Backend, opts Options) *Capability {
	return &Capability{
		lggr:          logger.Named(lggr, "SchedulerCapability"),
		backend:       backend,
		opts:          opts.withDefaults(),
		registrations: make(map[string]*registration),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}
}

// SetRegistry makes the capability add both servers to the registry on Start
// and remove them on Close.
func (c *Capability) SetRegistry(r registry.CapabilitiesRegistryBase) {
	c.registry = r
}

func rejectf(detail string, code caperrors.ErrorCode, format string, args ...any) caperrors.Error {
	msg := detail
	if format != "" {
		msg += ": " + fmt.Sprintf(format, args...)
	}
	return caperrors.NewPublicUserError(errors.New(msg), code)
}

func internalError(err error) caperrors.Error {
	return caperrors.NewPrivateSystemError(fmt.Errorf("%s: %w", detailInternal, err), caperrors.Internal)
}

func (c *Capability) Schedule(ctx context.Context, md capabilities.RequestMetadata, input *workflowscheduler.ScheduleRequest) (*capabilities.ResponseAndMetadata[*workflowscheduler.ScheduleReply], caperrors.Error) {
	s, cerr := c.buildSchedule(md, input)
	if cerr != nil {
		return nil, cerr
	}

	res, err := c.backend.Submit(ctx, state.Request{ID: s.ID, Kind: state.Create, Schedule: s})
	if err != nil {
		return nil, internalError(fmt.Errorf("schedule request failed to commit: %w", err))
	}
	switch res.Code {
	case state.Accepted:
	case state.LimitReached:
		return nil, caperrors.NewPublicSystemError(fmt.Errorf("%s: %s", detailLimitReached, res.Detail), caperrors.ResourceExhausted)
	default:
		return nil, internalError(fmt.Errorf("unexpected result %s: %s", res.Code, res.Detail))
	}

	c.lggr.Infow("schedule created",
		"scheduleID", s.ID, "callback", s.Callback, "triggerType", s.Kind.String(),
		"start", s.Start, "interval", s.Interval, "end", s.End, "terminateOnSuccess", s.TerminateOnSuccess,
		"workflowOwner", md.WorkflowOwner, "workflowName", md.WorkflowName)
	return &capabilities.ResponseAndMetadata[*workflowscheduler.ScheduleReply]{
		Response: &workflowscheduler.ScheduleReply{
			ScheduleId: s.ID,
			Status:     workflowscheduler.ScheduleStatus_SCHEDULE_ACCEPTED,
		},
	}, nil
}

// buildSchedule validates the request and turns it into a stored schedule.
// The checks run in a fixed order, so a request with several problems always
// gets the same error.
func (c *Capability) buildSchedule(md capabilities.RequestMetadata, input *workflowscheduler.ScheduleRequest) (*state.Schedule, caperrors.Error) {
	if input == nil {
		return nil, rejectf(detailRequestInvalid, caperrors.InvalidArgument, "request cannot be nil")
	}
	callback := input.GetCallback().GetCallback()
	if callback == "" {
		return nil, rejectf(detailRequestInvalid, caperrors.InvalidArgument, "callback is required")
	}
	if !c.isRegistered(registrationKey{owner: md.WorkflowOwner, name: md.WorkflowName, callback: callback}) {
		return nil, rejectf(detailCallbackNotRegistered, caperrors.InvalidArgument,
			"the workflow has no workflow-scheduled-trigger handler for callback %q", callback)
	}

	s := &state.Schedule{
		Owner:              md.WorkflowOwner,
		Name:               md.WorkflowName,
		Org:                md.OrgID,
		Callback:           callback,
		Params:             input.Params,
		ParentWorkflowID:   md.WorkflowID,
		ParentWorkflowName: displayName(md),
		ParentExecutionID:  md.WorkflowExecutionID,
	}
	if s.Org == "" {
		s.Org = md.WorkflowOwner
	}

	var start *timestamppb.Timestamp
	switch trigger := input.Trigger.(type) {
	case *workflowscheduler.ScheduleRequest_OneTime:
		s.Kind = state.OneTime
		start = trigger.OneTime.GetScheduledFor()
	case *workflowscheduler.ScheduleRequest_Cron:
		s.Kind = state.Interval
		cron := trigger.Cron
		start = cron.GetStartDatetime()
		s.TerminateOnSuccess = cron.GetTerminateOnSuccess()
		if cron.GetInterval() == nil {
			return nil, rejectf(detailRequestInvalid, caperrors.InvalidArgument, "cron interval is required")
		}
		if err := cron.GetInterval().CheckValid(); err != nil {
			return nil, rejectf(detailRequestInvalid, caperrors.InvalidArgument, "cron interval is invalid: %v", err)
		}
		s.Interval = cron.GetInterval().AsDuration()
		if s.Interval < c.opts.MinInterval {
			return nil, rejectf(detailRequestInvalid, caperrors.InvalidArgument, "interval must be at least %s", c.opts.MinInterval)
		}
		if end := cron.GetEndDatetime(); end != nil {
			if err := end.CheckValid(); err != nil {
				return nil, rejectf(detailRequestInvalid, caperrors.InvalidArgument, "end_datetime is invalid: %v", err)
			}
			s.End = end.AsTime()
		}
	default:
		return nil, rejectf(detailRequestInvalid, caperrors.InvalidArgument, "trigger is required, one_time or cron")
	}

	switch {
	case start != nil:
		if err := start.CheckValid(); err != nil {
			return nil, rejectf(detailRequestInvalid, caperrors.InvalidArgument, "start time is invalid: %v", err)
		}
		s.Start = start.AsTime()
	case !md.ExecutionTimestamp.IsZero():
		s.Start = md.ExecutionTimestamp
	default:
		return nil, rejectf(detailRequestInvalid, caperrors.InvalidArgument, "start time is required when the execution has no timestamp")
	}
	s.Start = s.Start.UTC()
	if !s.End.IsZero() {
		s.End = s.End.UTC()
		if !s.End.After(s.Start) {
			return nil, rejectf(detailRequestInvalid, caperrors.InvalidArgument, "end_datetime must be after the start time")
		}
	}

	reference := md.ExecutionTimestamp
	if reference.IsZero() {
		reference = c.opts.Clock.Now()
	}
	if s.Start.Sub(reference) > c.opts.MaxStartDelay {
		return nil, rejectf(detailDelayRange, caperrors.InvalidArgument,
			"start time is more than %s after %s", c.opts.MaxStartDelay, reference.UTC().Format(time.RFC3339))
	}
	if len(input.Params) > c.opts.MaxParamsBytes {
		return nil, rejectf(detailPayloadSize, caperrors.InvalidArgument,
			"params are %d bytes, at most %d allowed", len(input.Params), c.opts.MaxParamsBytes)
	}

	s.ID = scheduleID(md, input.IdempotencyKey)
	return s, nil
}

func (c *Capability) Cancel(ctx context.Context, md capabilities.RequestMetadata, input *workflowscheduler.CancelRequest) (*capabilities.ResponseAndMetadata[*workflowscheduler.CancelReply], caperrors.Error) {
	if err := c.stopSchedule(ctx, md, input.GetScheduleId(), state.Cancel); err != nil {
		return nil, err
	}
	return &capabilities.ResponseAndMetadata[*workflowscheduler.CancelReply]{Response: &workflowscheduler.CancelReply{}}, nil
}

func (c *Capability) MarkSuccess(ctx context.Context, md capabilities.RequestMetadata, input *workflowscheduler.MarkSuccessRequest) (*capabilities.ResponseAndMetadata[*workflowscheduler.MarkSuccessReply], caperrors.Error) {
	if err := c.stopSchedule(ctx, md, input.GetScheduleId(), state.MarkSuccess); err != nil {
		return nil, err
	}
	return &capabilities.ResponseAndMetadata[*workflowscheduler.MarkSuccessReply]{Response: &workflowscheduler.MarkSuccessReply{}}, nil
}

func (c *Capability) stopSchedule(ctx context.Context, md capabilities.RequestMetadata, id string, kind state.RequestKind) caperrors.Error {
	if id == "" {
		return rejectf(detailRequestInvalid, caperrors.InvalidArgument, "schedule_id is required")
	}
	req := state.Request{ID: id, Kind: kind, Owner: md.WorkflowOwner, Name: md.WorkflowName}
	res, err := c.backend.Submit(ctx, req)
	if err != nil {
		return internalError(fmt.Errorf("%s request failed to commit: %w", kind, err))
	}
	fields := []any{
		"scheduleID", id, "reason", stopReason(kind), "result", res.Code.String(),
		"workflowOwner", md.WorkflowOwner, "workflowName", md.WorkflowName,
	}
	switch res.Code {
	case state.Accepted:
		c.lggr.Infow("schedule stopped", fields...)
		return nil
	case state.NotFound:
		c.lggr.Infow("schedule not stopped", fields...)
		return rejectf(detailNotFound, caperrors.NotFound, "schedule %s", id)
	case state.InvalidState:
		c.lggr.Infow("schedule not stopped", append(fields, "detail", res.Detail)...)
		return rejectf(detailInvalidState, caperrors.FailedPrecondition, "%s", res.Detail)
	default:
		return internalError(fmt.Errorf("unexpected result %s: %s", res.Code, res.Detail))
	}
}

func (c *Capability) isRegistered(key registrationKey) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, reg := range c.registrations {
		if reg.key == key {
			return true
		}
	}
	return false
}

// RegisterTrigger subscribes a handler to the firings of its workflow's
// schedules for one callback.
func (c *Capability) RegisterTrigger(_ context.Context, triggerID string, md capabilities.RequestMetadata, input *workflowscheduled.TriggerConfig) (<-chan capabilities.TriggerAndId[*workflowscheduled.ScheduledExecutionContext], caperrors.Error) {
	if input.GetCallback() == "" {
		return nil, rejectf(detailRequestInvalid, caperrors.InvalidArgument, "callback is required")
	}
	reg := &registration{
		key: registrationKey{owner: md.WorkflowOwner, name: md.WorkflowName, callback: input.GetCallback()},
		ch:  make(chan capabilities.TriggerAndId[*workflowscheduled.ScheduledExecutionContext], registrationBuffer),
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	// Replace any older registration for the same trigger ID.
	if old, ok := c.registrations[triggerID]; ok {
		close(old.ch)
	}
	c.registrations[triggerID] = reg
	return reg.ch, nil
}

func (c *Capability) UnregisterTrigger(_ context.Context, triggerID string, _ capabilities.RequestMetadata, _ *workflowscheduled.TriggerConfig) caperrors.Error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r, ok := c.registrations[triggerID]; ok {
		close(r.ch)
		delete(c.registrations, triggerID)
	}
	return nil
}

func (c *Capability) AckEvent(_ context.Context, _ string, _ string, _ string) caperrors.Error {
	// Firings are not resent, so there is nothing to ack.
	return nil
}

func (c *Capability) Start(ctx context.Context) error {
	return c.StartOnce("SchedulerCapability", func() error {
		if err := c.backend.Start(ctx); err != nil {
			return fmt.Errorf("could not start the scheduler backend: %w", err)
		}
		if c.registry != nil {
			// registry.Add needs the server wrappers, which implement the
			// registry's capability interfaces. Their own Start and Close are
			// never called, so the lifecycle stays here.
			if err := c.registry.Add(ctx, actionserver.NewSchedulerServer(c)); err != nil {
				return errors.Join(fmt.Errorf("could not add %s to the registry: %w", SchedulerID, err), c.backend.Close())
			}
			if err := c.registry.Add(ctx, triggerserver.NewScheduledTriggerServer(&scheduledTrigger{c})); err != nil {
				return errors.Join(
					fmt.Errorf("could not add %s to the registry: %w", ScheduledTriggerID, err),
					c.registry.Remove(ctx, SchedulerID),
					c.backend.Close())
			}
		}
		go c.forwardFirings()
		return nil
	})
}

func (c *Capability) Close() error {
	return c.StopOnce("SchedulerCapability", func() error {
		close(c.stopCh)
		<-c.doneCh
		err := c.backend.Close()
		if c.registry != nil {
			for _, id := range []string{SchedulerID, ScheduledTriggerID} {
				if rerr := c.registry.Remove(context.Background(), id); rerr != nil {
					c.lggr.Warnw("could not remove a scheduler capability from the registry", "capabilityID", id, "err", rerr)
				}
			}
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		for id, r := range c.registrations {
			close(r.ch)
			delete(c.registrations, id)
		}
		return err
	})
}

// forwardFirings reads committed firings from the backend, turns each into a
// trigger event and delivers it.
func (c *Capability) forwardFirings() {
	defer close(c.doneCh)
	for {
		select {
		case <-c.stopCh:
			return
		case f := <-c.backend.Firings():
			c.deliver(f, triggerEvent(f))
		}
	}
}

func triggerEvent(f state.Firing) capabilities.TriggerAndId[*workflowscheduled.ScheduledExecutionContext] {
	status := workflowscheduled.ScheduledFireStatus_SCHEDULED_FIRE_STATUS_FIRED
	if f.Status == state.FireConditionNeverMet {
		status = workflowscheduled.ScheduledFireStatus_SCHEDULED_FIRE_STATUS_CONDITION_NEVER_MET
	}
	triggerType := workflowscheduled.TriggerType_TRIGGER_TYPE_CRON
	if f.Schedule.Kind == state.OneTime {
		triggerType = workflowscheduled.TriggerType_TRIGGER_TYPE_ONE_TIME
	}
	return capabilities.TriggerAndId[*workflowscheduled.ScheduledExecutionContext]{
		Id: fmt.Sprintf("%s/%d", f.Schedule.ID, f.FireNumber),
		Trigger: &workflowscheduled.ScheduledExecutionContext{
			ScheduleId:         f.Schedule.ID,
			Status:             status,
			TriggerType:        triggerType,
			ScheduledFor:       timestamppb.New(f.Due),
			ParentWorkflowId:   f.Schedule.ParentWorkflowID,
			ParentWorkflowName: f.Schedule.ParentWorkflowName,
			ParentExecutionId:  f.Schedule.ParentExecutionID,
			Params:             f.Schedule.Params,
			FireNumber:         f.FireNumber,
		},
	}
}

// deliver sends event to every registration for the firing's owner, workflow
// name and callback. It holds the lock while sending, so a registration cannot
// be closed mid-send. Sends never block, so holding the lock is cheap.
func (c *Capability) deliver(f state.Firing, event capabilities.TriggerAndId[*workflowscheduled.ScheduledExecutionContext]) {
	key := registrationKey{owner: f.Schedule.Owner, name: f.Schedule.Name, callback: f.Schedule.Callback}
	fields := []any{
		"scheduleID", f.Schedule.ID, "callback", f.Schedule.Callback, "fireNumber", f.FireNumber,
		"fireStatus", f.Status.String(), "scheduleStatus", f.Schedule.Status.String(),
		"workflowOwner", f.Schedule.Owner, "workflowName", f.Schedule.Name,
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	delivered := 0
	for triggerID, reg := range c.registrations {
		if reg.key != key {
			continue
		}
		select {
		case reg.ch <- event:
			delivered++
		default:
			c.lggr.Warnw("dropping firing, registration channel full", append(fields, "triggerID", triggerID)...)
		}
	}
	if delivered == 0 {
		// The schedule stays. A later firing reaches a registration made in
		// the meantime.
		c.lggr.Warnw("dropping firing, no workflow-scheduled-trigger registration for callback", fields...)
		return
	}
	c.lggr.Infow("schedule fired", append(fields, "registrations", delivered)...)
}

func (c *Capability) Initialise(_ context.Context, _ core.StandardCapabilitiesDependencies) error {
	// The capability is added to the registry directly, not through standard
	// capabilities.
	return nil
}

func (c *Capability) Name() string {
	return c.lggr.Name()
}

func (c *Capability) Description() string {
	return "Workflow scheduler. Lets a workflow schedule one of its own callbacks to run later, once or on an interval."
}

func (c *Capability) HealthReport() map[string]error {
	return map[string]error{c.Name(): c.Healthy()}
}

// scheduledTrigger is the trigger side of Capability, with its own description.
type scheduledTrigger struct {
	*Capability
}

func (t *scheduledTrigger) Description() string {
	return "Workflow scheduled trigger. Runs a workflow handler when a schedule for its callback fires."
}

func stopReason(kind state.RequestKind) string {
	if kind == state.MarkSuccess {
		return "marked_success"
	}
	return "cancelled"
}

// displayName is the human readable workflow name when the metadata has one.
func displayName(md capabilities.RequestMetadata) string {
	if md.DecodedWorkflowName != "" {
		return md.DecodedWorkflowName
	}
	return md.WorkflowName
}

// scheduleID is the same on every node, so every node computes the same ID
// and a retried call is a no-op. With an idempotency key it is the hex of
// sha256 over the workflow owner, workflow name and key, so the key spans
// executions. Without one it is the hex of sha256 over the workflow ID,
// execution ID and reference ID. Each part is length-prefixed.
func scheduleID(md capabilities.RequestMetadata, idempotencyKey string) string {
	parts := []string{md.WorkflowID, md.WorkflowExecutionID, md.ReferenceID}
	if idempotencyKey != "" {
		parts = []string{md.WorkflowOwner, md.WorkflowName, idempotencyKey}
	}
	h := sha256.New()
	for _, s := range parts {
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(s)))
		h.Write(lenBuf[:])
		h.Write([]byte(s))
	}
	return hex.EncodeToString(h.Sum(nil))
}
