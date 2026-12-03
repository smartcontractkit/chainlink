package libocrprobe

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The scenarios below force a follower (the victim) to lose, or win, the race between its own processing of a round
// and state sync, using gates instead of sleeps:
//
//   - The target round S is the second round of the first epoch, after the test arms the scenario, whose leader is not
//     the victim. Every oracle works S out from its own events, so all of them agree on it without any timing.
//   - A gate blocks a plugin method on entry until the test releases it. The test releases gates only after the event
//     that decides the outcome has happened (for example, state sync having written S into the victim's KV).
//
// Assertions are about the order of events and the set of rounds, never about durations.

const victim = 2

var errInjected = errors.New("injected fault")

type role int

const (
	roleVictim role = iota
	rolePeer
)

type faultKind int

const (
	faultGate faultKind = iota
	faultError
)

type faultKey struct {
	role   role
	method string
}

// scenario decides, inside the plugin hook, which call to block or fail.
type scenario struct {
	rec    *recorder
	faults map[faultKey]faultKind

	mu       sync.Mutex
	minEpoch uint64 // 0 until armed
	target   uint64 // S, once the victim has fired
	fired    map[faultKey]map[int]bool
	firedCh  map[faultKey]chan int // receives each oracle that fired
	gates    map[int]chan struct{}
	targetCh chan uint64
}

func newScenario(faults map[faultKey]faultKind) *scenario {
	s := &scenario{
		faults:   faults,
		fired:    map[faultKey]map[int]bool{},
		firedCh:  map[faultKey]chan int{},
		gates:    map[int]chan struct{}{},
		targetCh: make(chan uint64, 1),
	}
	for k := range faults {
		s.fired[k] = map[int]bool{}
		s.firedCh[k] = make(chan int, nOracles)
	}
	for i := range nOracles {
		s.gates[i] = make(chan struct{})
	}
	return s
}

// arm makes the scenario fire in the first qualifying epoch after every epoch any oracle has started so far.
func (s *scenario) arm() {
	var maxEpoch uint64
	for _, e := range s.rec.snapshot() {
		if e.kind == "log" && e.msg == "starting new epoch" {
			if ep, ok := fieldUint(e.fields, "epoch"); ok && ep > maxEpoch {
				maxEpoch = ep
			}
		}
	}
	s.mu.Lock()
	s.minEpoch = maxEpoch + 1
	s.mu.Unlock()
}

// targetRound works out S for an oracle from its own events: the second round of its current epoch, if that epoch
// qualifies.
func (s *scenario) targetRound(oracle int, minEpoch uint64) (uint64, bool) {
	s.rec.mu.Lock()
	defer s.rec.mu.Unlock()
	st, ok := s.rec.epochOf(oracle)
	if !ok || st.epoch < minEpoch || !st.leaderOK || st.leader == victim || !st.firstOK {
		return 0, false
	}
	return st.firstSeqNr + 1, true
}

func (s *scenario) hook(ctx context.Context, oracle int, method string, seqNr uint64) error {
	r := rolePeer
	if oracle == victim {
		r = roleVictim
	}
	key := faultKey{r, method}
	kind, ok := s.faults[key]
	if !ok {
		return nil
	}
	s.mu.Lock()
	minEpoch, done := s.minEpoch, s.fired[key][oracle]
	s.mu.Unlock()
	if minEpoch == 0 || done {
		return nil
	}
	target, ok := s.targetRound(oracle, minEpoch)
	if !ok || seqNr != target {
		return nil
	}

	s.mu.Lock()
	s.fired[key][oracle] = true
	if r == roleVictim && s.target == 0 {
		s.target = target
		s.targetCh <- target
	}
	s.mu.Unlock()
	s.firedCh[key] <- oracle

	switch kind {
	case faultError:
		return fmt.Errorf("%s(%d) on oracle %d: %w", method, seqNr, oracle, errInjected)
	default:
		select {
		case <-s.gates[oracle]:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (s *scenario) release(oracle int) { close(s.gates[oracle]) }

// waitFired waits until the fault for key has fired on n oracles, failing after waitBound like recorder.waitFor.
// t.Context is not a bound here: it is cancelled only after the test function returns.
func (s *scenario) waitFired(t *testing.T, key faultKey, n int) {
	t.Helper()
	timer := time.NewTimer(waitBound)
	defer timer.Stop()
	for i := range n {
		select {
		case <-s.firedCh[key]:
		case <-timer.C:
			t.Fatalf("timed out waiting for %v to fire: fired on %d of %d oracles", key, i, n)
		}
	}
}

// startScenario starts a DON with the scenario's hook, arms it, and returns S once the victim fires.
func startScenario(t *testing.T, faults map[faultKey]faultKind) (*don, *scenario) {
	t.Helper()
	s := newScenario(faults)
	d := startDON(t, defaultTiming, s.hook)
	s.rec = d.rec
	// Arm only once the victim's state sync can replay: it needs summaries from the other oracles first.
	for i := range nOracles {
		if i == victim {
			continue
		}
		peerID := strconv.Itoa(i)
		d.rec.waitFor(t, "the victim to receive a state sync summary from oracle "+peerID, func(e event) bool {
			return e.oracle == victim && e.kind == "log" && e.msg == "received messageStateSyncSummary" && fmt.Sprint(e.fields["sender"]) == peerID
		})
	}
	s.arm()
	return d, s
}

func callAt(oracle int, method string, seqNr uint64) func(event) bool {
	return func(e event) bool {
		return e.oracle == oracle && e.kind == "call" && e.method == method && e.seqNr == seqNr
	}
}

func logAt(oracle int, msg string, seqNr uint64) func(event) bool {
	return func(e event) bool {
		return e.oracle == oracle && e.kind == "log" && strings.HasPrefix(e.msg, msg) && e.seqNr == seqNr
	}
}

// TestFollowerFreezesAfterLosingToStateSync: the victim is inside Observation(S) when the other three commit S, and
// state sync writes S into its KV before Observation returns. Expect: libocr can't open the KV transaction for S, and
// the victim calls nothing in the plugin until the next epoch, while its KV keeps advancing by replay.
func TestFollowerFreezesAfterLosingToStateSync(t *testing.T) { //nolint:paralleltest // each test runs a whole DON; together they contend for CPU and loopback ports
	d, s := startScenario(t, map[faultKey]faultKind{{roleVictim, "Observation"}: faultGate})
	s.waitFired(t, faultKey{roleVictim, "Observation"}, 1)
	target := <-s.targetCh

	// The outcome is decided here: release only once state sync has written S.
	d.rec.waitFor(t, "state sync to replay S on the victim", logAt(victim, "StateBlockReplay: 🐌✅ committed", target))
	require.GreaterOrEqual(t, d.committedSeqNr(t, victim), target, "victim's KV should already hold S")
	requirePrecondition(t, d.rec, target)
	s.release(victim)

	d.rec.waitFor(t, "the failed KV transaction for S", logAt(victim, "could not create kv read/write transaction", target))
	d.rec.waitFor(t, "the victim to commit a later round itself", func(e event) bool {
		return e.oracle == victim && e.kind == "call" && e.method == "Committed" && e.seqNr > target
	})
	assertFrozenUntilNextEpoch(t, d, target, "")
}

// TestFollowerFreezesAfterStateTransitionError: the victim's StateTransition(S) returns an error. Expect the same
// freeze: the round commits without it and it sits out until the next epoch.
func TestFollowerFreezesAfterStateTransitionError(t *testing.T) { //nolint:paralleltest // each test runs a whole DON; together they contend for CPU and loopback ports
	d, s := startScenario(t, map[faultKey]faultKind{{roleVictim, "StateTransition"}: faultError})
	s.waitFired(t, faultKey{roleVictim, "StateTransition"}, 1)
	target := <-s.targetCh

	d.rec.waitFor(t, "the victim to commit a later round itself", func(e event) bool {
		return e.oracle == victim && e.kind == "call" && e.method == "Committed" && e.seqNr > target
	})
	assertFrozenUntilNextEpoch(t, d, target, "StateTransition")
}

// TestFollowerFreezesAfterObservationError: the victim's Observation(S) returns an error. Expect the same freeze.
func TestFollowerFreezesAfterObservationError(t *testing.T) { //nolint:paralleltest // each test runs a whole DON; together they contend for CPU and loopback ports
	d, s := startScenario(t, map[faultKey]faultKind{{roleVictim, "Observation"}: faultError})
	s.waitFired(t, faultKey{roleVictim, "Observation"}, 1)
	target := <-s.targetCh

	d.rec.waitFor(t, "the victim to commit a later round itself", func(e event) bool {
		return e.oracle == victim && e.kind == "call" && e.method == "Committed" && e.seqNr > target
	})
	assertFrozenUntilNextEpoch(t, d, target, "")
}

// TestSlowObservationAloneDoesNotFreeze is the control: the victim is just as stuck in Observation(S), but the other
// three can't commit S until the victim has started its own StateTransition(S), so state sync has nothing to replay.
// Expect: no failed transaction, and the victim runs every round itself.
func TestSlowObservationAloneDoesNotFreeze(t *testing.T) { //nolint:paralleltest // each test runs a whole DON; together they contend for CPU and loopback ports
	d, s := startScenario(t, map[faultKey]faultKind{
		{roleVictim, "Observation"}:   faultGate,
		{rolePeer, "StateTransition"}: faultGate,
	})
	s.waitFired(t, faultKey{roleVictim, "Observation"}, 1)
	target := <-s.targetCh
	s.waitFired(t, faultKey{rolePeer, "StateTransition"}, nOracles-1)
	require.Less(t, d.committedSeqNr(t, victim), target, "nobody can have committed S yet")

	s.release(victim)
	d.rec.waitFor(t, "the victim's own StateTransition(S)", callAt(victim, "StateTransition", target))
	for i := range nOracles {
		if i != victim {
			s.release(i)
		}
	}

	last := target + 3
	d.rec.waitFor(t, "the victim to commit S+3 itself", callAt(victim, "Committed", last))
	events := d.rec.snapshot()
	for n := target; n <= last; n++ {
		assert.True(t, has(events, callAt(victim, "StateTransition", n)), "victim StateTransition(%d)", n)
		assert.True(t, has(events, callAt(victim, "Committed", n)), "victim Committed(%d)", n)
	}
	assert.False(t, has(events, logAt(victim, "could not create kv read/write transaction", target)))
}

// assertFrozenUntilNextEpoch checks that, after its fault in round S, the victim sat out every remaining round of S's
// epoch while each peer committed all of them, and was called again only in a later epoch. allowedAtS names a method
// the victim legitimately called in S before failing (StateTransition when that is the fault).
func assertFrozenUntilNextEpoch(t *testing.T, d *don, target uint64, allowedAtS string) {
	t.Helper()
	events := d.rec.snapshot()

	// S is the second round of its epoch, and libocr ends an epoch after rMax rounds, so the epoch's last round is
	// S-1+rMax-1.
	last := target - 1 + d.tm.rMax - 1

	faultIdx := slices.IndexFunc(events, func(e event) bool {
		return e.oracle == victim && e.kind == "call" && e.seqNr == target
	})
	require.GreaterOrEqual(t, faultIdx, 0, "no victim call in S")
	epochS, ok := lastEpochStart(events[:faultIdx], victim)
	require.True(t, ok, "the victim started no epoch before S")

	// The epoch ran its full rMax rounds, so "the rest of the epoch" is S+1 through last.
	assert.True(t, has(events, func(e event) bool {
		ep, epOK := fieldUint(e.fields, "e")
		return e.oracle != victim && e.kind == "log" && e.msg == "✅ committed" && e.seqNr == last && epOK && ep == epochS
	}), "a peer should have committed the epoch's last round %d in epoch %d", last, epochS)

	for n := target; n <= last; n++ {
		for i := range nOracles {
			if i != victim {
				assert.True(t, has(events, callAt(i, "Committed", n)), "oracle %d should have committed %d", i, n)
			}
		}
		assert.True(t, has(events, logAt(victim, "StateBlockReplay: 🐌✅ committed", n)),
			"the victim's KV should have reached %d by replay", n)
	}

	for _, e := range events {
		if e.oracle != victim || e.kind != "call" || e.seqNr < target || e.seqNr > last {
			continue
		}
		if e.seqNr == target && (e.method == "Observation" || e.method == allowedAtS) {
			continue
		}
		t.Errorf("victim called %s(%d) in the rest of S's epoch", e.method, e.seqNr)
	}

	resumeIdx := slices.IndexFunc(events, func(e event) bool {
		return e.oracle == victim && e.kind == "call" && e.seqNr > target
	})
	require.GreaterOrEqual(t, resumeIdx, 0, "the victim never resumed")
	resume := events[resumeIdx]
	t.Logf("fault at S=%d in epoch %d (last round %d), victim resumed at %d (%s)", target, epochS, last, resume.seqNr, resume.method)

	epochR, ok := lastEpochStart(events[:resumeIdx], victim)
	require.True(t, ok, "the victim started no epoch before resuming")
	assert.Greater(t, epochR, epochS, "the victim should resume only in a later epoch")
}

// requirePrecondition fails the test, with a clear message, if state sync replayed S only after the victim had already
// moved to a later epoch. The scenario then tests something else (a stale Observation is simply discarded).
func requirePrecondition(t *testing.T, rec *recorder, target uint64) {
	t.Helper()
	events := rec.snapshot()
	obsIdx, replayIdx := -1, -1
	for _, e := range events {
		if obsIdx < 0 && callAt(victim, "Observation", target)(e) {
			obsIdx = e.idx
		}
		if replayIdx < 0 && logAt(victim, "StateBlockReplay: 🐌✅ committed", target)(e) {
			replayIdx = e.idx
		}
	}
	require.True(t, obsIdx >= 0 && replayIdx > obsIdx, "precondition not met: replay of S should follow Observation(S)")
	for _, e := range events[obsIdx:replayIdx] {
		if e.oracle == victim && e.kind == "log" && e.msg == "starting new epoch" {
			t.Fatalf("precondition not met: the victim started a new epoch before state sync replayed S=%d", target)
		}
	}
}

func has(events []event, pred func(event) bool) bool {
	return slices.ContainsFunc(events, pred)
}

// lastEpochStart returns the epoch of the oracle's last "starting new epoch" log in events.
func lastEpochStart(events []event, oracle int) (uint64, bool) {
	for _, e := range slices.Backward(events) {
		if e.oracle == oracle && e.kind == "log" && e.msg == "starting new epoch" {
			return fieldUint(e.fields, "epoch")
		}
	}
	return 0, false
}
