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

// lastRegularFire returns the fire number of the last regular due time of an
// interval schedule, which is the last one strictly before End. It is zero when
// no due time is before End, and only meaningful when End is set.
func lastRegularFire(s Schedule) uint64 {
	if s.Interval <= 0 || !s.End.After(s.Start) {
		return 0
	}
	span := s.End.Sub(s.Start)
	n := uint64(span / s.Interval)
	if span%s.Interval != 0 {
		n++
	}
	return n
}

// endReached reports whether an interval schedule with an End has reached it.
func endReached(s Schedule, now time.Time) bool {
	return !s.End.IsZero() && !now.Before(s.End)
}

// latestDue returns the highest regular fire number of s due at or before now,
// its due time, and whether any is due. Missed due times are skipped, but the
// returned fire number counts them. For an interval schedule with an End, only
// due times strictly before End count.
func latestDue(s Schedule, now time.Time) (fireNumber uint64, due time.Time, ok bool) {
	if now.Before(s.Start) {
		return 0, time.Time{}, false
	}
	if s.Kind == OneTime || s.Interval <= 0 {
		return 1, s.Start, true
	}
	n := uint64(now.Sub(s.Start)/s.Interval) + 1
	if !s.End.IsZero() {
		if last := lastRegularFire(s); n > last {
			n = last
		}
	}
	if n == 0 {
		return 0, time.Time{}, false
	}
	return n, dueTime(s, n), true
}

// nextEventTime returns when a non-terminal schedule next needs a round to
// look at it: the start of a one-time schedule, the next regular due time of
// an interval schedule, or End once no regular due time is left.
func nextEventTime(s Schedule) time.Time {
	if s.Kind == OneTime {
		return s.Start
	}
	if s.End.IsZero() || s.NextFire <= lastRegularFire(s) {
		return dueTime(s, s.NextFire)
	}
	return s.End
}
