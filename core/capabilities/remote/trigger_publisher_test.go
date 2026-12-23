package remote_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	commoncap "github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	caperrors "github.com/smartcontractkit/chainlink-common/pkg/capabilities/errors"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/pb"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services/servicetest"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/remote"
	p2ptypes "github.com/smartcontractkit/chainlink/v2/core/capabilities/remote/p2p/types"
	remotetypes "github.com/smartcontractkit/chainlink/v2/core/capabilities/remote/types"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/remote/types/mocks"
	"github.com/smartcontractkit/chainlink/v2/core/internal/testutils/synctest"
)

const capID = "cap_id@1"

func TestTriggerPublisher_Register(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	capabilityDONID, workflowDONID := uint32(1), uint32(2)

	underlyingTriggerCap, publisher, _, peers := newServices(t, capabilityDONID, workflowDONID, 1, time.Second)

	// invalid sender case - node 0 is not a member of the workflow DON, registration shouldn't happen
	regEvent := newRegisterTriggerMessage(t, workflowDONID, peers[0])
	publisher.Receive(ctx, regEvent)
	require.Empty(t, underlyingTriggerCap.registrationsCh)

	// valid registration
	regEvent = newRegisterTriggerMessage(t, workflowDONID, peers[1])
	publisher.Receive(ctx, regEvent)
	require.Eventually(t, func() bool { return len(underlyingTriggerCap.registrationsCh) > 0 }, 2*time.Second, 10*time.Millisecond)
	forwarded := <-underlyingTriggerCap.registrationsCh
	require.Equal(t, workflowID1, forwarded.Metadata.WorkflowID)
}

func TestTriggerPublisher_ReceiveTriggerEvents_NoBatching(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	capabilityDONID, workflowDONID := uint32(1), uint32(2)

	underlyingTriggerCap, publisher, dispatcher, peers := newServices(t, capabilityDONID, workflowDONID, 1, time.Second)
	regEvent := newRegisterTriggerMessage(t, workflowDONID, peers[1])
	publisher.Receive(ctx, regEvent)
	require.Eventually(t, func() bool { return len(underlyingTriggerCap.registrationsCh) > 0 }, 2*time.Second, 10*time.Millisecond)

	// send a trigger event and expect that it gets delivered right away
	awaitOutgoingMessageCh := make(chan struct{})
	dispatcher.On("Send", peers[1], mock.Anything).Run(func(args mock.Arguments) {
		awaitOutgoingMessageCh <- struct{}{}
	}).Return(nil)
	underlyingTriggerCap.eventCh <- commoncap.TriggerResponse{}
	<-awaitOutgoingMessageCh
}

func TestTriggerPublisher_ReceiveTriggerEvents_BatchingEnabled(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const batchPeriod = 50 * time.Millisecond
		ctx := t.Context()
		capabilityDONID, workflowDONID := uint32(1), uint32(2)

		underlyingTriggerCap, publisher, dispatcher, peers := newServices(t, capabilityDONID, workflowDONID, 2, batchPeriod)
		regEvent := newRegisterTriggerMessage(t, workflowDONID, peers[1])
		publisher.Receive(ctx, regEvent)
		require.Eventually(t, func() bool { return len(underlyingTriggerCap.registrationsCh) > 0 }, 2*time.Second, 10*time.Millisecond)

		awaitOutgoingMessageCh := make(chan struct{}, 1)

		// send two trigger events and expect them to be delivered in a batch
		dispatcher.On("Send", peers[1], mock.Anything).Run(func(args mock.Arguments) {
			msg := args.Get(1).(*remotetypes.MessageBody)
			require.Equal(t, capID, msg.CapabilityId)
			require.Equal(t, remotetypes.MethodTriggerEvent, msg.Method)
			require.NotEmpty(t, msg.Payload)
			metadata := msg.Metadata.(*remotetypes.MessageBody_TriggerEventMetadata)
			require.Len(t, metadata.TriggerEventMetadata.WorkflowIds, 2)
			awaitOutgoingMessageCh <- struct{}{}
		}).Return(nil).Once()
		underlyingTriggerCap.eventCh <- commoncap.TriggerResponse{}
		underlyingTriggerCap.eventCh <- commoncap.TriggerResponse{}
		<-awaitOutgoingMessageCh

		// if there are fewer pending event than the batch size,
		// the events should still be sent after the batch collection period
		dispatcher.On("Send", peers[1], mock.Anything).Run(func(args mock.Arguments) {
			msg := args.Get(1).(*remotetypes.MessageBody)
			metadata := msg.Metadata.(*remotetypes.MessageBody_TriggerEventMetadata)
			require.Len(t, metadata.TriggerEventMetadata.WorkflowIds, 1)
			awaitOutgoingMessageCh <- struct{}{}
		}).Return(nil).Once()
		underlyingTriggerCap.eventCh <- commoncap.TriggerResponse{}
		<-awaitOutgoingMessageCh
	})
}

func TestTriggerPublisher_ReceiveTriggerEventAcks(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	capabilityDONID, workflowDONID := uint32(1), uint32(2)
	underlyingTriggerCap, publisher, _, peers := newServices(t, capabilityDONID, workflowDONID, 2, time.Second)
	eventID := "123"
	triggerID := "trigA"
	regEvent := newAckEventMessage(t, eventID, triggerID, workflowDONID, peers[1])
	publisher.Receive(ctx, regEvent)

	require.Eventually(t, func() bool { return underlyingTriggerCap.ackCount.Load() == 1 }, 2*time.Second, 10*time.Millisecond)
}

func TestTriggerPublisher_AckEvent_ForwardedOnceAfterQuorum(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	capabilityDONID, workflowDONID := uint32(1), uint32(2)
	capInfo := commoncap.CapabilityInfo{
		ID:             capID,
		CapabilityType: commoncap.CapabilityTypeTrigger,
		Description:    "Remote Trigger",
	}

	peers := make([]p2ptypes.PeerID, 4)
	require.NoError(t, peers[0].UnmarshalText([]byte(peerID1)))
	require.NoError(t, peers[1].UnmarshalText([]byte(peerID2)))
	require.NoError(t, peers[2].UnmarshalText([]byte(peerID3)))
	require.NoError(t, peers[3].UnmarshalText([]byte("12D3KooWMoejJznyDuEk5aX6GvbjaG12UzeornPCBNzMRqdwrFJw")))

	capDonInfo := commoncap.DON{ID: capabilityDONID, Members: []p2ptypes.PeerID{peers[0]}}
	workflowDonInfo := commoncap.DON{ID: workflowDONID, Members: peers, F: 1}

	dispatcher := mocks.NewDispatcher(t)
	allowRegistrationChecks(dispatcher)
	config := &commoncap.RemoteTriggerConfig{
		RegistrationRefresh:     100 * time.Millisecond,
		RegistrationExpiry:      100 * time.Second,
		MinResponsesToAggregate: 1,
		MessageExpiry:           100 * time.Second,
		MaxBatchSize:            1,
		BatchCollectionPeriod:   time.Second,
	}
	underlying := &testTrigger{
		info:            capInfo,
		registrationsCh: make(chan commoncap.TriggerRegistrationRequest, 2),
		eventCh:         make(chan commoncap.TriggerResponse, 2),
	}
	publisher := remote.NewTriggerPublisher(capInfo.ID, "", dispatcher, logger.Test(t))
	require.NoError(t, publisher.SetConfig(config, underlying, capDonInfo, map[uint32]commoncap.DON{workflowDONID: workflowDonInfo}))
	servicetest.Run(t, publisher)

	eventID, triggerID := "evt-1", "trigA"
	publisher.Receive(ctx, newAckEventMessage(t, eventID, triggerID, workflowDONID, peers[0]))
	publisher.Receive(ctx, newAckEventMessage(t, eventID, triggerID, workflowDONID, peers[1]))
	require.Never(t, func() bool { return underlying.ackCount.Load() > 0 }, 100*time.Millisecond, 10*time.Millisecond)

	// 3rd ACK reaches 2F+1; the 4th and a retransmit must not forward again.
	publisher.Receive(ctx, newAckEventMessage(t, eventID, triggerID, workflowDONID, peers[2]))
	publisher.Receive(ctx, newAckEventMessage(t, eventID, triggerID, workflowDONID, peers[3]))
	publisher.Receive(ctx, newAckEventMessage(t, eventID, triggerID, workflowDONID, peers[0]))
	require.Eventually(t, func() bool { return underlying.ackCount.Load() == 1 }, 2*time.Second, 10*time.Millisecond)
	require.Never(t, func() bool { return underlying.ackCount.Load() > 1 }, 200*time.Millisecond, 10*time.Millisecond)
}

func TestTriggerPublisher_SetConfig_Basic(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)
	capInfo := commoncap.CapabilityInfo{
		ID:             capID,
		CapabilityType: commoncap.CapabilityTypeTrigger,
		Description:    "Remote Trigger",
	}
	peers := make([]p2ptypes.PeerID, 2)
	require.NoError(t, peers[0].UnmarshalText([]byte(peerID1)))
	require.NoError(t, peers[1].UnmarshalText([]byte(peerID2)))
	capDonInfo := commoncap.DON{
		ID:      1,
		Members: []p2ptypes.PeerID{peers[0]},
		F:       0,
	}
	workflowDonInfo := commoncap.DON{
		ID:      2,
		Members: []p2ptypes.PeerID{peers[1]},
		F:       0,
	}
	workflowDONs := map[uint32]commoncap.DON{
		workflowDonInfo.ID: workflowDonInfo,
	}
	underlying := &testTrigger{
		info:            capInfo,
		registrationsCh: make(chan commoncap.TriggerRegistrationRequest, 2),
		eventCh:         make(chan commoncap.TriggerResponse, 2),
	}

	t.Run("returns error when underlying trigger capability is nil", func(t *testing.T) {
		t.Parallel()

		dispatcher := mocks.NewDispatcher(t)
		publisher := remote.NewTriggerPublisher(capInfo.ID, "method", dispatcher, lggr)
		config := &commoncap.RemoteTriggerConfig{}
		err := publisher.SetConfig(config, nil, capDonInfo, workflowDONs)
		require.Error(t, err)
		require.Contains(t, err.Error(), "underlying trigger capability cannot be nil")
	})

	t.Run("handles nil config", func(t *testing.T) {
		t.Parallel()

		dispatcher := mocks.NewDispatcher(t)
		publisher := remote.NewTriggerPublisher(capInfo.ID, "method", dispatcher, lggr)
		// Set config as nil - should use defaults
		err := publisher.SetConfig(nil, underlying, capDonInfo, workflowDONs)
		require.NoError(t, err)

		// Verify config works
		ctx := t.Context()
		require.NoError(t, publisher.Start(ctx))
		require.NoError(t, publisher.Close())
	})

	t.Run("handles nil workflowDONs", func(t *testing.T) {
		t.Parallel()

		dispatcher := mocks.NewDispatcher(t)
		publisher := remote.NewTriggerPublisher(capInfo.ID, "method", dispatcher, lggr)
		config := &commoncap.RemoteTriggerConfig{
			RegistrationRefresh:     100 * time.Millisecond,
			RegistrationExpiry:      100 * time.Second,
			MinResponsesToAggregate: 1,
			MessageExpiry:           100 * time.Second,
		}
		// Set workflowDONs as nil - should create empty map
		err := publisher.SetConfig(config, underlying, capDonInfo, nil)
		require.NoError(t, err)

		// Verify config works
		ctx := t.Context()
		require.NoError(t, publisher.Start(ctx))
		require.NoError(t, publisher.Close())
	})

	t.Run("updates existing config", func(t *testing.T) {
		t.Parallel()

		dispatcher := mocks.NewDispatcher(t)
		publisher := remote.NewTriggerPublisher(capInfo.ID, "method", dispatcher, lggr)
		// Set initial config
		initialConfig := &commoncap.RemoteTriggerConfig{
			RegistrationRefresh:     100 * time.Millisecond,
			RegistrationExpiry:      100 * time.Second,
			MinResponsesToAggregate: 1,
			MessageExpiry:           100 * time.Second,
			MaxBatchSize:            1,
			BatchCollectionPeriod:   100 * time.Millisecond,
		}
		err := publisher.SetConfig(initialConfig, underlying, capDonInfo, workflowDONs)
		require.NoError(t, err)

		// Update with new config
		newConfig := &commoncap.RemoteTriggerConfig{
			RegistrationRefresh:     500 * time.Millisecond,
			RegistrationExpiry:      500 * time.Second,
			MinResponsesToAggregate: 3,
			MessageExpiry:           500 * time.Second,
			MaxBatchSize:            5,
			BatchCollectionPeriod:   500 * time.Millisecond,
		}
		err = publisher.SetConfig(newConfig, underlying, capDonInfo, workflowDONs)
		require.NoError(t, err)

		// Verify updated config works
		ctx := t.Context()
		require.NoError(t, publisher.Start(ctx))
		require.NoError(t, publisher.Close())
	})
}

func newServices(t *testing.T, capabilityDONID, workflowDONID, maxBatchSize uint32, batchCollectionPeriod time.Duration) (*testTrigger, remotetypes.ReceiverService, *mocks.Dispatcher, []p2ptypes.PeerID) {
	t.Helper()
	lggr := logger.Test(t)
	capInfo := commoncap.CapabilityInfo{
		ID:             capID,
		CapabilityType: commoncap.CapabilityTypeTrigger,
		Description:    "Remote Trigger",
	}
	peers := make([]p2ptypes.PeerID, 2)
	require.NoError(t, peers[0].UnmarshalText([]byte(peerID1)))
	require.NoError(t, peers[1].UnmarshalText([]byte(peerID2)))
	capDonInfo := commoncap.DON{
		ID:      capabilityDONID,
		Members: []p2ptypes.PeerID{peers[0]}, // peer 0 is in the capability DON
		F:       0,
	}
	workflowDonInfo := commoncap.DON{
		ID:      workflowDONID,
		Members: []p2ptypes.PeerID{peers[1]}, // peer 1 is in the workflow DON
		F:       0,
	}

	dispatcher := mocks.NewDispatcher(t)
	allowRegistrationChecks(dispatcher)
	config := &commoncap.RemoteTriggerConfig{
		RegistrationRefresh:     100 * time.Millisecond,
		RegistrationExpiry:      100 * time.Second,
		MinResponsesToAggregate: 1,
		MessageExpiry:           100 * time.Second,
		MaxBatchSize:            maxBatchSize,
		BatchCollectionPeriod:   batchCollectionPeriod,
	}
	workflowDONs := map[uint32]commoncap.DON{
		workflowDonInfo.ID: workflowDonInfo,
	}
	underlying := &testTrigger{
		info:            capInfo,
		registrationsCh: make(chan commoncap.TriggerRegistrationRequest, 2),
		eventCh:         make(chan commoncap.TriggerResponse, 2),
	}
	publisher := remote.NewTriggerPublisher(capInfo.ID, "", dispatcher, lggr)
	require.NoError(t, publisher.SetConfig(config, underlying, capDonInfo, workflowDONs))
	servicetest.Run(t, publisher)
	return underlying, publisher, dispatcher, peers
}

// allowRegistrationChecks accepts registration checks and returns a channel that signals each one.
func allowRegistrationChecks(dispatcher *mocks.Dispatcher) <-chan struct{} {
	checks := make(chan struct{}, 1)
	dispatcher.On("Send", mock.Anything, mock.MatchedBy(func(m *remotetypes.MessageBody) bool {
		return m.Method == remotetypes.MethodTriggerRegistrationCheck
	})).Run(func(mock.Arguments) {
		select {
		case checks <- struct{}{}:
		default:
		}
	}).Return(nil).Maybe()
	return checks
}

// waitForPublisherRegistered waits for a registration check, which the publisher only sends for
// registrations it has already recorded (RegisterTrigger returning on the mock is not enough).
func waitForPublisherRegistered(t *testing.T, checks <-chan struct{}) {
	t.Helper()
	select {
	case <-checks:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for registration check")
	}
}

func newRegisterTriggerMessage(t *testing.T, callerDonID uint32, sender p2ptypes.PeerID) *remotetypes.MessageBody {
	// trigger registration event
	triggerRequest := commoncap.TriggerRegistrationRequest{
		TriggerID: t.Name() + strconv.Itoa(rand.Int()),
		Metadata: commoncap.RequestMetadata{
			WorkflowID: workflowID1,
		},
	}
	marshaled, err := pb.MarshalTriggerRegistrationRequest(triggerRequest)
	require.NoError(t, err)
	return &remotetypes.MessageBody{
		Sender:      sender[:],
		Method:      remotetypes.MethodRegisterTrigger,
		CallerDonId: callerDonID,
		Payload:     marshaled,
	}
}

func newAckEventMessage(t *testing.T, eventID, triggerID string, callerDonID uint32, sender p2ptypes.PeerID) *remotetypes.MessageBody {
	return &remotetypes.MessageBody{
		Sender:      sender[:],
		Method:      remotetypes.MethodTriggerEventAck,
		CallerDonId: callerDonID,
		Metadata: &remotetypes.MessageBody_TriggerEventMetadata{
			TriggerEventMetadata: &remotetypes.TriggerEventMetadata{
				TriggerEventId: eventID,
				TriggerIds:     []string{triggerID},
			},
		},
	}
}

type testTrigger struct {
	info            commoncap.CapabilityInfo
	registrationsCh chan commoncap.TriggerRegistrationRequest
	eventCh         chan commoncap.TriggerResponse
	eventAckd       bool
	ackCount        atomic.Int32
	ackBlock        chan struct{}
}

func (tr *testTrigger) Info(_ context.Context) (commoncap.CapabilityInfo, error) {
	return tr.info, nil
}

// waitForRegistration blocks until async RegisterTrigger delivers to the underlying mock.
func waitForRegistration(t *testing.T, ch <-chan commoncap.TriggerRegistrationRequest) commoncap.TriggerRegistrationRequest {
	t.Helper()
	require.Eventually(t, func() bool { return len(ch) > 0 }, 2*time.Second, 10*time.Millisecond)
	return <-ch
}

// waitForUnregister blocks until UnregisterTrigger runs on the underlying mock.
func waitForUnregister(t *testing.T, ch <-chan string) string {
	t.Helper()
	require.Eventually(t, func() bool { return len(ch) > 0 }, 2*time.Second, 10*time.Millisecond)
	return <-ch
}

func (tr *testTrigger) RegisterTrigger(_ context.Context, request commoncap.TriggerRegistrationRequest) (<-chan commoncap.TriggerResponse, error) {
	tr.registrationsCh <- request
	return tr.eventCh, nil
}

func (tr *testTrigger) UnregisterTrigger(_ context.Context, request commoncap.TriggerRegistrationRequest) error {
	return nil
}

func (tr *testTrigger) AckEvent(_ context.Context, triggerID, eventID, method string) error {
	tr.eventAckd = true
	tr.ackCount.Add(1)
	if tr.ackBlock != nil {
		<-tr.ackBlock
	}
	return nil
}

func TestTriggerPublisher_AckEvent_DoesNotBlockReceive(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	capabilityDONID, workflowDONID := uint32(1), uint32(2)
	underlying, publisher, _, peers := newServices(t, capabilityDONID, workflowDONID, 1, time.Second)
	underlying.ackBlock = make(chan struct{})

	eventID := "evt-block-test"
	triggerID := "trigA"
	publisher.Receive(ctx, newAckEventMessage(t, eventID, triggerID, workflowDONID, peers[1]))

	regMsg := newRegisterTriggerMessage(t, workflowDONID, peers[1])
	regDone := make(chan struct{})
	go func() {
		publisher.Receive(ctx, regMsg)
		close(regDone)
	}()

	select {
	case <-regDone:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("RegisterTrigger Receive blocked while AckEvent in flight")
	}

	close(underlying.ackBlock)
	require.Eventually(t, func() bool { return underlying.ackCount.Load() == 1 }, 2*time.Second, 10*time.Millisecond)
}

func TestTriggerPublisher_MultipleTriggersSameWorkflow(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	lggr := logger.Test(t)
	capabilityDONID, workflowDONID := uint32(1), uint32(2)

	capInfo := commoncap.CapabilityInfo{
		ID:             capID,
		CapabilityType: commoncap.CapabilityTypeTrigger,
		Description:    "Remote Trigger",
	}
	peers := make([]p2ptypes.PeerID, 2)
	require.NoError(t, peers[0].UnmarshalText([]byte(peerID1)))
	require.NoError(t, peers[1].UnmarshalText([]byte(peerID2)))
	capDonInfo := commoncap.DON{
		ID:      capabilityDONID,
		Members: []p2ptypes.PeerID{peers[0]},
		F:       0,
	}
	workflowDonInfo := commoncap.DON{
		ID:      workflowDONID,
		Members: []p2ptypes.PeerID{peers[1]},
		F:       0,
	}
	workflowDONs := map[uint32]commoncap.DON{
		workflowDonInfo.ID: workflowDonInfo,
	}

	// Create a trigger that tracks registrations by triggerID
	underlying := newMultiTrigger(capInfo)

	dispatcher := mocks.NewDispatcher(t)
	allowRegistrationChecks(dispatcher)
	config := &commoncap.RemoteTriggerConfig{
		RegistrationRefresh:     100 * time.Millisecond,
		RegistrationExpiry:      100 * time.Second,
		MinResponsesToAggregate: 1,
		MessageExpiry:           100 * time.Second,
		MaxBatchSize:            1, // no batching
		BatchCollectionPeriod:   time.Second,
	}

	publisher := remote.NewTriggerPublisher(capInfo.ID, "", dispatcher, lggr)
	require.NoError(t, publisher.SetConfig(config, underlying, capDonInfo, workflowDONs))
	require.NoError(t, publisher.Start(ctx))

	// Register trigger1
	regEvent1 := newRegisterTriggerMessageWithTriggerID(t, workflowDONID, peers[1], "trigger1")
	publisher.Receive(ctx, regEvent1)
	reg1 := waitForRegistration(t, underlying.registrationsCh)
	require.Equal(t, "trigger1", reg1.TriggerID)
	require.Equal(t, workflowID1, reg1.Metadata.WorkflowID)

	// Register trigger2 for the same workflow
	regEvent2 := newRegisterTriggerMessageWithTriggerID(t, workflowDONID, peers[1], "trigger2")
	publisher.Receive(ctx, regEvent2)
	reg2 := waitForRegistration(t, underlying.registrationsCh)
	require.Equal(t, "trigger2", reg2.TriggerID)
	require.Equal(t, workflowID1, reg2.Metadata.WorkflowID) // same workflowID

	trigger1EventReceived := make(chan struct{})
	trigger2EventReceived := make(chan struct{})

	dispatcher.On("Send", peers[1], mock.Anything).Run(func(args mock.Arguments) {
		msg := args.Get(1).(*remotetypes.MessageBody)
		require.Equal(t, capID, msg.CapabilityId)
		require.Equal(t, remotetypes.MethodTriggerEvent, msg.Method)
		metadata := msg.Metadata.(*remotetypes.MessageBody_TriggerEventMetadata)
		require.Len(t, metadata.TriggerEventMetadata.WorkflowIds, 1)
		require.Len(t, metadata.TriggerEventMetadata.TriggerIds, 1)
		triggerID := metadata.TriggerEventMetadata.TriggerIds[0]
		eventID := metadata.TriggerEventMetadata.TriggerEventId
		if triggerID == "trigger1" && eventID == "event1" {
			close(trigger1EventReceived)
		} else if triggerID == "trigger2" && eventID == "event2" {
			close(trigger2EventReceived)
		}
	}).Return(nil)

	// Send both events and expect them to be delivered separately
	underlying.SendEvent("trigger1", commoncap.TriggerResponse{
		Event: commoncap.TriggerEvent{ID: "event1"},
	})
	underlying.SendEvent("trigger2", commoncap.TriggerResponse{
		Event: commoncap.TriggerEvent{ID: "event2"},
	})

	<-trigger1EventReceived
	<-trigger2EventReceived

	require.NoError(t, publisher.Close())
}

func TestTriggerPublisher_ExplicitUnregister(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	lggr := logger.Test(t)

	capabilityDONID, workflowDONID := uint32(1), uint32(2)

	capInfo := commoncap.CapabilityInfo{
		ID:             capID,
		CapabilityType: commoncap.CapabilityTypeTrigger,
		Description:    "Remote Trigger",
	}

	peers := make([]p2ptypes.PeerID, 2)
	require.NoError(t, peers[0].UnmarshalText([]byte(peerID1)))
	require.NoError(t, peers[1].UnmarshalText([]byte(peerID2)))

	capDonInfo := commoncap.DON{
		ID:      capabilityDONID,
		Members: []p2ptypes.PeerID{peers[0]},
		F:       0,
	}

	workflowDonInfo := commoncap.DON{
		ID:      workflowDONID,
		Members: []p2ptypes.PeerID{peers[1]},
		F:       0,
	}

	dispatcher := mocks.NewDispatcher(t)
	checkReceived := make(chan *remotetypes.MessageBody, 10)
	dispatcher.On("Send", mock.Anything, mock.MatchedBy(func(m *remotetypes.MessageBody) bool {
		return m.Method == remotetypes.MethodTriggerRegistrationCheck
	})).Run(func(args mock.Arguments) {
		msg := args.Get(1).(*remotetypes.MessageBody)
		checkReceived <- msg
	}).Return(nil).Maybe()

	config := &commoncap.RemoteTriggerConfig{
		RegistrationRefresh:     100 * time.Millisecond,
		RegistrationExpiry:      100 * time.Second,
		MinResponsesToAggregate: 1,
		MessageExpiry:           100 * time.Second,
		MaxBatchSize:            1,
		BatchCollectionPeriod:   time.Second,
	}

	workflowDONs := map[uint32]commoncap.DON{
		workflowDonInfo.ID: workflowDonInfo,
	}

	underlying := newMultiTrigger(capInfo)

	publisher := remote.NewTriggerPublisher(capInfo.ID, "", dispatcher, lggr)
	require.NoError(t, publisher.SetConfig(config, underlying, capDonInfo, workflowDONs))
	servicetest.Run(t, publisher)

	// Register trigger
	regEvent := newRegisterTriggerMessageWithTriggerID(t, workflowDONID, peers[1], "triggerA")
	publisher.Receive(ctx, regEvent)

	waitForRegistration(t, underlying.registrationsCh)

	// RegisterTrigger on the underlying capability runs asynchronously; the publisher only
	// records the registration (and becomes eligible to process an unregister for it) after
	// that call returns. Wait for a registration check, which is only sent for triggers
	// already present in the publisher's registration map, so the race below can't drop the
	// unregister message.
	select {
	case <-checkReceived:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for registration check message")
	}

	// Send unregister
	unregMsg := &remotetypes.MessageBody{
		Sender:      peers[1][:],
		Method:      remotetypes.MethodUnregisterTrigger,
		CallerDonId: workflowDONID,
		Metadata: &remotetypes.MessageBody_TriggerEventMetadata{
			TriggerEventMetadata: &remotetypes.TriggerEventMetadata{
				WorkflowIds: []string{workflowID1},
				TriggerIds:  []string{"triggerA"},
			},
		},
	}
	publisher.Receive(ctx, unregMsg)
	require.Equal(t, "triggerA", waitForUnregister(t, underlying.unregisterCalled))
}

func TestTriggerPublisher_CloseAndUnregister(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	lggr := logger.Test(t)
	capabilityDONID, workflowDONID := uint32(1), uint32(2)

	capInfo := commoncap.CapabilityInfo{
		ID:             capID,
		CapabilityType: commoncap.CapabilityTypeTrigger,
	}
	peers := make([]p2ptypes.PeerID, 2)
	require.NoError(t, peers[0].UnmarshalText([]byte(peerID1)))
	require.NoError(t, peers[1].UnmarshalText([]byte(peerID2)))
	capDonInfo := commoncap.DON{ID: capabilityDONID, Members: []p2ptypes.PeerID{peers[0]}}
	workflowDONs := map[uint32]commoncap.DON{
		workflowDONID: {ID: workflowDONID, Members: []p2ptypes.PeerID{peers[1]}},
	}
	config := &commoncap.RemoteTriggerConfig{
		RegistrationRefresh:     100 * time.Millisecond,
		RegistrationExpiry:      100 * time.Second,
		MinResponsesToAggregate: 1,
		MessageExpiry:           100 * time.Second,
		MaxBatchSize:            1,
		BatchCollectionPeriod:   time.Second,
	}

	t.Run("unregisters registered triggers from the underlying", func(t *testing.T) {
		t.Parallel()

		dispatcher := mocks.NewDispatcher(t)
		allowRegistrationChecks(dispatcher)
		underlying := newMultiTrigger(capInfo)
		publisher := remote.NewTriggerPublisher(capInfo.ID, "", dispatcher, lggr)
		require.NoError(t, publisher.SetConfig(config, underlying, capDonInfo, workflowDONs))
		servicetest.Run(t, publisher)

		publisher.Receive(ctx, newRegisterTriggerMessageWithTriggerID(t, workflowDONID, peers[1], "triggerA"))
		// No wait for the publisher to record the registration: CloseAndUnregister must wait for the in-flight register task.
		waitForRegistration(t, underlying.registrationsCh)

		require.NoError(t, publisher.CloseAndUnregister(ctx))
		require.Equal(t, "triggerA", waitForUnregister(t, underlying.unregisterCalled))

		// A second call has nothing left to unregister.
		require.NoError(t, publisher.CloseAndUnregister(ctx))
		require.Empty(t, underlying.unregisterCalled)
	})

	t.Run("skips registrations that failed with a user error", func(t *testing.T) {
		t.Parallel()

		dispatcher := mocks.NewDispatcher(t)
		allowRegistrationChecks(dispatcher)
		userErr := caperrors.NewPublicUserError(errors.New("bad workflow config"), caperrors.InvalidArgument)
		underlying := &errTrigger{info: capInfo, err: userErr}
		publisher := remote.NewTriggerPublisher(capInfo.ID, "", dispatcher, lggr)
		require.NoError(t, publisher.SetConfig(config, underlying, capDonInfo, workflowDONs))
		servicetest.Run(t, publisher)

		publisher.Receive(ctx, newRegisterTriggerMessage(t, workflowDONID, peers[1]))
		require.Eventually(t, func() bool { return underlying.callCount.Load() == 1 }, 2*time.Second, 10*time.Millisecond)

		require.NoError(t, publisher.CloseAndUnregister(ctx))
		require.Zero(t, underlying.unregisterCount.Load())
	})

	startWithTwoRegistrations := func(t *testing.T, underlying *unregisterFailingTrigger) interface {
		CloseAndUnregister(context.Context) error
	} {
		t.Helper()
		dispatcher := mocks.NewDispatcher(t)
		allowRegistrationChecks(dispatcher)
		publisher := remote.NewTriggerPublisher(capInfo.ID, "", dispatcher, lggr)
		require.NoError(t, publisher.SetConfig(config, underlying, capDonInfo, workflowDONs))
		servicetest.Run(t, publisher)
		publisher.Receive(ctx, newRegisterTriggerMessageWithTriggerID(t, workflowDONID, peers[1], "triggerA"))
		publisher.Receive(ctx, newRegisterTriggerMessageWithTriggerID(t, workflowDONID, peers[1], "triggerB"))
		require.Eventually(t, func() bool { return underlying.registerCount.Load() == 2 }, 2*time.Second, 10*time.Millisecond)
		return publisher
	}

	t.Run("keeps unregistering after a failed call", func(t *testing.T) {
		t.Parallel()

		underlying := &unregisterFailingTrigger{info: capInfo, unregisterErr: errors.New("filter not found")}
		publisher := startWithTwoRegistrations(t, underlying)

		err := publisher.CloseAndUnregister(ctx)
		require.ErrorContains(t, err, "filter not found")
		require.ErrorContains(t, err, "some unregisters failed; 2 registrations may still be held by the underlying (failed 2: [triggerA triggerB], not attempted 0: [])")
		require.Equal(t, int32(2), underlying.unregisterCount.Load())
	})

	t.Run("stops after an unresponsive underlying times out", func(t *testing.T) {
		t.Parallel()

		underlying := &unregisterFailingTrigger{info: capInfo, hang: true}
		publisher := startWithTwoRegistrations(t, underlying)

		// The parent deadline stands in for the per-call timeout so the test doesn't wait 5s.
		closeCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		err := publisher.CloseAndUnregister(closeCtx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "stopped unregistering after a timeout; 2 registrations may still be held by the underlying (failed 1: [trigger")
		require.ErrorContains(t, err, "not attempted 1: [trigger")
		require.Equal(t, int32(1), underlying.unregisterCount.Load())
	})

	t.Run("reports cancellation, not a timeout, when the caller's ctx is cancelled", func(t *testing.T) {
		t.Parallel()

		underlying := &unregisterFailingTrigger{info: capInfo, hang: true}
		publisher := startWithTwoRegistrations(t, underlying)

		closeCtx, cancel := context.WithCancel(ctx)
		time.AfterFunc(50*time.Millisecond, cancel)
		err := publisher.CloseAndUnregister(closeCtx)
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorContains(t, err, "stopped unregistering because the context was cancelled; 2 registrations may still be held by the underlying (failed 1: [trigger")
		require.ErrorContains(t, err, "not attempted 1: [trigger")
		require.NotContains(t, err.Error(), "timeout")
		require.Equal(t, int32(1), underlying.unregisterCount.Load())
	})

	// startExplicitUnregister registers triggerA, then sends an explicit unregister for it and waits
	// until the underlying's UnregisterTrigger has been called. receiveDone is closed when Receive returns.
	startExplicitUnregister := func(t *testing.T, underlying *cancellableUnregisterTrigger) (interface {
		CloseAndUnregister(context.Context) error
	}, <-chan struct{}) {
		t.Helper()
		dispatcher := mocks.NewDispatcher(t)
		checkReceived := make(chan struct{}, 1)
		dispatcher.On("Send", mock.Anything, mock.MatchedBy(func(m *remotetypes.MessageBody) bool {
			return m.Method == remotetypes.MethodTriggerRegistrationCheck
		})).Run(func(mock.Arguments) {
			select {
			case checkReceived <- struct{}{}:
			default:
			}
		}).Return(nil).Maybe()

		pub := remote.NewTriggerPublisher(capInfo.ID, "", dispatcher, lggr)
		require.NoError(t, pub.SetConfig(config, underlying, capDonInfo, workflowDONs))
		servicetest.Run(t, pub)

		pub.Receive(ctx, newRegisterTriggerMessageWithTriggerID(t, workflowDONID, peers[1], "triggerA"))
		// The explicit unregister below is only processed once the publisher has recorded the registration.
		select {
		case <-checkReceived:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for registration check message")
		}

		done := make(chan struct{})
		go func() {
			defer close(done)
			pub.Receive(ctx, &remotetypes.MessageBody{
				Sender:      peers[1][:],
				Method:      remotetypes.MethodUnregisterTrigger,
				CallerDonId: workflowDONID,
				Metadata: &remotetypes.MessageBody_TriggerEventMetadata{
					TriggerEventMetadata: &remotetypes.TriggerEventMetadata{
						WorkflowIds: []string{workflowID1},
						TriggerIds:  []string{"triggerA"},
					},
				},
			})
		}()
		<-underlying.firstUnregisterStarted
		return pub, done
	}

	t.Run("retries an explicit unregister cancelled by close", func(t *testing.T) {
		t.Parallel()

		underlying := &cancellableUnregisterTrigger{info: capInfo, firstUnregisterStarted: make(chan struct{})}
		publisher, receiveDone := startExplicitUnregister(t, underlying)

		require.NoError(t, publisher.CloseAndUnregister(ctx))
		<-receiveDone
		require.Equal(t, []string{"triggerA"}, underlying.succeeded())
	})

	t.Run("gives up on an in-flight explicit unregister that ignores cancellation", func(t *testing.T) {
		t.Parallel()

		release := make(chan struct{})
		underlying := &cancellableUnregisterTrigger{info: capInfo, firstUnregisterStarted: make(chan struct{}), ignoreCtxUntil: release}
		publisher, receiveDone := startExplicitUnregister(t, underlying)
		t.Cleanup(func() { close(release); <-receiveDone })

		// The parent deadline stands in for the total timeout so the test doesn't wait 30s.
		closeCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		err := publisher.CloseAndUnregister(closeCtx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "in-flight explicit unregisters didn't return")
		require.ErrorContains(t, err, "stopped unregistering; 1 registrations may still be held by the underlying (failed 0: [], not attempted 1: [triggerA])")
		require.Equal(t, int32(1), underlying.calls.Load(), "must not call the underlying again after giving up")
	})
}

// cancellableUnregisterTrigger blocks its first UnregisterTrigger call until the context is cancelled,
// or, if ignoreCtxUntil is set, until that channel is closed.
type cancellableUnregisterTrigger struct {
	info                   commoncap.CapabilityInfo
	firstUnregisterStarted chan struct{}
	ignoreCtxUntil         chan struct{}
	calls                  atomic.Int32
	mu                     sync.Mutex
	unregistered           []string
}

func (tr *cancellableUnregisterTrigger) Info(context.Context) (commoncap.CapabilityInfo, error) {
	return tr.info, nil
}

func (tr *cancellableUnregisterTrigger) RegisterTrigger(context.Context, commoncap.TriggerRegistrationRequest) (<-chan commoncap.TriggerResponse, error) {
	return make(chan commoncap.TriggerResponse), nil
}

func (tr *cancellableUnregisterTrigger) UnregisterTrigger(ctx context.Context, req commoncap.TriggerRegistrationRequest) error {
	if tr.calls.Add(1) == 1 {
		close(tr.firstUnregisterStarted)
		if tr.ignoreCtxUntil != nil {
			<-tr.ignoreCtxUntil
			return errors.New("released")
		}
		<-ctx.Done()
		return ctx.Err()
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.unregistered = append(tr.unregistered, req.TriggerID)
	return nil
}

func (tr *cancellableUnregisterTrigger) succeeded() []string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return tr.unregistered
}

func (tr *cancellableUnregisterTrigger) AckEvent(context.Context, string, string, string) error {
	return nil
}

// unregisterFailingTrigger accepts registrations and fails, or hangs until cancelled, on unregister.
type unregisterFailingTrigger struct {
	info            commoncap.CapabilityInfo
	unregisterErr   error
	hang            bool
	registerCount   atomic.Int32
	unregisterCount atomic.Int32
}

func (tr *unregisterFailingTrigger) Info(context.Context) (commoncap.CapabilityInfo, error) {
	return tr.info, nil
}

func (tr *unregisterFailingTrigger) RegisterTrigger(context.Context, commoncap.TriggerRegistrationRequest) (<-chan commoncap.TriggerResponse, error) {
	tr.registerCount.Add(1)
	return make(chan commoncap.TriggerResponse), nil
}

func (tr *unregisterFailingTrigger) UnregisterTrigger(ctx context.Context, _ commoncap.TriggerRegistrationRequest) error {
	tr.unregisterCount.Add(1)
	if tr.hang {
		<-ctx.Done()
		return ctx.Err()
	}
	return tr.unregisterErr
}

func (tr *unregisterFailingTrigger) AckEvent(context.Context, string, string, string) error {
	return nil
}

func TestTriggerPublisher_SendsRegistrationChecks(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	lggr := logger.Test(t)

	capabilityDONID, workflowDONID := uint32(1), uint32(2)

	capInfo := commoncap.CapabilityInfo{
		ID:             capID,
		CapabilityType: commoncap.CapabilityTypeTrigger,
		Description:    "Remote Trigger",
	}

	peers := make([]p2ptypes.PeerID, 2)
	require.NoError(t, peers[0].UnmarshalText([]byte(peerID1)))
	require.NoError(t, peers[1].UnmarshalText([]byte(peerID2)))

	capDonInfo := commoncap.DON{
		ID:      capabilityDONID,
		Members: []p2ptypes.PeerID{peers[0]},
		F:       0,
	}
	workflowDonInfo := commoncap.DON{
		ID:      workflowDONID,
		Members: []p2ptypes.PeerID{peers[1]},
		F:       0,
	}
	workflowDONs := map[uint32]commoncap.DON{
		workflowDonInfo.ID: workflowDonInfo,
	}

	underlying := newMultiTrigger(capInfo)
	dispatcher := mocks.NewDispatcher(t)

	config := &commoncap.RemoteTriggerConfig{
		RegistrationRefresh:     100 * time.Millisecond,
		RegistrationExpiry:      100 * time.Second,
		MinResponsesToAggregate: 1,
		MessageExpiry:           100 * time.Second,
		MaxBatchSize:            1,
		BatchCollectionPeriod:   time.Second,
	}

	publisher := remote.NewTriggerPublisher(capInfo.ID, "", dispatcher, lggr)
	require.NoError(t, publisher.SetConfig(config, underlying, capDonInfo, workflowDONs))

	checkReceived := make(chan *remotetypes.MessageBody, 10)
	dispatcher.On("Send", mock.Anything, mock.MatchedBy(func(m *remotetypes.MessageBody) bool {
		return m.Method == remotetypes.MethodTriggerRegistrationCheck
	})).Run(func(args mock.Arguments) {
		msg := args.Get(1).(*remotetypes.MessageBody)
		checkReceived <- msg
	}).Return(nil).Maybe()

	// Start before Receive so initMetrics() has run (RegisterTrigger success path records metrics).
	servicetest.Run(t, publisher)

	regEvent := newRegisterTriggerMessageWithTriggerID(t, workflowDONID, peers[1], "triggerA")
	publisher.Receive(ctx, regEvent)
	waitForRegistration(t, underlying.registrationsCh)

	select {
	case msg := <-checkReceived:
		meta := msg.GetTriggerEventMetadata()
		require.NotNil(t, meta)
		require.Equal(t, []string{workflowID1}, meta.WorkflowIds)
		require.Equal(t, []string{"triggerA"}, meta.TriggerIds)
		require.Equal(t, capabilityDONID, msg.CapabilityDonId)
		require.Equal(t, workflowDONID, msg.CallerDonId)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for registration check message")
	}
}

func TestTriggerPublisher_RegistrationChecksChunkByMaxBatchSize(t *testing.T) {
	if testing.Short() {
		t.Skip("too slow for testing.Short")
	}

	t.Parallel()
	ctx := t.Context()
	lggr := logger.Test(t)
	capabilityDONID, workflowDONID := uint32(1), uint32(2)

	capInfo := commoncap.CapabilityInfo{
		ID:             capID,
		CapabilityType: commoncap.CapabilityTypeTrigger,
		Description:    "Remote Trigger",
	}
	peers := make([]p2ptypes.PeerID, 2)
	require.NoError(t, peers[0].UnmarshalText([]byte(peerID1)))
	require.NoError(t, peers[1].UnmarshalText([]byte(peerID2)))
	capDonInfo := commoncap.DON{ID: capabilityDONID, Members: []p2ptypes.PeerID{peers[0]}, F: 0}
	workflowDonInfo := commoncap.DON{ID: workflowDONID, Members: []p2ptypes.PeerID{peers[1]}, F: 0}
	workflowDONs := map[uint32]commoncap.DON{workflowDonInfo.ID: workflowDonInfo}

	const maxBatchSize uint32 = 100
	const nRegs = 250

	config := &commoncap.RemoteTriggerConfig{
		RegistrationRefresh:     100 * time.Millisecond,
		RegistrationExpiry:      100 * time.Second,
		MinResponsesToAggregate: 1,
		MessageExpiry:           100 * time.Second,
		MaxBatchSize:            maxBatchSize,
		BatchCollectionPeriod:   time.Second,
	}

	underlying := newMultiTrigger(capInfo)
	dispatcher := mocks.NewDispatcher(t)

	var mu sync.Mutex
	var chunkLens []int
	dispatcher.On("Send", peers[1], mock.MatchedBy(func(m *remotetypes.MessageBody) bool {
		return m.Method == remotetypes.MethodTriggerRegistrationCheck
	})).Run(func(args mock.Arguments) {
		msg := args.Get(1).(*remotetypes.MessageBody)
		meta := msg.GetTriggerEventMetadata()
		require.NotNil(t, meta)
		mu.Lock()
		chunkLens = append(chunkLens, len(meta.WorkflowIds))
		mu.Unlock()
	}).Return(nil).Maybe()

	publisher := remote.NewTriggerPublisher(capInfo.ID, "", dispatcher, lggr)
	require.NoError(t, publisher.SetConfig(config, underlying, capDonInfo, workflowDONs))
	servicetest.Run(t, publisher)

	for i := range nRegs {
		publisher.Receive(ctx, newRegisterTriggerMessageWithTriggerID(t, workflowDONID, peers[1], fmt.Sprintf("trigger_%d", i)))
		waitForRegistration(t, underlying.registrationsCh)
	}

	// 250 registrations at MaxBatchSize=100 → chunk lengths 100, 100, 50 per tick per peer.
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		var has100, has50 bool
		var n100 int
		for _, n := range chunkLens {
			if n == 100 {
				has100 = true
				n100++
			}
			if n == 50 {
				has50 = true
			}
		}
		return has100 && has50 && n100 >= 2 && len(chunkLens) >= 3
	}, 3*time.Second, 20*time.Millisecond)
}

func TestTriggerPublisher_UnregisterValidatesSenderMembership(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	lggr := logger.Test(t)

	capabilityDONID, workflowDONID := uint32(1), uint32(2)

	capInfo := commoncap.CapabilityInfo{
		ID:             capID,
		CapabilityType: commoncap.CapabilityTypeTrigger,
		Description:    "Remote Trigger",
	}

	peers := make([]p2ptypes.PeerID, 3)
	require.NoError(t, peers[0].UnmarshalText([]byte(peerID1)))
	require.NoError(t, peers[1].UnmarshalText([]byte(peerID2)))
	// peers[2] is a random peer not in any DON
	peers[2] = p2ptypes.PeerID{0xff}

	capDonInfo := commoncap.DON{
		ID:      capabilityDONID,
		Members: []p2ptypes.PeerID{peers[0]},
		F:       0,
	}
	workflowDonInfo := commoncap.DON{
		ID:      workflowDONID,
		Members: []p2ptypes.PeerID{peers[1]},
		F:       0,
	}
	workflowDONs := map[uint32]commoncap.DON{
		workflowDonInfo.ID: workflowDonInfo,
	}

	underlying := newMultiTrigger(capInfo)
	dispatcher := mocks.NewDispatcher(t)
	checks := allowRegistrationChecks(dispatcher)

	config := &commoncap.RemoteTriggerConfig{
		RegistrationRefresh:     100 * time.Millisecond,
		RegistrationExpiry:      100 * time.Second,
		MinResponsesToAggregate: 1,
		MessageExpiry:           100 * time.Second,
		MaxBatchSize:            1,
		BatchCollectionPeriod:   time.Second,
	}

	publisher := remote.NewTriggerPublisher(capInfo.ID, "", dispatcher, lggr)
	require.NoError(t, publisher.SetConfig(config, underlying, capDonInfo, workflowDONs))
	servicetest.Run(t, publisher)

	// Register a trigger from the valid workflow DON member
	regEvent := newRegisterTriggerMessageWithTriggerID(t, workflowDONID, peers[1], "triggerA")
	publisher.Receive(ctx, regEvent)
	waitForRegistration(t, underlying.registrationsCh)
	waitForPublisherRegistered(t, checks)

	// Send unregister from a peer NOT in the workflow DON — should be ignored
	unregMsg := &remotetypes.MessageBody{
		Sender:      peers[2][:],
		Method:      remotetypes.MethodUnregisterTrigger,
		CallerDonId: workflowDONID,
		Metadata: &remotetypes.MessageBody_TriggerEventMetadata{
			TriggerEventMetadata: &remotetypes.TriggerEventMetadata{
				WorkflowIds: []string{workflowID1},
				TriggerIds:  []string{"triggerA"},
			},
		},
	}
	publisher.Receive(ctx, unregMsg)

	// UnregisterTrigger should NOT have been called on the underlying
	select {
	case trigID := <-underlying.unregisterCalled:
		t.Fatalf("expected no unregister, but got unregister for %s", trigID)
	default:
		// expected: no unregister
	}

	// Now send from the valid member — should succeed
	unregMsg.Sender = peers[1][:]
	publisher.Receive(ctx, unregMsg)
	require.Equal(t, "triggerA", waitForUnregister(t, underlying.unregisterCalled))
}

func TestTriggerPublisher_UnregisterRequiresQuorum(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	lggr := logger.Test(t)

	capabilityDONID, workflowDONID := uint32(1), uint32(2)

	capInfo := commoncap.CapabilityInfo{
		ID:             capID,
		CapabilityType: commoncap.CapabilityTypeTrigger,
		Description:    "Remote Trigger",
	}

	peers := make([]p2ptypes.PeerID, 4)
	require.NoError(t, peers[0].UnmarshalText([]byte(peerID1)))
	require.NoError(t, peers[1].UnmarshalText([]byte(peerID2)))
	require.NoError(t, peers[2].UnmarshalText([]byte(peerID3)))
	require.NoError(t, peers[3].UnmarshalText([]byte("12D3KooWMoejJznyDuEk5aX6GvbjaG12UzeornPCBNzMRqdwrFJw")))

	capDonInfo := commoncap.DON{
		ID:      capabilityDONID,
		Members: []p2ptypes.PeerID{peers[0]},
		F:       0,
	}
	workflowDonInfo := commoncap.DON{
		ID:      workflowDONID,
		Members: []p2ptypes.PeerID{peers[1], peers[2], peers[3]},
		F:       1,
	}
	workflowDONs := map[uint32]commoncap.DON{
		workflowDonInfo.ID: workflowDonInfo,
	}

	dispatcher := mocks.NewDispatcher(t)
	checks := allowRegistrationChecks(dispatcher)

	config := &commoncap.RemoteTriggerConfig{
		RegistrationRefresh:     100 * time.Millisecond,
		RegistrationExpiry:      100 * time.Second,
		MinResponsesToAggregate: 1,
		MessageExpiry:           100 * time.Second,
		MaxBatchSize:            1,
		BatchCollectionPeriod:   time.Second,
	}

	underlying := newMultiTrigger(capInfo)
	publisher := remote.NewTriggerPublisher(capInfo.ID, "", dispatcher, lggr)
	require.NoError(t, publisher.SetConfig(config, underlying, capDonInfo, workflowDONs))
	servicetest.Run(t, publisher)

	for _, p := range []p2ptypes.PeerID{peers[1], peers[2], peers[3]} {
		publisher.Receive(ctx, newRegisterTriggerMessageWithTriggerID(t, workflowDONID, p, "triggerA"))
	}
	require.Equal(t, "triggerA", waitForRegistration(t, underlying.registrationsCh).TriggerID)
	waitForPublisherRegistered(t, checks)

	unregMeta := &remotetypes.MessageBody_TriggerEventMetadata{
		TriggerEventMetadata: &remotetypes.TriggerEventMetadata{
			WorkflowIds: []string{workflowID1},
			TriggerIds:  []string{"triggerA"},
		},
	}
	recvUnreg := func(sender p2ptypes.PeerID) {
		publisher.Receive(ctx, &remotetypes.MessageBody{
			Sender:      sender[:],
			Method:      remotetypes.MethodUnregisterTrigger,
			CallerDonId: workflowDONID,
			Metadata:    unregMeta,
		})
	}

	recvUnreg(peers[1])
	recvUnreg(peers[2])
	select {
	case id := <-underlying.unregisterCalled:
		t.Fatalf("unregister after 2 of 3 nodes should not run; got %q", id)
	default:
	}

	recvUnreg(peers[3])
	require.Equal(t, "triggerA", waitForUnregister(t, underlying.unregisterCalled))
}

func TestTriggerPublisher_BatchedUnregister(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	lggr := logger.Test(t)
	capabilityDONID, workflowDONID := uint32(1), uint32(2)
	capInfo := commoncap.CapabilityInfo{
		ID:             capID,
		CapabilityType: commoncap.CapabilityTypeTrigger,
		Description:    "Remote Trigger",
	}

	peers := make([]p2ptypes.PeerID, 4)
	require.NoError(t, peers[0].UnmarshalText([]byte(peerID1)))
	require.NoError(t, peers[1].UnmarshalText([]byte(peerID2)))
	require.NoError(t, peers[2].UnmarshalText([]byte(peerID3)))
	require.NoError(t, peers[3].UnmarshalText([]byte("12D3KooWMoejJznyDuEk5aX6GvbjaG12UzeornPCBNzMRqdwrFJw")))
	workflowPeers := peers[1:]

	capDonInfo := commoncap.DON{ID: capabilityDONID, Members: []p2ptypes.PeerID{peers[0]}}
	workflowDONs := map[uint32]commoncap.DON{
		workflowDONID: {ID: workflowDONID, Members: workflowPeers, F: 1},
	}
	config := &commoncap.RemoteTriggerConfig{
		RegistrationRefresh:     100 * time.Millisecond,
		RegistrationExpiry:      100 * time.Second,
		MinResponsesToAggregate: 1,
		MessageExpiry:           100 * time.Second,
		MaxBatchSize:            2,
		BatchCollectionPeriod:   time.Second,
	}

	newRegisteredPublisher := func(t *testing.T) (remote.TriggerPublisher, *multiTrigger) {
		dispatcher := mocks.NewDispatcher(t)
		bothRegistered := make(chan struct{}, 1)
		dispatcher.On("Send", mock.Anything, mock.MatchedBy(func(m *remotetypes.MessageBody) bool {
			return m.Method == remotetypes.MethodTriggerRegistrationCheck
		})).Run(func(args mock.Arguments) {
			if len(args.Get(1).(*remotetypes.MessageBody).GetTriggerEventMetadata().TriggerIds) == 2 {
				select {
				case bothRegistered <- struct{}{}:
				default:
				}
			}
		}).Return(nil).Maybe()

		underlying := newMultiTrigger(capInfo)
		underlying.unregisterCalled = make(chan string, 4)
		publisher := remote.NewTriggerPublisher(capInfo.ID, "", dispatcher, lggr)
		require.NoError(t, publisher.SetConfig(config, underlying, capDonInfo, workflowDONs))
		servicetest.Run(t, publisher)

		for _, triggerID := range []string{"triggerA", "triggerB"} {
			for _, p := range workflowPeers {
				publisher.Receive(ctx, newRegisterTriggerMessageWithTriggerID(t, workflowDONID, p, triggerID))
			}
		}
		select {
		case <-bothRegistered:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for both registrations")
		}
		return publisher, underlying
	}

	unregMsg := func(sender p2ptypes.PeerID, workflowIDs, triggerIDs []string) *remotetypes.MessageBody {
		return &remotetypes.MessageBody{
			Sender:      sender[:],
			Method:      remotetypes.MethodUnregisterTrigger,
			CallerDonId: workflowDONID,
			Metadata: &remotetypes.MessageBody_TriggerEventMetadata{
				TriggerEventMetadata: &remotetypes.TriggerEventMetadata{
					WorkflowIds: workflowIDs,
					TriggerIds:  triggerIDs,
				},
			},
		}
	}

	t.Run("unregisters every entry once quorum is reached", func(t *testing.T) {
		t.Parallel()
		publisher, underlying := newRegisteredPublisher(t)

		for _, p := range workflowPeers[:2] {
			publisher.Receive(ctx, unregMsg(p, []string{workflowID1, workflowID1}, []string{"triggerA", "triggerB"}))
		}
		require.Empty(t, underlying.unregisterCalled)

		publisher.Receive(ctx, unregMsg(workflowPeers[2], []string{workflowID1, workflowID1}, []string{"triggerA", "triggerB"}))
		require.ElementsMatch(t, []string{"triggerA", "triggerB"},
			[]string{waitForUnregister(t, underlying.unregisterCalled), waitForUnregister(t, underlying.unregisterCalled)})
	})

	t.Run("invalid entries are skipped and valid ones processed", func(t *testing.T) {
		t.Parallel()
		publisher, underlying := newRegisteredPublisher(t)

		for _, p := range workflowPeers {
			publisher.Receive(ctx, unregMsg(p, []string{"not-hex", workflowID1}, []string{"triggerA", "triggerB"}))
		}
		require.Equal(t, "triggerB", waitForUnregister(t, underlying.unregisterCalled))
		require.Empty(t, underlying.unregisterCalled)
	})

	t.Run("batch larger than MaxBatchSize is rejected", func(t *testing.T) {
		t.Parallel()
		publisher, underlying := newRegisteredPublisher(t)

		for _, p := range workflowPeers {
			publisher.Receive(ctx, unregMsg(p,
				[]string{workflowID1, workflowID1, workflowID1},
				[]string{"triggerA", "triggerB", "triggerC"}))
		}
		require.Empty(t, underlying.unregisterCalled)
	})
}

func TestTriggerPublisher_UnregisterInvalidMetadata(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	_, publisher, _, peers := newServices(t, 1, 2, 1, time.Second)

	cases := []struct {
		name string
		meta *remotetypes.MessageBody_TriggerEventMetadata
	}{
		{
			name: "nil metadata",
			meta: nil,
		},
		{
			name: "empty workflow IDs",
			meta: &remotetypes.MessageBody_TriggerEventMetadata{
				TriggerEventMetadata: &remotetypes.TriggerEventMetadata{
					WorkflowIds: []string{},
					TriggerIds:  []string{"triggerA"},
				},
			},
		},
		{
			name: "empty trigger IDs",
			meta: &remotetypes.MessageBody_TriggerEventMetadata{
				TriggerEventMetadata: &remotetypes.TriggerEventMetadata{
					WorkflowIds: []string{workflowID1},
					TriggerIds:  []string{},
				},
			},
		},
		{
			name: "mismatched workflow and trigger ID lengths",
			meta: &remotetypes.MessageBody_TriggerEventMetadata{
				TriggerEventMetadata: &remotetypes.TriggerEventMetadata{
					WorkflowIds: []string{workflowID1, workflowID1},
					TriggerIds:  []string{"triggerA"},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			msg := &remotetypes.MessageBody{
				Sender:      peers[1][:],
				Method:      remotetypes.MethodUnregisterTrigger,
				CallerDonId: 2,
			}
			if tc.meta != nil {
				msg.Metadata = tc.meta
			}
			// Should not panic
			publisher.Receive(ctx, msg)
		})
	}
}

func TestTriggerPublisher_AckCacheExpiry_AllowsForwardingAgain(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		const messageExpiry = 200 * time.Millisecond
		capabilityDONID, workflowDONID := uint32(1), uint32(2)
		capInfo := commoncap.CapabilityInfo{
			ID:             capID,
			CapabilityType: commoncap.CapabilityTypeTrigger,
			Description:    "Remote Trigger",
		}

		peers := make([]p2ptypes.PeerID, 2)
		require.NoError(t, peers[0].UnmarshalText([]byte(peerID1)))
		require.NoError(t, peers[1].UnmarshalText([]byte(peerID2)))
		capDonInfo := commoncap.DON{ID: capabilityDONID, Members: []p2ptypes.PeerID{peers[0]}}
		workflowDonInfo := commoncap.DON{ID: workflowDONID, Members: []p2ptypes.PeerID{peers[1]}}

		dispatcher := mocks.NewDispatcher(t)
		allowRegistrationChecks(dispatcher)
		config := &commoncap.RemoteTriggerConfig{
			RegistrationRefresh:     100 * time.Millisecond,
			RegistrationExpiry:      100 * time.Second,
			MinResponsesToAggregate: 1,
			MessageExpiry:           messageExpiry,
			MaxBatchSize:            1,
			BatchCollectionPeriod:   time.Second,
		}
		underlying := &testTrigger{
			info:            capInfo,
			registrationsCh: make(chan commoncap.TriggerRegistrationRequest, 2),
			eventCh:         make(chan commoncap.TriggerResponse, 2),
		}
		publisher := remote.NewTriggerPublisher(capInfo.ID, "", dispatcher, logger.Test(t))
		require.NoError(t, publisher.SetConfig(config, underlying, capDonInfo, map[uint32]commoncap.DON{workflowDONID: workflowDonInfo}))
		servicetest.Run(t, publisher)

		ack := newAckEventMessage(t, "evt-1", "trigA", workflowDONID, peers[1])
		publisher.Receive(ctx, ack)
		require.Eventually(t, func() bool { return underlying.ackCount.Load() == 1 }, 2*time.Second, 10*time.Millisecond)

		// a repeated ACK is not forwarded again while the cache entry exists
		publisher.Receive(ctx, ack)
		synctest.Wait()
		require.Equal(t, int32(1), underlying.ackCount.Load())

		// after the entry expires and is cleaned up, the same ACK is forwarded again
		time.Sleep(3 * messageExpiry)
		publisher.Receive(ctx, ack)
		require.Eventually(t, func() bool { return underlying.ackCount.Load() == 2 }, 2*time.Second, 10*time.Millisecond)
	})
}

func TestTriggerPublisher_SecondDeliveryAfterFullAck_ReachesAllPeers(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	lggr := logger.Test(t)

	capabilityDONID, workflowDONID := uint32(1), uint32(2)

	capInfo := commoncap.CapabilityInfo{
		ID:             capID,
		CapabilityType: commoncap.CapabilityTypeTrigger,
		Description:    "Remote Trigger",
	}

	peers := make([]p2ptypes.PeerID, 2)
	require.NoError(t, peers[0].UnmarshalText([]byte(peerID1)))
	require.NoError(t, peers[1].UnmarshalText([]byte(peerID2)))

	capDonInfo := commoncap.DON{
		ID:      capabilityDONID,
		Members: []p2ptypes.PeerID{peers[0]},
		F:       0,
	}
	workflowDonInfo := commoncap.DON{
		ID:      workflowDONID,
		Members: []p2ptypes.PeerID{peers[0], peers[1]},
		F:       0,
	}
	workflowDONs := map[uint32]commoncap.DON{
		workflowDonInfo.ID: workflowDonInfo,
	}

	underlying := newMultiTrigger(capInfo)
	dispatcher := mocks.NewDispatcher(t)
	allowRegistrationChecks(dispatcher)

	var triggerEventMu sync.Mutex
	triggerEventSendCount := 0
	dispatcher.On("Send", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		msg := args.Get(1).(*remotetypes.MessageBody)
		if msg.Method == remotetypes.MethodTriggerEvent {
			triggerEventMu.Lock()
			triggerEventSendCount++
			triggerEventMu.Unlock()
		}
	}).Return(nil).Maybe()

	config := &commoncap.RemoteTriggerConfig{
		RegistrationRefresh:     100 * time.Millisecond,
		RegistrationExpiry:      100 * time.Second,
		MinResponsesToAggregate: 1,
		MessageExpiry:           100 * time.Second,
		MaxBatchSize:            1,
		BatchCollectionPeriod:   time.Second,
	}

	publisher := remote.NewTriggerPublisher(capInfo.ID, "", dispatcher, lggr)
	require.NoError(t, publisher.SetConfig(config, underlying, capDonInfo, workflowDONs))
	servicetest.Run(t, publisher)

	regEvent := newRegisterTriggerMessageWithTriggerID(t, workflowDONID, peers[0], "triggerA")
	publisher.Receive(ctx, regEvent)
	waitForRegistration(t, underlying.registrationsCh)

	eventID := "shared-event-second-delivery-regression"
	underlying.SendEvent("triggerA", commoncap.TriggerResponse{
		Event: commoncap.TriggerEvent{ID: eventID},
	})

	require.Eventually(t, func() bool {
		triggerEventMu.Lock()
		defer triggerEventMu.Unlock()
		return triggerEventSendCount >= 2
	}, 2*time.Second, 10*time.Millisecond, "first delivery should emit MethodTriggerEvent once per workflow peer")

	triggerEventMu.Lock()
	firstRoundTotal := triggerEventSendCount
	triggerEventMu.Unlock()
	require.Equal(t, 2, firstRoundTotal, "workflow DON has two members")

	publisher.Receive(ctx, newAckEventMessage(t, eventID, "triggerA", workflowDONID, peers[0]))
	publisher.Receive(ctx, newAckEventMessage(t, eventID, "triggerA", workflowDONID, peers[1]))

	underlying.SendEvent("triggerA", commoncap.TriggerResponse{
		Event: commoncap.TriggerEvent{ID: eventID},
	})

	require.Eventually(t, func() bool {
		triggerEventMu.Lock()
		defer triggerEventMu.Unlock()
		return triggerEventSendCount >= firstRoundTotal+2
	}, 2*time.Second, 10*time.Millisecond,
		"second delivery with same triggerEventID must still fan out to all workflow peers (regression: ack-cache peer skip used to send zero)")

	triggerEventMu.Lock()
	finalTotal := triggerEventSendCount
	triggerEventMu.Unlock()
	require.Equal(t, 4, finalTotal, "two delivery rounds × two workflow peers")
}

func TestTriggerPublisher_RegisterTrigger_FailureShortCircuit(t *testing.T) {
	t.Parallel()

	t.Run("user error suppresses retries", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		lggr := logger.Test(t)
		capabilityDONID, workflowDONID := uint32(1), uint32(2)

		peers := make([]p2ptypes.PeerID, 2)
		require.NoError(t, peers[0].UnmarshalText([]byte(peerID1)))
		require.NoError(t, peers[1].UnmarshalText([]byte(peerID2)))

		capDonInfo := commoncap.DON{
			ID:      capabilityDONID,
			Members: []p2ptypes.PeerID{peers[0]},
			F:       0,
		}
		workflowDonInfo := commoncap.DON{
			ID:      workflowDONID,
			Members: []p2ptypes.PeerID{peers[1]},
			F:       0,
		}
		workflowDONs := map[uint32]commoncap.DON{
			workflowDonInfo.ID: workflowDonInfo,
		}

		capInfo := commoncap.CapabilityInfo{
			ID:             capID,
			CapabilityType: commoncap.CapabilityTypeTrigger,
		}
		userErr := caperrors.NewPublicUserError(errors.New("bad workflow config"), caperrors.InvalidArgument)
		underlying := &errTrigger{info: capInfo, err: userErr}

		dispatcher := mocks.NewDispatcher(t)
		allowRegistrationChecks(dispatcher)
		config := &commoncap.RemoteTriggerConfig{
			RegistrationRefresh:     100 * time.Millisecond,
			RegistrationExpiry:      100 * time.Second,
			MinResponsesToAggregate: 1,
			MessageExpiry:           100 * time.Second,
			MaxBatchSize:            1,
			BatchCollectionPeriod:   time.Second,
		}
		publisher := remote.NewTriggerPublisher(capInfo.ID, "", dispatcher, lggr)
		require.NoError(t, publisher.SetConfig(config, underlying, capDonInfo, workflowDONs))
		servicetest.Run(t, publisher)

		regMsg := newRegisterTriggerMessage(t, workflowDONID, peers[1])
		publisher.Receive(ctx, regMsg)
		require.Eventually(t, func() bool { return underlying.callCount.Load() == 1 }, 2*time.Second, 10*time.Millisecond)

		publisher.Receive(ctx, regMsg)
		publisher.Receive(ctx, regMsg)
		require.Eventually(t, func() bool { return underlying.callCount.Load() == 1 }, 2*time.Second, 10*time.Millisecond)
	})

	t.Run("system error allows retries", func(t *testing.T) {
		t.Parallel()

		ctx := t.Context()
		lggr := logger.Test(t)
		capabilityDONID, workflowDONID := uint32(1), uint32(2)

		peers := make([]p2ptypes.PeerID, 2)
		require.NoError(t, peers[0].UnmarshalText([]byte(peerID1)))
		require.NoError(t, peers[1].UnmarshalText([]byte(peerID2)))

		capDonInfo := commoncap.DON{
			ID:      capabilityDONID,
			Members: []p2ptypes.PeerID{peers[0]},
			F:       0,
		}
		workflowDonInfo := commoncap.DON{
			ID:      workflowDONID,
			Members: []p2ptypes.PeerID{peers[1]},
			F:       0,
		}
		workflowDONs := map[uint32]commoncap.DON{
			workflowDonInfo.ID: workflowDonInfo,
		}

		capInfo := commoncap.CapabilityInfo{
			ID:             capID,
			CapabilityType: commoncap.CapabilityTypeTrigger,
		}
		underlying := &errTrigger{info: capInfo, err: errors.New("transient system failure")}

		dispatcher := mocks.NewDispatcher(t)
		allowRegistrationChecks(dispatcher)
		config := &commoncap.RemoteTriggerConfig{
			RegistrationRefresh:     100 * time.Millisecond,
			RegistrationExpiry:      100 * time.Second,
			MinResponsesToAggregate: 1,
			MessageExpiry:           100 * time.Second,
			MaxBatchSize:            1,
			BatchCollectionPeriod:   time.Second,
		}
		publisher := remote.NewTriggerPublisher(capInfo.ID, "", dispatcher, lggr)
		require.NoError(t, publisher.SetConfig(config, underlying, capDonInfo, workflowDONs))
		servicetest.Run(t, publisher)

		regMsg := newRegisterTriggerMessage(t, workflowDONID, peers[1])
		publisher.Receive(ctx, regMsg)
		require.Eventually(t, func() bool { return underlying.callCount.Load() == 1 }, 2*time.Second, 10*time.Millisecond)

		require.Eventually(t, func() bool {
			if underlying.callCount.Load() >= 2 {
				return true
			}
			publisher.Receive(ctx, regMsg)
			return underlying.callCount.Load() >= 2
		}, 2*time.Second, 10*time.Millisecond)

		require.Eventually(t, func() bool {
			if underlying.callCount.Load() >= 3 {
				return true
			}
			publisher.Receive(ctx, regMsg)
			return underlying.callCount.Load() >= 3
		}, 2*time.Second, 10*time.Millisecond)
	})
}

// errTrigger is a TriggerCapability that always returns an error from RegisterTrigger.
type errTrigger struct {
	info            commoncap.CapabilityInfo
	err             error
	callCount       atomic.Int32
	unregisterCount atomic.Int32
}

func (tr *errTrigger) Info(_ context.Context) (commoncap.CapabilityInfo, error) {
	return tr.info, nil
}

func (tr *errTrigger) RegisterTrigger(_ context.Context, _ commoncap.TriggerRegistrationRequest) (<-chan commoncap.TriggerResponse, error) {
	tr.callCount.Add(1)
	return nil, tr.err
}

func (tr *errTrigger) UnregisterTrigger(_ context.Context, _ commoncap.TriggerRegistrationRequest) error {
	tr.unregisterCount.Add(1)
	return nil
}

func (tr *errTrigger) AckEvent(_ context.Context, _, _, _ string) error {
	return nil
}

func newRegisterTriggerMessageWithTriggerID(t *testing.T, callerDonID uint32, sender p2ptypes.PeerID, triggerID string) *remotetypes.MessageBody {
	triggerRequest := commoncap.TriggerRegistrationRequest{
		TriggerID: triggerID,
		Metadata: commoncap.RequestMetadata{
			WorkflowID: workflowID1,
		},
	}
	marshaled, err := pb.MarshalTriggerRegistrationRequest(triggerRequest)
	require.NoError(t, err)
	return &remotetypes.MessageBody{
		Sender:      sender[:],
		Method:      remotetypes.MethodRegisterTrigger,
		CallerDonId: callerDonID,
		Payload:     marshaled,
	}
}

// multiTrigger is a test trigger that supports multiple trigger registrations
// and can send events to specific triggers by triggerID
type multiTrigger struct {
	info             commoncap.CapabilityInfo
	registrationsCh  chan commoncap.TriggerRegistrationRequest
	eventChans       map[string]chan commoncap.TriggerResponse
	unregisterCalled chan string
	mu               sync.Mutex
}

func newMultiTrigger(info commoncap.CapabilityInfo) *multiTrigger {
	return &multiTrigger{
		info:             info,
		registrationsCh:  make(chan commoncap.TriggerRegistrationRequest, 128),
		eventChans:       make(map[string]chan commoncap.TriggerResponse),
		unregisterCalled: make(chan string, 1),
	}
}

func (tr *multiTrigger) Info(_ context.Context) (commoncap.CapabilityInfo, error) {
	return tr.info, nil
}

func (tr *multiTrigger) AckEvent(_ context.Context, triggerID, eventID, method string) error {
	return nil
}

func (tr *multiTrigger) RegisterTrigger(_ context.Context, request commoncap.TriggerRegistrationRequest) (<-chan commoncap.TriggerResponse, error) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	ch := make(chan commoncap.TriggerResponse, 10)
	tr.eventChans[request.TriggerID] = ch
	tr.registrationsCh <- request
	return ch, nil
}

func (tr *multiTrigger) UnregisterTrigger(_ context.Context, request commoncap.TriggerRegistrationRequest) error {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.unregisterCalled <- request.TriggerID
	if ch, ok := tr.eventChans[request.TriggerID]; ok {
		close(ch)
		delete(tr.eventChans, request.TriggerID)
	}
	return nil
}

func (tr *multiTrigger) SendEvent(triggerID string, event commoncap.TriggerResponse) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if ch, ok := tr.eventChans[triggerID]; ok {
		ch <- event
	}
}

func TestTriggerPublisher_CloseDoesNotStopAtFirstExecutorError(t *testing.T) {
	t.Parallel()

	// Never started, so closing either executor fails.
	publisher := remote.NewTriggerPublisher(capID, "", mocks.NewDispatcher(t), logger.Test(t))
	err := publisher.Close()
	require.ErrorContains(t, err, "failed to close ack executor")
	require.ErrorContains(t, err, "failed to close register executor")
}
