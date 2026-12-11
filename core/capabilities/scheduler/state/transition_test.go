package state

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

var noLimit = Config{}

func testSchedule(id string) *Schedule {
	return &Schedule{
		ID:       id,
		Owner:    "owner",
		Name:     "workflow",
		Org:      "org",
		Callback: "tick",
		Kind:     Interval,
		Start:    t0,
		Interval: 30 * time.Second,
	}
}

func oneTimeSchedule(id string) *Schedule {
	s := testSchedule(id)
	s.Kind = OneTime
	s.Interval = 0
	return s
}

func createReq(s *Schedule) Request {
	return Request{ID: s.ID, Kind: Create, Schedule: s}
}

// stopReq is a Cancel or MarkSuccess from the workflow that owns testSchedule.
func stopReq(id string, kind RequestKind) Request {
	return Request{ID: id, Kind: kind, Owner: "owner", Name: "workflow"}
}

func transition(t *testing.T, kv KV, reqs []Request, now time.Time) Outcome {
	t.Helper()
	out, err := Transition(kv, noLimit, reqs, now)
	require.NoError(t, err)
	return out
}

func stored(t *testing.T, kv KV, id string) Schedule {
	t.Helper()
	s, err := StoredSchedule(kv, id)
	require.NoError(t, err)
	require.NotNil(t, s, "schedule %s is not stored", id)
	return *s
}

func activeInOrg(t *testing.T, kv KV, org string) int {
	t.Helper()
	n, err := ActiveInOrg(kv, org)
	require.NoError(t, err)
	return n
}

func TestTransition_RecurringFiresEachRound(t *testing.T) {
	kv := NewMemoryKV()
	s := testSchedule("a")
	s.Start = t0.Add(30 * time.Second)

	out := transition(t, kv, []Request{createReq(s)}, t0)
	require.Len(t, out.Results, 1)
	assert.Equal(t, Accepted, out.Results[0].Code)
	assert.Empty(t, out.Firings)
	assert.Equal(t, Pending, stored(t, kv, "a").Status)

	// Rounds at +30 s, +60 s, +90 s each fire the tick due at that time.
	for i, at := range []time.Time{t0.Add(30 * time.Second), t0.Add(60 * time.Second), t0.Add(90 * time.Second)} {
		out = transition(t, kv, nil, at)
		require.Len(t, out.Firings, 1, "round at %s", at)
		assert.Equal(t, uint64(i+1), out.Firings[0].FireNumber)
		assert.Equal(t, at, out.Firings[0].Due)
		assert.Equal(t, FireFired, out.Firings[0].Status)
		assert.Equal(t, Active, out.Firings[0].Schedule.Status)
	}

	got := stored(t, kv, "a")
	assert.Equal(t, uint64(4), got.NextFire)
	assert.Equal(t, Active, got.Status)
}

func TestTransition_CreateTwiceSameID(t *testing.T) {
	t.Run("in one round", func(t *testing.T) {
		kv := NewMemoryKV()
		out := transition(t, kv, []Request{createReq(testSchedule("a")), createReq(testSchedule("a"))}, t0.Add(-time.Minute))
		require.Len(t, out.Results, 2)
		assert.Equal(t, Accepted, out.Results[0].Code)
		assert.Equal(t, Accepted, out.Results[1].Code)

		// One schedule, one bucket entry, counted once.
		ids, err := BucketIDs(kv, t0)
		require.NoError(t, err)
		assert.Equal(t, []string{"a"}, ids)
		assert.Equal(t, 1, activeInOrg(t, kv, "org"))
	})

	t.Run("in two rounds", func(t *testing.T) {
		kv := NewMemoryKV()
		out := transition(t, kv, []Request{createReq(testSchedule("a"))}, t0)
		assert.Equal(t, Accepted, out.Results[0].Code)

		out = transition(t, kv, []Request{createReq(testSchedule("a"))}, t0.Add(time.Minute))
		require.Len(t, out.Results, 1)
		assert.Equal(t, Accepted, out.Results[0].Code)
		assert.Equal(t, 1, activeInOrg(t, kv, "org"))
	})

	t.Run("after it ended", func(t *testing.T) {
		kv := NewMemoryKV()
		transition(t, kv, []Request{createReq(oneTimeSchedule("a"))}, t0.Add(-time.Minute))
		transition(t, kv, nil, t0)
		require.Equal(t, Fired, stored(t, kv, "a").Status)

		out := transition(t, kv, []Request{createReq(oneTimeSchedule("a"))}, t0.Add(time.Minute))
		assert.Equal(t, Accepted, out.Results[0].Code)
		assert.Equal(t, Fired, stored(t, kv, "a").Status, "a retried create does not revive the schedule")
		assert.Equal(t, 0, activeInOrg(t, kv, "org"))
	})
}

func TestTransition_StopInDueRound(t *testing.T) {
	for _, kind := range []RequestKind{MarkSuccess, Cancel} {
		t.Run(kind.String(), func(t *testing.T) {
			kv := NewMemoryKV()
			s := testSchedule("a")
			s.TerminateOnSuccess = true
			transition(t, kv, []Request{createReq(s)}, t0.Add(-time.Minute))
			out := transition(t, kv, nil, t0)
			require.Len(t, out.Firings, 1)

			// The stop request lands in the same round as a due time. Requests
			// apply first, so there is no firing.
			out = transition(t, kv, []Request{stopReq("a", kind)}, t0.Add(30*time.Second))
			require.Len(t, out.Results, 1)
			assert.Equal(t, Accepted, out.Results[0].Code)
			assert.Empty(t, out.Firings)

			want := map[RequestKind]Status{MarkSuccess: Success, Cancel: Cancelled}[kind]
			got := stored(t, kv, "a")
			assert.Equal(t, want, got.Status)
			assert.Equal(t, t0.Add(30*time.Second), got.EndedAt)

			// Later rounds do not fire either.
			out = transition(t, kv, nil, t0.Add(5*time.Minute))
			assert.Empty(t, out.Firings)
		})
	}
}

func TestTransition_StopUnknownID(t *testing.T) {
	for _, kind := range []RequestKind{Cancel, MarkSuccess} {
		t.Run(kind.String(), func(t *testing.T) {
			kv := NewMemoryKV()
			out := transition(t, kv, []Request{stopReq("missing", kind)}, t0)
			require.Len(t, out.Results, 1)
			assert.Equal(t, NotFound, out.Results[0].Code)
			assert.NotEmpty(t, out.Results[0].Detail)
		})
	}
}

func TestTransition_OneTime(t *testing.T) {
	kv := NewMemoryKV()
	transition(t, kv, []Request{createReq(oneTimeSchedule("a"))}, t0.Add(-time.Minute))
	assert.Equal(t, 1, activeInOrg(t, kv, "org"))

	out := transition(t, kv, nil, t0)
	require.Len(t, out.Firings, 1)
	assert.Equal(t, uint64(1), out.Firings[0].FireNumber)
	assert.Equal(t, t0, out.Firings[0].Due)
	assert.Equal(t, FireFired, out.Firings[0].Status)
	assert.Equal(t, OneTime, out.Firings[0].Schedule.Kind)

	// The schedule stays stored as Fired after its single firing.
	got := stored(t, kv, "a")
	assert.Equal(t, Fired, got.Status)
	assert.Equal(t, t0, got.EndedAt)
	assert.Equal(t, 0, activeInOrg(t, kv, "org"))

	out = transition(t, kv, nil, t0.Add(time.Minute))
	assert.Empty(t, out.Firings)
}

func TestTransition_EndWithTerminateOnSuccess(t *testing.T) {
	kv := NewMemoryKV()
	s := testSchedule("a")
	s.TerminateOnSuccess = true
	s.End = t0.Add(100 * time.Second) // regular due times +0, +30, +60, +90

	transition(t, kv, []Request{createReq(s)}, t0.Add(-time.Minute))

	var fires []Firing
	for at := t0; !at.After(t0.Add(3 * time.Minute)); at = at.Add(10 * time.Second) {
		fires = append(fires, transition(t, kv, nil, at).Firings...)
	}
	require.Len(t, fires, 5)
	for i := 0; i < 4; i++ {
		assert.Equal(t, uint64(i+1), fires[i].FireNumber)
		assert.Equal(t, FireFired, fires[i].Status)
		assert.True(t, fires[i].Due.Before(s.End))
	}
	last := fires[4]
	assert.Equal(t, uint64(5), last.FireNumber)
	assert.Equal(t, s.End, last.Due)
	assert.Equal(t, FireConditionNeverMet, last.Status)
	assert.Equal(t, ConditionNeverMet, last.Schedule.Status)

	got := stored(t, kv, "a")
	assert.Equal(t, ConditionNeverMet, got.Status)
	assert.Equal(t, 0, activeInOrg(t, kv, "org"))
}

func TestTransition_EndWithoutTerminateOnSuccess(t *testing.T) {
	kv := NewMemoryKV()
	s := testSchedule("a")
	s.End = t0.Add(100 * time.Second)

	transition(t, kv, []Request{createReq(s)}, t0.Add(-time.Minute))

	var fires []Firing
	for at := t0; !at.After(t0.Add(3 * time.Minute)); at = at.Add(10 * time.Second) {
		fires = append(fires, transition(t, kv, nil, at).Firings...)
	}
	require.Len(t, fires, 4, "no firing at End")
	for _, f := range fires {
		assert.Equal(t, FireFired, f.Status)
	}
	got := stored(t, kv, "a")
	assert.Equal(t, Fired, got.Status)
	assert.Equal(t, 0, activeInOrg(t, kv, "org"))
}

func TestTransition_EndOnRegularDueTime(t *testing.T) {
	kv := NewMemoryKV()
	s := testSchedule("a")
	s.TerminateOnSuccess = true
	s.End = t0.Add(90 * time.Second) // +90 is End, not a regular due time

	transition(t, kv, []Request{createReq(s)}, t0.Add(-time.Minute))

	var fires []Firing
	for at := t0; !at.After(t0.Add(3 * time.Minute)); at = at.Add(30 * time.Second) {
		fires = append(fires, transition(t, kv, nil, at).Firings...)
	}
	require.Len(t, fires, 4)
	assert.Equal(t, []FireStatus{FireFired, FireFired, FireFired, FireConditionNeverMet},
		[]FireStatus{fires[0].Status, fires[1].Status, fires[2].Status, fires[3].Status})
	assert.Equal(t, uint64(4), fires[3].FireNumber)
	assert.Equal(t, s.End, fires[3].Due)
}

func TestTransition_GapAcrossEnd(t *testing.T) {
	kv := NewMemoryKV()
	s := testSchedule("a")
	s.TerminateOnSuccess = true
	s.End = t0.Add(5 * time.Minute)

	transition(t, kv, []Request{createReq(s)}, t0.Add(-time.Minute))
	out := transition(t, kv, nil, t0)
	require.Len(t, out.Firings, 1)

	// A 10-minute gap that crosses End: only the CONDITION_NEVER_MET firing.
	out = transition(t, kv, nil, t0.Add(10*time.Minute))
	require.Len(t, out.Firings, 1)
	assert.Equal(t, FireConditionNeverMet, out.Firings[0].Status)
	assert.Equal(t, uint64(11), out.Firings[0].FireNumber) // regular fires 1 to 10 are +0 to +4:30
	assert.Equal(t, s.End, out.Firings[0].Due)
	assert.Equal(t, ConditionNeverMet, stored(t, kv, "a").Status)
}

func TestTransition_MarkSuccess(t *testing.T) {
	setup := func(t *testing.T, s *Schedule, fire bool) *MemoryKV {
		kv := NewMemoryKV()
		transition(t, kv, []Request{createReq(s)}, t0.Add(-time.Minute))
		if fire {
			require.Len(t, transition(t, kv, nil, t0).Firings, 1)
		}
		return kv
	}

	t.Run("active interval with terminate_on_success", func(t *testing.T) {
		s := testSchedule("a")
		s.TerminateOnSuccess = true
		kv := setup(t, s, true)
		out := transition(t, kv, []Request{stopReq("a", MarkSuccess)}, t0.Add(time.Second))
		assert.Equal(t, Accepted, out.Results[0].Code)
		assert.Equal(t, Success, stored(t, kv, "a").Status)
		assert.Empty(t, transition(t, kv, nil, t0.Add(10*time.Minute)).Firings)

		// A second MarkSuccess or a Cancel after it is invalid_state.
		for _, kind := range []RequestKind{MarkSuccess, Cancel} {
			out = transition(t, kv, []Request{stopReq("a", kind)}, t0.Add(11*time.Minute))
			assert.Equal(t, InvalidState, out.Results[0].Code, kind.String())
			assert.Contains(t, out.Results[0].Detail, "SUCCESS")
		}
	})

	for _, tc := range []struct {
		name string
		s    func() *Schedule
		fire bool
	}{
		{"without terminate_on_success", func() *Schedule { return testSchedule("a") }, true},
		{"pending", func() *Schedule {
			s := testSchedule("a")
			s.TerminateOnSuccess = true
			s.Start = t0.Add(time.Hour)
			return s
		}, false},
		{"one-time", func() *Schedule {
			s := oneTimeSchedule("a")
			s.Start = t0.Add(time.Hour)
			return s
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kv := setup(t, tc.s(), tc.fire)
			before := stored(t, kv, "a")
			out := transition(t, kv, []Request{stopReq("a", MarkSuccess)}, t0.Add(time.Second))
			assert.Equal(t, InvalidState, out.Results[0].Code)
			assert.Equal(t, before.Status, stored(t, kv, "a").Status, "status unchanged")
		})
	}
}

func TestTransition_Cancel(t *testing.T) {
	t.Run("pending", func(t *testing.T) {
		kv := NewMemoryKV()
		s := testSchedule("a")
		s.Start = t0.Add(time.Hour)
		transition(t, kv, []Request{createReq(s)}, t0)
		out := transition(t, kv, []Request{stopReq("a", Cancel)}, t0.Add(time.Second))
		assert.Equal(t, Accepted, out.Results[0].Code)
		assert.Equal(t, Cancelled, stored(t, kv, "a").Status)
		assert.Equal(t, 0, activeInOrg(t, kv, "org"))
	})

	t.Run("active", func(t *testing.T) {
		kv := NewMemoryKV()
		transition(t, kv, []Request{createReq(testSchedule("a"))}, t0.Add(-time.Minute))
		require.Len(t, transition(t, kv, nil, t0).Firings, 1)
		out := transition(t, kv, []Request{stopReq("a", Cancel)}, t0.Add(time.Second))
		assert.Equal(t, Accepted, out.Results[0].Code)
		assert.Equal(t, Cancelled, stored(t, kv, "a").Status)
	})

	// Every terminal status answers invalid_state.
	terminal := map[Status]func(t *testing.T, kv *MemoryKV){
		Cancelled: func(t *testing.T, kv *MemoryKV) {
			transition(t, kv, []Request{createReq(testSchedule("a"))}, t0)
			transition(t, kv, []Request{stopReq("a", Cancel)}, t0.Add(time.Second))
		},
		Success: func(t *testing.T, kv *MemoryKV) {
			s := testSchedule("a")
			s.TerminateOnSuccess = true
			transition(t, kv, []Request{createReq(s)}, t0.Add(-time.Minute))
			transition(t, kv, nil, t0)
			transition(t, kv, []Request{stopReq("a", MarkSuccess)}, t0.Add(time.Second))
		},
		Fired: func(t *testing.T, kv *MemoryKV) {
			transition(t, kv, []Request{createReq(oneTimeSchedule("a"))}, t0.Add(-time.Minute))
			transition(t, kv, nil, t0)
		},
		ConditionNeverMet: func(t *testing.T, kv *MemoryKV) {
			s := testSchedule("a")
			s.TerminateOnSuccess = true
			s.End = t0.Add(time.Second)
			transition(t, kv, []Request{createReq(s)}, t0.Add(-time.Minute))
			transition(t, kv, nil, t0)
			transition(t, kv, nil, t0.Add(time.Minute))
		},
	}
	for status, setup := range terminal {
		t.Run("terminal "+status.String(), func(t *testing.T) {
			kv := NewMemoryKV()
			setup(t, kv)
			require.Equal(t, status, stored(t, kv, "a").Status)
			out := transition(t, kv, []Request{stopReq("a", Cancel)}, t0.Add(2*time.Minute))
			assert.Equal(t, InvalidState, out.Results[0].Code)
			assert.Equal(t, status, stored(t, kv, "a").Status)
		})
	}
}

func TestTransition_GapFiresLatestOnly(t *testing.T) {
	kv := NewMemoryKV()
	transition(t, kv, []Request{createReq(testSchedule("a"))}, t0.Add(-time.Minute))

	// A round after a 10-minute gap: the schedule fires once, at its latest due
	// time, and the fire number counts the skipped ticks.
	out := transition(t, kv, nil, t0.Add(10*time.Minute))
	require.Len(t, out.Firings, 1)
	assert.Equal(t, uint64(21), out.Firings[0].FireNumber) // 10 minutes / 30 s = 20 intervals
	assert.Equal(t, t0.Add(10*time.Minute), out.Firings[0].Due)

	// The cursor catches up to the minute before now's minute.
	cursor, err := Cursor(kv)
	require.NoError(t, err)
	assert.Equal(t, t0.Add(10*time.Minute).Add(-time.Minute), cursor)

	assert.Equal(t, uint64(22), stored(t, kv, "a").NextFire)
}

func TestTransition_StaleBucketIDsSkippedAndCleaned(t *testing.T) {
	kv := NewMemoryKV()
	transition(t, kv, []Request{createReq(testSchedule("a"))}, t0.Add(-time.Minute))

	// Cancel leaves the ID in its bucket.
	out := transition(t, kv, []Request{stopReq("a", Cancel)}, t0.Add(-time.Second))
	assert.Equal(t, Accepted, out.Results[0].Code)
	ids, err := BucketIDs(kv, t0)
	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, ids)

	// The round that processes the bucket skips the ended schedule and cleans
	// the bucket up.
	out = transition(t, kv, nil, t0)
	assert.Empty(t, out.Firings)
	ids, err = BucketIDs(kv, t0)
	require.NoError(t, err)
	assert.Empty(t, ids)
}

func TestTransition_OrgLimit(t *testing.T) {
	cfg := Config{MaxActivePerOrg: 2}
	run := func(kv KV, reqs []Request, now time.Time) Outcome {
		out, err := Transition(kv, cfg, reqs, now)
		require.NoError(t, err)
		return out
	}
	inOrg := func(id, org string) *Schedule {
		s := testSchedule(id)
		s.Org = org
		s.Start = t0.Add(time.Hour)
		return s
	}

	kv := NewMemoryKV()
	out := run(kv, []Request{createReq(inOrg("a", "org")), createReq(inOrg("b", "org"))}, t0)
	assert.Equal(t, Accepted, out.Results[0].Code)
	assert.Equal(t, Accepted, out.Results[1].Code)

	out = run(kv, []Request{createReq(inOrg("c", "org"))}, t0)
	assert.Equal(t, LimitReached, out.Results[0].Code)
	assert.Equal(t, "limit=2 active=2", out.Results[0].Detail)
	s, err := StoredSchedule(kv, "c")
	require.NoError(t, err)
	assert.Nil(t, s, "a rejected create stores nothing")

	// A repeated create of an existing ID at the limit is accepted.
	out = run(kv, []Request{createReq(inOrg("a", "org"))}, t0)
	assert.Equal(t, Accepted, out.Results[0].Code)

	// Another org has its own count.
	out = run(kv, []Request{createReq(inOrg("d", "other-org"))}, t0)
	assert.Equal(t, Accepted, out.Results[0].Code)

	// After a cancel, the first org has room again.
	out = run(kv, []Request{stopReq("a", Cancel), createReq(inOrg("c", "org"))}, t0)
	assert.Equal(t, Accepted, out.Results[0].Code)
	assert.Equal(t, Accepted, out.Results[1].Code)
	assert.Equal(t, 2, activeInOrg(t, kv, "org"))
}

// The org count goes down exactly once per schedule, whichever way it ends.
func TestTransition_OrgCountDownOnce(t *testing.T) {
	kv := NewMemoryKV()

	cancelled := testSchedule("cancelled")
	cancelled.Start = t0.Add(time.Hour)
	success := testSchedule("success")
	success.TerminateOnSuccess = true
	fired := oneTimeSchedule("fired")
	cnm := testSchedule("cnm")
	cnm.TerminateOnSuccess = true
	cnm.End = t0.Add(45 * time.Second)
	endedFired := testSchedule("ended-fired")
	endedFired.End = t0.Add(45 * time.Second)

	transition(t, kv, []Request{createReq(cancelled), createReq(success), createReq(fired), createReq(cnm), createReq(endedFired)}, t0.Add(-time.Minute))
	assert.Equal(t, 5, activeInOrg(t, kv, "org"))

	transition(t, kv, nil, t0)
	assert.Equal(t, 4, activeInOrg(t, kv, "org"), "one-time fired")

	transition(t, kv, []Request{stopReq("cancelled", Cancel), stopReq("success", MarkSuccess)}, t0.Add(time.Second))
	assert.Equal(t, 2, activeInOrg(t, kv, "org"))

	for at := t0.Add(10 * time.Second); !at.After(t0.Add(5 * time.Minute)); at = at.Add(10 * time.Second) {
		transition(t, kv, nil, at)
	}
	assert.Equal(t, 0, activeInOrg(t, kv, "org"))
	for id, want := range map[string]Status{
		"cancelled": Cancelled, "success": Success, "fired": Fired, "cnm": ConditionNeverMet, "ended-fired": Fired,
	} {
		assert.Equal(t, want, stored(t, kv, id).Status, id)
	}

	// Late stops on ended schedules do not move the count.
	transition(t, kv, []Request{stopReq("cancelled", Cancel), stopReq("cnm", Cancel)}, t0.Add(6*time.Minute))
	assert.Equal(t, 0, activeInOrg(t, kv, "org"))
	for _, k := range kv.Keys() {
		assert.False(t, IsOrgKey(k), "org key %s left at zero", k)
	}
}

func TestTransition_Determinism(t *testing.T) {
	run := func() (*MemoryKV, []Outcome) {
		kv := NewMemoryKV()
		var outcomes []Outcome
		a := testSchedule("a")
		a.TerminateOnSuccess = true
		b := testSchedule("b")
		b.End = t0.Add(2 * time.Minute)
		b.TerminateOnSuccess = true
		c := oneTimeSchedule("c")
		cfg := Config{MaxActivePerOrg: 3}
		steps := []struct {
			reqs []Request
			now  time.Time
		}{
			{[]Request{createReq(a), createReq(b), createReq(c)}, t0.Add(-time.Minute)},
			{nil, t0},
			{[]Request{stopReq("a", MarkSuccess)}, t0.Add(30 * time.Second)},
			{nil, t0.Add(5 * time.Minute)},
		}
		for _, step := range steps {
			out, err := Transition(kv, cfg, step.reqs, step.now)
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
	for id, want := range map[string]Status{"a": Success, "b": ConditionNeverMet, "c": Fired} {
		assert.Equal(t, want, stored(t, kv1, id).Status, id)
	}
}

// A round reads two buckets when the cursor trails now's minute. A schedule
// that fires from the earlier bucket and moves to the later one must still be
// in the later bucket after the round.
func TestTransition_MoveIntoLaterBucketInSameRound(t *testing.T) {
	kv := NewMemoryKV()
	s := testSchedule("a")
	s.Start = t0.Add(50 * time.Second) // due 12:00:50, 12:01:20, 12:01:50

	transition(t, kv, []Request{createReq(s)}, t0.Add(10*time.Second))

	// Reads buckets 12:00 and 12:01. Fire 1 moves the schedule to 12:01.
	out := transition(t, kv, nil, t0.Add(65*time.Second))
	require.Len(t, out.Firings, 1)
	assert.Equal(t, uint64(1), out.Firings[0].FireNumber)

	ids, err := BucketIDs(kv, t0.Add(time.Minute))
	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, ids)

	out = transition(t, kv, nil, t0.Add(85*time.Second))
	require.Len(t, out.Firings, 1)
	assert.Equal(t, uint64(2), out.Firings[0].FireNumber)
}

// A schedule whose first due time is in a minute the rounds already passed
// still fires, once, at its latest due time.
func TestTransition_StartBeforeFirstUnreadMinute(t *testing.T) {
	t.Run("behind the cursor", func(t *testing.T) {
		kv := NewMemoryKV()
		transition(t, kv, nil, t0.Add(10*time.Minute)) // cursor is now 12:09

		s := testSchedule("a")
		s.Start = t0.Add(5 * time.Minute)
		out := transition(t, kv, []Request{createReq(s)}, t0.Add(10*time.Minute+5*time.Second))
		require.Len(t, out.Firings, 1)
		assert.Equal(t, uint64(11), out.Firings[0].FireNumber) // due 12:10:00
		assert.Equal(t, t0.Add(10*time.Minute), out.Firings[0].Due)

		// It keeps firing on its interval afterwards.
		out = transition(t, kv, nil, t0.Add(10*time.Minute+30*time.Second))
		require.Len(t, out.Firings, 1)
		assert.Equal(t, uint64(12), out.Firings[0].FireNumber)
	})

	t.Run("first ever round", func(t *testing.T) {
		kv := NewMemoryKV()
		s := testSchedule("a")
		s.Start = t0.Add(-3 * time.Minute)
		out := transition(t, kv, []Request{createReq(s)}, t0.Add(5*time.Second))
		require.Len(t, out.Firings, 1)
		assert.Equal(t, uint64(7), out.Firings[0].FireNumber) // due 12:00:00
	})
}

// Cancel and MarkSuccess only stop a schedule of the calling workflow. Another
// workflow gets NotFound and the schedule keeps firing.
func TestTransition_StopFromOtherWorkflow(t *testing.T) {
	for _, kind := range []RequestKind{Cancel, MarkSuccess} {
		t.Run(kind.String(), func(t *testing.T) {
			kv := NewMemoryKV()
			s := testSchedule("a")
			s.TerminateOnSuccess = true
			transition(t, kv, []Request{createReq(s)}, t0.Add(-time.Minute))
			require.Len(t, transition(t, kv, nil, t0).Firings, 1)

			for _, other := range []Request{
				{ID: "a", Kind: kind, Owner: "other-owner", Name: "workflow"},
				{ID: "a", Kind: kind, Owner: "owner", Name: "other-workflow"},
			} {
				out := transition(t, kv, []Request{other}, t0.Add(time.Second))
				require.Len(t, out.Results, 1)
				assert.Equal(t, NotFound, out.Results[0].Code)
			}

			out := transition(t, kv, nil, t0.Add(30*time.Second))
			require.Len(t, out.Firings, 1)
		})
	}
}
