package state

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

var dueStart = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func TestLatestDue(t *testing.T) {
	recurring := Schedule{
		ID:       "s",
		Kind:     Interval,
		Start:    dueStart,
		Interval: 30 * time.Second,
	}
	oneTime := Schedule{
		ID:    "s",
		Kind:  OneTime,
		Start: dueStart,
	}
	withEnd := Schedule{
		ID:       "s",
		Kind:     Interval,
		Start:    dueStart,
		Interval: 30 * time.Second,
		End:      dueStart.Add(100 * time.Second), // last regular due time is +90 s
	}
	endOnDueTime := withEnd
	endOnDueTime.End = dueStart.Add(90 * time.Second) // +90 s is not before End, so the last is +60 s

	tests := []struct {
		name     string
		s        Schedule
		now      time.Time
		wantFire uint64
		wantDue  time.Time
		wantOK   bool
	}{
		{
			name:   "before start",
			s:      recurring,
			now:    dueStart.Add(-time.Second),
			wantOK: false,
		},
		{
			name:     "at start",
			s:        recurring,
			now:      dueStart,
			wantFire: 1,
			wantDue:  dueStart,
			wantOK:   true,
		},
		{
			name:     "between ticks",
			s:        recurring,
			now:      dueStart.Add(45 * time.Second),
			wantFire: 2,
			wantDue:  dueStart.Add(30 * time.Second),
			wantOK:   true,
		},
		{
			name:     "several missed ticks, latest only, fire number counts the skipped ones",
			s:        recurring,
			now:      dueStart.Add(95 * time.Second),
			wantFire: 4,
			wantDue:  dueStart.Add(90 * time.Second),
			wantOK:   true,
		},
		{
			name:     "after end, capped at the last due time before end",
			s:        withEnd,
			now:      dueStart.Add(10 * time.Minute),
			wantFire: 4,
			wantDue:  dueStart.Add(90 * time.Second),
			wantOK:   true,
		},
		{
			name:     "end on a due time, that due time is not regular",
			s:        endOnDueTime,
			now:      dueStart.Add(10 * time.Minute),
			wantFire: 3,
			wantDue:  dueStart.Add(60 * time.Second),
			wantOK:   true,
		},
		{
			name:   "one-time before start",
			s:      oneTime,
			now:    dueStart.Add(-time.Second),
			wantOK: false,
		},
		{
			name:     "one-time after start",
			s:        oneTime,
			now:      dueStart.Add(time.Hour),
			wantFire: 1,
			wantDue:  dueStart,
			wantOK:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fire, due, ok := latestDue(tt.s, tt.now)
			assert.Equal(t, tt.wantOK, ok)
			if tt.wantOK {
				assert.Equal(t, tt.wantFire, fire)
				assert.Equal(t, tt.wantDue, due)
			}
		})
	}
}

func TestLastRegularFire(t *testing.T) {
	s := Schedule{Kind: Interval, Start: dueStart, Interval: 30 * time.Second}

	s.End = dueStart.Add(100 * time.Second)
	assert.Equal(t, uint64(4), lastRegularFire(s)) // +0, +30, +60, +90

	s.End = dueStart.Add(90 * time.Second)
	assert.Equal(t, uint64(3), lastRegularFire(s)) // +90 is not before End

	s.End = dueStart.Add(time.Second)
	assert.Equal(t, uint64(1), lastRegularFire(s)) // only Start
}

func TestNextEventTime(t *testing.T) {
	oneTime := Schedule{Kind: OneTime, Start: dueStart, NextFire: 1}
	assert.Equal(t, dueStart, nextEventTime(oneTime))

	recurring := Schedule{Kind: Interval, Start: dueStart, Interval: 30 * time.Second, NextFire: 3}
	assert.Equal(t, dueStart.Add(60*time.Second), nextEventTime(recurring))

	withEnd := recurring
	withEnd.End = dueStart.Add(90 * time.Second)
	assert.Equal(t, dueStart.Add(60*time.Second), nextEventTime(withEnd), "fire 3 is still before End")
	withEnd.NextFire = 4
	assert.Equal(t, withEnd.End, nextEventTime(withEnd), "no regular due time left, End is next")
}
