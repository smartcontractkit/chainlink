package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/scheduler/state"
)

func TestLocalBackend_SubmitWaitsForRound(t *testing.T) {
	lggr := logger.Test(t)
	clock := clockwork.NewFakeClock()
	lb := NewLocalBackend(lggr, clock, time.Second, DefaultStateConfig()).(*localBackend)
	require.NoError(t, lb.Start(t.Context()))
	defer func() { _ = lb.Close() }()

	s := &state.Schedule{ID: "a", Owner: "o", Name: "w", Org: "org", Callback: "tick", Kind: state.OneTime, Start: clock.Now()}

	type submitOut struct {
		res state.Result
		err error
	}
	done := make(chan submitOut, 1)
	go func() {
		res, err := lb.Submit(context.Background(), state.Request{ID: "a", Kind: state.Create, Schedule: s})
		done <- submitOut{res, err}
	}()

	// Wait for the round ticker and the queued request. No round has run yet,
	// so Submit is still blocked.
	require.NoError(t, clock.BlockUntilContext(t.Context(), 1))
	require.Eventually(t, func() bool {
		lb.mu.Lock()
		defer lb.mu.Unlock()
		return len(lb.pending) == 1
	}, 5*time.Second, 10*time.Millisecond)
	select {
	case <-done:
		t.Fatal("Submit returned before a round ran")
	default:
	}

	clock.Advance(time.Second)

	select {
	case out := <-done:
		require.NoError(t, out.err)
		assert.Equal(t, state.Accepted, out.res.Code)
	case <-time.After(5 * time.Second):
		t.Fatal("Submit did not return after the round")
	}
}

func TestLocalBackend_SubmitContextCancelled(t *testing.T) {
	lggr := logger.Test(t)
	clock := clockwork.NewFakeClock()
	lb := NewLocalBackend(lggr, clock, time.Second, DefaultStateConfig()).(*localBackend)
	require.NoError(t, lb.Start(t.Context()))
	defer func() { _ = lb.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := lb.Submit(ctx, state.Request{ID: "a", Kind: state.Cancel})
		done <- err
	}()

	cancel()
	select {
	case err := <-done:
		assert.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("Submit did not return after its context ended")
	}
}
