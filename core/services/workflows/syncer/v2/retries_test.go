package v2

import (
	"errors"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"

	eventsv2 "github.com/smartcontractkit/chainlink-protos/workflows/go/v2"
)

func Test_activationRetriesExhausted(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                 string
		retryCount           int
		maxActivationRetries int
		want                 bool
	}{
		{name: "disabled", retryCount: 100, maxActivationRetries: 0, want: false},
		{name: "below limit", retryCount: 2, maxActivationRetries: 3, want: false},
		{name: "at limit", retryCount: 3, maxActivationRetries: 3, want: true},
		{name: "above limit", retryCount: 5, maxActivationRetries: 3, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, activationRetriesExhausted(tt.retryCount, tt.maxActivationRetries))
		})
	}
}

func Test_retryBackoff(t *testing.T) {
	t.Parallel()
	require.Equal(t, 24*time.Second, retryBackoff(1, 12*time.Second, 5*time.Minute))
	require.Equal(t, 48*time.Second, retryBackoff(2, 12*time.Second, 5*time.Minute))
	require.Equal(t, 5*time.Minute, retryBackoff(20, 12*time.Second, 5*time.Minute))
}

func testActivateAction(id string, status uint8, cause EventCause) *action {
	return &action{
		source: "src",
		key:    attemptKey{kind: actionActivate, id: id, status: status},
		event:  Event{Name: WorkflowActivated, Cause: cause},
	}
}

func newTestTracker(maxActivationRetries int) (*retryTracker, *clockwork.FakeClock) {
	clock := clockwork.NewFakeClockAt(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	return newRetryTracker(clock, 12*time.Second, 5*time.Minute, maxActivationRetries), clock
}

func Test_retryTracker(t *testing.T) {
	t.Parallel()
	const source = "src"
	errBoom := errors.New("boom")

	t.Run("a failed action is held back until its backoff elapses, then retried", func(t *testing.T) {
		t.Parallel()
		rt, clock := newTestTracker(0)
		a := testActivateAction("a", 0, CauseUserChange)

		require.Len(t, rt.Admit([]*action{a}).Run, 1)
		out := rt.Record(a, errBoom)
		require.Equal(t, 1, out.Retries)
		require.Equal(t, clock.Now().Add(24*time.Second), out.NextAt)
		require.False(t, out.Abandoned)

		adm := rt.Admit([]*action{a})
		require.Empty(t, adm.Run)
		require.Len(t, adm.Backoff, 1)

		clock.Advance(25 * time.Second)
		require.Len(t, rt.Admit([]*action{a}).Run, 1)
	})

	t.Run("success clears the attempt", func(t *testing.T) {
		t.Parallel()
		rt, _ := newTestTracker(0)
		a := testActivateAction("a", 0, CauseUserChange)
		rt.Record(a, errBoom)
		rt.Record(a, nil)
		require.Len(t, rt.Admit([]*action{a}).Run, 1)
		require.Equal(t, 1, rt.Record(a, errBoom).Retries)
	})

	t.Run("a changed key resets the retry count", func(t *testing.T) {
		t.Parallel()
		rt, _ := newTestTracker(0)
		rt.Record(testActivateAction("a", 0, CauseUserChange), errBoom)
		rt.Record(testActivateAction("a", 0, CauseUserChange), errBoom)

		changed := testActivateAction("a", 1, CauseUserChange)
		require.Len(t, rt.Admit([]*action{changed}).Run, 1)
		require.Equal(t, 1, rt.Record(changed, errBoom).Retries)
	})

	t.Run("a retried activation keeps its original cause", func(t *testing.T) {
		t.Parallel()
		rt, clock := newTestTracker(0)
		first := testActivateAction("a", 0, CauseUserChange)
		rt.Record(first, errBoom)
		clock.Advance(time.Hour)

		again := testActivateAction("a", 0, CauseReassigned)
		adm := rt.Admit([]*action{again})
		require.Len(t, adm.Run, 1)
		require.Equal(t, CauseUserChange, adm.Run[0].event.Cause)
	})

	t.Run("a retried delete takes the cause computed this tick", func(t *testing.T) {
		t.Parallel()
		rt, clock := newTestTracker(0)
		del := func(c EventCause) *action {
			return &action{source: "src", key: attemptKey{kind: actionDelete, id: "a"}, event: Event{Name: WorkflowDeleted, Cause: c}}
		}
		rt.Record(del(CauseUserChange), errBoom)
		clock.Advance(time.Hour)

		adm := rt.Admit([]*action{del(CauseReassigned)})
		require.Len(t, adm.Run, 1)
		require.Equal(t, CauseReassigned, adm.Run[0].event.Cause)
	})

	t.Run("a non-retryable activation error abandons immediately and stays skipped", func(t *testing.T) {
		t.Parallel()
		rt, _ := newTestTracker(0)
		a := testActivateAction("a", 0, CauseUserChange)
		out := rt.Record(a, nonRetryable(errBoom))
		require.True(t, out.Abandoned)
		require.Equal(t, eventsv2.ActivationAbandonReason_ACTIVATION_ABANDON_REASON_NON_RETRYABLE, out.Reason)

		adm := rt.Admit([]*action{a})
		require.Empty(t, adm.Run)
		require.Empty(t, adm.Backoff)
	})

	t.Run("an activation is abandoned once it exhausts its retries", func(t *testing.T) {
		t.Parallel()
		rt, _ := newTestTracker(2)
		a := testActivateAction("a", 0, CauseUserChange)
		require.False(t, rt.Record(a, errBoom).Abandoned)
		out := rt.Record(a, errBoom)
		require.True(t, out.Abandoned)
		require.Equal(t, eventsv2.ActivationAbandonReason_ACTIVATION_ABANDON_REASON_RETRY_LIMIT_EXCEEDED, out.Reason)
		require.Empty(t, rt.Admit([]*action{a}).Run)
	})

	t.Run("deletes and pauses are retried indefinitely", func(t *testing.T) {
		t.Parallel()
		rt, _ := newTestTracker(1)
		del := &action{source: "src", key: attemptKey{kind: actionDelete, id: "a"}, event: Event{Name: WorkflowDeleted}}
		for range 5 {
			require.False(t, rt.Record(del, errBoom).Abandoned)
		}
	})

	t.Run("sweep forgets workflows the plan no longer asks for, including abandoned ones", func(t *testing.T) {
		t.Parallel()
		rt, _ := newTestTracker(0)
		a := testActivateAction("a", 0, CauseUserChange)
		b := testActivateAction("b", 0, CauseUserChange)
		rt.Record(a, nonRetryable(errBoom))
		rt.Record(b, errBoom)

		rt.Sweep(map[string]struct{}{source: {}}, []*action{b})

		require.Len(t, rt.Admit([]*action{a}).Run, 1, "a starts from a clean slate")
		require.Empty(t, rt.Admit([]*action{b}).Run, "b is still in backoff")
	})

	t.Run("attempts are tracked per source", func(t *testing.T) {
		t.Parallel()
		rt, _ := newTestTracker(0)
		a := testActivateAction("a", 0, CauseUserChange)
		other := testActivateAction("a", 0, CauseUserChange)
		other.source = "other"
		rt.Record(a, nonRetryable(errBoom))
		require.Len(t, rt.Admit([]*action{other}).Run, 1)
	})

	t.Run("sweep leaves sources that were not planned this tick untouched", func(t *testing.T) {
		t.Parallel()
		rt, _ := newTestTracker(0)
		a := testActivateAction("a", 0, CauseUserChange)
		rt.Record(a, nonRetryable(errBoom))

		rt.Sweep(map[string]struct{}{"other": {}}, nil)

		require.Empty(t, rt.Admit([]*action{a}).Run, "the failing source keeps its abandoned state")
	})
}
