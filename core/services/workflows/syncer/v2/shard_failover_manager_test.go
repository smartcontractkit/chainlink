package v2

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	"google.golang.org/protobuf/proto"

	ragetypes "github.com/smartcontractkit/libocr/ragep2p/types"

	commoncap "github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/contexts"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/cresettings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	sdkpb "github.com/smartcontractkit/chainlink-protos/cre/go/sdk"
	ringpb "github.com/smartcontractkit/chainlink-protos/ring/go"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/remote/sharding"
	remotetypes "github.com/smartcontractkit/chainlink/v2/core/capabilities/remote/types"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/shardownership"
	v2 "github.com/smartcontractkit/chainlink/v2/core/services/workflows/v2"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/v2/triggers"
)

// --- test doubles ---

// fakeDispatcher implements remotetypes.Dispatcher for integration tests.
// It routes messages to receivers registered via SetReceiverForMethod, just
// like the real dispatcher, keyed by (capID, donID, method).
type fakeDispatcher struct {
	mu        sync.Mutex
	receivers map[string]remotetypes.Receiver
	sendErr   error
}

func newFakeDispatcher() *fakeDispatcher {
	return &fakeDispatcher{receivers: make(map[string]remotetypes.Receiver)}
}

func (d *fakeDispatcher) key(capID string, donID uint32, method string) string {
	return capID + ":" + uintToStr(donID) + ":" + method
}

func (d *fakeDispatcher) SetReceiverForMethod(capabilityID string, donID uint32, method string, receiver remotetypes.Receiver) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	k := d.key(capabilityID, donID, method)
	if _, ok := d.receivers[k]; ok {
		return &ReceiverExistsError{k}
	}
	d.receivers[k] = receiver
	return nil
}

func (d *fakeDispatcher) RemoveReceiverForMethod(capabilityID string, donID uint32, method string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.receivers, d.key(capabilityID, donID, method))
}

func (d *fakeDispatcher) Send(peerID ragetypes.PeerID, msgBody *remotetypes.MessageBody) error {
	if d.sendErr != nil {
		return d.sendErr
	}
	// Route to the receiver registered for this message's routing key.
	k := d.key(msgBody.CapabilityId, msgBody.CapabilityDonId, msgBody.CapabilityMethod)
	d.mu.Lock()
	rcv, ok := d.receivers[k]
	d.mu.Unlock()
	if ok {
		// Set sender so the receiver can validate quorum.
		msgBody.Sender = peerID[:]
		rcv.Receive(context.Background(), msgBody)
	}
	return nil
}

func (d *fakeDispatcher) SetReceiver(string, uint32, remotetypes.Receiver) error { return nil }
func (d *fakeDispatcher) RemoveReceiver(string, uint32)                          {}
func (d *fakeDispatcher) Start(context.Context) error                            { return nil }
func (d *fakeDispatcher) Close() error                                           { return nil }
func (d *fakeDispatcher) Ready() error                                           { return nil }
func (d *fakeDispatcher) HealthReport() map[string]error                         { return nil }
func (d *fakeDispatcher) Name() string                                           { return "fakeDispatcher" }

type ReceiverExistsError struct{ key string }

func (e *ReceiverExistsError) Error() string { return "receiver already exists for " + e.key }

// fakeShardResolver implements both ShardResolver and AllShardsResolver.
type fakeShardResolver struct {
	shards []uint32
	dons   map[uint32]commoncap.DON
}

func (r *fakeShardResolver) ResolveShard(_ context.Context, _ string, _ string) (uint32, bool, error) {
	if len(r.shards) == 0 {
		return 0, false, nil
	}
	return r.shards[0], true, nil
}

func (r *fakeShardResolver) ResolveShards(_ context.Context, workflowIDs []string, _ []string) (map[string]uint32, error) {
	result := make(map[string]uint32, len(workflowIDs))
	for _, wf := range workflowIDs {
		if len(r.shards) > 0 {
			result[wf] = r.shards[0]
		}
	}
	return result, nil
}

func (r *fakeShardResolver) ResolveAllShards(_ context.Context, _ string, _ string) ([]uint32, bool, error) {
	return r.shards, len(r.shards) > 0, nil
}

// fakeDonSubscriber immediately delivers a DON on Subscribe.
type fakeDonSubscriber struct {
	don commoncap.DON
}

func (s *fakeDonSubscriber) NotifyDonSet(don commoncap.DON) { s.don = don }
func (s *fakeDonSubscriber) WaitForDon(_ context.Context) (commoncap.DON, error) {
	return s.don, nil
}

func (s *fakeDonSubscriber) Subscribe(_ context.Context) (<-chan commoncap.DON, func(), error) {
	ch := make(chan commoncap.DON, 1)
	ch <- s.don
	return ch, func() {}, nil
}

// --- helpers ---

func makePeerID(b byte) ragetypes.PeerID {
	var id ragetypes.PeerID
	id[0] = b
	return id
}

func makeDON(id uint32, f uint8, members ...ragetypes.PeerID) commoncap.DON {
	return commoncap.DON{ID: id, F: f, Members: members}
}

func uintToStr(n uint32) string {
	if n == 0 {
		return "0"
	}
	var buf [10]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// shardDonLookup creates a lookup function that returns a DON for a given shard ID.
func shardDonLookup(dons map[uint32]commoncap.DON) func(ctx context.Context, shardID uint32) *commoncap.DON {
	return func(_ context.Context, shardID uint32) *commoncap.DON {
		if don, ok := dons[shardID]; ok {
			return &don
		}
		return nil
	}
}

// TestShardFailoverManager_MultipleWorkflowsSharedDispatcher proves that
// multiple ShardFailoverManager instances (one per workflow) sharing the same
// dispatcher and communicator can all wire failover and route
// ExecutionStatusUpdate messages without the second registration failing with
// "receiver already exists" — the exact problem the reviewer identified.
//
// With the OLD code (each manager calling Dispatcher.SetReceiverForMethod
// directly), the second manager's wireFailover would fail because the
// dispatcher already has a receiver for (capID, donID, method). With the fix
// (shared ShardFailoverCommunicator that registers once and routes
// internally), both managers wire successfully and each receives only its own
// workflow's messages.
func TestShardFailoverManager_MultipleWorkflowsSharedDispatcher(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// Two shard DONs: primary (DON 1) and secondary (DON 2).
	primaryDON := makeDON(1, 1, makePeerID(10), makePeerID(11), makePeerID(12), makePeerID(13))
	secondaryDON := makeDON(2, 1, makePeerID(20), makePeerID(21), makePeerID(22), makePeerID(23))
	dons := map[uint32]commoncap.DON{1: primaryDON, 2: secondaryDON}

	disp := newFakeDispatcher()
	donSub := &fakeDonSubscriber{don: secondaryDON}

	// Shared communicator — one instance for all workflows, registered once.
	comm := sharding.NewShardFailoverCommunicator(disp, secondaryDON.ID, logger.Test(t))

	// Shard resolver: this node (secondary, DON 2) is assigned shards [1, 2].
	// Shard 0 is primary, shard 1 is secondary.
	resolver := &fakeShardResolver{
		shards: []uint32{1, 2},
		dons:   dons,
	}

	shardDonLookupFn := shardDonLookup(dons)

	// Create two managers for two different workflows, sharing the same
	// dispatcher and communicator — exactly as the handler does.
	makeManager := func(workflowID string) *ShardFailoverManager {
		return NewShardFailoverManager(ShardFailoverManagerConfig{
			ShardingEnabled: true,
			MyShardIndex:    2,
			WorkflowID:      workflowID,
			WorkflowOwner:   "0xowner",
			ShardResolver:   resolver,
			ShardDonLookup:  shardDonLookupFn,
			DonSubscriber:   donSub,
			Failover: FailoverConfig{
				Communicator: comm,
			},
			Logger: logger.Test(t),
		})
	}

	mgr1 := makeManager("wf-1")
	mgr2 := makeManager("wf-2")

	// Both managers must wire failover successfully. With the old code,
	// mgr2.wireFailover would fail because mgr1 already registered a receiver
	// for the same (capID, donID, method) key on the dispatcher.
	require.NoError(t, mgr1.wireFailover(ctx), "first manager must wire failover")
	t.Cleanup(func() {
		comm.UnregisterHandler("wf-1")
		_ = comm.Close()
	})

	require.NoError(t, mgr2.wireFailover(ctx), "second manager must wire failover — this is the bug the reviewer identified")
	t.Cleanup(func() { comm.UnregisterHandler("wf-2") })

	// Verify the communicator registered exactly one receiver with the dispatcher.
	disp.mu.Lock()
	assert.Len(t, disp.receivers, 1, "dispatcher should have exactly one receiver (shared communicator)")
	disp.mu.Unlock()

	// Now prove messages route to the correct workflow handler.
	// Simulate the primary (DON 1) sending ExecutionStatusUpdate to the
	// secondary (DON 2) for each workflow.
	wf1Received := make(chan *ringpb.ExecutionStatusUpdate, 1)
	wf2Received := make(chan *ringpb.ExecutionStatusUpdate, 1)

	comm.RegisterHandler("wf-1", primaryDON, func(msg *ringpb.ExecutionStatusUpdate) {
		wf1Received <- msg
	})
	comm.RegisterHandler("wf-2", primaryDON, func(msg *ringpb.ExecutionStatusUpdate) {
		wf2Received <- msg
	})

	// Helper to send a status update from primary to secondary via the
	// communicator (simulating what the primary's forwardExecutionStatus does).
	sendStatusUpdate := func(workflowID, triggerEventID string, status ringpb.ExecutionStatus) {
		msg := &ringpb.ExecutionStatusUpdate{
			WorkflowId:     workflowID,
			TriggerEventId: triggerEventID,
			TriggerIndex:   0,
			Status:         status,
			PrimaryDonId:   primaryDON.ID,
		}
		payload, _ := proto.Marshal(msg)
		messageID := workflowID + ":" + triggerEventID + ":0"

		// Send from each primary member to simulate quorum (2F+1 = 3).
		for _, peer := range primaryDON.Members[:3] {
			body := &remotetypes.MessageBody{
				CapabilityId:     sharding.ShardExecutionStatusUpdateCapabilityID,
				Method:           remotetypes.MethodExecutionStatusUpdate,
				CapabilityMethod: remotetypes.MethodExecutionStatusUpdate,
				CapabilityDonId:  secondaryDON.ID,
				CallerDonId:      primaryDON.ID,
				Payload:          payload,
				MessageId:        []byte(messageID),
			}
			// Route through the fake dispatcher as if the message arrived over p2p.
			require.NoError(t, disp.Send(peer, body))
		}
	}

	// Send for wf-1
	sendStatusUpdate("wf-1", "evt-1", ringpb.ExecutionStatus_EXECUTION_STATUS_SYSTEM_ERROR)
	select {
	case got := <-wf1Received:
		assert.Equal(t, "wf-1", got.WorkflowId)
		assert.Equal(t, "evt-1", got.TriggerEventId)
	case <-time.After(2 * time.Second):
		t.Fatal("timeout: wf-1 handler not called")
	}

	// Send for wf-2
	sendStatusUpdate("wf-2", "evt-2", ringpb.ExecutionStatus_EXECUTION_STATUS_SUCCESS)
	select {
	case got := <-wf2Received:
		assert.Equal(t, "wf-2", got.WorkflowId)
		assert.Equal(t, "evt-2", got.TriggerEventId)
	case <-time.After(2 * time.Second):
		t.Fatal("timeout: wf-2 handler not called")
	}

	// Verify wf-1 did NOT receive wf-2's message and vice versa.
	select {
	case <-wf1Received:
		t.Fatal("wf-1 handler should not receive wf-2's message")
	case <-wf2Received:
		t.Fatal("wf-2 handler should not receive wf-1's message")
	default:
	}
}

// TestShardFailoverManager_DispatcherRejectsDuplicateReceiver is a regression
// test ensuring the dispatcher rejects a second receiver registration for the
// same (capID, donID, method) key. The shared communicator relies on this
// invariant — it registers exactly once and routes internally.
func TestShardFailoverManager_DispatcherRejectsDuplicateReceiver(t *testing.T) {
	t.Parallel()

	disp := newFakeDispatcher()

	err1 := disp.SetReceiverForMethod(
		sharding.ShardExecutionStatusUpdateCapabilityID, 2,
		remotetypes.MethodExecutionStatusUpdate,
		&noopReceiver{},
	)
	require.NoError(t, err1, "first registration must succeed")

	err2 := disp.SetReceiverForMethod(
		sharding.ShardExecutionStatusUpdateCapabilityID, 2,
		remotetypes.MethodExecutionStatusUpdate,
		&noopReceiver{},
	)
	require.Error(t, err2, "duplicate registration for the same routing key must fail")
}

type noopReceiver struct{}

func (r *noopReceiver) Receive(context.Context, *remotetypes.MessageBody) {}

// Ensure fakeDonNotifier satisfies the interface.
var _ capabilities.DonSubscriber = (*fakeDonSubscriber)(nil)

// newTestShardFailoverManager wraps engine in a manager that is never started,
// so the sharding collaborators are left nil.
func newTestShardFailoverManager(t *testing.T, engine v2.WorkflowEngine) *ShardFailoverManager {
	t.Helper()
	m := NewShardFailoverManager(ShardFailoverManagerConfig{
		ShardingEnabled: true,
		WorkflowID:      "wf-1",
		WorkflowOwner:   "0xowner",
		Logger:          logger.Test(t),
	})
	m.SetEngine(engine)
	return m
}

// TestShardFailoverManager_DelegatesIsCoordinated covers the classification of
// the wrapper a sharded node registers, which must follow the engine it wraps.
func TestShardFailoverManager_DelegatesIsCoordinated(t *testing.T) {
	t.Parallel()

	t.Run("wrapping a legacy engine reports legacy", func(t *testing.T) {
		t.Parallel()
		m := newTestShardFailoverManager(t, &mockEngine{})
		require.False(t, m.IsCoordinated())
	})

	t.Run("wrapping a coordinated engine reports coordinated", func(t *testing.T) {
		t.Parallel()
		m := newTestShardFailoverManager(t, &fakeCoordinatedDrainableEngine{})
		require.True(t, m.IsCoordinated())
	})
}

const (
	testMyDONID    = uint32(1)
	testOtherDONID = uint32(2)
)

// recordingEngine is a coordinated v2.WorkflowEngine that records the events
// delivered to ExecuteTrigger and the tenant on each call's context.
type recordingEngine struct {
	mockEngine
	subs    []*sdkpb.TriggerSubscription
	subErr  error
	execErr error

	mu       sync.Mutex
	executed []string
	tenants  []contexts.CRE
}

func (e *recordingEngine) IsCoordinated() bool { return true }

func (e *recordingEngine) Subscribe(context.Context) ([]*sdkpb.TriggerSubscription, error) {
	return e.subs, e.subErr
}

func (e *recordingEngine) ExecuteTrigger(ctx context.Context, event triggers.CoordinatedEvent) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.executed = append(e.executed, event.Event.Event.ID)
	e.tenants = append(e.tenants, contexts.CREValue(ctx))
	return e.execErr
}

// executedIDs returns the IDs of the events delivered so far, in order.
func (e *recordingEngine) executedIDs() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.executed...)
}

func (e *recordingEngine) executionTenants() []contexts.CRE {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]contexts.CRE(nil), e.tenants...)
}

func (e *recordingEngine) Tenant() contexts.CRE {
	return contexts.CRE{Org: "org-1", Owner: "0xowner", Workflow: "wf-1"}
}

// erroringShardResolver fails every lookup, as an unreachable orchestrator would.
type erroringShardResolver struct{}

func (erroringShardResolver) ResolveShard(context.Context, string, string) (uint32, bool, error) {
	return 0, false, errors.New("orchestrator unavailable")
}

func (erroringShardResolver) ResolveShards(context.Context, []string, []string) (map[string]uint32, error) {
	return nil, errors.New("orchestrator unavailable")
}

var _ shardownership.ShardResolver = erroringShardResolver{}

var (
	// ownerResolver makes this node (testMyDONID) the primary shard.
	ownerResolver = &fakeShardResolver{shards: []uint32{testMyDONID, testOtherDONID}}

	// secondaryResolver makes this node the secondary shard: listed, but not the owner.
	secondaryResolver = &fakeShardResolver{shards: []uint32{testOtherDONID, testMyDONID}}
)

// newAdmissionTestManager wraps engine in a manager for testMyDONID that is
// never started. cfg supplies the sharding and failover settings under test.
func newAdmissionTestManager(t *testing.T, engine v2.WorkflowEngine, cfg ShardFailoverManagerConfig) *ShardFailoverManager {
	t.Helper()
	cfg.MyDONID = testMyDONID
	cfg.WorkflowID = "wf-1"
	cfg.WorkflowOwner = "0xowner"
	cfg.Logger = logger.Test(t)
	m := NewShardFailoverManager(cfg)
	m.SetEngine(engine)
	return m
}

func testCoordinatedEvent(id string) triggers.CoordinatedEvent {
	return triggers.CoordinatedEvent{
		WorkflowID:   "wf-1",
		TriggerCapID: "cron-trigger@1.0.0",
		Event:        commoncap.TriggerResponse{Event: commoncap.TriggerEvent{ID: id}},
	}
}

// TestShardFailoverManager_Subscribe covers trigger registration on the
// coordinated path. The coordinator subscribes through the manager, which must
// hand back the wrapped engine's subscriptions.
func TestShardFailoverManager_Subscribe(t *testing.T) {
	t.Parallel()

	t.Run("returns the engine's subscriptions", func(t *testing.T) {
		t.Parallel()
		want := []*sdkpb.TriggerSubscription{{Id: "cron-trigger@1.0.0", Method: "Trigger"}}
		m := newTestShardFailoverManager(t, &recordingEngine{subs: want})

		got, err := m.Subscribe(t.Context())
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("passes through the engine's error", func(t *testing.T) {
		t.Parallel()
		wantErr := errors.New("subscribe failed")
		m := newTestShardFailoverManager(t, &recordingEngine{subErr: wantErr})

		_, err := m.Subscribe(t.Context())
		require.ErrorIs(t, err, wantErr)
	})
}

// TestShardFailoverManager_Admit covers admission on the coordinated path. The
// coordinated engine never calls OnTriggerAdmission, so the trigger coordinator
// calls Admit before enqueueing. Admit only decides: it never delivers.
func TestShardFailoverManager_Admit(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		cfg        ShardFailoverManagerConfig
		wantErr    error
		wantCached bool
	}{
		{
			name: "sharding disabled admits",
			cfg:  ShardFailoverManagerConfig{ShardingEnabled: false, ShardResolver: secondaryResolver},
		},
		{
			name: "owner admits",
			cfg:  ShardFailoverManagerConfig{ShardingEnabled: true, ShardResolver: ownerResolver},
		},
		{
			name: "secondary with failover enabled caches",
			cfg: ShardFailoverManagerConfig{
				ShardingEnabled: true, ShardResolver: secondaryResolver, Failover: FailoverConfig{ShardingFailoverGate: limits.NewGateLimiter(true)},
			},
			wantErr:    triggers.ErrAdmissionCached,
			wantCached: true,
		},
		{
			name: "non-owner with failover disabled is denied",
			cfg: ShardFailoverManagerConfig{
				ShardingEnabled: true, ShardResolver: secondaryResolver, Failover: FailoverConfig{ShardingFailoverGate: limits.NewGateLimiter(false)},
			},
			wantErr: triggers.ErrAdmissionDenied,
		},
		{
			name:    "non-owner without a failover gate is denied",
			cfg:     ShardFailoverManagerConfig{ShardingEnabled: true, ShardResolver: secondaryResolver},
			wantErr: triggers.ErrAdmissionDenied,
		},
		{
			name:    "orchestrator error is denied",
			cfg:     ShardFailoverManagerConfig{ShardingEnabled: true, ShardResolver: erroringShardResolver{}},
			wantErr: triggers.ErrAdmissionDenied,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			engine := &recordingEngine{}
			m := newAdmissionTestManager(t, engine, tc.cfg)

			err := m.Admit(t.Context(), testCoordinatedEvent("evt-1"))
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}

			assert.Empty(t, engine.executedIDs(), "Admit never delivers to the engine")
			_, gotCached := m.cache["evt-1"]
			assert.Equal(t, tc.wantCached, gotCached, "event cached for failover")
		})
	}
}

// TestShardFailoverManager_ExecuteTrigger covers delivery on the coordinated
// path. The event already passed Admit before it was queued, so ExecuteTrigger
// delegates without checking ownership again.
func TestShardFailoverManager_ExecuteTrigger(t *testing.T) {
	t.Parallel()

	t.Run("delivers without an ownership check", func(t *testing.T) {
		t.Parallel()
		engine := &recordingEngine{}
		// A secondary would be cached by Admit. ExecuteTrigger must not look.
		m := newAdmissionTestManager(t, engine, ShardFailoverManagerConfig{
			ShardingEnabled: true, ShardResolver: secondaryResolver, Failover: FailoverConfig{ShardingFailoverGate: limits.NewGateLimiter(true)},
		})

		require.NoError(t, m.ExecuteTrigger(t.Context(), testCoordinatedEvent("evt-1")))
		assert.Equal(t, []string{"evt-1"}, engine.executedIDs())
		assert.Empty(t, m.cache)
	})

	t.Run("engine error passes through", func(t *testing.T) {
		t.Parallel()
		engine := &recordingEngine{execErr: v2.ErrEngineDraining}
		m := newAdmissionTestManager(t, engine, ShardFailoverManagerConfig{ShardingEnabled: true, ShardResolver: ownerResolver})

		require.ErrorIs(t, m.ExecuteTrigger(t.Context(), testCoordinatedEvent("evt-1")), v2.ErrEngineDraining)
		assert.Equal(t, []string{"evt-1"}, engine.executedIDs())
	})
}

// blockingShardResolver stands in for an unresponsive orchestrator: ResolveShard
// blocks until its context ends, then fails the way a real resolver would.
type blockingShardResolver struct {
	started  chan struct{}
	deadline chan time.Time
}

func newBlockingShardResolver() *blockingShardResolver {
	return &blockingShardResolver{started: make(chan struct{}, 1), deadline: make(chan time.Time, 1)}
}

func (r *blockingShardResolver) ResolveShard(ctx context.Context, _ string, _ string) (uint32, bool, error) {
	deadline, _ := ctx.Deadline()
	r.deadline <- deadline
	r.started <- struct{}{}
	<-ctx.Done()
	return 0, false, fmt.Errorf("orchestrator unavailable: %w", ctx.Err())
}

func (r *blockingShardResolver) ResolveShards(context.Context, []string, []string) (map[string]uint32, error) {
	return nil, errors.New("not implemented")
}

// TestShardFailoverManager_AdmitBlockingResolver covers a shard ownership lookup
// that never returns, on the coordinated path. The lookup is bounded, and
// cancelling the caller's context cuts it short without a verdict: no denial, so
// the coordinator does not ACK, and no caching.
func TestShardFailoverManager_AdmitBlockingResolver(t *testing.T) {
	t.Parallel()

	resolver := newBlockingShardResolver()
	m := newAdmissionTestManager(t, &recordingEngine{}, ShardFailoverManagerConfig{
		ShardingEnabled: true, ShardResolver: resolver, Failover: FailoverConfig{ShardingFailoverGate: limits.NewGateLimiter(true)},
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	admitted := make(chan error, 1)
	start := time.Now()
	go func() { admitted <- m.Admit(ctx, testCoordinatedEvent("evt-1")) }()

	select {
	case <-resolver.started:
	case <-time.After(5 * time.Second):
		t.Fatal("ownership lookup never started")
	}
	deadline := <-resolver.deadline
	require.False(t, deadline.IsZero(), "the lookup must be bounded even if the caller sets no deadline")
	assert.WithinDuration(t, start.Add(cresettings.Default.ShardOwnershipCheckTimeout.DefaultValue), deadline, 5*time.Second)

	cancel()
	select {
	case err := <-admitted:
		require.ErrorIs(t, err, context.Canceled)
		require.NotErrorIs(t, err, triggers.ErrAdmissionDenied, "a cut-short lookup must not be ACKed as a denial")
		require.NotErrorIs(t, err, triggers.ErrAdmissionCached)
	case <-time.After(5 * time.Second):
		t.Fatal("Admit did not return after its context was cancelled")
	}
	assert.Empty(t, m.cache, "a cut-short lookup must not cache the event")
}

// TestShardFailoverManager_ShardOwnershipCheckTimeout covers where the bound on
// one ownership lookup comes from. A configured limiter sets it. A nil limiter
// or a non-positive value falls back to the cresettings default, so the lookup
// is never left unbounded.
func TestShardFailoverManager_ShardOwnershipCheckTimeout(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		limiter limits.TimeLimiter
		want    time.Duration
	}{
		{"nil limiter uses the default", nil, cresettings.Default.ShardOwnershipCheckTimeout.DefaultValue},
		{"configured", limits.NewTimeLimiter(2 * time.Minute), 2 * time.Minute},
		{"zero uses the default", limits.NewTimeLimiter(0), cresettings.Default.ShardOwnershipCheckTimeout.DefaultValue},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			resolver := newBlockingShardResolver()
			m := newAdmissionTestManager(t, &recordingEngine{}, ShardFailoverManagerConfig{
				ShardingEnabled: true, ShardResolver: resolver, ShardOwnershipCheckTimeout: tc.limiter,
				Failover: FailoverConfig{ShardingFailoverGate: limits.NewGateLimiter(true)},
			})

			ctx, cancel := context.WithCancel(t.Context())
			admitted := make(chan error, 1)
			start := time.Now()
			go func() { admitted <- m.Admit(ctx, testCoordinatedEvent("evt-1")) }()

			var deadline time.Time
			select {
			case deadline = <-resolver.deadline:
			case <-time.After(5 * time.Second):
				t.Fatal("ownership lookup never started")
			}
			cancel()
			require.ErrorIs(t, <-admitted, context.Canceled)
			assert.WithinDuration(t, start.Add(tc.want), deadline, 5*time.Second)
		})
	}
}

// TestShardFailoverManager_CachedEventOnStatusUpdate covers failover on the
// coordinated path. An event the secondary cached in Admit is dropped
// when the primary reports an outcome, and replayed on a system error. Replay
// goes straight to the wrapped engine.
func TestShardFailoverManager_CachedEventOnStatusUpdate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		status       ringpb.ExecutionStatus
		wantExecuted []string
		wantCached   bool
	}{
		{name: "success drops the event", status: ringpb.ExecutionStatus_EXECUTION_STATUS_SUCCESS},
		{name: "user error drops the event", status: ringpb.ExecutionStatus_EXECUTION_STATUS_USER_ERROR},
		{
			name:         "system error replays the event",
			status:       ringpb.ExecutionStatus_EXECUTION_STATUS_SYSTEM_ERROR,
			wantExecuted: []string{"evt-1"},
		},
		{
			name:       "unspecified keeps the event cached",
			status:     ringpb.ExecutionStatus_EXECUTION_STATUS_UNSPECIFIED,
			wantCached: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			engine := &recordingEngine{}
			m := newAdmissionTestManager(t, engine, ShardFailoverManagerConfig{
				ShardingEnabled: true, ShardResolver: secondaryResolver, Failover: FailoverConfig{ShardingFailoverGate: limits.NewGateLimiter(true)},
			})
			require.ErrorIs(t, m.Admit(t.Context(), testCoordinatedEvent("evt-1")), triggers.ErrAdmissionCached)

			m.HandleExecutionStatusUpdate(&ringpb.ExecutionStatusUpdate{
				WorkflowId:     "wf-1",
				ExecutionId:    "exec-1",
				TriggerEventId: "evt-1",
				Status:         tc.status,
			})
			m.replayWG.Wait()

			assert.Equal(t, tc.wantExecuted, engine.executedIDs(), "events delivered to the engine")
			_, gotCached := m.cache["evt-1"]
			assert.Equal(t, tc.wantCached, gotCached, "event cached for failover")
		})
	}
}

// TestShardFailoverManager_StatusUpdateAfterSwap covers a node that starts as
// primary and becomes secondary while its engine keeps running. It must act on
// the statuses of the new primary.
func TestShardFailoverManager_StatusUpdateAfterSwap(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		status       ringpb.ExecutionStatus
		wantExecuted []string
	}{
		{name: "success drops the event", status: ringpb.ExecutionStatus_EXECUTION_STATUS_SUCCESS},
		{
			name:         "system error replays the event",
			status:       ringpb.ExecutionStatus_EXECUTION_STATUS_SYSTEM_ERROR,
			wantExecuted: []string{"evt-1"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			myDON := makeDON(testMyDONID, 1, makePeerID(10), makePeerID(11), makePeerID(12), makePeerID(13))
			otherDON := makeDON(testOtherDONID, 1, makePeerID(20), makePeerID(21), makePeerID(22), makePeerID(23))
			resolver := &fakeShardResolver{shards: []uint32{myDON.ID, otherDON.ID}}
			disp := newFakeDispatcher()
			comm := sharding.NewShardFailoverCommunicator(disp, myDON.ID, logger.Test(t))
			t.Cleanup(func() { assert.NoError(t, comm.Close()) })
			engine := &recordingEngine{}
			m := newAdmissionTestManager(t, engine, ShardFailoverManagerConfig{
				ShardingEnabled: true,
				ShardResolver:   resolver,
				ShardDonLookup:  shardDonLookup(map[uint32]commoncap.DON{myDON.ID: myDON, otherDON.ID: otherDON}),
				DonSubscriber:   &fakeDonSubscriber{don: myDON},
				Failover:        FailoverConfig{ShardingFailoverGate: limits.NewGateLimiter(true), Communicator: comm},
			})
			require.NoError(t, m.wireFailover(t.Context()))
			require.NoError(t, m.Admit(t.Context(), testCoordinatedEvent("evt-0")), "primary before the swap")

			resolver.shards = []uint32{otherDON.ID, myDON.ID}
			require.ErrorIs(t, m.Admit(t.Context(), testCoordinatedEvent("evt-1")), triggers.ErrAdmissionCached)

			payload, err := proto.Marshal(&ringpb.ExecutionStatusUpdate{
				WorkflowId:     m.cfg.WorkflowID,
				ExecutionId:    "exec-1",
				TriggerEventId: "evt-1",
				Status:         tc.status,
				PrimaryDonId:   otherDON.ID,
			})
			require.NoError(t, err)
			for _, peer := range otherDON.Members[:3] {
				require.NoError(t, disp.Send(peer, &remotetypes.MessageBody{
					CapabilityId:     sharding.ShardExecutionStatusUpdateCapabilityID,
					Method:           remotetypes.MethodExecutionStatusUpdate,
					CapabilityMethod: remotetypes.MethodExecutionStatusUpdate,
					CapabilityDonId:  myDON.ID,
					CallerDonId:      otherDON.ID,
					Payload:          payload,
				}))
			}
			m.replayWG.Wait()

			assert.Equal(t, tc.wantExecuted, engine.executedIDs(), "events delivered to the engine")
			assert.Empty(t, m.cacheIDs(), "events left in the cache")
		})
	}
}

// --- automatic failover (CRE-SHARD-M5-3) test doubles ---

type fakeGateLimiter struct {
	mu   sync.Mutex
	open bool
}

func (g *fakeGateLimiter) Limit(context.Context) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.open, nil
}

func (g *fakeGateLimiter) AllowErr(ctx context.Context) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.open {
		return limits.ErrorNotAllowed{}
	}
	return nil
}

func (g *fakeGateLimiter) IsOpen(ctx context.Context) (bool, error) {
	return g.Limit(ctx)
}

func (g *fakeGateLimiter) Close() error { return nil }

func (g *fakeGateLimiter) setOpen(open bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.open = open
}

type fakeWindowLimiter struct {
	window time.Duration
}

func (w *fakeWindowLimiter) Limit(context.Context) (time.Duration, error) {
	return w.window, nil
}

func (w *fakeWindowLimiter) WithTimeout(ctx context.Context) (context.Context, func(), error) {
	window, _ := w.Limit(ctx)
	timeoutCtx, cancel := context.WithTimeout(ctx, window)
	return timeoutCtx, cancel, nil
}

func (w *fakeWindowLimiter) Close() error { return nil }

type switchableShardResolver struct {
	mu       sync.Mutex
	ownerDON uint32
	found    bool
}

func (r *switchableShardResolver) ResolveShard(context.Context, string, string) (uint32, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ownerDON, r.found, nil
}

func (r *switchableShardResolver) ResolveShards(_ context.Context, workflowIDs []string, _ []string) (map[string]uint32, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	result := make(map[string]uint32, len(workflowIDs))
	for _, wf := range workflowIDs {
		result[wf] = r.ownerDON
	}
	return result, nil
}

func (r *switchableShardResolver) setOwner(donID uint32) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ownerDON = donID
}

func timeoutBasedFailoverTestEvent(id string) triggers.CoordinatedEvent {
	return triggers.CoordinatedEvent{
		WorkflowID:   "wf-1",
		TriggerCapID: "cron-trigger",
		Event:        commoncap.TriggerResponse{Event: commoncap.TriggerEvent{ID: id}},
	}
}

// newTimeoutBasedFailoverManager builds a secondary-shard manager (DON 2, owner DON 1);
// a nil gate or window leaves automatic failover unconfigured.
func newTimeoutBasedFailoverManager(t *testing.T, eng *recordingEngine, gate *fakeGateLimiter, window *fakeWindowLimiter, resolver *switchableShardResolver) *ShardFailoverManager {
	t.Helper()

	var autoGate limits.GateLimiter
	if gate != nil {
		autoGate = gate
	}
	var autoWindow limits.TimeLimiter
	if window != nil {
		autoWindow = window
	}

	m := NewShardFailoverManager(ShardFailoverManagerConfig{
		ShardingEnabled: true,
		MyDONID:         2,
		MyShardIndex:    1,
		WorkflowID:      "wf-1",
		WorkflowOwner:   "0xowner",
		ShardResolver:   resolver,
		Failover: FailoverConfig{
			ShardingFailoverGate:       &fakeGateLimiter{open: true},
			TimeoutBasedFailoverGate:   autoGate,
			TimeoutBasedFailoverWindow: autoWindow,
		},
		Logger: logger.Test(t),
	})
	m.SetEngine(eng)
	return m
}

func TestShardFailoverManager_TimeoutBasedFailover_ExecutesCachedEventAfterWindow(t *testing.T) {
	t.Parallel()

	eng := &recordingEngine{}
	gate := &fakeGateLimiter{open: true}
	// Wide enough that a slow runner cannot reach the deadline before the first pass.
	window := &fakeWindowLimiter{window: 2 * time.Second}
	resolver := &switchableShardResolver{ownerDON: 1, found: true}
	m := newTimeoutBasedFailoverManager(t, eng, gate, window, resolver)

	err := m.admissionCheck(t.Context(), timeoutBasedFailoverTestEvent("evt-1"))
	require.ErrorIs(t, err, v2.ErrAdmissionCache, "a secondary with the failover gate open must cache, not drop")

	m.executeDueTimeoutBasedFailovers(t.Context())
	assert.Empty(t, eng.executedIDs(), "cached event executed before the failover window elapsed")

	// Run a pass per tick until the window elapses; execution is async.
	wantTenant := contexts.CREValue(contexts.WithCRE(context.Background(), eng.Tenant()))
	require.Eventually(t, func() bool {
		m.executeDueTimeoutBasedFailovers(t.Context())
		ids := eng.executedIDs()
		if len(ids) != 1 || ids[0] != "evt-1" {
			return false
		}
		tenants := eng.executionTenants()
		return len(tenants) == 1 && tenants[0] == wantTenant
	}, 10*time.Second, 50*time.Millisecond, "cached event was not auto-executed with the workflow tenant after the failover window elapsed")

	m.executeDueTimeoutBasedFailovers(t.Context())
	assert.Equal(t, []string{"evt-1"}, eng.executedIDs(), "auto-executed event was executed twice")
}

// TestShardFailoverManager_SystemErrorReplay_ExecutesWithTenantContext covers
// the pre-existing failover replay path the replayExecCtx fix repairs: a
// secondary that cached a denied trigger event replays it when the primary
// reports a SYSTEM_ERROR outcome, and the replay must carry the workflow's
// tenant identity on the context - the engine's queue path stamps it, and
// capability calls (e.g. the shared-vault secret fetch) fail without it.
func TestShardFailoverManager_SystemErrorReplay_ExecutesWithTenantContext(t *testing.T) {
	t.Parallel()

	eng := &recordingEngine{}
	// Timeout-based failover stays unconfigured so only the replay path runs.
	m := newTimeoutBasedFailoverManager(t, eng, nil, nil, &switchableShardResolver{ownerDON: 1, found: true})

	err := m.admissionCheck(t.Context(), timeoutBasedFailoverTestEvent("evt-1"))
	require.ErrorIs(t, err, v2.ErrAdmissionCache)

	m.HandleExecutionStatusUpdate(&ringpb.ExecutionStatusUpdate{
		WorkflowId:     "wf-1",
		TriggerEventId: "evt-1",
		ExecutionId:    "exec-1",
		Status:         ringpb.ExecutionStatus_EXECUTION_STATUS_SYSTEM_ERROR,
	})
	m.replayWG.Wait()

	assert.Equal(t, []string{"evt-1"}, eng.executedIDs(), "the SYSTEM_ERROR replay did not execute the cached event")

	tenants := eng.executionTenants()
	require.Len(t, tenants, 1, "the SYSTEM_ERROR replay did not go through the recording engine")
	wantTenant := contexts.CREValue(contexts.WithCRE(context.Background(), eng.Tenant()))
	assert.Equal(t, wantTenant, tenants[0],
		"replayed event ran without the workflow tenant on the context")
}

func TestShardFailoverManager_SystemErrorReplay_WaitsForExecutionSlot(t *testing.T) {
	t.Parallel()

	eng := &recordingEngine{}
	m := newTimeoutBasedFailoverManager(t, eng, nil, nil, &switchableShardResolver{ownerDON: 1, found: true})
	limiter := limits.GlobalResourcePoolLimiter(1)
	m.cfg.Failover.ExecutionConcurrency = limiter
	require.NoError(t, limiter.Use(t.Context(), 1))

	require.ErrorIs(t, m.admissionCheck(t.Context(), timeoutBasedFailoverTestEvent("evt-1")), v2.ErrAdmissionCache)
	m.HandleExecutionStatusUpdate(&ringpb.ExecutionStatusUpdate{
		WorkflowId:     "wf-1",
		TriggerEventId: "evt-1",
		ExecutionId:    "exec-1",
		Status:         ringpb.ExecutionStatus_EXECUTION_STATUS_SYSTEM_ERROR,
	})
	time.Sleep(50 * time.Millisecond)
	assert.Empty(t, eng.executedIDs(), "the SYSTEM_ERROR replay ran without an execution slot")

	require.NoError(t, limiter.Free(t.Context(), 1))
	m.replayWG.Wait()
	assert.Equal(t, []string{"evt-1"}, eng.executedIDs())
}

// blockingEngine blocks ExecuteTrigger until ctx is done.
type blockingEngine struct {
	recordingEngine
	started chan struct{}
}

func (e *blockingEngine) ExecuteTrigger(ctx context.Context, event triggers.CoordinatedEvent) error {
	_ = e.recordingEngine.ExecuteTrigger(ctx, event)
	close(e.started)
	<-ctx.Done()
	return ctx.Err()
}

// TestShardFailoverManager_SystemErrorReplay_DoesNotBlockHandler covers the
// handler running on the dispatcher's shared receive goroutine: it must return
// while the replay is still executing, and Close must cancel the replay.
func TestShardFailoverManager_SystemErrorReplay_DoesNotBlockHandler(t *testing.T) {
	t.Parallel()

	eng := &blockingEngine{started: make(chan struct{})}
	m := newFailoverTestManager(t, &eng.recordingEngine)
	m.SetEngine(eng)
	require.NoError(t, m.Start(t.Context()))
	require.ErrorIs(t, m.Admit(t.Context(), testCoordinatedEvent("evt-1")), triggers.ErrAdmissionCached)

	m.HandleExecutionStatusUpdate(&ringpb.ExecutionStatusUpdate{
		WorkflowId:     "wf-1",
		TriggerEventId: "evt-1",
		Status:         ringpb.ExecutionStatus_EXECUTION_STATUS_SYSTEM_ERROR,
	})

	select {
	case <-eng.started:
	case <-time.After(5 * time.Second):
		t.Fatal("replay never started")
	}
	assert.Equal(t, []string{"evt-1"}, eng.executedIDs())

	require.NoError(t, m.Close())

	// a SYSTEM_ERROR after close does not start a replay
	m.HandleExecutionStatusUpdate(&ringpb.ExecutionStatusUpdate{
		WorkflowId:     "wf-1",
		TriggerEventId: "evt-1",
		Status:         ringpb.ExecutionStatus_EXECUTION_STATUS_SYSTEM_ERROR,
	})
	assert.Equal(t, []string{"evt-1"}, eng.executedIDs())
}

func TestShardFailoverManager_TimeoutBasedFailover_DropsCachedEventWhenOwnerAgain(t *testing.T) {
	t.Parallel()

	eng := &recordingEngine{}
	gate := &fakeGateLimiter{open: true}
	window := &fakeWindowLimiter{window: 10 * time.Millisecond}
	resolver := &switchableShardResolver{ownerDON: 1, found: true}
	m := newTimeoutBasedFailoverManager(t, eng, gate, window, resolver)

	err := m.admissionCheck(t.Context(), timeoutBasedFailoverTestEvent("evt-1"))
	require.ErrorIs(t, err, v2.ErrAdmissionCache)

	resolver.setOwner(2)
	time.Sleep(15 * time.Millisecond)

	m.executeDueTimeoutBasedFailovers(t.Context())
	assert.Empty(t, eng.executedIDs(), "cached event was executed although this shard became the owner again")
	assert.Empty(t, m.cacheIDs(), "cached event was not dropped after this shard became the owner")
}

func TestShardFailoverManager_TimeoutBasedFailover_GateClosed(t *testing.T) {
	t.Parallel()

	t.Run("gate closed at cache time", func(t *testing.T) {
		t.Parallel()
		eng := &recordingEngine{}
		gate := &fakeGateLimiter{open: false}
		window := &fakeWindowLimiter{window: 10 * time.Millisecond}
		m := newTimeoutBasedFailoverManager(t, eng, gate, window, &switchableShardResolver{ownerDON: 1, found: true})

		err := m.admissionCheck(t.Context(), timeoutBasedFailoverTestEvent("evt-1"))
		require.ErrorIs(t, err, v2.ErrAdmissionCache)

		time.Sleep(15 * time.Millisecond)
		m.executeDueTimeoutBasedFailovers(t.Context())
		assert.Empty(t, eng.executedIDs(), "cached event was auto-executed with the automatic failover gate closed")
	})

	t.Run("gate closed after cache time", func(t *testing.T) {
		t.Parallel()
		eng := &recordingEngine{}
		gate := &fakeGateLimiter{open: true}
		window := &fakeWindowLimiter{window: 10 * time.Millisecond}
		m := newTimeoutBasedFailoverManager(t, eng, gate, window, &switchableShardResolver{ownerDON: 1, found: true})

		err := m.admissionCheck(t.Context(), timeoutBasedFailoverTestEvent("evt-1"))
		require.ErrorIs(t, err, v2.ErrAdmissionCache)

		gate.setOpen(false)
		time.Sleep(15 * time.Millisecond)

		m.executeDueTimeoutBasedFailovers(t.Context())
		assert.Empty(t, eng.executedIDs(), "cached event was auto-executed after the gate was closed at runtime")
	})
}

func TestShardFailoverManager_TimeoutBasedFailover_CompletionDrainsCache(t *testing.T) {
	t.Parallel()

	eng := &recordingEngine{}
	gate := &fakeGateLimiter{open: true}
	window := &fakeWindowLimiter{window: 10 * time.Millisecond}
	m := newTimeoutBasedFailoverManager(t, eng, gate, window, &switchableShardResolver{ownerDON: 1, found: true})

	err := m.admissionCheck(t.Context(), timeoutBasedFailoverTestEvent("evt-1"))
	require.ErrorIs(t, err, v2.ErrAdmissionCache)

	m.HandleExecutionStatusUpdate(&ringpb.ExecutionStatusUpdate{
		WorkflowId:     "wf-1",
		TriggerEventId: "evt-1",
		Status:         ringpb.ExecutionStatus_EXECUTION_STATUS_SUCCESS,
	})

	time.Sleep(15 * time.Millisecond)
	m.executeDueTimeoutBasedFailovers(t.Context())
	assert.Empty(t, eng.executedIDs(), "cached event was auto-executed although the primary reported success")
}

// releasableEngine holds each execution until release receives a value.
type releasableEngine struct {
	recordingEngine
	release chan struct{}
}

func (e *releasableEngine) ExecuteTrigger(ctx context.Context, event triggers.CoordinatedEvent) error {
	err := e.recordingEngine.ExecuteTrigger(ctx, event)
	select {
	case <-e.release:
	case <-ctx.Done():
	}
	return err
}

func TestShardFailoverManager_TimeoutBasedFailover_ExecutionConcurrencyBound(t *testing.T) {
	t.Parallel()

	eng := &releasableEngine{release: make(chan struct{})}
	t.Cleanup(func() { close(eng.release) })
	gate := &fakeGateLimiter{open: true}
	window := &fakeWindowLimiter{window: 10 * time.Millisecond}
	m := newTimeoutBasedFailoverManager(t, &eng.recordingEngine, gate, window, &switchableShardResolver{ownerDON: 1, found: true})
	m.SetEngine(eng)
	m.cfg.Failover.ExecutionConcurrency = limits.GlobalResourcePoolLimiter(3)

	for i := range 10 {
		err := m.admissionCheck(t.Context(), timeoutBasedFailoverTestEvent(fmt.Sprintf("evt-%d", i)))
		require.ErrorIs(t, err, v2.ErrAdmissionCache)
	}

	require.Eventually(t, func() bool {
		m.executeDueTimeoutBasedFailovers(t.Context())
		return len(eng.executedIDs()) == 3
	}, 10*time.Second, 10*time.Millisecond, "auto failover did not start executions up to the concurrency limit")
	assert.Len(t, m.cacheIDs(), 7, "events over the concurrency limit were not kept in the cache")

	eng.release <- struct{}{}
	require.Eventually(t, func() bool {
		m.executeDueTimeoutBasedFailovers(t.Context())
		return len(eng.executedIDs()) == 4
	}, 10*time.Second, 10*time.Millisecond, "a later tick did not execute a cached event after a slot was freed")
	assert.Len(t, m.cacheIDs(), 6, "a later tick executed more cached events than the freed slots")
}

// countingLimiter records Use and Free calls. useErr, when set, fails every Use; onUse runs
// after a successful Use.
type countingLimiter struct {
	limits.ResourcePoolLimiter[int]
	useErr error
	onUse  func()

	mu    sync.Mutex
	used  int
	freed int
}

func (l *countingLimiter) Use(context.Context, int) error {
	if l.useErr != nil {
		return l.useErr
	}
	l.mu.Lock()
	l.used++
	l.mu.Unlock()
	if l.onUse != nil {
		l.onUse()
	}
	return nil
}

func (l *countingLimiter) Free(context.Context, int) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.freed++
	return nil
}

func (l *countingLimiter) counts() (used, freed int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.used, l.freed
}

func newConcurrencyTestManager(t *testing.T, eng *recordingEngine, limiter limits.ResourcePoolLimiter[int], eventIDs ...string) *ShardFailoverManager {
	t.Helper()
	window := &fakeWindowLimiter{window: 10 * time.Millisecond}
	m := newTimeoutBasedFailoverManager(t, eng, &fakeGateLimiter{open: true}, window, &switchableShardResolver{ownerDON: 1, found: true})
	m.cfg.Failover.ExecutionConcurrency = limiter
	for _, id := range eventIDs {
		require.ErrorIs(t, m.admissionCheck(t.Context(), timeoutBasedFailoverTestEvent(id)), v2.ErrAdmissionCache)
	}
	time.Sleep(15 * time.Millisecond)
	return m
}

func TestShardFailoverManager_TimeoutBasedFailover_LimiterErrorKeepsEventsCached(t *testing.T) {
	t.Parallel()

	eng := &recordingEngine{}
	m := newConcurrencyTestManager(t, eng, &countingLimiter{useErr: errors.New("limiter stopped")}, "evt-1", "evt-2", "evt-3")

	m.executeDueTimeoutBasedFailovers(t.Context())

	assert.Empty(t, eng.executedIDs(), "events were executed although the limiter failed")
	assert.Len(t, m.cacheIDs(), 3, "events were not kept in the cache after a limiter error")
}

func TestShardFailoverManager_TimeoutBasedFailover_FreesSlotWhenExecuteTriggerFails(t *testing.T) {
	t.Parallel()

	eng := &recordingEngine{execErr: errors.New("execution failed")}
	limiter := &countingLimiter{}
	m := newConcurrencyTestManager(t, eng, limiter, "evt-1")

	m.executeDueTimeoutBasedFailovers(t.Context())

	require.Eventually(t, func() bool {
		used, freed := limiter.counts()
		return used == 1 && freed == 1
	}, 10*time.Second, 10*time.Millisecond, "slot was not freed after ExecuteTrigger failed")
}

func TestShardFailoverManager_TimeoutBasedFailover_FreesSlotWhenEventLeftCache(t *testing.T) {
	t.Parallel()

	eng := &recordingEngine{}
	limiter := &countingLimiter{}
	m := newConcurrencyTestManager(t, eng, limiter, "evt-1")
	limiter.onUse = func() { m.removeCachedEvent("evt-1") }

	m.executeDueTimeoutBasedFailovers(t.Context())

	used, freed := limiter.counts()
	assert.Equal(t, 1, used)
	assert.Equal(t, 1, freed, "slot leaked when the event left the cache before it was popped")
	assert.Empty(t, eng.executedIDs())
}

type countingShardResolver struct {
	switchableShardResolver
	calls atomic.Int32
}

func (r *countingShardResolver) ResolveShard(ctx context.Context, workflowID, owner string) (uint32, bool, error) {
	r.calls.Add(1)
	return r.switchableShardResolver.ResolveShard(ctx, workflowID, owner)
}

func TestShardFailoverManager_TimeoutBasedFailover_ChecksOwnershipOncePerPass(t *testing.T) {
	t.Parallel()

	eng := &recordingEngine{}
	m := newConcurrencyTestManager(t, eng, &countingLimiter{}, "evt-1", "evt-2", "evt-3")
	resolver := &countingShardResolver{switchableShardResolver: switchableShardResolver{ownerDON: 1, found: true}}
	m.cfg.ShardResolver = resolver

	m.executeDueTimeoutBasedFailovers(t.Context())
	require.Eventually(t, func() bool {
		return len(eng.executedIDs()) == 3
	}, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, int32(1), resolver.calls.Load(), "ownership must be looked up once per pass, not once per due event")

	m.executeDueTimeoutBasedFailovers(t.Context())
	assert.Equal(t, int32(1), resolver.calls.Load(), "a pass with no due events must not look up ownership")
}

func TestNewShardFailoverManager_WarnsOnNilExecutionConcurrency(t *testing.T) {
	t.Parallel()

	lggr, logs := logger.TestObserved(t, zapcore.WarnLevel)
	NewShardFailoverManager(ShardFailoverManagerConfig{Logger: lggr})
	assert.Len(t, logs.FilterMessageSnippet("ExecutionConcurrency").All(), 1)

	lggr, logs = logger.TestObserved(t, zapcore.WarnLevel)
	NewShardFailoverManager(ShardFailoverManagerConfig{
		Failover: FailoverConfig{ExecutionConcurrency: limits.GlobalResourcePoolLimiter(1)},
		Logger:   lggr,
	})
	assert.Empty(t, logs.FilterMessageSnippet("ExecutionConcurrency").All())
}

func TestShardFailoverManager_TimeoutBasedFailover_FreesSlotWhenContextCancelled(t *testing.T) {
	t.Parallel()

	eng := &releasableEngine{release: make(chan struct{})}
	t.Cleanup(func() { close(eng.release) })
	limiter := &countingLimiter{}
	m := newConcurrencyTestManager(t, &eng.recordingEngine, limiter, "evt-1")
	m.SetEngine(eng)

	ctx, cancel := context.WithCancel(t.Context())
	m.executeDueTimeoutBasedFailovers(ctx)
	require.Eventually(t, func() bool { return len(eng.executedIDs()) == 1 }, 10*time.Second, 10*time.Millisecond)
	cancel()

	require.Eventually(t, func() bool {
		_, freed := limiter.counts()
		return freed == 1
	}, 10*time.Second, 10*time.Millisecond, "slot was not freed after the context was cancelled")
}

func TestShardFailoverManager_TimeoutBasedFailover_DisabledByDefault(t *testing.T) {
	t.Parallel()

	eng := &recordingEngine{}
	m := newTimeoutBasedFailoverManager(t, eng, nil, nil, &switchableShardResolver{ownerDON: 1, found: true})

	err := m.admissionCheck(t.Context(), timeoutBasedFailoverTestEvent("evt-1"))
	require.ErrorIs(t, err, v2.ErrAdmissionCache)

	time.Sleep(15 * time.Millisecond)
	m.executeDueTimeoutBasedFailovers(t.Context())
	assert.Empty(t, eng.executedIDs(), "cached event was auto-executed with automatic failover unconfigured")

	m.mu.RLock()
	_, stillCached := m.cache["evt-1"]
	m.mu.RUnlock()
	assert.True(t, stillCached, "cached event should remain for the SYSTEM_ERROR replay path when automatic failover is unconfigured")
}

func (m *ShardFailoverManager) cacheIDs() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]string, 0, len(m.cache))
	for id := range m.cache {
		ids = append(ids, id)
	}
	return ids
}

func TestShardFailoverManager_TimeoutBasedFailover_RedeliveryAfterCompletion(t *testing.T) {
	t.Parallel()

	eng := &recordingEngine{}
	gate := &fakeGateLimiter{open: true}
	window := &fakeWindowLimiter{window: 10 * time.Millisecond}
	m := newTimeoutBasedFailoverManager(t, eng, gate, window, &switchableShardResolver{ownerDON: 1, found: true})

	require.ErrorIs(t, m.admissionCheck(t.Context(), timeoutBasedFailoverTestEvent("evt-1")), v2.ErrAdmissionCache)
	m.HandleExecutionStatusUpdate(&ringpb.ExecutionStatusUpdate{
		WorkflowId:     "wf-1",
		TriggerEventId: "evt-1",
		Status:         ringpb.ExecutionStatus_EXECUTION_STATUS_SUCCESS,
	})
	// the capability retransmits the event the secondary never ACKed
	require.ErrorIs(t, m.admissionCheck(t.Context(), timeoutBasedFailoverTestEvent("evt-1")), v2.ErrAdmissionCache)

	time.Sleep(15 * time.Millisecond)
	m.executeDueTimeoutBasedFailovers(t.Context())
	assert.Never(t, func() bool { return len(eng.executedIDs()) > 0 }, 500*time.Millisecond, 20*time.Millisecond,
		"event re-run after the primary reported success")
}

func TestShardFailoverManager_TimeoutBasedFailover_StatusBeforeCache(t *testing.T) {
	t.Parallel()

	eng := &recordingEngine{}
	gate := &fakeGateLimiter{open: true}
	window := &fakeWindowLimiter{window: 10 * time.Millisecond}
	m := newTimeoutBasedFailoverManager(t, eng, gate, window, &switchableShardResolver{ownerDON: 1, found: true})

	// the primary's status arrives before the secondary's capability DON delivers the event
	m.HandleExecutionStatusUpdate(&ringpb.ExecutionStatusUpdate{
		WorkflowId:     "wf-1",
		TriggerEventId: "evt-1",
		Status:         ringpb.ExecutionStatus_EXECUTION_STATUS_SUCCESS,
	})
	require.ErrorIs(t, m.admissionCheck(t.Context(), timeoutBasedFailoverTestEvent("evt-1")), v2.ErrAdmissionCache)

	time.Sleep(15 * time.Millisecond)
	m.executeDueTimeoutBasedFailovers(t.Context())
	assert.Never(t, func() bool { return len(eng.executedIDs()) > 0 }, 500*time.Millisecond, 20*time.Millisecond,
		"event run although the primary reported success before it was cached")
}
