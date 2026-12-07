package state

import (
	"time"
)

// dueTime returns the due time of fire number n of s, counting from 1.
// Fire number k is due at start + (k-1) * interval.
func dueTime(s Schedule, fireNumber uint64) time.Time {
	if fireNumber == 0 {
		fireNumber = 1
	}
	return s.Start.Add(time.Duration(fireNumber-1) * s.Interval)
}

// latestDue returns the highest fire number of s due at or before now, its due
// time, and whether any fire number is due. Missed due times are skipped, but
// the returned fire number counts them.
func latestDue(s Schedule, now time.Time) (fireNumber uint64, due time.Time, ok bool) {
	if now.Before(s.Start) {
		return 0, time.Time{}, false
	}
	if s.Interval <= 0 {
		// One-off: only fire number 1, due at Start.
		return 1, s.Start, true
	}
	// Number of intervals fully elapsed since Start.
	elapsed := now.Sub(s.Start)
	n := uint64(elapsed/s.Interval) + 1
	if !s.End.IsZero() {
		// The last fire number due at or before End.
		last := uint64(s.End.Sub(s.Start)/s.Interval) + 1
		if s.End.Before(s.Start) {
			last = 0
		}
		if n > last {
			n = last
		}
	}
	if n == 0 {
		return 0, time.Time{}, false
	}
	return n, dueTime(s, n), true
}

// exhausted reports whether fire number n was the schedule's last: a one-off
// after its single firing, or a schedule whose next due time is after End.
func exhausted(s Schedule, fireNumber uint64) bool {
	if s.Interval <= 0 {
		return fireNumber >= 1
	}
	if s.End.IsZero() {
		return false
	}
	return dueTime(s, fireNumber+1).After(s.End)
}
