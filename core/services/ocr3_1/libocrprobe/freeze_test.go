package libocrprobe

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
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
	fired    map[faultKey]map[int]bool
	firedCh  map[faultKey]chan uint64 // receives the round of each oracle that fired
	gates    map[int]chan struct{}
}

func newScenario(faults map[faultKey]faultKind) *scenario {
	s := &scenario{
		faults:  faults,
		fired:   map[faultKey]map[int]bool{},
		firedCh: map[faultKey]chan uint64{},
		gates:   map[int]chan struct{}{},
	}
	for k := range faults {
		s.fired[k] = map[int]bool{}
		s.firedCh[k] = make(chan uint64, nOracles)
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
		if e.kind == "log" && e.msg == msgEpochStart {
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
	s.mu.Unlock()
	s.firedCh[key] <- seqNr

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

// waitFired waits until the fault for key has fired on n oracles and returns S, the round it fired in. It fails after
// waitBound like recorder.waitFor; t.Context is no bound here, as it is cancelled only after the test function returns.
func (s *scenario) waitFired(t *testing.T, key faultKey, n int) uint64 {
	t.Helper()
	timer := time.NewTimer(waitBound)
	defer timer.Stop()
	var seqNr uint64
	for i := range n {
		select {
		case seqNr = <-s.firedCh[key]:
		case <-timer.C:
			t.Fatalf("timed out waiting for %v to fire: fired on %d of %d oracles", key, i, n)
		}
	}
	return seqNr
}

// startScenario starts a DON with the scenario's hook and arms it.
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
			return logOf(victim, msgSummary)(e) && fmt.Sprint(e.fields["sender"]) == peerID
		})
	}
	s.arm()
	return d, s
}

// TestFollowerFreezesAfterLosingToStateSync: the victim is inside Observation(S) when the other three commit S, and
// state sync writes S into its KV before Observation returns. Expect: libocr can't open the KV transaction for S, and
// the victim calls nothing in the plugin until the next epoch, while its KV keeps advancing by replay.
func TestFollowerFreezesAfterLosingToStateSync(t *testing.T) { //nolint:paralleltest // each test runs a whole DON; together they contend for CPU and loopback ports
	d, s := startScenario(t, map[faultKey]faultKind{{roleVictim, "Observation"}: faultGate})
	target := s.waitFired(t, faultKey{roleVictim, "Observation"}, 1)

	// The outcome is decided here: release only once state sync has written S.
	d.rec.waitFor(t, "state sync to replay S on the victim", logAt(victim, msgReplayed, target))
	require.GreaterOrEqual(t, d.committedSeqNr(t, victim), target, "victim's KV should already hold S")
	// If the victim had moved to a later epoch, libocr would discard its Observation(S) as stale, which is not what
	// this test is about.
	events := d.rec.snapshot()
	obs := slices.IndexFunc(events, callAt(victim, "Observation", target))
	require.False(t, has(events[obs:], logOf(victim, msgEpochStart)),
		"precondition not met: the victim started a new epoch before state sync replayed S=%d", target)
	s.release(victim)

	d.rec.waitFor(t, "the failed KV transaction for S", logAt(victim, msgKVTxnFailed, target))
	assertFrozenUntilNextEpoch(t, d, target, "Observation")
}

// TestFollowerFreezesAfterPluginError: the victim's Observation(S) or StateTransition(S) returns an error. Expect the
// same freeze: the round commits without it and it sits out until the next epoch.
func TestFollowerFreezesAfterPluginError(t *testing.T) { //nolint:paralleltest // each test runs a whole DON; together they contend for CPU and loopback ports
	for _, method := range []string{"Observation", "StateTransition"} { //nolint:paralleltest // as above
		t.Run(method, func(t *testing.T) {
			d, s := startScenario(t, map[faultKey]faultKind{{roleVictim, method}: faultError})
			target := s.waitFired(t, faultKey{roleVictim, method}, 1)
			assertFrozenUntilNextEpoch(t, d, target, method)
		})
	}
}

// TestSlowObservationAloneDoesNotFreeze is the control: the victim is just as stuck in Observation(S), but the other
// three can't commit S until the victim has started its own StateTransition(S), so state sync has nothing to replay.
// Expect: no failed transaction, and the victim runs every round itself.
func TestSlowObservationAloneDoesNotFreeze(t *testing.T) { //nolint:paralleltest // each test runs a whole DON; together they contend for CPU and loopback ports
	d, s := startScenario(t, map[faultKey]faultKind{
		{roleVictim, "Observation"}:   faultGate,
		{rolePeer, "StateTransition"}: faultGate,
	})
	target := s.waitFired(t, faultKey{roleVictim, "Observation"}, 1)
	require.Equal(t, target, s.waitFired(t, faultKey{rolePeer, "StateTransition"}, nOracles-1), "the oracles should agree on S")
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
	var want []string
	for n := target; n <= last; n++ {
		want = append(want, fmt.Sprintf("Observation(%d)", n), fmt.Sprintf("StateTransition(%d)", n), fmt.Sprintf("Committed(%d)", n))
	}
	assert.Equal(t, want, callsIn(events, victim, target, last), "the victim's plugin calls from S to S+3")
	assert.False(t, has(events, logAt(victim, msgKVTxnFailed, target)), "the victim's KV transaction for S should not fail")
}

// assertFrozenUntilNextEpoch waits for the victim to commit a round after S, then checks that after its fault in S it
// sat out the rest of S's epoch while every peer committed each round of it, and was called again only in a later
// epoch. faulted is the method that failed in S; the victim's calls in S stop there.
func assertFrozenUntilNextEpoch(t *testing.T, d *don, target uint64, faulted string) {
	t.Helper()
	d.rec.waitFor(t, "the victim to commit a later round itself", func(e event) bool {
		return callOf(victim, "Committed")(e) && e.seqNr > target
	})
	events := d.rec.snapshot()

	// S is the second round of its epoch, and libocr ends an epoch after rMax rounds.
	last := target - 1 + d.tm.rMax - 1
	_, epochS := lastEpochStart(events[:slices.IndexFunc(events, callAt(victim, "Observation", target))], victim)
	assert.True(t, has(events, func(e event) bool {
		ep, _ := fieldUint(e.fields, "e")
		return e.oracle != victim && e.kind == "log" && e.msg == msgCommitted && e.seqNr == last && ep == epochS
	}), "the epoch should run its full rMax rounds: a peer should commit its last round %d in epoch %d", last, epochS)

	wantCalls := []string{fmt.Sprintf("Observation(%d)", target)}
	if faulted == "StateTransition" {
		wantCalls = append(wantCalls, fmt.Sprintf("StateTransition(%d)", target))
	}
	assert.Equal(t, wantCalls, callsIn(events, victim, target, last), "the victim's plugin calls from S to the end of its epoch")

	var wantRounds []string
	for n := target; n <= last; n++ {
		wantRounds = append(wantRounds, strconv.FormatUint(n, 10))
	}
	for i := range nOracles {
		if i != victim {
			assert.Equal(t, wantRounds, roundsIn(events, callOf(i, "Committed"), target, last), "rounds oracle %d committed", i)
		}
	}
	assert.Equal(t, wantRounds, roundsIn(events, logOf(victim, msgReplayed), target, last), "rounds the victim's KV reached by replay")

	resume := slices.IndexFunc(events, func(e event) bool { return e.oracle == victim && e.kind == "call" && e.seqNr > target })
	_, epochR := lastEpochStart(events[:resume], victim)
	assert.Greater(t, epochR, epochS, "the victim should be called again only in a later epoch")
	t.Logf("fault at S=%d in epoch %d (last round %d), victim called again at %s in epoch %d",
		target, epochS, last, events[resume].callString(), epochR)
}

// callsIn lists an oracle's plugin calls for rounds from..to, in the order it made them.
func callsIn(events []event, oracle int, from, to uint64) []string {
	var out []string
	for _, e := range events {
		if e.oracle == oracle && e.kind == "call" && e.seqNr >= from && e.seqNr <= to {
			out = append(out, e.callString())
		}
	}
	return out
}

// roundsIn lists the seqNrs in from..to of the events matching pred, in the order they happened. They are strings so
// a failed comparison prints them in decimal (testify prints uint64s in hex).
func roundsIn(events []event, pred func(event) bool, from, to uint64) []string {
	var out []string
	for _, e := range events {
		if pred(e) && e.seqNr >= from && e.seqNr <= to {
			out = append(out, strconv.FormatUint(e.seqNr, 10))
		}
	}
	return out
}
