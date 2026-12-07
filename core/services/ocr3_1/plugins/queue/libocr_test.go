package queue

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/pb"
)

// victim is the oracle the freeze test holds back.
const victim = 2

// TestLibOCR_FollowerDropsEventsDecidedWhileFrozen reproduces CRE-7586. A follower that loses a round to state sync
// sits out the rest of its epoch, so the plugin's Committed isn't called for those rounds. Events the other nodes decide
// meanwhile must still leave the follower's local queue when it rejoins. Otherwise it observes them again every round
// until they expire.
//
// Gates force the order. The victim is held in Observation(S) until state sync has replayed S into its KV, which makes
// it lose S and sit out the epoch. The other three are held at Observation(S+1) until the events are in every queue,
// so they all vote for the events in S+1 and decide them there. With the victim out, those three are the quorum, so
// none of them can fall behind by itself.
func TestLibOCR_FollowerDropsEventsDecidedWhileFrozen(t *testing.T) { //nolint:paralleltest // runs a whole DON; DONs in parallel contend for CPU and loopback ports
	rec := newRecorder()
	gates := newFreezeGates(rec)
	d := startLibOCRDON(t, rec, gates.before)

	// The victim can replay rounds only once it has a state sync summary from every other oracle.
	for i := range donN {
		if i == victim {
			continue
		}
		rec.waitFor(t, fmt.Sprintf("the victim to receive a state sync summary from oracle %d", i), func(e event) bool {
			return e.oracle == victim && e.kind == kindLog && e.msg == msgSummary && fmt.Sprint(e.fields["sender"]) == strconv.Itoa(i)
		})
	}
	gates.arm()

	held := gates.waitHeld(t)
	s := held[victim]
	for i := range donN {
		if i != victim {
			require.Equal(t, s+1, held[i], "oracle %d should be held at S+1", i)
		}
	}

	// The others commit S without the victim, and state sync writes S into its KV while its Observation(S) is held.
	rec.waitFor(t, "state sync to replay S on the victim", logAt(victim, msgReplayed, s))
	events := rec.snapshot()
	obsS := slices.IndexFunc(events, func(e event) bool { return callOf(victim, kindCall, "Observation")(e) && e.seqNr == s })
	require.False(t, slices.ContainsFunc(events[obsS:], func(e event) bool {
		return e.oracle == victim && e.kind == kindLog && e.msg == msgEpochStart
	}), "precondition: the victim must still be in S's epoch, or libocr discards its Observation(S) as stale")
	gates.release(victim)
	rec.waitFor(t, "the victim to lose S", logAt(victim, msgKVTxnFailed, s))

	// The victim now sits out the rest of the epoch. Queue the events everywhere before anyone observes S+1.
	execIDs := d.putEverywhere(t, "evt-0", "evt-1", "evt-2")
	for i := range donN {
		if i != victim {
			gates.release(i)
		}
	}
	for i := range donN {
		if i == victim {
			continue
		}
		committed := rec.waitFor(t, fmt.Sprintf("oracle %d to commit S+1", i), func(e event) bool {
			return callOf(i, kindReturn, "Committed")(e) && e.seqNr == s+1
		})
		require.Subset(t, committed.consensus, execIDs, "precondition: S+1 decides the events on oracle %d", i)
	}

	// The victim takes part again only in a later epoch.
	resumed := rec.waitFor(t, "the victim's first Observation after S", func(e event) bool {
		return callOf(victim, kindReturn, "Observation")(e) && e.seqNr > s
	})
	require.NoError(t, resumed.err)
	require.Greater(t, resumed.seqNr, s+2, "precondition: the victim sat out the round that decided the events and the one that cleared them")
	assert.Empty(t, callsBetween(rec.snapshot(), victim, s, resumed.seqNr),
		"precondition: the victim's plugin is not called for rounds between S and its return")

	var obs pb.ConsensusQueueObservation
	require.NoError(t, proto.Unmarshal(resumed.obs, &obs))
	observed := make([]string, 0, len(obs.Events))
	for _, e := range obs.Events {
		observed = append(observed, e.ExecutionID)
	}
	queued := d.nodes[victim].queued(t)
	for _, id := range execIDs {
		assert.NotContains(t, observed, id, "the victim observes again an event decided while it was frozen")
		assert.NotContains(t, queued, id, "the victim still queues an event decided while it was frozen")
	}
}

// callsBetween lists the oracle's plugin calls for rounds strictly between from and to.
func callsBetween(events []event, oracle int, from, to uint64) []string {
	var out []string
	for _, e := range events {
		if e.oracle == oracle && e.kind == kindCall && e.seqNr > from && e.seqNr < to {
			out = append(out, fmt.Sprintf("%s(%d)", e.method, e.seqNr))
		}
	}
	return out
}

// freezeGates holds the victim at Observation(S) and every other oracle at Observation(S+1). S is the second round of
// the first epoch after arming whose leader is not the victim. Each oracle works S out from its own events, so all of
// them agree on it without any timing.
type freezeGates struct {
	rec *recorder

	mu       sync.Mutex
	minEpoch uint64 // 0 until armed
	held     map[int]bool
	heldCh   chan heldAt
	releases map[int]chan struct{}
}

type heldAt struct {
	oracle int
	seqNr  uint64
}

func newFreezeGates(rec *recorder) *freezeGates {
	g := &freezeGates{rec: rec, held: map[int]bool{}, heldCh: make(chan heldAt, donN), releases: map[int]chan struct{}{}}
	for i := range donN {
		g.releases[i] = make(chan struct{})
	}
	return g
}

// arm makes the gates hold the oracles in the first qualifying epoch after every epoch any oracle has started so far.
func (g *freezeGates) arm() {
	minEpoch := g.rec.maxEpoch() + 1
	g.mu.Lock()
	g.minEpoch = minEpoch
	g.mu.Unlock()
}

func (g *freezeGates) before(ctx context.Context, oracle int, seqNr uint64) error {
	g.mu.Lock()
	minEpoch, done := g.minEpoch, g.held[oracle]
	g.mu.Unlock()
	if minEpoch == 0 || done {
		return nil
	}
	st, ok := g.rec.epochOf(oracle)
	if !ok || st.epoch < minEpoch || !st.leaderOK || st.leader == victim || !st.firstOK {
		return nil
	}
	target := st.firstSeqNr + 1 // S
	if oracle != victim {
		target++ // S+1
	}
	if seqNr != target {
		return nil
	}

	g.mu.Lock()
	g.held[oracle] = true
	g.mu.Unlock()
	g.heldCh <- heldAt{oracle: oracle, seqNr: seqNr}
	select {
	case <-g.releases[oracle]:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *freezeGates) release(oracle int) { close(g.releases[oracle]) }

// waitHeld waits until every oracle is held, and returns the round each is held at.
func (g *freezeGates) waitHeld(t *testing.T) map[int]uint64 {
	t.Helper()
	timer := time.NewTimer(waitBound)
	defer timer.Stop()
	held := map[int]uint64{}
	for len(held) < donN {
		select {
		case h := <-g.heldCh:
			held[h.oracle] = h.seqNr
		case <-timer.C:
			t.Fatalf("timed out waiting for every oracle to be held: held %v", held)
		}
	}
	return held
}
