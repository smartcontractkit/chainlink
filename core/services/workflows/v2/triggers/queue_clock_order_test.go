package triggers

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/pb"
)

// TestQueue_SortedMatchesValidatorOrder checks that the queue hands out events in the order a leader
// expects. A node builds its observation from Sorted. The leader's ValidateObservation rejects the whole
// observation with "events must be sorted" unless the events follow pb.ConsensusQueueEvent.CompareDeadline:
// the wall-clock deadline, then the timeless hash.
//
// A time.Time from time.Now() holds two clocks, the wall clock and the monotonic clock. Inside the node,
// time.Time.Compare uses the monotonic clock. The protobuf deadline the leader sees has only the wall clock.
// Events stamped at the same instant can be in a different order on the two clocks, or tie on the wall
// clock while their monotonic readings differ. Either way the queue's order and the leader's order differ.
//
// Each iteration plays one cron tick:
//  1. Release many goroutines at once. Each stamps its event with time.Now(), as ReadLoop does.
//  2. Put the events on a real CentralQueue.
//  3. Read them back with Sorted, as assembleEvents does, keeping the protobuf deadline and the hash.
//  4. Check the order with CompareDeadline, the same check ValidateObservation makes.
//
// The queue, the protobuf conversion, the clocks and CompareDeadline are real. Only the capacity limit,
// the metrics and the logger are test doubles.
func TestQueue_SortedMatchesValidatorOrder(t *testing.T) {
	const (
		eventsPerTick = 593 // cron workflows firing on the same schedule
		ticks         = 200
		queueTimeout  = 10 * time.Minute
	)

	var badTicks int
	var firstBad string
	for tick := range ticks {
		// A fresh queue per tick. The limit fits the whole tick, so no event is dropped as queue full.
		q := newTestCentralQueue(t, &fakeLimit{limit: eventsPerTick})

		// Step 1: every goroutine waits on release, then all stamp their event at the same instant.
		// Each event has its own workflow ID, so each has its own hash.
		events := make([]CoordinatedEvent, eventsPerTick)
		var release, done sync.WaitGroup
		release.Add(1)
		for i := range eventsPerTick {
			done.Add(1)
			go func() {
				defer done.Done()
				release.Wait()
				observed := time.Now() // the coordinator's clock is clockwork.NewRealClock()
				e := centralEvent(fmt.Sprintf("wf-%d", i), 0, fmt.Sprintf("tick-%d", tick))
				e.ObservedAt = observed
				e.Deadline = observed.Add(queueTimeout) // as in the coordinator's enqueue function
				events[i] = e
			}()
		}
		release.Done()
		done.Wait()

		// Step 2: the put order does not matter, Sorted orders the events again.
		putAll(t, q, events...)

		// Step 3: build the observation's events the way assembleEvents does. They keep the Sorted order,
		// the protobuf deadline and the timeless hash.
		var observed []*pb.ConsensusQueueEvent
		for hash, e := range q.Sorted(t.Context(), eventsPerTick, 0) {
			observed = append(observed, &pb.ConsensusQueueEvent{Deadline: e.Deadline, TimelessHash: hash})
		}
		require.Len(t, observed, eventsPerTick)

		// Step 4: the check ValidateObservation makes. A failure here is an observation a leader rejects.
		if !slices.IsSortedFunc(observed, (*pb.ConsensusQueueEvent).CompareDeadline) {
			badTicks++
			if firstBad == "" {
				firstBad = describeFirstInversion(observed)
			}
		}
	}

	t.Logf("ticks whose observation a leader would reject: %d of %d", badTicks, ticks)
	require.Zero(t, badTicks, "Sorted order differs from CompareDeadline order, first case: %s", firstBad)
}

// describeFirstInversion names the first adjacent pair that CompareDeadline puts the other way round.
func describeFirstInversion(events []*pb.ConsensusQueueEvent) string {
	for i := 1; i < len(events); i++ {
		a, b := events[i-1], events[i]
		if a.CompareDeadline(b) <= 0 {
			continue
		}
		da, db := a.Deadline.AsTime(), b.Deadline.AsTime()
		if da.Equal(db) {
			return fmt.Sprintf("positions %d and %d tie on the wall clock (%s), the queue kept monotonic order "+
				"but the validator orders ties by hash (%x > %x)", i-1, i, da.Format(time.RFC3339Nano), a.TimelessHash[:4], b.TimelessHash[:4])
		}
		return fmt.Sprintf("position %d has wall deadline %s, position %d has %s, which is %s earlier",
			i-1, da.Format(time.RFC3339Nano), i, db.Format(time.RFC3339Nano), da.Sub(db))
	}
	return "none"
}
