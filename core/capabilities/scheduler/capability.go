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

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	caperrors "github.com/smartcontractkit/chainlink-common/pkg/capabilities/errors"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/v2/scheduler/workflow"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/v2/scheduler/workflow/server"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	"github.com/smartcontractkit/chainlink-common/pkg/types/core"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/scheduler/state"
)

const (
	// CapabilityID is the ID the engine finds the scheduler under.
	CapabilityID = server.SchedulerID

	minInterval    = 30 * time.Second
	maxPayloadSize = 4 * 1024

	// registrationBuffer bounds the queued firings per OnSchedule registration.
	registrationBuffer = 64
)

var _ server.SchedulerCapability = (*Capability)(nil)

// Capability implements server.SchedulerCapability on top of a Backend.
type Capability struct {
	services.StateMachine

	lggr    logger.Logger
	backend Backend

	// registry, when set, is where the capability adds itself on Start.
	registry registry.CapabilitiesRegistryBase

	// registrations are keyed by trigger ID. Several can share an owner,
	// workflow name and target, when a workflow has more than one handler for
	// the same target. Each firing goes to all of them.
	mu            sync.Mutex
	registrations map[string]*registration

	stopCh chan struct{}
	doneCh chan struct{}
}

type registrationKey struct {
	owner, name, target string
}

type registration struct {
	key registrationKey
	ch  chan capabilities.TriggerAndId[*workflow.Payload]
}

func New(lggr logger.Logger, backend Backend) *Capability {
	return &Capability{
		lggr:          logger.Named(lggr, "SchedulerCapability"),
		backend:       backend,
		registrations: make(map[string]*registration),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}
}

// SetRegistry makes the capability add its server wrapper to the registry on
// Start and remove it on Close.
func (c *Capability) SetRegistry(r registry.CapabilitiesRegistryBase) {
	c.registry = r
}

func (c *Capability) Schedule(ctx context.Context, metadata capabilities.RequestMetadata, input *workflow.ScheduleRequest) (*capabilities.ResponseAndMetadata[*workflow.ScheduleResponse], caperrors.Error) {
	if err := validateScheduleRequest(input); err != nil {
		return nil, caperrors.NewPublicUserError(err, caperrors.InvalidArgument)
	}

	id := scheduleID(metadata)
	s := &state.Schedule{
		ID:                id,
		Owner:             metadata.WorkflowOwner,
		Name:              metadata.WorkflowName,
		Target:            input.Target,
		Start:             input.StartTime.AsTime(),
		Payload:           input.Payload,
		ParentWorkflowID:  metadata.WorkflowID,
		ParentExecutionID: metadata.WorkflowExecutionID,
		NextFire:          1,
	}
	if input.Interval != nil {
		s.Interval = input.Interval.AsDuration()
	}
	if input.EndTime != nil {
		s.End = input.EndTime.AsTime()
	}

	res, err := c.backend.Submit(ctx, state.Request{ID: id, Kind: state.Create, Schedule: s})
	if err != nil {
		return nil, caperrors.NewPrivateSystemError(fmt.Errorf("schedule request failed to commit: %w", err), caperrors.Unknown)
	}
	if !res.Accepted {
		return nil, caperrors.NewPublicUserError(errors.New(res.Reason), caperrors.InvalidArgument)
	}

	c.lggr.Infow("schedule created",
		"scheduleID", id, "target", input.Target,
		"workflowOwner", metadata.WorkflowOwner, "workflowName", metadata.WorkflowName)
	return &capabilities.ResponseAndMetadata[*workflow.ScheduleResponse]{
		Response: &workflow.ScheduleResponse{ScheduleId: id},
	}, nil
}

func (c *Capability) Cancel(ctx context.Context, metadata capabilities.RequestMetadata, input *workflow.CancelRequest) (*capabilities.ResponseAndMetadata[*workflow.CancelResponse], caperrors.Error) {
	return c.stopSchedule(ctx, metadata, input.ScheduleId, state.Cancel)
}

func (c *Capability) Complete(ctx context.Context, metadata capabilities.RequestMetadata, input *workflow.CompleteRequest) (*capabilities.ResponseAndMetadata[*workflow.CompleteResponse], caperrors.Error) {
	res, err := c.stopSchedule(ctx, metadata, input.ScheduleId, state.Complete)
	if err != nil {
		return nil, err
	}
	return &capabilities.ResponseAndMetadata[*workflow.CompleteResponse]{
		Response: &workflow.CompleteResponse{Found: res.Response.Found},
	}, nil
}

func (c *Capability) stopSchedule(ctx context.Context, metadata capabilities.RequestMetadata, id string, kind state.RequestKind) (*capabilities.ResponseAndMetadata[*workflow.CancelResponse], caperrors.Error) {
	if id == "" {
		return nil, caperrors.NewPublicUserError(errors.New("schedule_id cannot be empty"), caperrors.InvalidArgument)
	}
	req := state.Request{ID: id, Kind: kind, Owner: metadata.WorkflowOwner, Name: metadata.WorkflowName}
	res, err := c.backend.Submit(ctx, req)
	if err != nil {
		return nil, caperrors.NewPrivateSystemError(fmt.Errorf("%s request failed to commit: %w", kind, err), caperrors.Unknown)
	}
	c.lggr.Infow("schedule stopped",
		"scheduleID", id, "reason", stopReason(kind), "found", res.Accepted,
		"workflowOwner", metadata.WorkflowOwner, "workflowName", metadata.WorkflowName)
	return &capabilities.ResponseAndMetadata[*workflow.CancelResponse]{
		Response: &workflow.CancelResponse{Found: res.Accepted},
	}, nil
}

func (c *Capability) RegisterOnSchedule(_ context.Context, triggerID string, metadata capabilities.RequestMetadata, input *workflow.Config) (<-chan capabilities.TriggerAndId[*workflow.Payload], caperrors.Error) {
	if input == nil || input.Target == "" {
		return nil, caperrors.NewPublicUserError(errors.New("config target cannot be empty"), caperrors.InvalidArgument)
	}
	reg := &registration{
		key: registrationKey{owner: metadata.WorkflowOwner, name: metadata.WorkflowName, target: input.Target},
		ch:  make(chan capabilities.TriggerAndId[*workflow.Payload], registrationBuffer),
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

func (c *Capability) UnregisterOnSchedule(_ context.Context, triggerID string, _ capabilities.RequestMetadata, _ *workflow.Config) caperrors.Error {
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
			// registry.Add needs the server wrapper, which implements the
			// combined capability interface.
			if err := c.registry.Add(ctx, server.NewSchedulerServer(c)); err != nil {
				return errors.Join(fmt.Errorf("could not add the scheduler capability to the registry: %w", err), c.backend.Close())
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
			if rerr := c.registry.Remove(context.Background(), CapabilityID); rerr != nil {
				c.lggr.Warnw("could not remove the scheduler capability from the registry", "err", rerr)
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
			payload := &workflow.Payload{
				ScheduleId:        f.Schedule.ID,
				FireNumber:        f.FireNumber,
				ScheduledTime:     timestamppb.New(f.Due),
				Payload:           f.Schedule.Payload,
				ParentWorkflowId:  f.Schedule.ParentWorkflowID,
				ParentExecutionId: f.Schedule.ParentExecutionID,
			}
			event := capabilities.TriggerAndId[*workflow.Payload]{
				Id:      fmt.Sprintf("%s/%d", f.Schedule.ID, f.FireNumber),
				Trigger: payload,
			}
			c.deliver(f, event)
		}
	}
}

// deliver sends event to every registration for the firing's owner, workflow
// name and target. It holds the lock while sending, so a registration cannot
// be closed mid-send. Sends never block, so holding the lock is cheap.
func (c *Capability) deliver(f state.Firing, event capabilities.TriggerAndId[*workflow.Payload]) {
	key := registrationKey{owner: f.Schedule.Owner, name: f.Schedule.Name, target: f.Schedule.Target}
	fields := []any{
		"scheduleID", f.Schedule.ID, "target", f.Schedule.Target, "fireNumber", f.FireNumber,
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
		c.lggr.Warnw("dropping firing, no OnSchedule registration for target", fields...)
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
	return "Workflow scheduler capability. Lets a workflow run one of its own handlers later, once or on an interval."
}

func (c *Capability) HealthReport() map[string]error {
	return map[string]error{c.Name(): c.Healthy()}
}

func stopReason(kind state.RequestKind) string {
	if kind == state.Complete {
		return "completed"
	}
	return "cancelled"
}

// scheduleID is the hex of sha256 over the workflow ID, execution ID and
// reference ID of the request, each length-prefixed. All three are the same on
// every node, so every node computes the same ID and a retried call is a no-op.
func scheduleID(md capabilities.RequestMetadata) string {
	h := sha256.New()
	for _, s := range []string{md.WorkflowID, md.WorkflowExecutionID, md.ReferenceID} {
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(s)))
		h.Write(lenBuf[:])
		h.Write([]byte(s))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func validateScheduleRequest(input *workflow.ScheduleRequest) error {
	if input == nil {
		return errors.New("request cannot be nil")
	}
	if input.Target == "" {
		return errors.New("target cannot be empty")
	}
	if input.StartTime == nil {
		return errors.New("start_time is required")
	}
	if err := input.StartTime.CheckValid(); err != nil {
		return fmt.Errorf("start_time is invalid: %w", err)
	}
	if input.Interval != nil {
		if err := input.Interval.CheckValid(); err != nil {
			return fmt.Errorf("interval is invalid: %w", err)
		}
		if d := input.Interval.AsDuration(); d != 0 && d < minInterval {
			return fmt.Errorf("interval must be zero or at least %s", minInterval)
		}
	}
	if input.EndTime != nil {
		if err := input.EndTime.CheckValid(); err != nil {
			return fmt.Errorf("end_time is invalid: %w", err)
		}
		if !input.EndTime.AsTime().After(input.StartTime.AsTime()) {
			return errors.New("end_time must be after start_time")
		}
	}
	if len(input.Payload) > maxPayloadSize {
		return fmt.Errorf("payload is %d bytes, at most %d allowed", len(input.Payload), maxPayloadSize)
	}
	return nil
}
