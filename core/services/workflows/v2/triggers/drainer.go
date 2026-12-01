package triggers

import (
	"context"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/cresettings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/monitoring"
)

// _buffer is the observed batch buffer; a full channel drops observed batches
const _buffer = 1

// minDrainInterval is the shortest wait between drains. Shorter configured intervals are raised to it.
const minDrainInterval = 200 * time.Millisecond

// consumerStartupGrace is how long after the drainer starts that consensus-routed events may wait with no consumer
// before it alerts. The consensus queue plugin is launched from the capabilities registry and needs its first OCR
// round before it reads the queue, so a node that just started has no consumer for a while.
// TODO(CRE-7462): set from a staging measurement of the time to the plugin's first read.
const consumerStartupGrace = 5 * time.Minute

// drainerHooks are the drainer's lifecycle hooks.
// Unset hooks default to no-ops, so the drainer never nil-checks.
type drainerHooks struct {
	// OnObservedEvents receives each non-empty batch the drainer observes. It
	// is fired asynchronously on a dedicated worker goroutine and never blocks
	// the drain loop.
	// Batches are dropped rather than blocking. It should honor ctx, which is
	// cancelled when the drainer is closed; Close waits for an in-flight call to return, and a
	// batch still buffered at that point is discarded.
	OnObservedEvents func(ctx context.Context, events []CoordinatedEvent)
}

// set all to non-nil so the drainer doesn't have to check before each call
func (h *drainerHooks) setDefaultHooks() {
	if h.OnObservedEvents == nil {
		h.OnObservedEvents = func(context.Context, []CoordinatedEvent) {}
	}
}

// drainer is a consumer of the Queue; on each tick it observes the queue.  Events
// may be handled by defining an OnObservedEvents hook.  The handler runs async
// to the drain loop.
//
// drainer exists to be simple.  Do not attempt to overload OnObservedEvents and
// ensure that hook definitions respect the passed context.
type drainer struct {
	services.Service
	eng *services.Engine

	queue    Queue
	interval limits.BoundLimiter[time.Duration]
	clock    clockwork.Clock
	hooks    drainerHooks

	// consumed and grace are set only for the central queue's drainer. See NewCentralQueueDrainer.
	consumed ConsumedQueue
	grace    func(context.Context) (time.Duration, error)
	// startedAt is when the drainer started, for consumerStartupGrace.
	startedAt time.Time

	// observed batches awaiting OnObservedEvents
	batches chan []CoordinatedEvent
	metrics *monitoring.TriggerDrainerMetricLabeler
	lggr    logger.Logger
}

// NewDrainer returns a drainer that calls queue.Drain every interval. The interval is read again before
// every wait, so a settings change applies once the current wait ends. Values below 200ms are raised to
// 200ms, and a failed read uses the CentralTriggerQueueDrainInterval default. metrics must be non-nil.
func NewDrainer(queue Queue, interval limits.BoundLimiter[time.Duration], hooks drainerHooks, metrics *monitoring.TriggerDrainerMetricLabeler, clock clockwork.Clock, lggr logger.Logger) *drainer {
	hooks.setDefaultHooks()
	d := &drainer{
		queue:    queue,
		interval: interval,
		clock:    clock,
		hooks:    hooks,
		batches:  make(chan []CoordinatedEvent, _buffer),
		metrics:  metrics,
		lggr:     logger.Named(lggr, "TriggerQueueDrainer"),
	}
	d.Service, d.eng = services.Config{
		Name:  "TriggerQueueDrainer",
		Start: d.start,
	}.NewServiceEngine(d.lggr)
	return d
}

// ConsumedQueue is a Queue that reports when it was last read by a consumer other than the drainer, can drop
// the events that are past their deadline, and can drain only the events that are not consensus routed.
type ConsumedQueue interface {
	Queue
	// LastConsumed is when the queue was last read for consensus, or the zero time if never.
	LastConsumed() time.Time
	// DropExpired removes the events with a deadline before cutoff. It returns how many, and how many of those were
	// consensus routed.
	DropExpired(ctx context.Context, cutoff time.Time) (dropped, consensusRouted int)
	// DrainCopies removes and returns the events that are not consensus routed, and keeps the rest.
	DrainCopies(ctx context.Context) ([]CoordinatedEvent, error)
	// PendingConsensus describes the consensus-routed events still queued.
	PendingConsensus() ConsensusBacklog
}

// ConsensusBacklog describes the consensus-routed events in the central queue.
type ConsensusBacklog struct {
	// Count is how many there are.
	Count int
	// OldestObservedAt is when the oldest of them was observed. It is zero if Count is zero.
	OldestObservedAt time.Time
	// WorkflowIDs are the workflows they belong to, sorted, without repeats.
	WorkflowIDs []string
}

// minConsumerWindow is the least time since the queue was last consumed for a consumer to count as active.
const minConsumerWindow = 30 * time.Second

// consumerWindow is how recently the queue must have been read for a consumer to count as active: three drain
// intervals, so that a missed round does not hand the events to the drainer, and at least minConsumerWindow.
func consumerWindow(interval time.Duration) time.Duration {
	return max(minConsumerWindow, 3*interval)
}

// NewCentralQueueDrainer returns the temporary drainer of the central queue. Drained events are discarded after
// one debug line per workflow per batch, which lets smoke tests see that shadow mode reached the queue.
//
// While something else is consuming the queue (the consensus queue plugin reads it every round), the drainer leaves
// the events alone, as draining them would race the consumer for each event. It then only drops those past their
// deadline plus the grace period, which the consumer would never take. When the consumer goes quiet, it drains the
// shadow copies again. Consensus-routed events are never drained, because nothing else would run them. They stay for
// the plugin until they expire, and an expired one is counted as lost.
//
// Once consumerStartupGrace has passed since it started, every drain that finds consensus-routed events with no
// consumer logs an error and records their count on the unconsumed consensus events gauge. The gauge is zero
// otherwise. So a node whose consensus queue plugin is missing or stuck alerts within one drain interval.
func NewCentralQueueDrainer(queue ConsumedQueue, grace func(context.Context) (time.Duration, error), interval limits.BoundLimiter[time.Duration], metrics *monitoring.TriggerDrainerMetricLabeler, clock clockwork.Clock, lggr logger.Logger) *drainer {
	hookLggr := logger.Named(lggr, "TriggerQueueDrainer")
	hooks := drainerHooks{OnObservedEvents: func(_ context.Context, events []CoordinatedEvent) {
		logDrainedEvents(hookLggr, events)
	}}
	d := NewDrainer(queue, interval, hooks, metrics, clock, lggr)
	d.consumed, d.grace = queue, grace
	return d
}

// start launches the hook worker and the drain loop. Both run until the
// engine's context is cancelled, which happens when the service is closed;
// Close then waits for both goroutines to exit.
func (d *drainer) start(context.Context) error {
	d.startedAt = d.clock.Now()
	d.eng.Go(d.runHooks)
	d.eng.Go(d.run)
	return nil
}

// run drains the queue after each wait until ctx is cancelled. The interval is read before every wait, so a
// changed setting applies once the current wait ends.
func (d *drainer) run(ctx context.Context) {
	for {
		timer := d.clock.NewTimer(d.nextInterval(ctx))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.Chan():
		}
		d.drain(ctx)
	}
}

// nextInterval reads the interval, using the setting's default when the read fails and minDrainInterval when
// the value is shorter.
func (d *drainer) nextInterval(ctx context.Context) time.Duration {
	interval, err := d.interval.Limit(ctx)
	if err != nil {
		d.lggr.Warnw("Failed to read the drain interval, using the default", "err", err)
		interval = cresettings.Default.CentralTriggerQueueDrainInterval.DefaultValue
	}
	return max(interval, minDrainInterval)
}

// runHooks delivers queued batches to OnObservedEvents until ctx is cancelled.
func (d *drainer) runHooks(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case events := <-d.batches:
			start := time.Now()
			d.hooks.OnObservedEvents(ctx, events)
			d.metrics.RecordHookDurationSeconds(ctx, time.Since(start).Seconds())
		}
	}
}

// drain empties the queue once and hands the returned events to the hook
// worker without blocking. A Drain error is logged and does not stop the
// loop. The hook is not called for an empty batch.
func (d *drainer) drain(ctx context.Context) {
	active := d.consumerActive(ctx)
	if d.consumed != nil {
		defer d.reportUnconsumed(ctx, active)
	}
	if active {
		d.dropExpired(ctx)
		return
	}
	var (
		events []CoordinatedEvent
		err    error
	)
	if d.consumed != nil {
		// Copies first, so the expiry below only sees the consensus-routed events left behind.
		events, err = d.consumed.DrainCopies(ctx)
		d.dropExpired(ctx)
	} else {
		events, err = d.queue.Drain(ctx)
	}
	if err != nil {
		d.lggr.Errorw("Failed to observe trigger queue", "err", err)
		return
	}
	if len(events) == 0 {
		return
	}
	d.lggr.Debugw("Observed trigger events", "count", len(events))
	select {
	case d.batches <- events:
	default:
		// drop this batch rather than block the drain loop
		d.metrics.IncrementDroppedEventsCounter(ctx, monitoring.TriggerDrainerDropReasonHookBusy, len(events))
		d.lggr.Debugw("Events handler is blocked, dropping the batch", "count", len(events))
	}
}

// consumerActive reports whether something else has read the queue recently enough to be taking its events.
func (d *drainer) consumerActive(ctx context.Context) bool {
	if d.consumed == nil {
		return false
	}
	last := d.consumed.LastConsumed()
	return !last.IsZero() && d.clock.Since(last) <= consumerWindow(d.nextInterval(ctx))
}

// reportUnconsumed records how many consensus-routed events wait with no consumer, and logs an error if any do. It
// reports zero while a consumer is active and during consumerStartupGrace, when the plugin may not have started yet.
func (d *drainer) reportUnconsumed(ctx context.Context, consumerActive bool) {
	if consumerActive || d.clock.Since(d.startedAt) < consumerStartupGrace {
		d.metrics.RecordUnconsumedConsensusEvents(ctx, 0)
		return
	}
	backlog := d.consumed.PendingConsensus()
	d.metrics.RecordUnconsumedConsensusEvents(ctx, backlog.Count)
	if backlog.Count == 0 {
		return
	}
	d.lggr.Errorw("Consensus trigger events are waiting and nothing reads the central queue. Is the consensus queue plugin running?",
		"count", backlog.Count, "oldestAge", d.clock.Since(backlog.OldestObservedAt), "workflowIDs", backlog.WorkflowIDs)
}

// dropExpired drops the events that are past their deadline and the grace period. Consensus-routed events among them
// had no other path to run, so they are counted as lost.
func (d *drainer) dropExpired(ctx context.Context) {
	grace, err := d.grace(ctx)
	if err != nil {
		d.lggr.Warnw("Failed to read the expiration grace period, using the default", "grace", grace, "err", err)
	}
	dropped, consensusRouted := d.consumed.DropExpired(ctx, d.clock.Now().Add(-max(0, grace)))
	if consensusRouted > 0 {
		d.metrics.IncrementDroppedEventsCounter(ctx, monitoring.TriggerDrainerDropReasonExpiredUnconsumed, consensusRouted)
		d.lggr.Errorw("Dropped consensus trigger events that expired before the consensus queue plugin started them",
			"count", consensusRouted)
	}
	if copies := dropped - consensusRouted; copies > 0 {
		d.lggr.Debugw("Dropped expired trigger events nothing took", "count", copies)
	}
}

// logDrainedEvents logs how many events each workflow had in one drained batch.
func logDrainedEvents(lggr logger.Logger, events []CoordinatedEvent) {
	counts := map[string]int{}
	for _, e := range events {
		counts[e.WorkflowID]++
	}
	for workflowID, n := range counts {
		lggr.Debugw("Drained shadow trigger events", "workflowID", workflowID, "count", n)
	}
}
