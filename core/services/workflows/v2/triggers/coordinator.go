package triggers

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jonboulle/clockwork"
	"go.opentelemetry.io/otel/metric"

	commonconfig "github.com/smartcontractkit/chainlink-common/pkg/config"
	"github.com/smartcontractkit/chainlink-common/pkg/contexts"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	"github.com/smartcontractkit/chainlink-common/pkg/settings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/cresettings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink/v2/core/platform"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/monitoring"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/types"
)

// ErrWorkflowNotCoordinated is returned by UnregisterTriggers for
// a workflowID the coordinator never registered.
var ErrWorkflowNotCoordinated = errors.New("workflow not registered with the trigger coordinator")

// ErrCapacityNotSupported is returned by AvailableCapacity when the coordinator's
// ExecutionConcurrency limiter is not the 4-element [workflow, owner, org, global]
// limits.MultiResourcePoolLimiter[int] shape NewLimiters builds in production (for
// example, a test fixture using a single unscoped pool).
var ErrCapacityNotSupported = errors.New("execution concurrency limiter does not report per-scope capacity")

const (
	defaultDrainTimeout = 10 * time.Minute
	shutdownTimeout     = 5 * time.Second

	// pinnedWorkflowDonConfigVersion mirrors v2's pin to 1, so config updates on
	// the registry don't force forwarder contract updates.
	pinnedWorkflowDonConfigVersion = types.PinnedWorkflowDonConfigVersion
)

// RegistrationParams is the per-workflow metadata RegisterTriggers needs to
// build each capability's RequestMetadata.
type RegistrationParams struct {
	WorkflowOwner                 string
	WorkflowName                  types.WorkflowName
	WorkflowTag                   string
	WorkflowDonID                 uint32
	WorkflowRegistryChainSelector string
	WorkflowRegistryAddress       string
}

// Coordinator owns trigger registration, the trigger handle map, event
// delivery, and acknowledgement for every workflow running the coordinated engine.
// It is a node-level singleton, started and stopped with the syncer.
type Coordinator interface {
	services.Service
	Acknowledger

	// RegisterTriggers calls subscriber.Subscribe to obtain the engine's trigger
	// subscriptions, registers them with the capability registry, retains the
	// resulting handles and reader goroutines, and returns the registered
	// trigger capability IDs. On any failure it unregisters what it already
	// registered for this call and returns the error.
	// Partial registration is never left behind.
	RegisterTriggers(ctx context.Context, subscriber Subscriber, params RegistrationParams) ([]string, error)

	// UnregisterTriggers stops ingress for workflowID immediately (unregisters with the capability registry)
	// and cleans up the handle map once the engine has been drained and closed, so an execution already in flight
	// can still resolve its handle to ACK. It also frees the workflow-count limit slot acquired at registration.
	//
	// Returns ErrWorkflowNotCoordinated if workflowID was never registered here.
	// A failed capability unregistration is returned and retried on the next call.
	UnregisterTriggers(ctx context.Context, workflowID string) error

	// AvailableCapacity reports free execution-concurrency capacity at every
	// scope. Each scope is read separately, with no lock across scopes, so an
	// execution that starts or finishes during the call can make scopes
	// disagree slightly. Treat the result as an approximate reading, not a
	// reservation: capacity it reports as free can be taken before it is used.
	// Returns ErrCapacityNotSupported if the shared ExecutionConcurrency
	// limiter does not break down by scope.
	AvailableCapacity(ctx context.Context) (Capacity, error)

	// StartExecution starts execution of the triggered event, and returns without waiting for anything beyond finding the
	// workflow's engine: not for an execution slot, and not for the execution to finish. In the background it takes an
	// execution slot like any admitted event, and holds it until the execution finishes, so that AvailableCapacity
	// reflects it. It returns an error if the workflow is not registered, or its engine is gone or not coordinated.
	// How the execution itself ends, or that no slot could be taken, is logged and counted.
	// Starting an event that is already executing is not an error, the engine ignores it, so it is safe to call repeatedly.
	StartExecution(context.Context, CoordinatedEvent) error

	// WorkflowOrg returns the org of a workflow that is registered with the coordinator, to label metrics with.
	// ok is false if the workflow is not registered.
	WorkflowOrg(workflowID string) (orgID string, ok bool)
}

// RegisteredEngine is what EngineRegistry.Get returns: a sink the coordinator
// can deliver events to, plus the flag callers must check before doing so.
type RegisteredEngine interface {
	EventSink

	// IsCoordinated is true if the engine does not manage its own
	// trigger registration, trigger dequeuing, execution or acknowledgement.
	IsCoordinated() bool
}

// AdmissionLimiters are the limiters the coordinator admits trigger events with.
// ExecutionConcurrency is shared by every registration; each registration gets
// its own queue from NewTriggerEventQueue.
type AdmissionLimiters struct {
	// NewTriggerEventQueue creates the queue that buffers one registration's
	// events between its readers and its admitter. A full queue drops the event.
	// RegisterTriggers calls it once per registration and fails if it returns an
	// error.
	NewTriggerEventQueue func() (limits.QueueLimiter[CoordinatedEvent], error)

	// TriggerEventQueueTimeout is how long an event may wait in the queue
	// before it expires. The reader stamps event.Deadline with it at enqueue
	// time, so changing the setting later does not affect queued events.
	TriggerEventQueueTimeout limits.BoundLimiter[time.Duration]

	// ExecutionConcurrency bounds how many executions run at the same time. It
	// must be the instance the legacy engines use as the counts live in the
	// instance.  Sharing it makes legacy and coordinated executions count
	// against the same workflow, owner, org and global limits.
	ExecutionConcurrency limits.ResourcePoolLimiter[int]
}

// Capacity is a snapshot of free execution-concurrency capacity, read from the
// shared ExecutionConcurrency pool. PerOrg, PerOwner and PerWorkflow cover only
// the tenants of workflows registered with this coordinator right now: neither
// the pool nor the settings behind it expose a way to list every tenant ID that
// has ever been seen or configured, so a tenant with no active registration
// never appears here, even if it has a custom limit configured in settings.
type Capacity struct {
	Global      int
	PerOrg      map[string]int
	PerOwner    map[string]int
	PerWorkflow map[string]int
}

// EngineRegistry is the coordinator's read-only view of running engines. It is
// how the coordinator resolves a workflow's engine at delivery time; the
// coordinator keeps no engine map of its own.
type EngineRegistry interface {
	// Get returns the engine for workflowID, or false if none is registered
	// (e.g. the workflow was unregistered while events were still queued).
	Get(workflowID types.WorkflowID) (RegisteredEngine, bool)
}

type coordinator struct {
	services.Service
	eng  *services.Engine
	lggr logger.Logger

	// deps carries the node-level logger and metrics; RegisterTriggers
	// overrides both with the workflow-scoped ones.
	deps           RegisterDeps
	admission      AdmissionLimiters
	engines        EngineRegistry
	workflowLimits limits.ResourceLimiter[int]
	clock          clockwork.Clock

	drainTimeout time.Duration

	// expirationGrace is how long past its deadline an event may still run. nil means none.
	expirationGrace func(context.Context) (time.Duration, error)

	// lifetime, if set, learns the timeout of every event.
	lifetime *EventLifetime

	// central is nil unless WithShadowMode is set.
	central *centralRouting
	// consensusWindow is nil unless consensus mode is set. It has no effect without central.
	consensusWindow limits.RangeLimiter[commonconfig.Timestamp]
	// consensusQueueAvailable reports whether this node runs the consensus queue plugin. nil means it does not.
	consensusQueueAvailable func() bool
	// drainer is nil unless WithDrainer is set.
	drainer services.Service

	workflows *workflowRegistry

	// consensusDispatches tells the first StartExecution call for an event from the repeats, for the metrics.
	consensusDispatches *consensusDispatchDedup

	// Gauge backings for the coordinator's node-level load metrics. Readers and
	// workflows are tracked separately: a workflow has one registry entry but N
	// reader goroutines (one per subscribed trigger). The gauges observe them at
	// collection time through gaugesReg, registered on start.
	readersGauge   atomic.Int64
	workflowsGauge atomic.Int64
	gaugesReg      metric.Registration
}

// coordinatedWorkflow represents the state of a workflow's triggers within the coordinator.
// A successful call to RegisterTriggers creates a coordinatedWorkflow.
// It tracks the workflow ID, the context for cancellation, the handles for each trigger,
// and the status of unregistration and release.
type coordinatedWorkflow struct {
	wid   types.WorkflowID
	cre   contexts.CRE
	donID uint32
	// cancel stops reading all trigger events for this coordinated workflow instance.
	// A workflow can be re-registered to the same triggers multiple times. This cancellation,
	// is independent of subsequent trigger registrations.
	cancel  context.CancelFunc
	handles map[string]*Handle

	// readers counts the reader goroutines, one per trigger. Each reads the
	// trigger's channel and puts events in the queue.
	readers sync.WaitGroup
	// executions counts the admitter and every execution it starts. The admitter
	// holds a count while it runs, so the count only reaches zero once nothing
	// can start another execution.
	executions sync.WaitGroup
	// queue carries events from the readers to the admitter. It belongs to this
	// registration and is closed when the registration is released.
	queue limits.QueueLimiter[CoordinatedEvent]

	unregistered atomic.Bool // capability-side unregistration succeeded
	releasing    atomic.Bool // release waiter spawned

	// consensusUnavailable is set at registration when the workflow's consensus window is open or scheduled and the
	// node has no consensus queue plugin. Release clears the gauge it set.
	consensusUnavailable bool

	lggr    logger.Logger
	metrics *monitoring.WorkflowsMetricLabeler
}

func NewCoordinator(
	deps RegisterDeps,
	admission AdmissionLimiters,
	engineRegistry EngineRegistry,
	workflowLimits limits.ResourceLimiter[int],
	clock clockwork.Clock,
	opts ...CoordinatorOption,
) Coordinator {
	c := &coordinator{
		lggr:           logger.Named(deps.Logger, "TriggerCoordinator"),
		deps:           deps,
		admission:      admission,
		engines:        engineRegistry,
		workflowLimits: workflowLimits,
		clock:          clock,
		drainTimeout:   defaultDrainTimeout,
		workflows:      newWorkflowRegistry(),
	}
	for _, opt := range opts {
		opt(c)
	}
	c.consensusDispatches = newConsensusDispatchDedup(clock, c.eventLifetime)

	c.Service, c.eng = services.Config{
		Name:  "TriggerCoordinator",
		Start: c.start,
		Close: c.close,
		NewSubServices: func(logger.Logger) []services.Service {
			if c.drainer == nil {
				return nil
			}
			return []services.Service{c.drainer}
		},
	}.NewServiceEngine(c.lggr)

	return c
}

// CoordinatorOption configures optional coordinator behaviour.
type CoordinatorOption func(*coordinator)

// ConsensusQueueExpirationGrace returns how long past its deadline an event is still kept, as configured by
// ConsensusQueueExpirationGraceInterval. The consensus queue and the coordinator both honor it, so they agree on what has expired.
// It is node-wide rather than per workflow: each event's deadline already reflects its workflow's timeout, and the grace
// is slack for clock skew and consensus latency, which the consensus queue applies to every workflow at once.
func ConsensusQueueExpirationGrace(lf limits.Factory) func(context.Context) (time.Duration, error) {
	return func(ctx context.Context) (time.Duration, error) {
		return cresettings.Default.ConsensusQueueExpirationGraceInterval.GetOrDefault(ctx, lf.Settings)
	}
}

// EventLifetime tracks how long an event can be held for: the longest timeout that events have been given, plus the
// grace period. The timeout is a per workflow setting, so there is no fixed maximum, only the longest seen so far.
// It is for anything that has to remember an event for as long as it can be run, to tell a repeat from a new event.
type EventLifetime struct {
	grace func(context.Context) (time.Duration, error)

	mu      sync.Mutex
	longest time.Duration
}

// NewEventLifetime returns a tracker that starts with the default timeout, and adds the grace period.
func NewEventLifetime(grace func(context.Context) (time.Duration, error)) *EventLifetime {
	return &EventLifetime{grace: grace, longest: cresettings.Default.PerWorkflow.TriggerEventQueueTimeout.DefaultValue}
}

func (l *EventLifetime) observeTimeout(timeout time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.longest = max(l.longest, timeout)
}

// Longest returns the longest time an event can be held for, so far. If the grace period cannot be read, the value
// that was returned with the error is used.
func (l *EventLifetime) Longest(ctx context.Context) time.Duration {
	grace, _ := l.grace(ctx)
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.longest + max(0, grace)
}

// WithEventLifetime records the timeout of every event that is given a deadline in lifetime.
func WithEventLifetime(lifetime *EventLifetime) CoordinatorOption {
	return func(c *coordinator) { c.lifetime = lifetime }
}

// WithExpirationGrace lets events run for up to grace past their deadline, instead of dropping them at the deadline.
// If grace returns an error, its (default) value is still used.
func WithExpirationGrace(grace func(context.Context) (time.Duration, error)) CoordinatorOption {
	return func(c *coordinator) { c.expirationGrace = grace }
}

// expirationGraceDur returns the current grace period, which is zero if unset.
func (c *coordinator) expirationGraceDur(ctx context.Context, lggr logger.Logger) time.Duration {
	if c.expirationGrace == nil {
		return 0
	}
	grace, err := c.expirationGrace(ctx)
	if err != nil {
		lggr.Warnw("Failed to get expiration grace duration - using default", "grace", grace, "err", err)
	}
	return max(0, grace)
}

// eventLifetime returns how long an event can be held: the longest timeout seen so far plus the grace period, or the
// default timeout plus the grace period if WithEventLifetime is not set.
func (c *coordinator) eventLifetime(ctx context.Context) time.Duration {
	if c.lifetime != nil {
		return c.lifetime.Longest(ctx)
	}
	return cresettings.Default.PerWorkflow.TriggerEventQueueTimeout.DefaultValue + c.expirationGraceDur(ctx, c.lggr)
}

// WithShadowMode copies each event observed inside activePeriod to queue before the event enters its
// workflow's own queue. The copy is best-effort. A full queue never delays or drops the event.
//
// The window has one-second resolution. An event is inside when the second it was observed in is inside
// activePeriod, so both ends are inclusive and an event observed just under a second past the end is still
// copied.
func WithShadowMode(queue Queue, activePeriod limits.RangeLimiter[commonconfig.Timestamp]) CoordinatorOption {
	return func(c *coordinator) {
		c.central = &centralRouting{queue: queue, shadow: activePeriod}
	}
}

// WithConsensusMode makes activePeriod the consensus window. An event observed inside it goes only to the central
// queue, and only the consensus queue plugin starts it, through StartExecution. It takes precedence over the shadow
// window, so the two may overlap.
//
// It needs WithShadowMode for the central queue, and does nothing without it. Every node in the workflow DON must
// run the consensus queue plugin, or events in the window are never started.
func WithConsensusMode(activePeriod limits.RangeLimiter[commonconfig.Timestamp]) CoordinatorOption {
	return func(c *coordinator) { c.consensusWindow = activePeriod }
}

// WithConsensusQueueAvailable sets how the coordinator tells whether this node runs the consensus queue plugin. It
// is checked when a workflow registers. Without it the plugin counts as missing.
func WithConsensusQueueAvailable(available func() bool) CoordinatorOption {
	return func(c *coordinator) { c.consensusQueueAvailable = available }
}

// centralRouting is the central queue, and the shadow window in which events are copied to it.
type centralRouting struct {
	queue  Queue
	shadow limits.RangeLimiter[commonconfig.Timestamp]
}

// triggerMode is how a coordinated event is routed and started. It is decided by the windows that contain the
// second the event was observed in.
type triggerMode int

const (
	// triggerModeLegacy events go to the workflow's own queue, and the workflow starts them.
	triggerModeLegacy triggerMode = iota + 1
	// triggerModeShadow events also get a copy in the central queue. The workflow starts them, and the consensus
	// queue plugin's choice of the copy is only logged.
	triggerModeShadow
	// triggerModeConsensus events go to the central queue only, and only the consensus queue plugin starts them.
	triggerModeConsensus
	// triggerModeUnknown is used when the consensus window cannot be read. The event goes to both queues and is
	// started by whichever path gets to it first. The engine ignores the repeat.
	triggerModeUnknown
)

func (m triggerMode) String() string {
	switch m {
	case triggerModeLegacy:
		return "legacy"
	case triggerModeShadow:
		return "shadow"
	case triggerModeConsensus:
		return "consensus"
	case triggerModeUnknown:
		return "unknown"
	default:
		return fmt.Sprintf("triggerMode(%d)", int(m))
	}
}

// WithDrainer makes drainer a sub-service of the coordinator. It starts before the coordinator, closes after
// it, and is part of the coordinator's readiness and health report. It is for the temporary drainer of the
// central queue.
func WithDrainer(drainer services.Service) CoordinatorOption {
	return func(c *coordinator) { c.drainer = drainer }
}

func (c *coordinator) RegisterTriggers(ctx context.Context, subscriber Subscriber, params RegistrationParams) (triggerCapIDs []string, err error) {
	cre := subscriber.Tenant()
	workflowID := cre.Workflow
	wid, idErr := types.WorkflowIDFromHex(workflowID)
	if idErr != nil {
		return nil, fmt.Errorf("invalid workflow id %q: %w", workflowID, idErr)
	}
	ctx = contexts.WithCRE(ctx, cre)

	lggr := logger.With(c.lggr, "workflowID", workflowID)
	wfMetrics := c.deps.Metrics.With(
		platform.KeyWorkflowID, workflowID,
		platform.KeyWorkflowOwner, params.WorkflowOwner,
		platform.KeyWorkflowName, params.WorkflowName.String(),
		platform.KeyOrganizationID, cre.Org,
		platform.KeySDK, subscriber.SdkName(),
	)

	// Registration IDs derive from the workflowID, so a leftover registration
	// must be unregistered first: unregistering it later would remove this one.
	if err = c.UnregisterTriggers(ctx, workflowID); err != nil && !errors.Is(err, ErrWorkflowNotCoordinated) {
		lggr.Errorw("Failed to unregister previous trigger registration", "err", err)
	}

	if err = c.useWorkflowLimit(ctx, lggr, wfMetrics); err != nil {
		return nil, err
	}
	// Any failure return frees the limit slot because of the named err.
	// Keep returns explicit (no naked return) so the defer always sees the final err.
	defer func() {
		if err != nil {
			c.freeWorkflowLimit(ctx, lggr)
		}
	}()

	queue, err := c.admission.NewTriggerEventQueue()
	if err != nil {
		return nil, fmt.Errorf("failed to create trigger event queue: %w", err)
	}
	defer func() {
		if err != nil {
			if closeErr := queue.Close(); closeErr != nil {
				lggr.Errorw("Failed to close trigger event queue", "err", closeErr)
			}
		}
	}()

	subs, err := subscriber.Subscribe(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to subscribe to triggers: %w", err)
	}

	deps := c.deps
	deps.Logger = lggr
	deps.Metrics = wfMetrics
	triggerCapIDs, handles, eventChans, err := Register(ctx, deps, RegisterMetadata{
		WorkflowID:                    workflowID,
		WorkflowOwner:                 params.WorkflowOwner,
		WorkflowName:                  params.WorkflowName,
		WorkflowTag:                   params.WorkflowTag,
		WorkflowDonID:                 params.WorkflowDonID,
		WorkflowDonConfigVersion:      pinnedWorkflowDonConfigVersion,
		WorkflowRegistryChainSelector: params.WorkflowRegistryChainSelector,
		WorkflowRegistryAddress:       params.WorkflowRegistryAddress,
		OrgID:                         cre.Org,
	}, subs)
	if err != nil {
		return nil, err
	}

	readerCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	cw := &coordinatedWorkflow{
		wid:     wid,
		cre:     cre,
		donID:   params.WorkflowDonID,
		cancel:  cancel,
		handles: handles,
		queue:   queue,
		lggr:    lggr,
		metrics: wfMetrics,
	}

	cw.consensusUnavailable = c.checkConsensusAvailable(ctx, cw)

	// Set before publishing cw: an UnregisterTriggers racing in right after
	// must not see zero readers or executions and release before they've even started.
	cw.readers.Add(len(eventChans))
	cw.executions.Add(1) // the admitter

	c.workflows.set(workflowID, cw)
	c.workflowsGauge.Add(1)
	c.readersGauge.Add(int64(len(eventChans)))

	c.eng.GoCtx(readerCtx, func(ctx context.Context) {
		defer cw.executions.Done()
		c.admit(ctx, cw)
	})

	enqueueFn := c.buildEnqueueFn(cw)
	for idx, eventCh := range eventChans {
		triggerCapID := triggerCapIDs[idx]
		c.eng.GoCtx(readerCtx, func(ctx context.Context) {
			defer cw.readers.Done()
			defer c.readersGauge.Add(-1)
			ReadLoop(ctx, lggr, wfMetrics, c.clock, workflowID, triggerCapID, idx, eventCh, enqueueFn)
		})
	}

	return triggerCapIDs, nil
}

func (c *coordinator) UnregisterTriggers(ctx context.Context, workflowID string) error {
	cw, ok := c.workflows.get(workflowID)
	if !ok {
		return ErrWorkflowNotCoordinated
	}
	if cw.unregistered.Load() {
		return nil
	}
	// CAS: exactly one caller spawns the release waiter.
	spawnRelease := cw.releasing.CompareAndSwap(false, true)

	// call cancel to stop all reader goroutines associated with this workflow.
	cw.cancel()
	if spawnRelease {
		// Free the slot now: a replacement registration must not wait behind
		// the drain below, which only exists so an in-flight execution can
		// still ACK against the retained handles.
		c.freeWorkflowLimit(contexts.WithCRE(ctx, cw.cre), cw.lggr)
		c.eng.Go(func(ctx context.Context) { c.releaseWhenDrained(ctx, cw) })
	}

	ctx, cancel := c.eng.Ctx(ctx)
	defer cancel()
	ctx = contexts.WithCRE(ctx, cw.cre)

	if failCount := Unregister(ctx, cw.lggr, workflowID, cw.donID, cw.cre.Org, cw.handles); failCount > 0 {
		cw.metrics.IncrementTriggerCoordinatorUnregisterFailuresCounter(ctx, int64(failCount))
		return fmt.Errorf("failed to unregister %d of %d triggers", failCount, len(cw.handles))
	}

	cw.unregistered.Store(true)

	cw.lggr.Infow("Unregistered triggers, retaining handles until drained", "numTriggers", len(cw.handles))
	cw.metrics.IncrementWorkflowUnregisteredCounter(ctx)
	return nil
}

func (c *coordinator) AvailableCapacity(ctx context.Context) (Capacity, error) {
	pools, ok := c.admission.ExecutionConcurrency.(limits.MultiResourcePoolLimiter[int])
	if !ok || len(pools) != 4 {
		return Capacity{}, ErrCapacityNotSupported
	}
	// Order fixed by NewLimiters (config.go): workflow, owner, org, global.
	wfPool, ownerPool, orgPool, globalPool := pools[0], pools[1], pools[2], pools[3]

	// Global has no tenant key: it is one pool shared by everyone, so it needs no
	// per-workflow context and is read even with zero workflows registered.
	global, err := globalPool.Available(ctx)
	if err != nil {
		return Capacity{}, fmt.Errorf("global scope: %w", err)
	}

	capacity := Capacity{
		Global:      global,
		PerOrg:      map[string]int{},
		PerOwner:    map[string]int{},
		PerWorkflow: map[string]int{},
	}
	for _, cw := range c.workflows.all() {
		tenantCtx := contexts.WithCRE(ctx, cw.cre)

		wf, err := wfPool.Available(tenantCtx)
		if err != nil {
			return Capacity{}, fmt.Errorf("workflow scope (%s): %w", cw.cre.Workflow, err)
		}
		capacity.PerWorkflow[cw.cre.Workflow] = wf

		// Many workflows share an owner or org; its pool gives the same answer for
		// each of them, so its read once.
		if _, seen := capacity.PerOwner[cw.cre.Owner]; !seen {
			owner, err := ownerPool.Available(tenantCtx)
			if err != nil {
				return Capacity{}, fmt.Errorf("owner scope (%s): %w", cw.cre.Owner, err)
			}
			capacity.PerOwner[cw.cre.Owner] = owner
		}

		if _, seen := capacity.PerOrg[cw.cre.Org]; !seen {
			org, err := orgPool.Available(tenantCtx)
			if err != nil {
				return Capacity{}, fmt.Errorf("org scope (%s): %w", cw.cre.Org, err)
			}
			capacity.PerOrg[cw.cre.Org] = org
		}
	}
	return capacity, nil
}

func (c *coordinator) Ack(ctx context.Context, triggerCapID, triggerRegistrationID, eventID string) error {
	workflowID, err := ParseWorkflowID(triggerRegistrationID)
	if err != nil {
		return err
	}

	var handle *Handle
	lggr, wfMetrics := c.lggr, c.deps.Metrics
	if cw, ok := c.workflows.get(workflowID); ok {
		handle = cw.handles[triggerRegistrationID]
		lggr, wfMetrics = cw.lggr, cw.metrics
	}
	return Ack(ctx, lggr, wfMetrics, triggerCapID, triggerRegistrationID, eventID, handle)
}

// start registers the callback that reports the workflows and readers gauges.
func (c *coordinator) start(context.Context) error {
	reg, err := c.deps.Metrics.RegisterTriggerCoordinatorGauges(c.workflowsGauge.Load, c.readersGauge.Load)
	if err != nil {
		return fmt.Errorf("register trigger coordinator gauges: %w", err)
	}
	c.gaugesReg = reg
	return nil
}

func (c *coordinator) WorkflowOrg(workflowID string) (string, bool) {
	cw, ok := c.workflows.get(workflowID)
	if !ok {
		return "", false
	}
	return cw.cre.Org, true
}

func (c *coordinator) StartExecution(ctx context.Context, event CoordinatedEvent) error {
	cw, ok := c.workflows.get(event.WorkflowID)
	if !ok {
		return fmt.Errorf("workflow %s: not registered", event.WorkflowID)
	}
	engine, err := c.lookupEngine(cw.wid)
	if err != nil {
		return fmt.Errorf("workflow %s: %w", cw.wid, err)
	}

	tm := cw.metrics.With(platform.KeyTriggerID, event.TriggerCapID)
	// Recorded before the shadow check, so in shadow mode it is when consensus would have started the event. Only the
	// first call for an event counts, as the plugin starts every event more than once.
	if c.consensusDispatches.first(ctx, event) {
		tm.RecordTriggerEventDispatched(ctx, monitoring.TriggerDispatchPathConsensus, c.clock.Since(event.ObservedAt).Seconds())
	}

	// In shadow mode the event is only logged. The plugin that calls this still treats it as started, so it is not
	// started again, while the workflow runs the event from its own queue as usual. Every other mode starts it: at
	// worst that repeats an execution, which the engine ignores, while skipping could lose the event.
	mode, err := c.triggerMode(contexts.WithCRE(ctx, cw.cre), event)
	if err != nil {
		cw.lggr.Warnw("Failed to check trigger mode, starting the event", "triggerID", event.TriggerCapID, "eventID", event.Event.Event.ID,
			"mode", mode, "err", err)
	}
	if mode == triggerModeShadow {
		tm.IncrementTriggerEventShadowSkippedCounter(ctx)
		cw.lggr.Infow("Shadow mode: not starting the coordinated event", "triggerID", event.TriggerCapID, "eventID", event.Event.Event.ID,
			"triggerIndex", event.TriggerIndex, "observedAt", event.ObservedAt)
		return nil
	}
	if mode == triggerModeLegacy && err == nil {
		// Routing only puts an event on the central queue inside a window, so this is not expected. It is still
		// started: the workflow also runs it from its own queue, and the engine ignores the repeat.
		tm.IncrementTriggerEventStartedLegacyCounter(ctx)
		cw.lggr.Warnw("Starting a coordinated event outside the shadow and consensus windows", "triggerID", event.TriggerCapID,
			"eventID", event.Event.Event.ID, "observedAt", event.ObservedAt)
	}
	cw.lggr.Debugw("Starting the coordinated event chosen by consensus", "mode", mode.String(), "triggerID", event.TriggerCapID,
		"eventID", event.Event.Event.ID, "observedAt", event.ObservedAt)

	// Everything else happens in the background, so that the caller never waits: not for the execution, and not for a
	// slot either. Events are started more than once on purpose, and the engine ignores the repeats, but only after a
	// slot has been taken. If the caller waited for it, a repeat would wait behind the slot held by the first run.
	c.eng.Go(func(ctx context.Context) {
		// Like the admitter, act for the workflow's tenant, so that the slot is taken from its scopes' pools.
		ctx = contexts.WithCRE(ctx, cw.cre)

		semWaitStart := c.clock.Now()
		free, err := c.admission.ExecutionConcurrency.Wait(ctx, 1)
		tm.RecordExecutionSemaphoreWaitSeconds(ctx, c.clock.Now().Sub(semWaitStart).Seconds())
		if err != nil {
			cw.lggr.Errorw("Failed to acquire executions semaphore", "triggerID", event.TriggerCapID, "eventID", event.Event.Event.ID, "err", err)
			tm.IncrementTriggerEventDroppedTotal(ctx, monitoring.TriggerDropReasonExecutionSemaphoreWaitFailed)
			return
		}
		defer free()

		// WithoutCancel: as for the admitter, stopping must not kill an execution that is already running.
		err = engine.ExecuteTrigger(context.WithoutCancel(ctx), event)
		// Starting the same event again is routine here, so a duplicate is not worth more than a debug message.
		logExecuteResult(cw.lggr, event, err, true)
	})
	return nil
}

// close runs after the reader and release goroutines exit.
// It unregisters any triggers still in a pending state before returning.
func (c *coordinator) close() error {
	pending := c.workflows.pending()

	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	var errs error
	for workflowID, cw := range pending {
		cw.cancel()
		if failCount := Unregister(contexts.WithCRE(ctx, cw.cre), cw.lggr, workflowID, cw.donID, cw.cre.Org, cw.handles); failCount > 0 {
			cw.metrics.IncrementTriggerCoordinatorUnregisterFailuresCounter(ctx, int64(failCount))
			errs = errors.Join(errs, fmt.Errorf("workflow %s: failed to unregister %d of %d triggers", workflowID, failCount, len(cw.handles)))
		}
	}
	if c.gaugesReg != nil {
		if err := c.gaugesReg.Unregister(); err != nil {
			errs = errors.Join(errs, fmt.Errorf("unregister trigger coordinator gauges: %w", err))
		}
	}
	return errs
}

// buildEnqueueFn creates the readers' deliver function. It never waits for an
// execution: it runs the engine's admission check, stamps the event's deadline,
// puts it on the registration's queue for the admitter, and drops it if the
// queue is full. The event's trigger mode decides whether it is also copied to
// the central queue, or in consensus mode goes only there.
func (c *coordinator) buildEnqueueFn(cw *coordinatedWorkflow) func(context.Context, CoordinatedEvent) {
	return func(ctx context.Context, event CoordinatedEvent) {
		tm := cw.metrics.With(platform.KeyTriggerID, event.TriggerCapID)

		if !c.admitEvent(ctx, cw, tm, event) {
			return
		}

		// The deadline needs ObservedAt. Drop the event if it is missing.
		if event.ObservedAt.IsZero() {
			cw.lggr.Errorw("Trigger event missing ObservedAt, dropping", "triggerID", event.TriggerCapID, "eventID", event.Event.Event.ID)
			tm.IncrementTriggerEventDroppedTotal(ctx, monitoring.TriggerDropReasonObservedAtMissing)
			return
		}
		queueTimeout, err := c.admission.TriggerEventQueueTimeout.Limit(ctx)
		if err != nil {
			if !limits.IsErrRecoverable(err) {
				// No value was resolved, so the deadline below would already be expired.
				cw.lggr.Errorw("Failed to get trigger event queue time limit with no usable value", "err", err)
				tm.IncrementTriggerEventDroppedTotal(ctx, monitoring.TriggerDropReasonQueueAgeLimitReadFailed)
				return
			}
			// The limiter still returned a usable timeout, so use it instead of dropping the event.
			cw.lggr.Errorw("Failed to get trigger event queue time limit; continuing with the value the limiter returned", "err", err)
			cw.metrics.IncrementLimitReadFallbackCounter(ctx, cresettings.Default.PerWorkflow.TriggerEventQueueTimeout.Key)
		}
		event.Deadline = event.ObservedAt.Add(queueTimeout)
		if c.lifetime != nil {
			c.lifetime.observeTimeout(queueTimeout)
		}

		mode, err := c.triggerMode(ctx, event)
		switch {
		case err == nil:
		case mode == triggerModeUnknown:
			cw.lggr.Warnw("Failed to check the consensus window, putting the event on both queues", "triggerID", event.TriggerCapID,
				"eventID", event.Event.Event.ID, "err", err)
		default:
			cw.lggr.Warnw("Failed to check the shadow window, not copying the event to the central queue", "err", err)
			tm.IncrementTriggerEventShadowFailedCounter(ctx, monitoring.ShadowFailReasonWindowCheckFailed)
		}
		switch mode {
		case triggerModeConsensus:
			// Only the consensus queue plugin starts the event, so it never enters the workflow queue.
			c.putConsensus(ctx, cw, tm, event)
			return
		case triggerModeShadow, triggerModeUnknown:
			// Events are copied to the central queue before being put to the workflow queue, so the central queue
			// also sees events the engine path later drops.
			c.putCopy(ctx, cw, tm, event)
		case triggerModeLegacy:
		}

		if err := cw.queue.Put(ctx, event); err != nil {
			tm.IncrementTriggerEventEnqueueDroppedCounter(ctx)
			if _, isFull := errors.AsType[limits.ErrorQueueFull](err); isFull {
				cw.lggr.Errorw("Trigger event queue is full, dropping event", "triggerID", event.TriggerCapID, "triggerIndex", event.TriggerIndex, "err", err)
				tm.IncrementWorkflowTriggerEventQueueFullCounter(ctx)
				tm.IncrementTriggerEventDroppedTotal(ctx, monitoring.TriggerDropReasonEnqueueQueueFull)
			} else {
				tm.IncrementTriggerEventDroppedTotal(ctx, monitoring.TriggerDropReasonEnqueueFailed)
			}
			cw.lggr.Errorw("Failed to enqueue trigger event", "triggerID", event.TriggerCapID, "triggerIndex", event.TriggerIndex, "err", err)
			tm.IncrementWorkflowTriggerEventErrorCounter(ctx)
			return
		}
		tm.IncrementTriggerEventEnqueuedCounter(ctx)
		cw.lggr.Debugw("Enqueued trigger event", "triggerID", event.TriggerCapID, "eventID", event.Event.Event.ID)
	}
}

// triggerMode returns the mode for event. The windows are read every time, never cached, and checked against the
// time the event was observed rather than the current time. So every node, and both the routing and the start
// check, decide the same way for the same event. Consensus takes precedence over shadow, so the windows may overlap.
// Without a central queue every event is legacy.
//
// A failed read of the consensus window returns triggerModeUnknown with the error. A failed read of the shadow window
// returns triggerModeLegacy with the error, so the event is neither copied nor skipped.
func (c *coordinator) triggerMode(ctx context.Context, event CoordinatedEvent) (triggerMode, error) {
	if c.central == nil {
		return triggerModeLegacy, nil
	}
	at := commonconfig.NewTimestamp(event.ObservedAt)
	if c.consensusWindow != nil {
		in, err := inWindow(ctx, c.consensusWindow, at)
		if err != nil {
			return triggerModeUnknown, fmt.Errorf("check consensus window: %w", err)
		}
		if in {
			return triggerModeConsensus, nil
		}
	}
	in, err := inWindow(ctx, c.central.shadow, at)
	if err != nil {
		return triggerModeLegacy, fmt.Errorf("check shadow window: %w", err)
	}
	if in {
		return triggerModeShadow, nil
	}
	return triggerModeLegacy, nil
}

// putConsensus puts event on the central queue only, for the consensus queue plugin to start. The workflow queue is
// no fallback, because the event must not run outside consensus, so a failed put drops the event and counts it.
func (c *coordinator) putConsensus(ctx context.Context, cw *coordinatedWorkflow, tm *monitoring.WorkflowsMetricLabeler, event CoordinatedEvent) {
	event.ConsensusRouted = true
	if err := c.central.queue.Put(ctx, event); err != nil {
		reason := monitoring.TriggerDropReasonCentralPutFailed
		if errors.Is(err, ErrQueueFull) {
			reason = monitoring.TriggerDropReasonCentralQueueFull
		}
		tm.IncrementTriggerEventDroppedTotal(ctx, reason)
		tm.IncrementWorkflowTriggerEventErrorCounter(ctx)
		cw.lggr.Errorw("Failed to put trigger event on the central queue in consensus mode, dropping it", "triggerID", event.TriggerCapID,
			"triggerIndex", event.TriggerIndex, "eventID", event.Event.Event.ID, "err", err)
		return
	}
	tm.IncrementTriggerEventConsensusRoutedCounter(ctx)
	cw.lggr.Debugw("Routed trigger event to consensus", "triggerID", event.TriggerCapID, "eventID", event.Event.Event.ID)
}

// putCopy copies event to the central queue, for a shadow event or one whose consensus window could not be read. A
// failed copy is never returned, because the event still runs on the engine path. Accepted and failed copies are
// counted on tm, which carries the workflow labels.
func (c *coordinator) putCopy(ctx context.Context, cw *coordinatedWorkflow, tm *monitoring.WorkflowsMetricLabeler, event CoordinatedEvent) {
	if err := c.central.queue.Put(ctx, event); err != nil {
		cw.lggr.Debugw("Failed to copy trigger event to the central queue", "triggerID", event.TriggerCapID,
			"eventID", event.Event.Event.ID, "err", err)
		reason := monitoring.ShadowFailReasonPutFailed
		if errors.Is(err, ErrQueueFull) {
			reason = monitoring.ShadowFailReasonQueueFull
		}
		tm.IncrementTriggerEventShadowFailedCounter(ctx, reason)
		return
	}
	tm.IncrementTriggerEventShadowedCounter(ctx)
}

// admitEvent runs the engine's admission check, if it has one, before the
// event is queued. It uses the reader's context, so UnregisterTriggers
// cancels a check that is stuck. It reports false if the event must not be queued.
func (c *coordinator) admitEvent(ctx context.Context, cw *coordinatedWorkflow, tm *monitoring.WorkflowsMetricLabeler, event CoordinatedEvent) bool {
	engine, ok := c.coordinatedEngine(ctx, cw, tm, event)
	if !ok {
		return false
	}
	admitter, ok := engine.(Admitter)
	if !ok {
		return true
	}

	err := admitter.Admit(ctx, event)
	switch {
	case err == nil:
		return true
	case errors.Is(err, ErrAdmissionCached):
		// ACKed so the trigger capability stops resending it; the failover cache
		// keeps it for replay. Checked before ctx.Err(), as in the legacy put, so
		// an event cached just before an unregister is not counted as an
		// unregistered drop.
		cw.lggr.Infow("Trigger event cached for failover, not enqueuing", "triggerID", event.TriggerCapID, "eventID", event.Event.Event.ID)
		c.ackCachedEvent(context.WithoutCancel(ctx), cw, event)
	case ctx.Err() != nil:
		// Unregistered during the check. Nothing was decided, so the event is not ACKed.
		cw.lggr.Infow("Trigger admission cut short, dropping event without ACK", "triggerID", event.TriggerCapID, "eventID", event.Event.Event.ID, "err", err)
		tm.IncrementTriggerEventDroppedTotal(ctx, monitoring.TriggerDropReasonUnregistered)
	case errors.Is(err, ErrAdmissionDenied):
		cw.lggr.Infow("Trigger event denied admission, dropping", "triggerID", event.TriggerCapID, "eventID", event.Event.Event.ID, "err", err)
		// WithoutCancel: an unregister racing in must not stop the ACK of a decided denial.
		c.dropDeniedEvent(context.WithoutCancel(ctx), cw, event, err)
	default:
		cw.lggr.Errorw("Trigger admission check failed, dropping event", "triggerID", event.TriggerCapID, "eventID", event.Event.Event.ID, "err", err)
		tm.IncrementTriggerEventDroppedTotal(ctx, monitoring.TriggerDropReasonAdmissionDenied)
	}
	return false
}

// admit is the registration's admitter. It takes events off the registration's
// queue, waits for an execution-concurrency slot, and runs each event on its own
// goroutine, which holds the slot until the execution returns. It returns when
// ctx is cancelled, which happens when the registration is unregistered or the
// coordinator closes.
func (c *coordinator) admit(ctx context.Context, cw *coordinatedWorkflow) {
	for {
		event, err := cw.queue.Wait(ctx)
		if err != nil {
			return
		}
		tm := cw.metrics.With(platform.KeyTriggerID, event.TriggerCapID)

		now := c.clock.Now()
		eventAge := now.Sub(event.ObservedAt)
		cw.lggr.Debugw("Popped a trigger event from the queue", "eventID", event.Event.Event.ID, "eventAgeMs", eventAge.Milliseconds())
		tm.RecordTriggerEventQueueWaitSeconds(ctx, eventAge.Seconds())
		if now.After(event.Deadline.Add(c.expirationGraceDur(ctx, cw.lggr))) {
			cw.lggr.Warnw("Trigger event is too old, skipping execution", "triggerID", event.TriggerCapID, "eventID", event.Event.Event.ID, "eventAgeMs", eventAge.Milliseconds())
			tm.IncrementTriggerEventExpiredCounter(ctx)
			tm.IncrementTriggerEventDroppedTotal(ctx, monitoring.TriggerDropReasonExpired)
			continue
		}

		engine, ok := c.coordinatedEngine(ctx, cw, tm, event)
		if !ok {
			continue
		}
		tm.RecordTriggerEventDispatched(ctx, monitoring.TriggerDispatchPathCoordinator, c.clock.Since(event.ObservedAt).Seconds())

		semWaitStart := c.clock.Now()
		free, err := c.admission.ExecutionConcurrency.Wait(ctx, 1)
		tm.RecordExecutionSemaphoreWaitSeconds(ctx, c.clock.Now().Sub(semWaitStart).Seconds())
		if err != nil {
			if ctx.Err() != nil {
				tm.IncrementTriggerEventDequeueDroppedCounter(ctx)
				tm.IncrementTriggerEventDroppedTotal(ctx, monitoring.TriggerDropReasonUnregistered)
				return
			}
			cw.lggr.Errorw("Failed to acquire executions semaphore", "err", err)
			tm.IncrementTriggerEventDroppedTotal(ctx, monitoring.TriggerDropReasonExecutionSemaphoreWaitFailed)
			continue
		}

		cw.executions.Add(1)
		c.eng.Go(func(context.Context) {
			defer cw.executions.Done()
			defer free()
			// WithoutCancel: unregistering stops ingress, it must not kill an execution already running.
			err := engine.ExecuteTrigger(context.WithoutCancel(ctx), event)
			logExecuteResult(cw.lggr, event, err, false)
		})
	}
}

// coordinatedEngine looks up the workflow's engine fresh for every event
// instead of caching it, since the engine for a workflow can change while the
// registration is running. It reports false, after logging why and counting
// the drop, if there is no engine to deliver to.
var (
	errEngineGone           = errors.New("engine not found")
	errEngineNotCoordinated = errors.New("engine not coordinated")
)

// lookupEngine returns the workflow's engine, if it exists and is coordinated.
func (c *coordinator) lookupEngine(wid types.WorkflowID) (RegisteredEngine, error) {
	engine, found := c.engines.Get(wid)
	if !found {
		return nil, errEngineGone
	}
	if !engine.IsCoordinated() {
		return nil, errEngineNotCoordinated
	}
	return engine, nil
}

func (c *coordinator) coordinatedEngine(ctx context.Context, cw *coordinatedWorkflow, tm *monitoring.WorkflowsMetricLabeler, event CoordinatedEvent) (RegisteredEngine, bool) {
	engine, err := c.lookupEngine(cw.wid)
	switch {
	case err == nil:
		return engine, true
	case errors.Is(err, errEngineGone):
		cw.lggr.Infow("Engine gone, dropping trigger event", "triggerID", event.TriggerCapID, "eventID", event.Event.Event.ID)
		tm.IncrementTriggerEventDroppedTotal(ctx, monitoring.TriggerDropReasonEngineGone)
	default:
		cw.lggr.Errorw("Engine is not coordinated, dropping trigger event", "triggerID", event.TriggerCapID, "eventID", event.Event.Event.ID)
		tm.IncrementTriggerEventDroppedTotal(ctx, monitoring.TriggerDropReasonEngineNotCoordinated)
	}
	return nil, false
}

// logExecuteResult logs how an execution ended, at a level that suits it. routineDuplicates is for callers that start an
// event more than once on purpose, for which a duplicate is not worth more than a debug message.
func logExecuteResult(lggr logger.Logger, event CoordinatedEvent, err error, routineDuplicates bool) {
	switch {
	case err == nil:
	case errors.Is(err, ErrEngineDraining):
		lggr.Infow("Engine is draining, dropping trigger event", "triggerID", event.TriggerCapID, "eventID", event.Event.Event.ID)
	case errors.Is(err, ErrDuplicateExecution) && routineDuplicates:
		lggr.Debugw("Trigger event is already executing", "triggerID", event.TriggerCapID, "eventID", event.Event.Event.ID)
	case errors.Is(err, ErrDuplicateExecution), errors.Is(err, ErrEngineClosed):
		lggr.Infow("Skipping trigger event execution", "triggerID", event.TriggerCapID, "eventID", event.Event.Event.ID, "err", err)
	default:
		lggr.Errorw("Failed to execute trigger event", "triggerID", event.TriggerCapID, "eventID", event.Event.Event.ID, "err", err)
	}
}

// dropDeniedEvent handles an event the engine's admission check rejected with err. The event will never execute, so
// it is ACKed and counted as dropped.
func (c *coordinator) ackCachedEvent(ctx context.Context, cw *coordinatedWorkflow, event CoordinatedEvent) {
	eventID := event.Event.Event.ID
	registrationID := RegistrationID(cw.wid.Hex(), event.TriggerIndex)
	if ackErr := Ack(ctx, cw.lggr, cw.metrics, event.TriggerCapID, registrationID, eventID, cw.handles[registrationID]); ackErr != nil {
		cw.lggr.Errorw("Failed to ACK cached trigger event", "triggerID", event.TriggerCapID, "eventID", eventID, "err", ackErr)
	}
}

func (c *coordinator) dropDeniedEvent(ctx context.Context, cw *coordinatedWorkflow, event CoordinatedEvent, err error) {
	eventID := event.Event.Event.ID
	registrationID := RegistrationID(cw.wid.Hex(), event.TriggerIndex)
	if ackErr := Ack(ctx, cw.lggr, cw.metrics, event.TriggerCapID, registrationID, eventID, cw.handles[registrationID]); ackErr != nil {
		cw.lggr.Errorw("Failed to ACK trigger event after admission denial", "triggerID", event.TriggerCapID, "eventID", eventID, "err", ackErr)
	}
	CountAdmissionDenied(ctx, cw.metrics.With(platform.KeyTriggerID, event.TriggerCapID), err)
}

// releaseWhenDrained drops the registration's handles and closes its queue
// once no execution can still need them to ACK: once this registration's
// readers, its admitter and every execution the admitter started have
// returned. The workflow-count limit is a separate concern and is already
// free by the time this runs; UnregisterTriggers frees it synchronously.
func (c *coordinator) releaseWhenDrained(ctx context.Context, cw *coordinatedWorkflow) {
	ctx = contexts.WithCRE(ctx, cw.cre)

	// Close the queue on every path out of this waiter: drained, timed out, or
	// coordinator shutdown. Events still queued are never admitted, so count
	// them as drops first.
	defer func() {
		cw.dropQueued(context.WithoutCancel(ctx))
		if err := cw.queue.Close(); err != nil {
			cw.lggr.Errorw("Failed to close trigger event queue", "err", err)
		}
	}()

	select {
	case <-cw.drained():
	case <-c.clock.After(c.drainTimeout):
		cw.lggr.Errorw("Timed out waiting for drain, releasing trigger handles anyway")
	case <-ctx.Done():
		return
	}

	c.workflows.deleteIf(cw.wid.Hex(), cw)
	c.workflowsGauge.Add(-1)
	if cw.consensusUnavailable {
		cw.metrics.UpdateTriggerConsensusModeUnavailableGauge(ctx, false)
	}

	cw.lggr.Infow("Released trigger handles")
}

// checkConsensusAvailable alerts when the workflow's consensus window is open now or scheduled for later, and this node
// cannot start its events because it has no consensus queue plugin or no central queue. It reports whether it alerted.
// The window is read with the workflow's own scopes, so a window set for one workflow, owner or org is seen. It only
// alerts and never rejects the workflow: until the window opens the workflow runs on the legacy path as usual. A
// window changed after registration is not re-checked here. The drainer's unconsumed events alert covers that.
func (c *coordinator) checkConsensusAvailable(ctx context.Context, cw *coordinatedWorkflow) bool {
	if c.consensusWindow == nil {
		return false
	}
	window, err := c.consensusWindow.Limit(ctx)
	if err != nil {
		cw.lggr.Warnw("Failed to read the consensus trigger window, not checking for the consensus queue plugin", "err", err)
		return false
	}
	// The default window is a placeholder far in the future that means off, so it is not a scheduled window.
	if window == cresettings.Default.PerWorkflow.FeatureTriggerConsensusEnabledActivePeriod.DefaultValue {
		return false
	}
	if time.Unix(int64(window.Upper), 0).Before(c.clock.Now()) {
		return false
	}
	if c.central != nil && c.consensusQueueAvailable != nil && c.consensusQueueAvailable() {
		return false
	}
	cw.metrics.UpdateTriggerConsensusModeUnavailableGauge(ctx, true)
	cw.lggr.Errorw("The consensus trigger window is open or scheduled, but this node has no consensus queue plugin. "+
		"Events in the window will not run here.", "windowStart", window.Lower, "windowEnd", window.Upper)
	return true
}

// useWorkflowLimit acquires one slot of the node's workflow-count limit,
// mapping a limit breach to the scope-specific sentinel the syncer expects.
func (c *coordinator) useWorkflowLimit(ctx context.Context, lggr logger.Logger, wfMetrics *monitoring.WorkflowsMetricLabeler) error {
	err := c.workflowLimits.Use(ctx, 1)
	if err == nil {
		return nil
	}

	errLimited, ok := errors.AsType[limits.ErrorResourceLimited[int]](err)
	if !ok {
		return err
	}
	switch errLimited.Scope {
	case settings.ScopeOwner:
		lggr.Infow("Per owner workflow count limit reached", "err", err)
		wfMetrics.IncrementWorkflowLimitPerOwnerCounter(ctx)
		return types.ErrPerOwnerWorkflowCountLimitReached
	case settings.ScopeGlobal:
		lggr.Infow("Global workflow count limit reached", "err", err)
		wfMetrics.IncrementWorkflowLimitGlobalCounter(ctx)
		return types.ErrGlobalWorkflowCountLimitReached
	default:
		lggr.Errorw("Workflow count limit reached for unexpected scope", "scope", errLimited.Scope, "err", err)
		return err
	}
}

// freeWorkflowLimit expects ctx to carry the workflow's CRE: the limit is keyed on it.
func (c *coordinator) freeWorkflowLimit(ctx context.Context, lggr logger.Logger) {
	if err := c.workflowLimits.Free(ctx, 1); err != nil {
		lggr.Errorw("Failed to free workflow count limit", "err", err)
	}
}

// drained returns a channel that is closed once the readers, the admitter and
// every execution have returned. After that, nothing can still ACK, so the
// handles can be dropped.
func (cw *coordinatedWorkflow) drained() chan struct{} {
	drained := make(chan struct{})
	// Exits with the executions; outlives this waiter only on a timeout.
	go func() {
		cw.readers.Wait()
		cw.executions.Wait()
		close(drained)
	}()
	return drained
}

// dropQueued empties the queue, recording each event left on it as dropped
// because the registration was unregistered. Once drained, the readers and the
// admitter have returned, so this sees every event left. After a drain timeout
// or coordinator shutdown they may still be running: an event the admitter takes
// is counted by the admitter instead, but one a reader enqueues after this
// returns is discarded by Close uncounted.
func (cw *coordinatedWorkflow) dropQueued(ctx context.Context) {
	dropped := 0
	for {
		event, err := cw.queue.Get(ctx)
		if err != nil {
			break
		}
		dropped++
		tm := cw.metrics.With(platform.KeyTriggerID, event.TriggerCapID)
		tm.IncrementTriggerEventDequeueDroppedCounter(ctx)
		tm.IncrementTriggerEventDroppedTotal(ctx, monitoring.TriggerDropReasonUnregistered)
	}
	if dropped > 0 {
		cw.lggr.Warnw("Dropped trigger events still queued at unregistration", "count", dropped)
	}
}

// workflowRegistry guards the workflowID -> triggers map so coordinator
// methods never handle the mutex directly.
type workflowRegistry struct {
	mu        sync.Mutex
	workflows map[string]*coordinatedWorkflow // workflowID (hex) -> state
}

func newWorkflowRegistry() *workflowRegistry {
	return &workflowRegistry{workflows: make(map[string]*coordinatedWorkflow)}
}

func (r *workflowRegistry) get(workflowID string) (*coordinatedWorkflow, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cw, ok := r.workflows[workflowID]
	return cw, ok
}

func (r *workflowRegistry) set(workflowID string, cw *coordinatedWorkflow) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.workflows[workflowID] = cw
}

// deleteIf removes workflowID only if it still maps to cw: the workflow may
// have been re-registered while draining, and that state is not ours to drop.
func (r *workflowRegistry) deleteIf(workflowID string, cw *coordinatedWorkflow) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.workflows[workflowID] == cw {
		delete(r.workflows, workflowID)
	}
}

// pending returns the workflows whose capability-side unregistration has not
// completed yet.
func (r *workflowRegistry) pending() map[string]*coordinatedWorkflow {
	r.mu.Lock()
	defer r.mu.Unlock()
	pending := make(map[string]*coordinatedWorkflow, len(r.workflows))
	for workflowID, cw := range r.workflows {
		if !cw.unregistered.Load() {
			pending[workflowID] = cw
		}
	}
	return pending
}

// all returns every currently registered workflow, a snapshot taken under the lock.
func (r *workflowRegistry) all() []*coordinatedWorkflow {
	r.mu.Lock()
	defer r.mu.Unlock()
	all := make([]*coordinatedWorkflow, 0, len(r.workflows))
	for _, cw := range r.workflows {
		all = append(all, cw)
	}
	return all
}

// inWindow reports whether at is inside window. Outside the window is not an error. An error is a failed read.
func inWindow(ctx context.Context, window limits.RangeLimiter[commonconfig.Timestamp], at commonconfig.Timestamp) (bool, error) {
	if err := window.Check(ctx, at); err != nil {
		if _, outside := errors.AsType[limits.ErrorRangeLimited[commonconfig.Timestamp]](err); outside {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
