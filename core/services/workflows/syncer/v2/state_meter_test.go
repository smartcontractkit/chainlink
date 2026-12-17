package v2

import (
	"encoding/hex"
	"testing"
	"time"

	commonlogger "github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/resourcemanager"
	meteringpb "github.com/smartcontractkit/chainlink-protos/metering/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// hexOwner formats a raw workflow owner the way the syncer's emit callers do.
func hexOwner(owner []byte) string {
	return hex.EncodeToString(owner)
}

// fakeStateTicker is a test-driven stateTicker: the re-emit loop's tick fires
// only when the test calls tick().
type fakeStateTicker struct {
	c chan time.Time
}

func newFakeStateTicker() *fakeStateTicker {
	return &fakeStateTicker{c: make(chan time.Time, 1)}
}

func (f *fakeStateTicker) tick() {
	f.c <- time.Now()
}

func (f *fakeStateTicker) C() <-chan time.Time {
	return f.c
}

func (f *fakeStateTicker) Stop() {}

func TestStateMeter_EmitLevel(t *testing.T) {
	t.Parallel()

	emitter := &recordingEmitter{}
	rm := newMeteringResourceManager(t, true, emitter)
	sm := NewStateMeter(commonlogger.Test(t), rm, resourcemanager.ResourceIdentity{}, nil)

	// First sight: emits the level-1 fact immediately.
	sm.EmitLevel(t.Context(), "wf-1", hexOwner([]byte{0xab}), 1700000000, 1)
	records := emitter.Records()
	require.Len(t, records, 1)
	assert.Equal(t, meteringpb.MeterAction_METER_ACTION_STATE_UPDATE, records[0].GetAction())
	require.Len(t, records[0].GetUtilizations(), 1)
	u := records[0].GetUtilizations()[0]
	assert.Equal(t, "operations", u.GetResourceType())
	assert.Equal(t, "wf-1", u.GetResourceId())
	assert.Equal(t, "0", u.GetValue(), "the state fact's value is informational zero")
	// The observed level rides in the event ID.
	assert.Regexp(t, `^wf-state\|1\|wf-1\|1700000000\|\d+$`, u.GetEventId())

	// Same level again: no emit.
	sm.EmitLevel(t.Context(), "wf-1", hexOwner([]byte{0xab}), 1700000000, 1)
	assert.Len(t, emitter.Records(), 1)

	// Level change: emits level 0 with a fresh T.
	sm.EmitLevel(t.Context(), "wf-1", hexOwner([]byte{0xab}), 1700000000, 0)
	records = emitter.Records()
	require.Len(t, records, 2)
	assert.Regexp(t, `^wf-state\|0\|wf-1\|1700000000\|\d+$`, records[1].GetUtilizations()[0].GetEventId())
}

func TestStateMeter_EmitDeleted(t *testing.T) {
	t.Parallel()

	emitter := &recordingEmitter{}
	rm := newMeteringResourceManager(t, true, emitter)
	sm := NewStateMeter(commonlogger.Test(t), rm, resourcemanager.ResourceIdentity{}, nil)

	// Never observed: nothing to release, nothing sent.
	sm.EmitDeleted(t.Context(), "wf-1")
	assert.Empty(t, emitter.Records())

	// Observed active, then deleted: emits the level-0 fact.
	sm.EmitLevel(t.Context(), "wf-1", hexOwner([]byte{0xab}), 1700000000, 1)
	sm.EmitDeleted(t.Context(), "wf-1")
	records := emitter.Records()
	require.Len(t, records, 2)
	assert.Equal(t, meteringpb.MeterAction_METER_ACTION_STATE_UPDATE, records[1].GetAction())
	assert.Regexp(t, `^wf-state\|0\|wf-1\|1700000000\|\d+$`, records[1].GetUtilizations()[0].GetEventId())

	// Already released: no second emit.
	sm.EmitDeleted(t.Context(), "wf-1")
	assert.Len(t, emitter.Records(), 2)
}

func TestStateMeter_Reemit(t *testing.T) {
	t.Parallel()

	emitter := &recordingEmitter{}
	rm := newMeteringResourceManager(t, true, emitter)

	ticker := newFakeStateTicker()
	sm := NewStateMeter(commonlogger.Test(t), rm, resourcemanager.ResourceIdentity{}, nil)
	sm.reemitTicker = func(d time.Duration) stateTicker {
		require.Equal(t, defaultStateReemitInterval, d)
		return ticker
	}
	require.NoError(t, sm.Start(t.Context()))
	t.Cleanup(func() { _ = sm.Close() })

	sm.EmitLevel(t.Context(), "wf-1", hexOwner([]byte{0xab}), 1700000000, 1)
	require.Len(t, emitter.Records(), 1)
	first := emitter.Records()[0].GetUtilizations()[0].GetEventId()

	// The re-emit pass sends the identical event ID: an unchanged fact carries
	// the stored T, so the consumer sees a touch.
	ticker.tick()
	require.Eventually(t, func() bool {
		return len(emitter.Records()) == 2
	}, time.Second, time.Millisecond)
	assert.Equal(t, first, emitter.Records()[1].GetUtilizations()[0].GetEventId(),
		"an unchanged re-emit carries the identical event ID")
}
