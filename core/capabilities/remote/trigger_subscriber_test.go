package remote_test

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	commoncap "github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/pb"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	"github.com/smartcontractkit/chainlink-common/pkg/services/servicetest"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink-protos/cre/go/values"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/remote"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/remote/aggregation"
	p2ptypes "github.com/smartcontractkit/chainlink/v2/core/capabilities/remote/p2p/types"
	remotetypes "github.com/smartcontractkit/chainlink/v2/core/capabilities/remote/types"
	remoteMocks "github.com/smartcontractkit/chainlink/v2/core/capabilities/remote/types/mocks"
	"github.com/smartcontractkit/chainlink/v2/core/internal/testutils/synctest"
	"github.com/smartcontractkit/chainlink/v2/core/utils"
)

const (
	peerID1     = "12D3KooWF3dVeJ6YoT5HFnYhmwQWWMoEwVFzJQ5kKCMX3ZityxMC"
	peerID2     = "12D3KooWQsmok6aD8PZqt3RnJhQRrNzKHLficq7zYFRp7kZ1hHP8"
	peerID3     = "12D3KooWBCF1XT5Wi8FzfgNCqRL76Swv8TRU3TiD4QiJm8NMNX7N"
	workflowID1 = "15c631d295ef5e32deb99a10ee6804bc4af13855687559d7ff6552ac6dbb2ce0"
)

var (
	triggerEvent1 = map[string]any{"event": "triggerEvent1"}
)

func TestTriggerSubscriber_RegisterAndReceive(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)
	capInfo, capDon, workflowDon := buildTwoTestDONs(t, 1, 1)
	dispatcher := remoteMocks.NewDispatcher(t)
	dispatcher.On("Send", mock.Anything, mock.Anything).Return(nil).Maybe()

	// register trigger
	config := &commoncap.RemoteTriggerConfig{
		RegistrationRefresh:     100 * time.Millisecond,
		RegistrationExpiry:      100 * time.Second,
		MinResponsesToAggregate: 1,
		MessageExpiry:           100 * time.Second,
	}
	subscriber := remote.NewTriggerSubscriber(capInfo.ID, "method", dispatcher, limits.NewGateLimiter(false), lggr)
	agg := aggregation.NewDefaultModeAggregator(config.MinResponsesToAggregate)
	require.NoError(t, subscriber.SetConfig(config, capInfo, workflowDon.ID, capDon, agg))
	require.NoError(t, subscriber.Start(t.Context()))

	req := commoncap.TriggerRegistrationRequest{
		Metadata: commoncap.RequestMetadata{
			WorkflowID: workflowID1,
		},
	}
	triggerEventCallbackCh, err := subscriber.RegisterTrigger(t.Context(), req)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, subscriber.UnregisterTrigger(t.Context(), req))
		// calling UnregisterTrigger repeatedly is safe
		require.NoError(t, subscriber.UnregisterTrigger(t.Context(), req))
		require.NoError(t, subscriber.Close())
	})

	// receive trigger event
	triggerEventValue, err := values.NewMap(triggerEvent1)
	require.NoError(t, err)
	triggerEvent := buildTriggerEvent(t, capDon.Members[0][:])
	subscriber.Receive(t.Context(), triggerEvent)
	response := <-triggerEventCallbackCh
	require.Equal(t, response.Event.Outputs, triggerEventValue)
}

func TestTriggerSubscriber_CorrectEventExpiryCheck(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const (
			messageExpiry       = 10 * time.Second
			staleNodeDelay      = 2 * time.Second
			freshNodesExtraWait = 13 * time.Second // staleNodeDelay + freshNodesExtraWait = 15s total
		)

		cfg := &commoncap.RemoteTriggerConfig{
			RegistrationRefresh:     time.Hour,
			MinResponsesToAggregate: 2,
			MessageExpiry:           messageExpiry,
		}
		regReq := commoncap.TriggerRegistrationRequest{
			Metadata: commoncap.RequestMetadata{
				WorkflowID: workflowID1,
			},
		}
		subscriber, capDon, callbackCh := newTriggerSubscriberForTest(t, 3, cfg, regReq)

		expectedOutputs, err := values.NewMap(triggerEvent1)
		require.NoError(t, err)
		triggerEvent := buildTriggerEvent(t, capDon.Members[0][:])

		// Phase 1: peer0 sends early; message cached but not ready (need 2 peers).
		time.Sleep(staleNodeDelay)
		subscriber.Receive(t.Context(), triggerEvent)

		// Phase 2: advance past the T=10s cleanup tick. Cleanup uses cutoff 0, so the
		// event created at T=2s is retained. At T=15s peer0 is outside the 10s window.
		time.Sleep(freshNodesExtraWait)
		triggerEvent.Sender = capDon.Members[1][:]
		subscriber.Receive(t.Context(), triggerEvent)
		require.Empty(t, callbackCh, "stale peer0 + one fresh peer must not aggregate")

		triggerEvent.Sender = capDon.Members[2][:]
		subscriber.Receive(t.Context(), triggerEvent)

		response := <-callbackCh
		require.Equal(t, expectedOutputs, response.Event.Outputs)
	})
}

func TestTriggerSubscriber_SetConfig_Basic(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)
	capInfo, capDon, workflowDon := buildTwoTestDONs(t, 3, 1)
	agg := aggregation.NewDefaultModeAggregator(1)

	t.Run("returns error when capability info ID doesn't match subscriber's ID", func(t *testing.T) {
		t.Parallel()

		dispatcher := remoteMocks.NewDispatcher(t)
		subscriber := remote.NewTriggerSubscriber(capInfo.ID, "method", dispatcher, limits.NewGateLimiter(false), lggr)
		config := &commoncap.RemoteTriggerConfig{}
		mismatchedCapInfo := commoncap.CapabilityInfo{ID: "different_id", CapabilityType: commoncap.CapabilityTypeTrigger}
		err := subscriber.SetConfig(config, mismatchedCapInfo, workflowDon.ID, capDon, agg)
		require.Error(t, err)
		require.Contains(t, err.Error(), "capability info provided does not match")
		require.Contains(t, err.Error(), "different_id")
		require.Contains(t, err.Error(), capInfo.ID)
	})

	t.Run("returns error when aggregator is nil", func(t *testing.T) {
		t.Parallel()

		dispatcher := remoteMocks.NewDispatcher(t)
		subscriber := remote.NewTriggerSubscriber(capInfo.ID, "method", dispatcher, limits.NewGateLimiter(false), lggr)
		config := &commoncap.RemoteTriggerConfig{}
		err := subscriber.SetConfig(config, capInfo, workflowDon.ID, capDon, nil)
		require.Error(t, err)
		require.Contains(t, err.Error(), "aggregator not set")
	})

	t.Run("updates existing config", func(t *testing.T) {
		t.Parallel()

		dispatcher := remoteMocks.NewDispatcher(t)
		subscriber := remote.NewTriggerSubscriber(capInfo.ID, "method", dispatcher, limits.NewGateLimiter(false), lggr)
		// Set initial config
		initialConfig := &commoncap.RemoteTriggerConfig{
			RegistrationRefresh:     100 * time.Millisecond,
			MinResponsesToAggregate: 1,
			MessageExpiry:           100 * time.Second,
		}
		err := subscriber.SetConfig(initialConfig, capInfo, workflowDon.ID, capDon, agg)
		require.NoError(t, err)

		// Update with new config
		newConfig := &commoncap.RemoteTriggerConfig{
			RegistrationRefresh:     500 * time.Millisecond,
			MinResponsesToAggregate: 3,
			MessageExpiry:           500 * time.Second,
		}
		err = subscriber.SetConfig(newConfig, capInfo, workflowDon.ID, capDon, agg)
		require.NoError(t, err)

		// Verify updated config works
		require.NoError(t, subscriber.Start(t.Context()))
		require.NoError(t, subscriber.Close())
	})
	t.Run("handles nil initial config", func(t *testing.T) {
		t.Parallel()

		dispatcher := remoteMocks.NewDispatcher(t)
		subscriber := remote.NewTriggerSubscriber(capInfo.ID, "method", dispatcher, limits.NewGateLimiter(false), lggr)
		// Set initial config as nil
		err := subscriber.SetConfig(nil, capInfo, workflowDon.ID, capDon, agg)
		require.NoError(t, err)

		// Verify config works
		require.NoError(t, subscriber.Start(t.Context()))
		require.NoError(t, subscriber.Close())
	})
}

func TestTriggerSubscriber_MultipleTriggersSameWorkflow(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)
	capInfo, capDon, workflowDon := buildTwoTestDONs(t, 1, 1)
	dispatcher := remoteMocks.NewDispatcher(t)
	dispatcher.On("Send", mock.Anything, mock.Anything).Return(nil).Maybe()

	config := &commoncap.RemoteTriggerConfig{
		RegistrationRefresh:     100 * time.Millisecond,
		RegistrationExpiry:      100 * time.Second,
		MinResponsesToAggregate: 1,
		MessageExpiry:           100 * time.Second,
	}
	subscriber := remote.NewTriggerSubscriber(capInfo.ID, "method", dispatcher, limits.NewGateLimiter(false), lggr)
	agg := aggregation.NewDefaultModeAggregator(config.MinResponsesToAggregate)
	require.NoError(t, subscriber.SetConfig(config, capInfo, workflowDon.ID, capDon, agg))
	require.NoError(t, subscriber.Start(t.Context()))

	// Register two triggers for the same workflow with different triggerIDs
	req1 := commoncap.TriggerRegistrationRequest{
		TriggerID: "trigger1",
		Metadata: commoncap.RequestMetadata{
			WorkflowID: workflowID1,
		},
	}
	req2 := commoncap.TriggerRegistrationRequest{
		TriggerID: "trigger2",
		Metadata: commoncap.RequestMetadata{
			WorkflowID: workflowID1,
		},
	}

	callbackCh1, err := subscriber.RegisterTrigger(t.Context(), req1)
	require.NoError(t, err)
	callbackCh2, err := subscriber.RegisterTrigger(t.Context(), req2)
	require.NoError(t, err)

	t.Cleanup(func() {
		require.NoError(t, subscriber.UnregisterTrigger(t.Context(), req1))
		require.NoError(t, subscriber.UnregisterTrigger(t.Context(), req2))
		require.NoError(t, subscriber.Close())
	})

	// Send message for trigger1 - should only go to callbackCh1
	triggerEvent1Msg := buildTriggerEventWithTriggerID(t, capDon.Members[0][:], workflowID1, "trigger1", "event1")
	subscriber.Receive(t.Context(), triggerEvent1Msg)

	resp := <-callbackCh1
	require.NotNil(t, resp.Event.Outputs)

	select {
	case <-callbackCh2:
		t.Fatal("did not expect message on callbackCh2")
	default:
		// expected - no message on callbackCh2
	}

	// Send message for trigger2 - should only go to callbackCh2
	triggerEvent2Msg := buildTriggerEventWithTriggerID(t, capDon.Members[0][:], workflowID1, "trigger2", "event2")
	subscriber.Receive(t.Context(), triggerEvent2Msg)

	resp = <-callbackCh2
	require.NotNil(t, resp.Event.Outputs)

	select {
	case <-callbackCh1:
		t.Fatal("did not expect another message on callbackCh1")
	default:
		// expected - no message on callbackCh1
	}
}

func TestTriggerSubscriber_DropsMessageWithoutTriggerID(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)
	capInfo, capDon, workflowDon := buildTwoTestDONs(t, 1, 1)
	dispatcher := remoteMocks.NewDispatcher(t)
	dispatcher.On("Send", mock.Anything, mock.Anything).Return(nil).Maybe()

	config := &commoncap.RemoteTriggerConfig{
		RegistrationRefresh:     100 * time.Millisecond,
		RegistrationExpiry:      100 * time.Second,
		MinResponsesToAggregate: 1,
		MessageExpiry:           100 * time.Second,
	}
	subscriber := remote.NewTriggerSubscriber(capInfo.ID, "method", dispatcher, limits.NewGateLimiter(false), lggr)
	agg := aggregation.NewDefaultModeAggregator(config.MinResponsesToAggregate)
	require.NoError(t, subscriber.SetConfig(config, capInfo, workflowDon.ID, capDon, agg))
	require.NoError(t, subscriber.Start(t.Context()))

	// Register a single trigger
	req := commoncap.TriggerRegistrationRequest{
		TriggerID: "trigger1",
		Metadata: commoncap.RequestMetadata{
			WorkflowID: workflowID1,
		},
	}

	callbackCh, err := subscriber.RegisterTrigger(t.Context(), req)
	require.NoError(t, err)

	t.Cleanup(func() {
		require.NoError(t, subscriber.UnregisterTrigger(t.Context(), req))
		require.NoError(t, subscriber.Close())
	})

	// A message without a triggerID is dropped, even with a single registered trigger.
	subscriber.Receive(t.Context(), buildTriggerEvent(t, capDon.Members[0][:]))
	select {
	case r := <-callbackCh:
		t.Fatalf("expected message without triggerID to be dropped, got %+v", r)
	default:
	}

	subscriber.Receive(t.Context(), buildTriggerEventWithTriggerID(t, capDon.Members[0][:], workflowID1, "trigger1", "event-1"))
	resp := <-callbackCh
	require.NotNil(t, resp.Event.Outputs)
}

func TestTriggerSubscriber_AckReplayOnDuplicateReceive(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)
	capInfo, capDon, workflowDon := buildTwoTestDONs(t, 3, 1)
	dispatcher := remoteMocks.NewDispatcher(t)
	// Count ACK fan-out sends through a synchronized hook rather than reading the
	// mock's internal Calls slice directly: the background registrationLoop keeps
	// calling Send concurrently, so touching dispatcher.Calls unsynchronized races.
	// Filtering by method isolates ACKs from the loop's MethodRegisterTrigger sends.
	var ackSendsTotal atomic.Int64
	dispatcher.On("Send", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		if m, ok := args.Get(1).(*remotetypes.MessageBody); ok && m.Method == remotetypes.MethodTriggerEventAck {
			ackSendsTotal.Add(1)
		}
	}).Return(nil).Maybe()

	config := &commoncap.RemoteTriggerConfig{
		RegistrationRefresh:     100 * time.Millisecond,
		RegistrationExpiry:      100 * time.Second,
		MinResponsesToAggregate: 1,
		MessageExpiry:           100 * time.Second,
	}
	subscriber := remote.NewTriggerSubscriber(capInfo.ID, "method", dispatcher, limits.NewGateLimiter(false), lggr)
	agg := aggregation.NewDefaultModeAggregator(config.MinResponsesToAggregate)
	require.NoError(t, subscriber.SetConfig(config, capInfo, workflowDon.ID, capDon, agg))
	require.NoError(t, subscriber.Start(t.Context()))

	triggerRegID := fmt.Sprintf("trigger_reg_%s_%d", workflowID1, 0)
	req := commoncap.TriggerRegistrationRequest{
		TriggerID: triggerRegID,
		Metadata: commoncap.RequestMetadata{
			WorkflowID: workflowID1,
		},
	}
	callbackCh, err := subscriber.RegisterTrigger(t.Context(), req)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, subscriber.UnregisterTrigger(t.Context(), req))
		require.NoError(t, subscriber.Close())
	})

	eventID := "event-ack-replay-1"
	msg := buildTriggerEventWithTriggerID(t, capDon.Members[0][:], workflowID1, triggerRegID, eventID)
	subscriber.Receive(t.Context(), msg)
	<-callbackCh

	beforeAck := ackSendsTotal.Load()
	require.NoError(t, subscriber.AckEvent(t.Context(), triggerRegID, eventID, "method"))
	require.Equal(t, int64(len(capDon.Members)), ackSendsTotal.Load()-beforeAck, "AckEvent should fan out ACK to all capability DON members")

	// Duplicate receive replays the ACK fan-out synchronously within Receive.
	before := ackSendsTotal.Load()
	subscriber.Receive(t.Context(), msg)

	require.Equal(t, int64(len(capDon.Members)), ackSendsTotal.Load()-before, "duplicate receive should fan out ACK to all capability DON members")

	select {
	case r := <-callbackCh:
		t.Fatalf("expected no second aggregated delivery to engine, got %+v", r)
	default:
	}
}

func TestTriggerSubscriber_UnregisterOneTriggerKeepsOther(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)
	capInfo, capDon, workflowDon := buildTwoTestDONs(t, 1, 1)
	dispatcher := remoteMocks.NewDispatcher(t)
	dispatcher.On("Send", mock.Anything, mock.Anything).Return(nil).Maybe()

	config := &commoncap.RemoteTriggerConfig{
		RegistrationRefresh:     100 * time.Millisecond,
		RegistrationExpiry:      100 * time.Second,
		MinResponsesToAggregate: 1,
		MessageExpiry:           100 * time.Second,
	}
	subscriber := remote.NewTriggerSubscriber(capInfo.ID, "method", dispatcher, limits.NewGateLimiter(false), lggr)
	agg := aggregation.NewDefaultModeAggregator(config.MinResponsesToAggregate)
	require.NoError(t, subscriber.SetConfig(config, capInfo, workflowDon.ID, capDon, agg))
	require.NoError(t, subscriber.Start(t.Context()))

	// Register two triggers
	req1 := commoncap.TriggerRegistrationRequest{
		TriggerID: "trigger1",
		Metadata: commoncap.RequestMetadata{
			WorkflowID: workflowID1,
		},
	}
	req2 := commoncap.TriggerRegistrationRequest{
		TriggerID: "trigger2",
		Metadata: commoncap.RequestMetadata{
			WorkflowID: workflowID1,
		},
	}

	_, err := subscriber.RegisterTrigger(t.Context(), req1)
	require.NoError(t, err)
	callbackCh2, err := subscriber.RegisterTrigger(t.Context(), req2)
	require.NoError(t, err)

	t.Cleanup(func() {
		require.NoError(t, subscriber.UnregisterTrigger(t.Context(), req2))
		require.NoError(t, subscriber.Close())
	})

	// Unregister trigger1
	require.NoError(t, subscriber.UnregisterTrigger(t.Context(), req1))

	// trigger2 should still work
	triggerEvent2Msg := buildTriggerEventWithTriggerID(t, capDon.Members[0][:], workflowID1, "trigger2", "event2")
	subscriber.Receive(t.Context(), triggerEvent2Msg)

	resp := <-callbackCh2
	require.NotNil(t, resp.Event.Outputs)
}

func TestTriggerSubscriber_UnregisterWhileDeliveryBlocked(t *testing.T) {
	t.Parallel()
	config := &commoncap.RemoteTriggerConfig{
		RegistrationRefresh:     100 * time.Millisecond,
		RegistrationExpiry:      100 * time.Second,
		MinResponsesToAggregate: 1,
		MessageExpiry:           100 * time.Second,
	}
	req := commoncap.TriggerRegistrationRequest{TriggerID: "trigger1", Metadata: commoncap.RequestMetadata{WorkflowID: workflowID1}}
	subscriber, capDon, callbackCh := newTriggerSubscriberForTest(t, 1, config, req)
	sender := capDon.Members[0][:]

	// Fill the callback buffer without consuming it.
	for i := range cap(callbackCh) {
		subscriber.Receive(t.Context(), buildTriggerEventWithTriggerID(t, sender, workflowID1, "trigger1", fmt.Sprintf("event-%d", i)))
	}
	require.Len(t, callbackCh, cap(callbackCh))

	blockedMsg := buildTriggerEventWithTriggerID(t, sender, workflowID1, "trigger1", "event-blocked")
	receiveDone := make(chan struct{})
	go func() {
		defer close(receiveDone)
		subscriber.Receive(t.Context(), blockedMsg)
	}()
	select {
	case <-receiveDone:
		t.Fatal("Receive should block on a full callback channel")
	case <-time.After(100 * time.Millisecond):
	}

	require.NoError(t, subscriber.UnregisterTrigger(t.Context(), req))
	select {
	case <-receiveDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Receive still blocked after UnregisterTrigger")
	}

	n := 0
	for range callbackCh {
		n++
	}
	require.Equal(t, cap(callbackCh), n)
}

type subscriberSvc interface {
	remote.TriggerSubscriber
	services.Service
}

func TestTriggerSubscriber_RegistrationCheck(t *testing.T) {
	t.Parallel()

	lggr := logger.Test(t)
	capInfo, capDon, workflowDon := buildTwoTestDONs(t, 1, 1)

	newSubscriber := func(t *testing.T) (subscriberSvc, *remoteMocks.Dispatcher) {
		dispatcher := remoteMocks.NewDispatcher(t)
		dispatcher.On("Send", mock.Anything, mock.Anything).Return(nil).Maybe()

		cfg := &commoncap.RemoteTriggerConfig{
			RegistrationRefresh:     time.Hour,
			MinResponsesToAggregate: 1,
			MessageExpiry:           time.Minute,
		}

		sub := remote.NewTriggerSubscriber(capInfo.ID, "method", dispatcher, limits.NewGateLimiter(false), lggr)
		agg := aggregation.NewDefaultModeAggregator(1)

		require.NoError(t, sub.SetConfig(cfg, capInfo, workflowDon.ID, capDon, agg))
		require.NoError(t, sub.Start(t.Context()))

		t.Cleanup(func() {
			require.NoError(t, sub.Close())
		})

		return sub, dispatcher
	}

	buildCheckMsg := func(workflowID, triggerID string) *remotetypes.MessageBody {
		return &remotetypes.MessageBody{
			Sender:      capDon.Members[0][:],
			Method:      remotetypes.MethodTriggerRegistrationCheck,
			CallerDonId: workflowDon.ID,
			Metadata: &remotetypes.MessageBody_TriggerEventMetadata{
				TriggerEventMetadata: &remotetypes.TriggerEventMetadata{
					WorkflowIds: []string{workflowID},
					TriggerIds:  []string{triggerID},
				},
			},
		}
	}

	t.Run("does not resend registration when trigger exists", func(t *testing.T) {
		t.Parallel()

		sub, dispatcher := newSubscriber(t)

		_, err := sub.RegisterTrigger(t.Context(), commoncap.TriggerRegistrationRequest{
			TriggerID: "triggerA",
			Metadata: commoncap.RequestMetadata{
				WorkflowID: workflowID1,
			},
		})
		require.NoError(t, err)

		dispatcher.Calls = nil
		sub.Receive(t.Context(), buildCheckMsg(workflowID1, "triggerA"))

		// With the batching optimization, the subscriber no longer resends
		// MethodRegisterTrigger in response to a check for an existing
		// registration — the periodic registrationLoop handles that, and
		// the publisher ignores duplicate re-registrations anyway. Only
		// unregisters are sent for missing registrations.
		for _, call := range dispatcher.Calls {
			if call.Method != "Send" {
				continue
			}
			msg := call.Arguments.Get(1).(*remotetypes.MessageBody)
			require.NotEqual(t, remotetypes.MethodRegisterTrigger, msg.Method,
				"should not resend registration for existing trigger")
		}
	})

	t.Run("sends unregister when trigger missing with correct metadata", func(t *testing.T) {
		t.Parallel()

		sub, dispatcher := newSubscriber(t)

		dispatcher.Calls = nil
		sub.Receive(t.Context(), buildCheckMsg(workflowID1, "triggerA"))

		var found bool
		for _, call := range dispatcher.Calls {
			if call.Method != "Send" {
				continue
			}
			msg := call.Arguments.Get(1).(*remotetypes.MessageBody)
			if msg.Method == remotetypes.MethodUnregisterTrigger {
				require.Equal(t, capInfo.ID, msg.CapabilityId)
				require.Equal(t, capDon.ID, msg.CapabilityDonId)
				require.Equal(t, workflowDon.ID, msg.CallerDonId)
				meta := msg.GetTriggerEventMetadata()
				require.NotNil(t, meta)
				require.Equal(t, []string{workflowID1}, meta.WorkflowIds)
				require.Equal(t, []string{"triggerA"}, meta.TriggerIds)
				found = true
				break
			}
		}
		require.True(t, found, "expected a MethodUnregisterTrigger Send call")
	})

	t.Run("sends unregister after trigger is unregistered locally", func(t *testing.T) {
		t.Parallel()

		sub, dispatcher := newSubscriber(t)

		req := commoncap.TriggerRegistrationRequest{
			TriggerID: "triggerA",
			Metadata: commoncap.RequestMetadata{
				WorkflowID: workflowID1,
			},
		}
		_, err := sub.RegisterTrigger(t.Context(), req)
		require.NoError(t, err)

		// While registered, a check should NOT send anything (no resend).
		dispatcher.Calls = nil
		sub.Receive(t.Context(), buildCheckMsg(workflowID1, "triggerA"))
		for _, call := range dispatcher.Calls {
			if call.Method != "Send" {
				continue
			}
			msg := call.Arguments.Get(1).(*remotetypes.MessageBody)
			require.NotEqual(t, remotetypes.MethodRegisterTrigger, msg.Method,
				"should not resend registration for existing trigger")
		}

		// Unregister locally
		require.NoError(t, sub.UnregisterTrigger(t.Context(), req))

		// Now the same check should result in unregister
		dispatcher.Calls = nil
		sub.Receive(t.Context(), buildCheckMsg(workflowID1, "triggerA"))
		dispatcher.AssertCalled(t, "Send", mock.Anything, mock.MatchedBy(func(m *remotetypes.MessageBody) bool {
			return m.Method == remotetypes.MethodUnregisterTrigger
		}))
	})

	t.Run("ignores check with mismatched WorkflowIds and TriggerIds lengths", func(t *testing.T) {
		t.Parallel()

		for _, tc := range []struct {
			name        string
			workflowIDs []string
			triggerIDs  []string
		}{
			{
				name:        "more WorkflowIds than TriggerIds",
				workflowIDs: []string{workflowID1},
				triggerIDs:  nil,
			},
			{
				name:        "more TriggerIds than WorkflowIds",
				workflowIDs: nil,
				triggerIDs:  []string{"triggerA"},
			},
			{
				name:        "multiple WorkflowIds with shorter TriggerIds",
				workflowIDs: []string{workflowID1, "workflow2", "workflow3"},
				triggerIDs:  []string{"triggerA"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				sub, dispatcher := newSubscriber(t)

				malformedMsg := &remotetypes.MessageBody{
					Sender:      capDon.Members[0][:],
					Method:      remotetypes.MethodTriggerRegistrationCheck,
					CallerDonId: workflowDon.ID,
					Metadata: &remotetypes.MessageBody_TriggerEventMetadata{
						TriggerEventMetadata: &remotetypes.TriggerEventMetadata{
							WorkflowIds: tc.workflowIDs,
							TriggerIds:  tc.triggerIDs,
						},
					},
				}

				dispatcher.Calls = nil
				// Must not panic.
				sub.Receive(t.Context(), malformedMsg)

				for _, call := range dispatcher.Calls {
					if call.Method == "Send" {
						t.Errorf("expected no dispatcher.Send for malformed check message, got method=%v",
							call.Arguments.Get(1).(*remotetypes.MessageBody).Method)
					}
				}
			})
		}
	})

	t.Run("ignores check from unknown sender", func(t *testing.T) {
		t.Parallel()

		sub, dispatcher := newSubscriber(t)

		unknownPeer := p2ptypes.PeerID{0xaa}
		checkMsg := &remotetypes.MessageBody{
			Sender:      unknownPeer[:],
			Method:      remotetypes.MethodTriggerRegistrationCheck,
			CallerDonId: workflowDon.ID,
			Metadata: &remotetypes.MessageBody_TriggerEventMetadata{
				TriggerEventMetadata: &remotetypes.TriggerEventMetadata{
					WorkflowIds: []string{workflowID1},
					TriggerIds:  []string{"triggerA"},
				},
			},
		}

		dispatcher.Calls = nil
		sub.Receive(t.Context(), checkMsg)

		// No registration or unregistration calls should have been made
		for _, call := range dispatcher.Calls {
			if call.Method == "Send" {
				msg := call.Arguments.Get(1).(*remotetypes.MessageBody)
				require.NotEqual(t, remotetypes.MethodRegisterTrigger, msg.Method, "should not re-register from unknown sender")
				require.NotEqual(t, remotetypes.MethodUnregisterTrigger, msg.Method, "should not unregister from unknown sender")
			}
		}
	})
}

func TestTriggerSubscriber_RegistrationCheckHardening(t *testing.T) {
	t.Parallel()

	lggr := logger.Test(t)
	capInfo, capDon, workflowDon := buildTwoTestDONs(t, 3, 1)
	checker := capDon.Members[1]
	workflowID2 := fmt.Sprintf("%064x", 2)
	workflowID3 := fmt.Sprintf("%064x", 3)

	newSubscriber := func(t *testing.T, maxBatchSize uint32) (remote.TriggerSubscriber, *remoteMocks.Dispatcher) {
		dispatcher := remoteMocks.NewDispatcher(t)
		dispatcher.On("Send", mock.Anything, mock.Anything).Return(nil).Maybe()
		cfg := &commoncap.RemoteTriggerConfig{
			RegistrationRefresh:     time.Hour,
			MinResponsesToAggregate: 1,
			MessageExpiry:           time.Minute,
			MaxBatchSize:            maxBatchSize,
		}
		sub := remote.NewTriggerSubscriber(capInfo.ID, "method", dispatcher, limits.NewGateLimiter(false), lggr)
		require.NoError(t, sub.SetConfig(cfg, capInfo, workflowDon.ID, capDon, aggregation.NewDefaultModeAggregator(1)))
		require.NoError(t, sub.Start(t.Context()))
		t.Cleanup(func() { require.NoError(t, sub.Close()) })
		dispatcher.Calls = nil
		return sub, dispatcher
	}

	checkMsg := func(workflowIDs, triggerIDs []string) *remotetypes.MessageBody {
		return &remotetypes.MessageBody{
			Sender:      checker[:],
			Method:      remotetypes.MethodTriggerRegistrationCheck,
			CallerDonId: workflowDon.ID,
			Metadata: &remotetypes.MessageBody_TriggerEventMetadata{
				TriggerEventMetadata: &remotetypes.TriggerEventMetadata{
					WorkflowIds: workflowIDs,
					TriggerIds:  triggerIDs,
				},
			},
		}
	}

	type sentUnregister struct {
		peer       p2ptypes.PeerID
		workflowID string
		triggerID  string
	}
	unregistersSent := func(dispatcher *remoteMocks.Dispatcher) []sentUnregister {
		var sent []sentUnregister
		for _, call := range dispatcher.Calls {
			msg := call.Arguments.Get(1).(*remotetypes.MessageBody)
			if msg.Method != remotetypes.MethodUnregisterTrigger {
				continue
			}
			meta := msg.GetTriggerEventMetadata()
			require.Len(t, meta.WorkflowIds, 1)
			require.Len(t, meta.TriggerIds, 1)
			sent = append(sent, sentUnregister{
				peer:       call.Arguments.Get(0).(p2ptypes.PeerID),
				workflowID: meta.WorkflowIds[0],
				triggerID:  meta.TriggerIds[0],
			})
		}
		return sent
	}

	t.Run("unregister is sent only to the checking peer", func(t *testing.T) {
		t.Parallel()
		sub, dispatcher := newSubscriber(t, 10)

		sub.Receive(t.Context(), checkMsg([]string{workflowID1, workflowID2}, []string{"triggerA", "triggerB"}))

		require.Equal(t, []sentUnregister{
			{peer: checker, workflowID: workflowID1, triggerID: "triggerA"},
			{peer: checker, workflowID: workflowID2, triggerID: "triggerB"},
		}, unregistersSent(dispatcher))
	})

	t.Run("invalid identifiers are dropped", func(t *testing.T) {
		t.Parallel()
		sub, dispatcher := newSubscriber(t, 10)

		sub.Receive(t.Context(), checkMsg(
			[]string{"", "not-hex", workflowID1, workflowID1},
			[]string{"", "triggerA", "", "trigger\x00A"},
		))

		require.Empty(t, unregistersSent(dispatcher))
	})

	t.Run("duplicate pairs produce one unregister", func(t *testing.T) {
		t.Parallel()
		sub, dispatcher := newSubscriber(t, 10)

		sub.Receive(t.Context(), checkMsg(
			[]string{workflowID1, workflowID1, workflowID1},
			[]string{"triggerA", "triggerA", "triggerA"},
		))

		require.Equal(t, []sentUnregister{
			{peer: checker, workflowID: workflowID1, triggerID: "triggerA"},
		}, unregistersSent(dispatcher))
	})

	t.Run("entries beyond MaxBatchSize are ignored", func(t *testing.T) {
		t.Parallel()
		sub, dispatcher := newSubscriber(t, 2)

		sub.Receive(t.Context(), checkMsg(
			[]string{workflowID1, workflowID2, workflowID3},
			[]string{"triggerA", "triggerB", "triggerC"},
		))

		require.Equal(t, []sentUnregister{
			{peer: checker, workflowID: workflowID1, triggerID: "triggerA"},
			{peer: checker, workflowID: workflowID2, triggerID: "triggerB"},
		}, unregistersSent(dispatcher))
	})

	t.Run("registered pairs are not unregistered", func(t *testing.T) {
		t.Parallel()
		sub, dispatcher := newSubscriber(t, 10)
		_, err := sub.RegisterTrigger(t.Context(), commoncap.TriggerRegistrationRequest{
			TriggerID: "triggerA",
			Metadata:  commoncap.RequestMetadata{WorkflowID: workflowID1},
		})
		require.NoError(t, err)
		dispatcher.Calls = nil

		sub.Receive(t.Context(), checkMsg([]string{workflowID1, workflowID2}, []string{"triggerA", "triggerB"}))

		require.Equal(t, []sentUnregister{
			{peer: checker, workflowID: workflowID2, triggerID: "triggerB"},
		}, unregistersSent(dispatcher))
	})
}

func newTriggerSubscriberForTest(
	t *testing.T,
	capDonMembers int,
	cfg *commoncap.RemoteTriggerConfig,
	regReq commoncap.TriggerRegistrationRequest,
) (remote.TriggerSubscriber, commoncap.DON, <-chan commoncap.TriggerResponse) {
	t.Helper()

	lggr := logger.Test(t)
	capInfo, capDon, workflowDon := buildTwoTestDONs(t, capDonMembers, 1)
	dispatcher := remoteMocks.NewDispatcher(t)
	dispatcher.On("Send", mock.Anything, mock.Anything).Return(nil).Maybe()

	subscriber := remote.NewTriggerSubscriber(capInfo.ID, "method", dispatcher, limits.NewGateLimiter(false), lggr)
	agg := aggregation.NewDefaultModeAggregator(cfg.MinResponsesToAggregate)
	require.NoError(t, subscriber.SetConfig(cfg, capInfo, workflowDon.ID, capDon, agg))
	require.NoError(t, subscriber.Start(t.Context()))

	callbackCh, err := subscriber.RegisterTrigger(t.Context(), regReq)
	require.NoError(t, err)

	t.Cleanup(func() {
		if t.Failed() {
			return // a leaked subscriber mutex would block Unregister/Close and hang the suite
		}
		require.NoError(t, subscriber.UnregisterTrigger(t.Context(), regReq))
		require.NoError(t, subscriber.Close())
	})

	return subscriber, capDon, callbackCh
}

func buildTwoTestDONs(t *testing.T, capDonSize int, workflowDonSize int) (commoncap.CapabilityInfo, commoncap.DON, commoncap.DON) {
	capInfo := commoncap.CapabilityInfo{
		ID:             "cap_id@1",
		CapabilityType: commoncap.CapabilityTypeTrigger,
		Description:    "Remote Trigger",
	}

	capDon := commoncap.DON{
		ID:      1,
		Members: []p2ptypes.PeerID{},
		F:       0,
	}
	for range capDonSize {
		pid := utils.MustNewPeerID()
		peer := p2ptypes.PeerID{}
		require.NoError(t, peer.UnmarshalText([]byte(pid)))
		capDon.Members = append(capDon.Members, peer)
	}

	workflowDon := commoncap.DON{
		ID:      2,
		Members: []p2ptypes.PeerID{},
		F:       0,
	}
	for range workflowDonSize {
		pid := utils.MustNewPeerID()
		peer := p2ptypes.PeerID{}
		require.NoError(t, peer.UnmarshalText([]byte(pid)))
		workflowDon.Members = append(workflowDon.Members, peer)
	}
	return capInfo, capDon, workflowDon
}

func buildTriggerEvent(t *testing.T, sender []byte) *remotetypes.MessageBody {
	triggerEventValue, err := values.NewMap(triggerEvent1)
	require.NoError(t, err)
	capResponse := commoncap.TriggerResponse{
		Event: commoncap.TriggerEvent{
			Outputs: triggerEventValue,
		},
		Err: nil,
	}
	marshaled, err := pb.MarshalTriggerResponse(capResponse)
	require.NoError(t, err)

	return &remotetypes.MessageBody{
		Sender: sender,
		Method: remotetypes.MethodTriggerEvent,
		Metadata: &remotetypes.MessageBody_TriggerEventMetadata{
			TriggerEventMetadata: &remotetypes.TriggerEventMetadata{
				WorkflowIds: []string{workflowID1},
			},
		},
		Payload: marshaled,
	}
}

func buildTriggerEventWithTriggerID(t *testing.T, sender []byte, workflowID, triggerID, eventID string) *remotetypes.MessageBody {
	triggerEventValue, err := values.NewMap(triggerEvent1)
	require.NoError(t, err)
	capResponse := commoncap.TriggerResponse{
		Event: commoncap.TriggerEvent{
			ID:      eventID,
			Outputs: triggerEventValue,
		},
		Err: nil,
	}
	marshaled, err := pb.MarshalTriggerResponse(capResponse)
	require.NoError(t, err)

	return &remotetypes.MessageBody{
		Sender: sender,
		Method: remotetypes.MethodTriggerEvent,
		Metadata: &remotetypes.MessageBody_TriggerEventMetadata{
			TriggerEventMetadata: &remotetypes.TriggerEventMetadata{
				TriggerEventId: eventID,
				WorkflowIds:    []string{workflowID},
				TriggerIds:     []string{triggerID},
			},
		},
		Payload: marshaled,
	}
}

type toggleGate struct {
	limits.GateLimiter
	open atomic.Bool
}

func (g *toggleGate) IsOpen(context.Context) (bool, error) {
	return g.open.Load(), nil
}

func TestTriggerSubscriber_PropagateOrgIDEvaluatedEachTick(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)
	capInfo, capDon, workflowDon := buildTwoTestDONs(t, 1, 1)

	var lastOrgID atomic.Pointer[string]
	dispatcher := remoteMocks.NewDispatcher(t)
	dispatcher.On("Send", mock.Anything, mock.MatchedBy(func(m *remotetypes.MessageBody) bool {
		return m.Method == remotetypes.MethodRegisterTrigger
	})).Run(func(args mock.Arguments) {
		msg := args.Get(1).(*remotetypes.MessageBody)
		req, err := pb.UnmarshalTriggerRegistrationRequest(msg.Payload)
		if err != nil {
			t.Errorf("failed to unmarshal trigger registration: %v", err)
			return
		}
		lastOrgID.Store(&req.Metadata.OrgID)
	}).Return(nil)

	config := &commoncap.RemoteTriggerConfig{
		RegistrationRefresh:     20 * time.Millisecond,
		RegistrationExpiry:      100 * time.Second,
		MinResponsesToAggregate: 1,
		MessageExpiry:           100 * time.Second,
	}
	gate := &toggleGate{GateLimiter: limits.NewGateLimiter(false)}
	subscriber := remote.NewTriggerSubscriber(capInfo.ID, "method", dispatcher, gate, lggr)
	agg := aggregation.NewDefaultModeAggregator(config.MinResponsesToAggregate)
	require.NoError(t, subscriber.SetConfig(config, capInfo, workflowDon.ID, capDon, agg))
	servicetest.Run(t, subscriber)

	_, err := subscriber.RegisterTrigger(t.Context(), commoncap.TriggerRegistrationRequest{
		TriggerID: "trigger-1",
		Metadata: commoncap.RequestMetadata{
			WorkflowID: workflowID1,
			OrgID:      "org-123",
		},
	})
	require.NoError(t, err)

	orgIDSent := func(want string) func() bool {
		return func() bool {
			got := lastOrgID.Load()
			return got != nil && *got == want
		}
	}
	require.Eventually(t, orgIDSent(""), 5*time.Second, 10*time.Millisecond, "OrgID must be stripped while the flag is off")

	gate.open.Store(true)
	require.Eventually(t, orgIDSent("org-123"), 5*time.Second, 10*time.Millisecond, "OrgID must be sent once the flag is on, without re-registering")

	gate.open.Store(false)
	require.Eventually(t, orgIDSent(""), 5*time.Second, 10*time.Millisecond, "OrgID must be stripped again once the flag is off")
}

// Regression: an event whose workflow is registered but whose trigger ID is not (the same state a
// pause/unregister racing Receive produces) must not leave the subscriber mutex held.
func TestTriggerSubscriber_UnregisteredTriggerIDReleasesLock(t *testing.T) {
	t.Parallel()
	config := &commoncap.RemoteTriggerConfig{
		RegistrationRefresh:     100 * time.Millisecond,
		RegistrationExpiry:      100 * time.Second,
		MinResponsesToAggregate: 1,
		MessageExpiry:           100 * time.Second,
	}
	req := commoncap.TriggerRegistrationRequest{
		TriggerID: "trigger1",
		Metadata: commoncap.RequestMetadata{
			WorkflowID: workflowID1,
		},
	}
	subscriber, capDon, callbackCh := newTriggerSubscriberForTest(t, 1, config, req)
	sender := capDon.Members[0][:]

	subscriber.Receive(t.Context(), buildTriggerEventWithTriggerID(t, sender, workflowID1, "unknown-trigger", "event1"))

	// Every lock-taking path must still complete and a valid event must still be delivered.
	validMsg := buildTriggerEventWithTriggerID(t, sender, workflowID1, "trigger1", "event2")
	done := make(chan struct{})
	go func() {
		defer close(done)
		other := commoncap.TriggerRegistrationRequest{
			TriggerID: "trigger2",
			Metadata:  commoncap.RequestMetadata{WorkflowID: workflowID1},
		}
		if _, err := subscriber.RegisterTrigger(t.Context(), other); err != nil {
			t.Error(err)
			return
		}
		if err := subscriber.UnregisterTrigger(t.Context(), other); err != nil {
			t.Error(err)
			return
		}
		subscriber.Receive(t.Context(), validMsg)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("subscriber mutex was not released after event for unregistered trigger ID")
	}
	select {
	case resp := <-callbackCh:
		require.Equal(t, "event2", resp.Event.ID)
	case <-time.After(5 * time.Second):
		t.Fatal("expected trigger event delivery")
	}
}
