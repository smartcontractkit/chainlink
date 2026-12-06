package oidcauth

import (
	"sync"
	"time"
)

// logThrottle limits a warning that unauthenticated callers can trigger to one
// line per key per interval. Keys are routes or caps, never client addresses,
// so the number of warnings does not grow with the number of addresses an
// attacker uses. The first event in an interval is reported together with the
// count suppressed since the last report. The zero value is ready to use, with
// defaultLogThrottleInterval and the wall clock.
type logThrottle struct {
	interval time.Duration
	now      func() time.Time

	mu    sync.Mutex
	state map[string]*throttleState
}

type throttleState struct {
	last       time.Time
	suppressed int
}

const defaultLogThrottleInterval = time.Minute

func newLogThrottle(interval time.Duration) *logThrottle {
	return &logThrottle{interval: interval, now: time.Now, state: map[string]*throttleState{}}
}

// allow reports whether to log now for key and, if so, how many events were
// suppressed since the last logged one.
func (t *logThrottle) allow(key string) (bool, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	if t.now != nil {
		now = t.now()
	}
	interval := t.interval
	if interval == 0 {
		interval = defaultLogThrottleInterval
	}
	if t.state == nil {
		t.state = map[string]*throttleState{}
	}
	s, ok := t.state[key]
	if !ok {
		t.state[key] = &throttleState{last: now}
		return true, 0
	}
	if now.Sub(s.last) < interval {
		s.suppressed++
		return false, 0
	}
	n := s.suppressed
	s.last, s.suppressed = now, 0
	return true, n
}

// warnRefusal logs a refused unauthenticated request: every one at debug, and
// at most one warning per key per interval, with the suppressed count.
func (oi *oidcAuthenticator) warnRefusal(key, format string, args ...any) {
	oi.lggr.Debugf(format, args...)
	ok, suppressed := oi.refusalLog.allow(key)
	if !ok {
		return
	}
	if suppressed > 0 {
		oi.lggr.Warnf(format+" (%d similar refusals not logged since the last warning)", append(args, suppressed)...)
		return
	}
	oi.lggr.Warnf(format, args...)
}
