package state

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func testSchedule(id string) *Schedule {
	return &Schedule{
		ID:       id,
		Owner:    "owner",
		Name:     "workflow",
		Target:   "tick",
		Start:    t0,
		Interval: 30 * time.Second,
		NextFire: 1,
	}
}

func createReq(s *Schedule) Request {
	return Request{ID: s.ID, Kind: Create, Schedule: s}
}

// stopReq is a Cancel or Complete from the workflow that owns testSchedule.
func stopReq(id string, kind RequestKind) Request {
	return Request{ID: id, Kind: kind, Owner: "owner", Name: "workflow"}
}

func TestTransition_RecurringFiresEachRound(t *testing.T) {
	kv := NewMemoryKV()
	s := testSchedule("a")
	s.Start = t0.Add(30 * time.Second)

	out, err := Transition(kv, []Request{createReq(s)}, t0)
	require.NoError(t, err)
	require.Len(t, out.Results, 1)
	assert.True(t, out.Results[0].Accepted)
	assert.Empty(t, out.Firings)

	// Rounds at +30 s, +60 s, +90 s each fire the tick due at that time.
	for i, at := range []time.Time{t0.Add(30 * time.Second), t0.Add(60 * time.Second), t0.Add(90 * time.Second)} {
		out, err = Transition(kv, nil, at)
		require.NoError(t, err)
		require.Len(t, out.Firings, 1, "round at %s", at)
		assert.Equal(t, uint64(i+1), out.Firings[0].FireNumber)
		assert.Equal(t, at, out.Firings[0].Due)
	}

	stored, err := StoredSchedule(kv, "a")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, uint64(4), stored.NextFire)
}

func TestTransition_CreateTwiceSameID(t *testing.T) {
	t.Run("in one round", func(t *testing.T) {
		kv := NewMemoryKV()
		out, err := Transition(kv, []Request{createReq(testSchedule("a")), createReq(testSchedule("a"))}, t0)
		require.NoError(t, err)
		require.Len(t, out.Results, 2)
		assert.True(t, out.Results[0].Accepted)
		assert.True(t, out.Results[1].Accepted)

		// One schedule, one bucket entry.
		ids, err := BucketIDs(kv, t0)
		require.NoError(t, err)
		assert.Equal(t, []string{"a"}, ids)
	})

	t.Run("in two rounds", func(t *testing.T) {
		kv := NewMemoryKV()
		out, err := Transition(kv, []Request{createReq(testSchedule("a"))}, t0)
		require.NoError(t, err)
		assert.True(t, out.Results[0].Accepted)

		out, err = Transition(kv, []Request{createReq(testSchedule("a"))}, t0.Add(time.Minute))
		require.NoError(t, err)
		require.Len(t, out.Results, 1)
		assert.True(t, out.Results[0].Accepted)

		stored, err := StoredSchedule(kv, "a")
		require.NoError(t, err)
		require.NotNil(t, stored)
	})
}

func TestTransition_CompleteAndCancelInDueRound(t *testing.T) {
	for _, kind := range []RequestKind{Complete, Cancel} {
		t.Run(kind.String(), func(t *testing.T) {
			kv := NewMemoryKV()
			s := testSchedule("a")
			_, err := Transition(kv, []Request{createReq(s)}, t0.Add(-time.Minute))
			require.NoError(t, err)

			// The stop request lands in the same round as a due time. Requests
			// apply first, so there is no firing.
			out, err := Transition(kv, []Request{stopReq("a", kind)}, t0)
			require.NoError(t, err)
			require.Len(t, out.Results, 1)
			assert.True(t, out.Results[0].Accepted)
			assert.Empty(t, out.Firings)

			stored, err := StoredSchedule(kv, "a")
			require.NoError(t, err)
			assert.Nil(t, stored)

			// Later rounds do not fire either.
			out, err = Transition(kv, nil, t0.Add(time.Minute))
			require.NoError(t, err)
			assert.Empty(t, out.Firings)
		})
	}
}

func TestTransition_CancelCompleteUnknownID(t *testing.T) {
	for _, kind := range []RequestKind{Cancel, Complete} {
		t.Run(kind.String(), func(t *testing.T) {
			kv := NewMemoryKV()
			out, err := Transition(kv, []Request{stopReq("missing", kind)}, t0)
			require.NoError(t, err)
			require.Len(t, out.Results, 1)
			assert.False(t, out.Results[0].Accepted)
			assert.NotEmpty(t, out.Results[0].Reason)
		})
	}
}

func TestTransition_OneOff(t *testing.T) {
	kv := NewMemoryKV()
	s := testSchedule("a")
	s.Interval = 0

	_, err := Transition(kv, []Request{createReq(s)}, t0.Add(-time.Minute))
	require.NoError(t, err)

	out, err := Transition(kv, nil, t0)
	require.NoError(t, err)
	require.Len(t, out.Firings, 1)
	assert.Equal(t, uint64(1), out.Firings[0].FireNumber)
	assert.Equal(t, t0, out.Firings[0].Due)

	// The schedule is gone after its single firing.
	stored, err := StoredSchedule(kv, "a")
	require.NoError(t, err)
	assert.Nil(t, stored)

	out, err = Transition(kv, nil, t0.Add(time.Minute))
	require.NoError(t, err)
	assert.Empty(t, out.Firings)
}

func TestTransition_GapFiresLatestOnly(t *testing.T) {
	kv := NewMemoryKV()
	s := testSchedule("a")

	_, err := Transition(kv, []Request{createReq(s)}, t0.Add(-time.Minute))
	require.NoError(t, err)

	// A round after a 10-minute gap: the schedule fires once, at its latest due
	// time, and the fire number counts the skipped ticks.
	out, err := Transition(kv, nil, t0.Add(10*time.Minute))
	require.NoError(t, err)
	require.Len(t, out.Firings, 1)
	assert.Equal(t, uint64(21), out.Firings[0].FireNumber) // 10 minutes / 30 s = 20 intervals
	assert.Equal(t, t0.Add(10*time.Minute), out.Firings[0].Due)

	// The cursor catches up to the minute before now's minute.
	cursor, err := Cursor(kv)
	require.NoError(t, err)
	assert.Equal(t, t0.Add(10*time.Minute).Add(-time.Minute), cursor)

	stored, err := StoredSchedule(kv, "a")
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, uint64(22), stored.NextFire)
}

func TestTransition_StaleBucketIDsSkippedAndCleaned(t *testing.T) {
	kv := NewMemoryKV()
	s := testSchedule("a")

	_, err := Transition(kv, []Request{createReq(s)}, t0.Add(-time.Minute))
	require.NoError(t, err)

	// Cancel leaves the ID in its bucket.
	out, err := Transition(kv, []Request{stopReq("a", Cancel)}, t0.Add(-time.Second))
	require.NoError(t, err)
	assert.True(t, out.Results[0].Accepted)
	ids, err := BucketIDs(kv, t0)
	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, ids)

	// The round that processes the bucket skips the stale ID and cleans the
	// bucket up.
	out, err = Transition(kv, nil, t0)
	require.NoError(t, err)
	assert.Empty(t, out.Firings)
	ids, err = BucketIDs(kv, t0)
	require.NoError(t, err)
	assert.Empty(t, ids)
}

func TestTransition_Determinism(t *testing.T) {
	run := func() (*MemoryKV, []Outcome) {
		kv := NewMemoryKV()
		var outcomes []Outcome
		steps := []struct {
			reqs []Request
			now  time.Time
		}{
			{[]Request{createReq(testSchedule("a")), createReq(testSchedule("b"))}, t0.Add(-time.Minute)},
			{nil, t0},
			{[]Request{stopReq("a", Complete)}, t0.Add(30 * time.Second)},
			{nil, t0.Add(5 * time.Minute)},
		}
		for _, step := range steps {
			out, err := Transition(kv, step.reqs, step.now)
			require.NoError(t, err)
			outcomes = append(outcomes, out)
		}
		return kv, outcomes
	}

	kv1, out1 := run()
	kv2, out2 := run()

	assert.Equal(t, out1, out2)
	keys1, keys2 := kv1.Keys(), kv2.Keys()
	assert.ElementsMatch(t, keys1, keys2)
	for _, k := range keys1 {
		v1, err := kv1.Read([]byte(k))
		require.NoError(t, err)
		v2, err := kv2.Read([]byte(k))
		require.NoError(t, err)
		assert.Equal(t, v1, v2, "key %s", k)
	}
}

// A round reads two buckets when the cursor trails now's minute. A schedule
// that fires from the earlier bucket and moves to the later one must still be
// in the later bucket after the round.
func TestTransition_MoveIntoLaterBucketInSameRound(t *testing.T) {
	kv := NewMemoryKV()
	s := testSchedule("a")
	s.Start = t0.Add(50 * time.Second) // due 12:00:50, 12:01:20, 12:01:50

	_, err := Transition(kv, []Request{createReq(s)}, t0.Add(10*time.Second))
	require.NoError(t, err)

	// Reads buckets 12:00 and 12:01. Fire 1 moves the schedule to 12:01.
	out, err := Transition(kv, nil, t0.Add(65*time.Second))
	require.NoError(t, err)
	require.Len(t, out.Firings, 1)
	assert.Equal(t, uint64(1), out.Firings[0].FireNumber)

	ids, err := BucketIDs(kv, t0.Add(time.Minute))
	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, ids)

	out, err = Transition(kv, nil, t0.Add(85*time.Second))
	require.NoError(t, err)
	require.Len(t, out.Firings, 1)
	assert.Equal(t, uint64(2), out.Firings[0].FireNumber)
}

// A schedule whose first due time is in a minute the rounds already passed
// still fires, once, at its latest due time.
func TestTransition_StartBeforeFirstUnreadMinute(t *testing.T) {
	t.Run("behind the cursor", func(t *testing.T) {
		kv := NewMemoryKV()
		_, err := Transition(kv, nil, t0.Add(10*time.Minute)) // cursor is now 12:09
		require.NoError(t, err)

		s := testSchedule("a")
		s.Start = t0.Add(5 * time.Minute)
		out, err := Transition(kv, []Request{createReq(s)}, t0.Add(10*time.Minute+5*time.Second))
		require.NoError(t, err)
		require.Len(t, out.Firings, 1)
		assert.Equal(t, uint64(11), out.Firings[0].FireNumber) // due 12:10:00
		assert.Equal(t, t0.Add(10*time.Minute), out.Firings[0].Due)

		// It keeps firing on its interval afterwards.
		out, err = Transition(kv, nil, t0.Add(10*time.Minute+30*time.Second))
		require.NoError(t, err)
		require.Len(t, out.Firings, 1)
		assert.Equal(t, uint64(12), out.Firings[0].FireNumber)
	})

	t.Run("first ever round", func(t *testing.T) {
		kv := NewMemoryKV()
		s := testSchedule("a")
		s.Start = t0.Add(-3 * time.Minute)
		out, err := Transition(kv, []Request{createReq(s)}, t0.Add(5*time.Second))
		require.NoError(t, err)
		require.Len(t, out.Firings, 1)
		assert.Equal(t, uint64(7), out.Firings[0].FireNumber) // due 12:00:00
	})
}

// Cancel and Complete only stop a schedule of the calling workflow. Another
// workflow gets found=false and the schedule keeps firing.
func TestTransition_StopFromOtherWorkflow(t *testing.T) {
	for _, kind := range []RequestKind{Cancel, Complete} {
		t.Run(kind.String(), func(t *testing.T) {
			kv := NewMemoryKV()
			s := testSchedule("a")
			s.Start = t0.Add(30 * time.Second)
			_, err := Transition(kv, []Request{createReq(s)}, t0)
			require.NoError(t, err)

			for _, other := range []Request{
				{ID: "a", Kind: kind, Owner: "other-owner", Name: "workflow"},
				{ID: "a", Kind: kind, Owner: "owner", Name: "other-workflow"},
			} {
				out, err := Transition(kv, []Request{other}, t0.Add(time.Second))
				require.NoError(t, err)
				require.Len(t, out.Results, 1)
				assert.False(t, out.Results[0].Accepted)
			}

			out, err := Transition(kv, nil, t0.Add(30*time.Second))
			require.NoError(t, err)
			require.Len(t, out.Firings, 1)
		})
	}
}
