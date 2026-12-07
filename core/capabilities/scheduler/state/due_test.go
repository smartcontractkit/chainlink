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
		Start:    dueStart,
		Interval: 30 * time.Second,
	}
	oneOff := Schedule{
		ID:    "s",
		Start: dueStart,
	}
	withEnd := Schedule{
		ID:       "s",
		Start:    dueStart,
		Interval: 30 * time.Second,
		End:      dueStart.Add(90 * time.Second), // last due time is +90 s
	}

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
			name:     "after end",
			s:        withEnd,
			now:      dueStart.Add(10 * time.Minute),
			wantFire: 4,
			wantDue:  dueStart.Add(90 * time.Second),
			wantOK:   true,
		},
		{
			name:   "one-off before start",
			s:      oneOff,
			now:    dueStart.Add(-time.Second),
			wantOK: false,
		},
		{
			name:     "one-off after start",
			s:        oneOff,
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

func TestExhausted(t *testing.T) {
	oneOff := Schedule{ID: "s", Start: dueStart}
	assert.True(t, exhausted(oneOff, 1))

	recurring := Schedule{ID: "s", Start: dueStart, Interval: 30 * time.Second}
	assert.False(t, exhausted(recurring, 100))

	withEnd := Schedule{ID: "s", Start: dueStart, Interval: 30 * time.Second, End: dueStart.Add(90 * time.Second)}
	assert.False(t, exhausted(withEnd, 3)) // fire 4 at +90 s is still due, at End
	assert.True(t, exhausted(withEnd, 4))  // fire 5 at +120 s is after End
}
