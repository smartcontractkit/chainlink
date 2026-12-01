package triggers

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
)

const testDedupLifetime = 10 * time.Minute

func newTestConsensusDispatchDedup() (*consensusDispatchDedup, *clockwork.FakeClock) {
	clock := clockwork.NewFakeClock()
	return newConsensusDispatchDedup(clock, func(context.Context) time.Duration { return testDedupLifetime }), clock
}

func dedupEvent(id string) CoordinatedEvent {
	return CoordinatedEvent{WorkflowID: validWorkflowID, TriggerIndex: 0, Event: capabilities.TriggerResponse{Event: capabilities.TriggerEvent{ID: id}}}
}

func TestConsensusDispatchDedup_FirstOnly(t *testing.T) {
	t.Parallel()
	d, _ := newTestConsensusDispatchDedup()
	event := dedupEvent("evt-1")

	assert.True(t, d.first(t.Context(), event))
	for range 3 {
		assert.False(t, d.first(t.Context(), event))
	}
	assert.True(t, d.first(t.Context(), dedupEvent("evt-2")), "another event is counted on its own")

	other := event
	other.TriggerIndex = 1
	assert.True(t, d.first(t.Context(), other), "the same event ID on another trigger is another event")
}

// TestConsensusDispatchDedup_Lifetime asserts an event is remembered across a rotation of the maps, and forgotten
// once it is more than two lifetimes old.
func TestConsensusDispatchDedup_Lifetime(t *testing.T) {
	t.Parallel()
	d, clock := newTestConsensusDispatchDedup()
	require.True(t, d.first(t.Context(), dedupEvent("early")))

	// Added just before the maps rotate.
	clock.Advance(testDedupLifetime - time.Second)
	require.True(t, d.first(t.Context(), dedupEvent("late")))

	// The maps rotate here, and both events move to the previous map.
	clock.Advance(testDedupLifetime - time.Second)
	assert.False(t, d.first(t.Context(), dedupEvent("late")), "an event within its lifetime is remembered")
	assert.False(t, d.first(t.Context(), dedupEvent("early")), "an event is kept for up to two lifetimes")

	// The maps rotate again, and the previous map is dropped.
	clock.Advance(testDedupLifetime)
	assert.True(t, d.first(t.Context(), dedupEvent("late")), "an event past its lifetime is forgotten")

	clock.Advance(2 * testDedupLifetime)
	assert.True(t, d.first(t.Context(), dedupEvent("new")))
	assert.Equal(t, 1, d.len(), "after two idle lifetimes nothing old is kept")
}

func TestConsensusDispatchDedup_Full(t *testing.T) {
	t.Parallel()
	d, _ := newTestConsensusDispatchDedup()
	for i := range maxConsensusDispatches {
		require.True(t, d.first(t.Context(), dedupEvent(strconv.Itoa(i))))
	}
	require.Equal(t, maxConsensusDispatches, d.len())

	for range 2 {
		assert.True(t, d.first(t.Context(), dedupEvent("overflow")), "past the cap an event is still counted, though not remembered")
	}
	assert.Equal(t, maxConsensusDispatches, d.len())
}
