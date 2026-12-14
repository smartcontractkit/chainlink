package triggers

import (
	"context"
	"sync"
	"time"

	"github.com/jonboulle/clockwork"
)

// maxConsensusDispatches caps the events consensusDispatchDedup remembers. Past it, a new event is still reported as
// first but not remembered, so a repeat of it is reported again.
const maxConsensusDispatches = 100_000

// consensusDispatchKey identifies an event on the consensus path.
type consensusDispatchKey struct {
	workflowID   string
	triggerIndex int
	eventID      string
}

// consensusDispatchDedup is only used for metrics. It tells the first StartExecution call for an event from the
// repeats, so the consensus path is counted and timed once per event, like the other paths.
//
// The plugin starts every event more than once on purpose. It starts the events of round N from Committed(N), and
// again from the next Observation, as Committed is not guaranteed. A failed round runs that Observation again, so
// repeats can come for as long as an event can be held. An event is remembered at least that long.
//
// Events are kept in two maps. When the current map is older than the lifetime, it becomes the previous one and the
// old previous one is dropped. So an event is kept between one and two lifetimes, with no scan of the maps.
type consensusDispatchDedup struct {
	clock clockwork.Clock
	// lifetime is how long an event can be held, after which it can no longer be started.
	lifetime func(context.Context) time.Duration

	mu       sync.Mutex
	current  map[consensusDispatchKey]struct{}
	previous map[consensusDispatchKey]struct{}
	// rotatedAt is when current was created. window is the lifetime read then.
	rotatedAt time.Time
	window    time.Duration
}

func newConsensusDispatchDedup(clock clockwork.Clock, lifetime func(context.Context) time.Duration) *consensusDispatchDedup {
	return &consensusDispatchDedup{clock: clock, lifetime: lifetime}
}

// first reports whether this is the first StartExecution call for event that it has seen.
func (d *consensusDispatchDedup) first(ctx context.Context, event CoordinatedEvent) bool {
	key := consensusDispatchKey{workflowID: event.WorkflowID, triggerIndex: event.TriggerIndex, eventID: event.Event.Event.ID}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.rotate(ctx)
	if _, ok := d.current[key]; ok {
		return false
	}
	if _, ok := d.previous[key]; ok {
		return false
	}
	if len(d.current)+len(d.previous) < maxConsensusDispatches {
		d.current[key] = struct{}{}
	}
	return true
}

// rotate drops the previous map once the current one is older than the window. Must be called with mu held.
func (d *consensusDispatchDedup) rotate(ctx context.Context) {
	now := d.clock.Now()
	age := now.Sub(d.rotatedAt)
	if d.current != nil && age < d.window {
		return
	}
	switch {
	case d.current == nil || age >= 2*d.window:
		// Nothing yet, or both maps are older than the lifetime.
		d.previous = nil
	default:
		d.previous = d.current
	}
	d.current = map[consensusDispatchKey]struct{}{}
	d.rotatedAt = now
	d.window = d.lifetime(ctx)
}

// len returns how many events are remembered.
func (d *consensusDispatchDedup) len() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.current) + len(d.previous)
}
