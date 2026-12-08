package triggers

import (
	"context"
	"crypto/sha256"
	"errors"
	"iter"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/pb"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/metrics"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink-common/pkg/workflows"
	"github.com/smartcontractkit/chainlink/v2/core/platform"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/monitoring"
)

// testDrainerMetrics returns a labeler backed by a ManualReader so emitted
// values can be read back.
func testDrainerMetrics(t *testing.T) (*monitoring.TriggerDrainerMetricLabeler, *sdkmetric.ManualReader) {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	tm, err := monitoring.NewTriggerDrainerMetrics(mp.Meter("test"))
	require.NoError(t, err)
	return monitoring.NewTriggerDrainerMetricLabeler(metrics.NewLabeler(), tm), reader
}

// findMetric returns the named metric from the reader, or nil.
func findMetric(t *testing.T, reader *sdkmetric.ManualReader, name string) *metricdata.Metrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for i := range sm.Metrics {
			if sm.Metrics[i].Name == name {
				return &sm.Metrics[i]
			}
		}
	}
	return nil
}

// fakeQueue is a minimal Queue whose Observe pops a scripted sequence of
// results and counts calls. Once the script is exhausted it returns empty.
type fakeQueue struct {
	mu         sync.Mutex
	results    []*observeResult
	drainCalls int
}

func (q *fakeQueue) Sorted(_ context.Context, limit, _ int) iter.Seq2[[]byte, *pb.CoordinatedEvent] {
	q.mu.Lock()
	events := slices.Clone(q.results[0].events)
	q.mu.Unlock()
	slices.SortFunc(events, func(a, b centralQueueEvent) int { return a.Compare(b) })
	return func(yield func([]byte, *pb.CoordinatedEvent) bool) {
		var count int
		for _, cqe := range events[:min(limit, len(events))] {
			if count++; count > limit {
				return
			}
			if !yield(cqe.timelessHash, cqe.pb) {
				return
			}
		}
	}
}

// never consumed by anything else
func (q *fakeQueue) LastConsumed() time.Time { return time.Time{} }

func (q *fakeQueue) DropExpired(context.Context, time.Time) (int, int) { return 0, 0 }

// PendingConsensus is empty: the scripted events are never consensus routed.
func (q *fakeQueue) PendingConsensus() ConsensusBacklog { return ConsensusBacklog{} }

// DrainCopies is Drain: the scripted events are never consensus routed.
func (q *fakeQueue) DrainCopies(ctx context.Context) ([]CoordinatedEvent, error) { return q.Drain(ctx) }

func (q *fakeQueue) Remove(ctx context.Context, execIDs iter.Seq[string]) (removed int) {
	execIDSet := map[string]struct{}{}
	for execID := range execIDs {
		execIDSet[execID] = struct{}{}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, r := range q.results {
		r.events = slices.DeleteFunc(r.events, func(e centralQueueEvent) bool {
			_, ok := execIDSet[e.executionID]
			if ok {
				removed++
			}
			return ok
		})
		// note: empty results remain
	}
	return removed
}

type observeResult struct {
	events []centralQueueEvent
	err    error
}

func (q *fakeQueue) Put(context.Context, CoordinatedEvent) error { return nil }

func (q *fakeQueue) Stats(context.Context) (Stats, error) { return Stats{}, nil }

func (q *fakeQueue) Drain(context.Context) ([]CoordinatedEvent, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.drainCalls++
	if len(q.results) == 0 {
		return nil, nil
	}
	r := q.results[0]
	q.results = q.results[1:]
	events := make([]CoordinatedEvent, len(r.events))
	for i, e := range r.events {
		events[i] = e.CoordinatedEvent
	}
	return events, r.err
}

func (q *fakeQueue) getDrainCalls() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.drainCalls
}

func (q *fakeQueue) remaining() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.results)
}

// batchOf returns a one-event batch tagged with id.
func batchOf(id string) []CoordinatedEvent { return []CoordinatedEvent{{WorkflowID: id}} }

func centralQueueEvents(t *testing.T, events []CoordinatedEvent) []centralQueueEvent {
	cqes := make([]centralQueueEvent, len(events))
	for i, e := range events {
		pbe := e.ToProto()
		cqes[i] = centralQueueEvent{
			CoordinatedEvent: e,
			pb:               pbe,
			timelessHash: func() []byte {
				b, err := pbe.MarshalTimeless()
				require.NoError(t, err)
				hash := sha256.Sum256(b)
				return hash[:]
			}(),
			executionID: func() string {
				execID, err := workflows.GenerateExecutionIDWithTriggerIndex(e.WorkflowID, e.Event.Event.ID, e.TriggerIndex)
				require.NoError(t, err)
				return execID
			}(),
		}
	}
	return cqes
}

// TestDrainer_Drain calls drain directly (no worker running), so the batches
// it hands off stay in the channel for inspection.
func TestDrainer_Drain(t *testing.T) {
	t.Parallel()

	// queued drains and returns the batches waiting for the hook worker, without
	// needing the worker to be running.
	queued := func(d *drainer) [][]CoordinatedEvent {
		var out [][]CoordinatedEvent
		for {
			select {
			case b := <-d.batches:
				out = append(out, b)
			default:
				return out
			}
		}
	}

	tests := []struct {
		name    string
		results []*observeResult // one per drain call
		want    [][]CoordinatedEvent
	}{
		{
			name:    "queues an observed batch",
			results: []*observeResult{{events: centralQueueEvents(t, batchOf("a"))}},
			want:    [][]CoordinatedEvent{batchOf("a")},
		},
		{
			name:    "empty observe queues nothing",
			results: []*observeResult{{}},
		},
		{
			name:    "observe error queues nothing, even with events",
			results: []*observeResult{{events: centralQueueEvents(t, batchOf("ignored")), err: errors.New("boom")}},
		},
		{
			name:    "full buffer drops the overflow and keeps the oldest",
			results: []*observeResult{{events: centralQueueEvents(t, batchOf("a"))}, {events: centralQueueEvents(t, batchOf("b"))}},
			want:    [][]CoordinatedEvent{batchOf("a")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			q := &fakeQueue{results: tt.results}
			var hookCalled atomic.Bool
			dm, _ := testDrainerMetrics(t)
			d := NewDrainer(q, limits.NewUpperBoundLimiter(time.Hour), drainerHooks{OnObservedEvents: func(context.Context, []CoordinatedEvent) {
				hookCalled.Store(true)
			}}, dm, clockwork.NewRealClock(), logger.Test(t))

			for range tt.results {
				d.drain(t.Context()) // must return even when the buffer is full
			}

			assert.Equal(t, len(tt.results), q.getDrainCalls(), "one Observe per drain")
			assert.Equal(t, tt.want, queued(d))
			assert.False(t, hookCalled.Load(), "drain never calls the hook itself; only the worker does")
		})
	}
}

// TestDrainer_DroppedEventsMetric overflows the buffer and checks the dropped
// events counter.
func TestDrainer_DroppedEventsMetric(t *testing.T) {
	t.Parallel()

	dm, reader := testDrainerMetrics(t)
	q := &fakeQueue{results: []*observeResult{
		{events: centralQueueEvents(t, batchOf("a"))},
		{events: append(centralQueueEvents(t, batchOf("b")), centralQueueEvents(t, batchOf("c"))...)}, // dropped: the buffer holds "a"
	}}
	d := NewDrainer(q, limits.NewUpperBoundLimiter(time.Hour), drainerHooks{}, dm, clockwork.NewRealClock(), logger.Test(t))
	d.drain(t.Context())
	d.drain(t.Context())

	m := findMetric(t, reader, "platform_engine_trigger_drainer_dropped_events_total")
	require.NotNil(t, m)
	sum, ok := m.Data.(metricdata.Sum[int64])
	require.True(t, ok)
	require.Len(t, sum.DataPoints, 1)
	assert.Equal(t, int64(2), sum.DataPoints[0].Value)
	reason, ok := sum.DataPoints[0].Attributes.Value(attribute.Key(platform.KeyTriggerDropReason))
	require.True(t, ok)
	assert.Equal(t, monitoring.TriggerDrainerDropReasonHookBusy, reason.AsString())
}

// TestDrainer_HookDurationMetric checks one histogram observation per hook call.
func TestDrainer_HookDurationMetric(t *testing.T) {
	t.Parallel()

	dm, reader := testDrainerMetrics(t)
	q := &fakeQueue{results: []*observeResult{{events: centralQueueEvents(t, batchOf("a"))}}}
	d := NewDrainer(q, limits.NewUpperBoundLimiter(minDrainInterval), drainerHooks{}, dm, clockwork.NewRealClock(), logger.Test(t))
	require.NoError(t, d.Start(t.Context()))
	t.Cleanup(func() { assert.NoError(t, d.Close()) })

	require.Eventually(t, func() bool {
		m := findMetric(t, reader, "platform_engine_trigger_drainer_hook_duration_seconds")
		if m == nil {
			return false
		}
		h, ok := m.Data.(metricdata.Histogram[float64])
		return ok && len(h.DataPoints) == 1 && h.DataPoints[0].Count == 1
	}, 5*time.Second, 5*time.Millisecond)
}

// TestDrainer_Running starts the drainer and checks what its hook receives.
func TestDrainer_Running(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		results []*observeResult
		want    []string // workflow IDs the hook should see
	}{
		{
			name:    "hook receives an observed batch",
			results: []*observeResult{{events: centralQueueEvents(t, batchOf("a"))}},
			want:    []string{"a"},
		},
		{
			name:    "loop survives an observe error",
			results: []*observeResult{{err: errors.New("boom")}, {events: centralQueueEvents(t, batchOf("a"))}},
			want:    []string{"a"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			q := &fakeQueue{results: tt.results}
			received := make(chan string, len(tt.results))
			dm, _ := testDrainerMetrics(t)
			d := NewDrainer(q, limits.NewUpperBoundLimiter(minDrainInterval), drainerHooks{OnObservedEvents: func(_ context.Context, events []CoordinatedEvent) {
				for _, e := range events {
					received <- e.WorkflowID
				}
			}}, dm, clockwork.NewRealClock(), logger.Test(t))

			require.NoError(t, d.Start(t.Context()))
			t.Cleanup(func() { assert.NoError(t, d.Close()) })

			var got []string
			for range tt.want {
				select {
				case id := <-received:
					got = append(got, id)
				case <-time.After(5 * time.Second):
					t.Fatalf("timed out; hook saw %v, want %v", got, tt.want)
				}
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestDrainer_BlockedHook uses a hook that blocks until its context is
// cancelled. It checks the drain loop is not stalled by the hook, and that
// Close cancels the hook and waits for it to return.
func TestDrainer_BlockedHook(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		batches      int
		maxHookCalls int // the batch the worker holds plus whatever fits in the buffer
	}{
		{name: "single batch", batches: 1, maxHookCalls: 1},
		{name: "overflow batches are dropped", batches: 10, maxHookCalls: _buffer + 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			results := make([]*observeResult, tt.batches)
			for i := range results {
				results[i] = &observeResult{events: centralQueueEvents(t, batchOf("x"))}
			}
			q := &fakeQueue{results: results}

			var once sync.Once
			entered := make(chan struct{})
			var inFlight, calls atomic.Int32
			dm, _ := testDrainerMetrics(t)
			d := NewDrainer(q, limits.NewUpperBoundLimiter(minDrainInterval), drainerHooks{OnObservedEvents: func(ctx context.Context, _ []CoordinatedEvent) {
				calls.Add(1)
				inFlight.Add(1)
				defer inFlight.Add(-1)
				once.Do(func() { close(entered) })
				<-ctx.Done()
			}}, dm, clockwork.NewRealClock(), logger.Test(t))

			require.NoError(t, d.Start(t.Context()))
			<-entered // the hook is now blocked

			// The loop keeps observing and drains the queue even though
			// the hook never returns.
			require.Eventually(t, func() bool { return q.remaining() == 0 },
				5*time.Second, 5*time.Millisecond)

			// unblock the hook by closing the drainer
			require.NoError(t, d.Close())
			assert.Zero(t, inFlight.Load(), "Close returned while the hook was still running")
			assert.LessOrEqual(t, int(calls.Load()), tt.maxHookCalls, "overflow batches must be dropped, not queued without bound")
		})
	}
}

// fakeInterval is a BoundLimiter[time.Duration] whose value and read error can change between calls.
type fakeInterval struct {
	mu    sync.Mutex
	value time.Duration
	err   error
}

func (f *fakeInterval) Limit(context.Context) (time.Duration, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.value, f.err
}

func (f *fakeInterval) Check(context.Context, time.Duration) error { return nil }
func (f *fakeInterval) Close() error                               { return nil }

func (f *fakeInterval) set(value time.Duration, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.value, f.err = value, err
}

// TestDrainer_IntervalReRead asserts the interval is read again before every wait. A change applies once the
// current wait ends. Values below 200ms, including zero and negative values, are raised to 200ms. A failed
// read uses the 500ms default.
func TestDrainer_IntervalReRead(t *testing.T) {
	t.Parallel()
	clock := clockwork.NewFakeClock()
	interval := &fakeInterval{value: 500 * time.Millisecond}
	q := &fakeQueue{}
	dm, _ := testDrainerMetrics(t)
	d := NewDrainer(q, interval, drainerHooks{}, dm, clock, logger.Test(t))
	require.NoError(t, d.Start(t.Context()))
	t.Cleanup(func() { assert.NoError(t, d.Close()) })

	// waiting returns once the drainer is waiting on the clock.
	waiting := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		require.NoError(t, clock.BlockUntilContext(ctx, 1), "the drainer is not waiting on the clock")
	}
	// drainsAfter asserts the next drain happens exactly when wait has passed.
	drainsAfter := func(wait time.Duration) {
		t.Helper()
		waiting()
		before := q.getDrainCalls()
		clock.Advance(wait - time.Millisecond)
		assert.Never(t, func() bool { return q.getDrainCalls() > before }, 50*time.Millisecond, 5*time.Millisecond,
			"drained before %s", wait)
		clock.Advance(time.Millisecond)
		require.Eventually(t, func() bool { return q.getDrainCalls() == before+1 }, 5*time.Second, 5*time.Millisecond,
			"no drain at %s", wait)
	}

	waiting()
	interval.set(time.Second, nil)
	drainsAfter(500 * time.Millisecond) // the wait already started keeps its 500ms
	drainsAfter(time.Second)

	waiting()
	interval.set(50*time.Millisecond, nil)
	drainsAfter(time.Second)
	drainsAfter(200 * time.Millisecond)

	waiting()
	interval.set(5*time.Second, assert.AnError)
	drainsAfter(200 * time.Millisecond)
	drainsAfter(500 * time.Millisecond)

	waiting()
	interval.set(0, nil)
	drainsAfter(500 * time.Millisecond)
	drainsAfter(200 * time.Millisecond)

	waiting()
	interval.set(-time.Second, nil)
	drainsAfter(200 * time.Millisecond)
	drainsAfter(200 * time.Millisecond)
}

// TestNewCentralQueueDrainer_LogsDrainedEvents asserts the central queue drainer logs one debug line per workflow in a
// drained batch, with that workflow's event count.
func TestNewCentralQueueDrainer_LogsDrainedEvents(t *testing.T) {
	t.Parallel()
	clock := clockwork.NewFakeClock()
	batch := append(append(batchOf("wf-a"), batchOf("wf-b")...), batchOf("wf-a")...)
	q := &fakeQueue{results: []*observeResult{{events: centralQueueEvents(t, batch)}}}
	dm, _ := testDrainerMetrics(t)
	lggr, logs := logger.TestObserved(t, zapcore.DebugLevel)
	grace := func(context.Context) (time.Duration, error) { return time.Minute, nil }
	d := NewCentralQueueDrainer(q, grace, limits.NewUpperBoundLimiter(minDrainInterval), dm, clock, lggr)
	require.NoError(t, d.Start(t.Context()))
	t.Cleanup(func() { assert.NoError(t, d.Close()) })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, clock.BlockUntilContext(ctx, 1), "the drainer is not waiting on the clock")
	clock.Advance(minDrainInterval)

	drained := func() []observer.LoggedEntry {
		return logs.FilterMessage("Drained shadow trigger events").All()
	}
	require.Eventually(t, func() bool { return len(drained()) == 2 }, 5*time.Second, 5*time.Millisecond)
	got := map[string]int64{}
	for _, entry := range drained() {
		fields := entry.ContextMap()
		workflowID, ok := fields["workflowID"].(string)
		require.True(t, ok, "workflowID field is %T", fields["workflowID"])
		count, ok := fields["count"].(int64)
		require.True(t, ok, "count field is %T", fields["count"])
		got[workflowID] = count
	}
	assert.Equal(t, map[string]int64{"wf-a": 2, "wf-b": 1}, got)
}

// While something else is consuming the central queue, the drainer leaves live events to it and only drops those
// that have expired. Once the consumer is quiet it drains everything again.
func TestCentralQueueDrainer_YieldsToAConsumer(t *testing.T) {
	t.Parallel()

	q := newTestCentralQueue(t, &fakeLimit{limit: 10})
	clock := clockwork.NewFakeClockAt(time.Now())
	grace := func(context.Context) (time.Duration, error) { return time.Minute, nil }
	dm, _ := testDrainerMetrics(t)
	var mu sync.Mutex
	var drained []string
	d := NewCentralQueueDrainer(q, grace, limits.NewUpperBoundLimiter(time.Second), dm, clock, logger.Test(t))
	d.hooks.OnObservedEvents = func(_ context.Context, events []CoordinatedEvent) {
		mu.Lock()
		defer mu.Unlock()
		drained = append(drained, eventIDs(events)...)
	}
	require.NoError(t, d.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, d.Close()) })

	put := func(id string, deadline time.Time) {
		e := centralEvent("wf-a", 0, id)
		e.Deadline = deadline
		require.NoError(t, q.Put(t.Context(), e))
	}
	depth := func() uint64 {
		stats, err := q.Stats(t.Context())
		require.NoError(t, err)
		return stats.DepthByWorkflow["wf-a"]
	}
	now := clock.Now()
	put("live", now.Add(time.Hour))
	put("expired", now.Add(-2*time.Minute)) // past its deadline by more than the grace period
	put("in-grace", now.Add(-30*time.Second))

	// no consumer yet: everything is drained
	d.drain(t.Context())
	assert.Zero(t, depth())
	handed := func() int { mu.Lock(); defer mu.Unlock(); return len(drained) }
	require.Eventually(t, func() bool { return handed() == 3 }, 5*time.Second, 5*time.Millisecond, "the hook is called on its own goroutine")

	// a consumer reads the queue
	put("live", now.Add(time.Hour))
	put("expired", now.Add(-2*time.Minute))
	put("in-grace", now.Add(-30*time.Second))
	for range q.Sorted(t.Context(), 10, 0) {
	}
	clock.Advance(0) // the consumer read at the real time of the test, which is the clock's start
	d.drain(t.Context())
	assert.Equal(t, uint64(2), depth(), "only the event past its deadline and the grace period was dropped, and the rest was not drained")

	// the consumer goes quiet for longer than the window
	clock.Advance(consumerWindow(time.Second) + time.Second)
	d.drain(t.Context())
	assert.Zero(t, depth(), "so the rest is drained")
	require.Eventually(t, func() bool { return handed() == 5 }, 5*time.Second, 5*time.Millisecond)
}

func TestConsumerWindow(t *testing.T) {
	t.Parallel()
	assert.Equal(t, minConsumerWindow, consumerWindow(time.Second), "at least the minimum")
	assert.Equal(t, 3*time.Minute, consumerWindow(time.Minute), "and otherwise three intervals")
}

// TestCentralQueueDrainer_KeepsConsensusEvents asserts that with no consumer the drainer hands the shadow copies to
// its hook but keeps consensus-routed events for the plugin. A consensus-routed event past its deadline and the grace
// period is dropped and counted as expired_unconsumed. A live one is never dropped.
func TestCentralQueueDrainer_KeepsConsensusEvents(t *testing.T) {
	t.Parallel()
	q := newTestCentralQueue(t, &fakeLimit{limit: 10})
	clock := clockwork.NewFakeClockAt(time.Now())
	grace := func(context.Context) (time.Duration, error) { return time.Minute, nil }
	dm, reader := testDrainerMetrics(t)
	d := NewCentralQueueDrainer(q, grace, limits.NewUpperBoundLimiter(time.Second), dm, clock, logger.Test(t))

	now := clock.Now()
	put := func(id string, deadline time.Time, routed bool) {
		e := centralEvent("wf-a", 0, id)
		e.Deadline, e.ConsensusRouted = deadline, routed
		require.NoError(t, q.Put(t.Context(), e))
	}
	put("copy", now.Add(time.Hour), false)
	put("routed-live", now.Add(time.Hour), true)
	put("routed-in-grace", now.Add(-30*time.Second), true)
	put("routed-expired", now.Add(-2*time.Minute), true)

	d.drain(t.Context())

	select {
	case batch := <-d.batches:
		assert.Equal(t, []string{"copy"}, eventIDs(batch), "only the shadow copy is handed to the hook")
	default:
		t.Fatal("no batch was handed to the hook")
	}
	remaining, err := q.Drain(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"routed-live", "routed-in-grace"}, eventIDs(remaining))

	m := findMetric(t, reader, "platform_engine_trigger_drainer_dropped_events_total")
	require.NotNil(t, m)
	sum, ok := m.Data.(metricdata.Sum[int64])
	require.True(t, ok, "dropped events is %T", m.Data)
	require.Len(t, sum.DataPoints, 1)
	reason, _ := sum.DataPoints[0].Attributes.Value(platform.KeyTriggerDropReason)
	assert.Equal(t, monitoring.TriggerDrainerDropReasonExpiredUnconsumed, reason.AsString())
	assert.Equal(t, int64(1), sum.DataPoints[0].Value)
}

// TestCentralQueueDrainer_AlertsWithNoConsumer asserts the unconsumed consensus events gauge and error log. They fire
// only for consensus-routed events, with no active consumer, after the startup grace period.
func TestCentralQueueDrainer_AlertsWithNoConsumer(t *testing.T) {
	t.Parallel()
	const alertMessage = "Consensus trigger events are waiting and nothing reads the central queue. Is the consensus queue plugin running?"
	tests := []struct {
		name         string
		sinceStart   time.Duration
		routed       bool
		consumerRead bool
		wantGauge    int64
	}{
		{name: "alerts after the startup grace period", sinceStart: consumerStartupGrace, routed: true, wantGauge: 1},
		{name: "quiet during the startup grace period", sinceStart: consumerStartupGrace - time.Second, routed: true},
		{name: "quiet while a consumer reads the queue", sinceStart: consumerStartupGrace, routed: true, consumerRead: true},
		{name: "quiet with only shadow copies", sinceStart: consumerStartupGrace},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			q := newTestCentralQueue(t, &fakeLimit{limit: 10})
			clock := clockwork.NewFakeClockAt(time.Now())
			grace := func(context.Context) (time.Duration, error) { return time.Minute, nil }
			dm, reader := testDrainerMetrics(t)
			lggr, logs := logger.TestObserved(t, zapcore.ErrorLevel)
			d := NewCentralQueueDrainer(q, grace, limits.NewUpperBoundLimiter(time.Second), dm, clock, lggr)
			d.startedAt = clock.Now().Add(-tt.sinceStart)

			e := centralEvent("wf-a", 0, "evt-1")
			e.Deadline, e.ConsensusRouted = clock.Now().Add(time.Hour), tt.routed
			require.NoError(t, q.Put(t.Context(), e))
			if tt.consumerRead {
				for range q.Sorted(t.Context(), 10, 0) {
				}
			}

			d.drain(t.Context())

			assert.Equal(t, tt.wantGauge, unconsumedGauge(t, reader))
			assert.Len(t, logs.FilterMessage(alertMessage).All(), int(tt.wantGauge))
		})
	}
}

// TestCentralQueueDrainer_AlertClears asserts the gauge drops back to zero once the plugin reads the queue again.
func TestCentralQueueDrainer_AlertClears(t *testing.T) {
	t.Parallel()
	q := newTestCentralQueue(t, &fakeLimit{limit: 10})
	clock := clockwork.NewFakeClockAt(time.Now())
	grace := func(context.Context) (time.Duration, error) { return time.Minute, nil }
	dm, reader := testDrainerMetrics(t)
	d := NewCentralQueueDrainer(q, grace, limits.NewUpperBoundLimiter(time.Second), dm, clock, logger.Test(t))
	d.startedAt = clock.Now().Add(-consumerStartupGrace)

	for _, id := range []string{"evt-1", "evt-2"} {
		e := centralEvent("wf-a", 0, id)
		e.Deadline, e.ConsensusRouted = clock.Now().Add(time.Hour), true
		require.NoError(t, q.Put(t.Context(), e))
	}
	d.drain(t.Context())
	assert.Equal(t, int64(2), unconsumedGauge(t, reader))

	for range q.Sorted(t.Context(), 10, 0) {
	}
	d.drain(t.Context())
	assert.Equal(t, int64(0), unconsumedGauge(t, reader))
}

// unconsumedGauge returns the last value of the unconsumed consensus events gauge, or zero if it was never recorded.
func unconsumedGauge(t *testing.T, reader *sdkmetric.ManualReader) int64 {
	t.Helper()
	m := findMetric(t, reader, "platform_engine_central_trigger_queue_unconsumed_consensus_events")
	if m == nil {
		return 0
	}
	gauge, ok := m.Data.(metricdata.Gauge[int64])
	require.True(t, ok, "unconsumed consensus events is %T", m.Data)
	require.Len(t, gauge.DataPoints, 1)
	return gauge.DataPoints[0].Value
}
