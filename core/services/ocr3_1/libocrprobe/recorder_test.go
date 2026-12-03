package libocrprobe

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/smartcontractkit/libocr/commontypes"
)

// event is one thing an oracle did: a call into the plugin or a libocr log line. Events from one oracle are recorded
// in the order that oracle produced them, because libocr logs synchronously from the goroutine doing the work and the
// plugin records a call before doing anything else.
type event struct {
	idx    int
	oracle int
	kind   string // "call" or "log"
	method string // for calls
	seqNr  uint64 // for calls, and for logs that carry a seqNr field
	level  string // for logs
	msg    string // for logs
	fields commontypes.LogFields
}

func (e event) String() string {
	if e.kind == "call" {
		return fmt.Sprintf("#%d o%d call %s(%d)", e.idx, e.oracle, e.method, e.seqNr)
	}
	return fmt.Sprintf("#%d o%d %s %q %v", e.idx, e.oracle, e.level, e.msg, e.fields)
}

// recorder keeps every event of every oracle and lets the test wait for one. Waiting is the only place the test uses
// a clock, and only as a bound on failure: no outcome depends on how long anything takes.
type recorder struct {
	mu     sync.Mutex
	cond   *sync.Cond
	events []event
}

func newRecorder() *recorder {
	r := &recorder{}
	r.cond = sync.NewCond(&r.mu)
	return r
}

func (r *recorder) add(e event) {
	r.mu.Lock()
	e.idx = len(r.events)
	r.events = append(r.events, e)
	r.mu.Unlock()
	r.cond.Broadcast()
}

// waitFor blocks until an event matching pred exists, and returns the first one.
func (r *recorder) waitFor(t *testing.T, desc string, pred func(event) bool) event {
	t.Helper()
	deadline := time.Now().Add(waitBound)
	stop := time.AfterFunc(waitBound, r.cond.Broadcast)
	defer stop.Stop()

	r.mu.Lock()
	defer r.mu.Unlock()
	for {
		for _, e := range r.events {
			if pred(e) {
				return e
			}
		}
		if time.Now().After(deadline) {
			r.mu.Unlock()
			r.dump(t)
			r.mu.Lock()
			t.Fatalf("timed out waiting for %s", desc)
		}
		r.cond.Wait()
	}
}

func (r *recorder) snapshot() []event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]event(nil), r.events...)
}

// dump logs the plugin calls and the interesting libocr lines, for a failed test.
func (r *recorder) dump(t *testing.T) {
	t.Helper()
	for _, e := range r.snapshot() {
		if e.kind == "call" || interestingLog(e) {
			t.Log(e.String())
		}
	}
}

func interestingLog(e event) bool {
	for _, s := range []string{"starting new epoch", "could not create kv", "StateBlockReplay: 🐌✅", "wrong phase", "failed"} {
		if strings.Contains(e.msg, s) {
			return true
		}
	}
	return false
}

// epochState describes where an oracle is, from its own events: the epoch it last started, that epoch's leader (once
// known), and the seqNr of its first round in that epoch (once started).
type epochState struct {
	epoch      uint64
	leader     uint64
	leaderOK   bool
	firstSeqNr uint64
	firstOK    bool
}

// epochOf works out an oracle's current epoch state. Call with r.mu held.
func (r *recorder) epochOf(oracle int) (epochState, bool) {
	start := -1
	var st epochState
	for i, e := range slices.Backward(r.events) {
		if e.oracle == oracle && e.kind == "log" && e.msg == "starting new epoch" {
			ep, ok := fieldUint(e.fields, "epoch")
			if !ok {
				return st, false
			}
			st.epoch, start = ep, i
			break
		}
	}
	if start < 0 {
		return st, false
	}
	for _, e := range r.events[start+1:] {
		if e.oracle != oracle || e.kind != "log" {
			continue
		}
		if ep, ok := fieldUint(e.fields, "e"); !ok || ep != st.epoch {
			continue
		}
		if l, ok := fieldUint(e.fields, "l"); ok && !st.leaderOK {
			st.leader, st.leaderOK = l, true
		}
		if e.msg == "starting new follower round" && !st.firstOK {
			if s, ok := fieldUint(e.fields, "seqNr"); ok {
				st.firstSeqNr, st.firstOK = s, true
			}
		}
	}
	return st, true
}

func fieldUint(f commontypes.LogFields, key string) (uint64, bool) {
	v, ok := f[key]
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseUint(fmt.Sprint(v), 10, 64)
	return n, err == nil
}

// oracleLogger records an oracle's libocr log lines. It is the Logger given to that oracle and its peer.
type oracleLogger struct {
	oracle  int
	rec     *recorder
	t       *testing.T
	verbose bool
}

func (l oracleLogger) log(level, msg string, fields commontypes.LogFields) {
	e := event{oracle: l.oracle, kind: "log", level: level, msg: msg, fields: fields}
	if s, ok := fieldUint(fields, "seqNr"); ok {
		e.seqNr = s
	}
	l.rec.add(e)
	if l.verbose && (level == "warn" || level == "error" || level == "critical") {
		l.t.Logf("o%d %s %s %v", l.oracle, level, msg, fields)
	}
}

func (l oracleLogger) Trace(msg string, f commontypes.LogFields)    { l.log("trace", msg, f) }
func (l oracleLogger) Debug(msg string, f commontypes.LogFields)    { l.log("debug", msg, f) }
func (l oracleLogger) Info(msg string, f commontypes.LogFields)     { l.log("info", msg, f) }
func (l oracleLogger) Warn(msg string, f commontypes.LogFields)     { l.log("warn", msg, f) }
func (l oracleLogger) Error(msg string, f commontypes.LogFields)    { l.log("error", msg, f) }
func (l oracleLogger) Critical(msg string, f commontypes.LogFields) { l.log("critical", msg, f) }
