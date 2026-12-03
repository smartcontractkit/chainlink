package capabilities

import (
	"context"
	"crypto/rand"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
	"github.com/smartcontractkit/libocr/ragep2p"
	ragetypes "github.com/smartcontractkit/libocr/ragep2p/types"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	capabilitiespb "github.com/smartcontractkit/chainlink-common/pkg/capabilities/pb"
	regpkg "github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	"github.com/smartcontractkit/chainlink-common/pkg/services/servicetest"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/globalconfig"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/remote"
	remotetypes "github.com/smartcontractkit/chainlink/v2/core/capabilities/remote/types"
	remoteMocks "github.com/smartcontractkit/chainlink/v2/core/capabilities/remote/types/mocks"
	p2ptypes "github.com/smartcontractkit/chainlink/v2/core/services/p2p/types"
	"github.com/smartcontractkit/chainlink/v2/core/services/p2p/types/mocks"
	"github.com/smartcontractkit/chainlink/v2/core/utils"
)

// RandomUTF8BytesWord generates a [32]byte array containing random UTF-8 encoded characters.
func RandomUTF8BytesWord() [32]byte {
	var result [32]byte
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"

	for i := range 32 {
		num, err := rand.Int(rand.Reader, big.NewInt(int64(len(letters))))
		if err != nil {
			panic(err)
		}
		result[i] = letters[num.Int64()]
	}
	return result
}

var _ capabilities.TriggerCapability = (*mockTrigger)(nil)

type mockDonNotifier struct{}

func (m *mockDonNotifier) NotifyDonSet(don capabilities.DON) {
}

type mockTrigger struct {
	capabilities.CapabilityInfo
}

func (m *mockTrigger) AckEvent(ctx context.Context, triggerID string, eventID string, method string) error {
	return nil
}

func (m *mockTrigger) RegisterTrigger(ctx context.Context, request capabilities.TriggerRegistrationRequest) (<-chan capabilities.TriggerResponse, error) {
	return nil, nil
}

func (m *mockTrigger) UnregisterTrigger(ctx context.Context, request capabilities.TriggerRegistrationRequest) error {
	return nil
}

func newMockTrigger(info capabilities.CapabilityInfo) *mockTrigger {
	return &mockTrigger{CapabilityInfo: info}
}

var _ capabilities.ExecutableCapability = (*mockCapability)(nil)

type mockCapability struct {
	capabilities.CapabilityInfo
}

func (m *mockCapability) Execute(ctx context.Context, req capabilities.CapabilityRequest) (capabilities.CapabilityResponse, error) {
	return capabilities.CapabilityResponse{}, nil
}

func (m *mockCapability) RegisterToWorkflow(ctx context.Context, request capabilities.RegisterToWorkflowRequest) error {
	return nil
}

func (m *mockCapability) UnregisterFromWorkflow(ctx context.Context, request capabilities.UnregisterFromWorkflowRequest) error {
	return nil
}

func TestLauncher(t *testing.T) {
	t.Parallel()
	t.Run("start and close", func(t *testing.T) {
		t.Parallel()
		lggr := logger.Test(t)
		registry := regpkg.NewRegistry(lggr)
		dispatcher := remoteMocks.NewDispatcher(t)
		sharedPeer := mocks.NewSharedPeer(t)
		sharedPeer.On("ID").Return(ragetypes.PeerID(RandomUTF8BytesWord()))
		launcher, err := NewLauncher(
			lggr,
			sharedPeer,
			nil,
			dispatcher,
			registry,
			&mockDonNotifier{}, limits.Factory{},
			false, 0,
		)
		require.NoError(t, err)
		require.NoError(t, launcher.Start(t.Context()))
		require.NoError(t, launcher.Close())
	})
}

func TestSyncer_IgnoresCapabilitiesForPrivateDON(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)
	registry := regpkg.NewRegistry(lggr)
	dispatcher := remoteMocks.NewDispatcher(t)

	nodes := newNodes(4)
	sharedPeer := mocks.NewSharedPeer(t)
	sharedPeer.On("ID").Return(nodes[0])
	sharedPeer.On("IsBootstrap").Return(false)
	sharedPeer.On("UpdateConnectionsByDONs", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	dID := uint32(1)
	triggerID := "streams-trigger@1.0.0"
	hashedTriggerID := RandomUTF8BytesWord()
	targetID := "write-chain_evm_1@1.0.0"
	hashedTargetID := RandomUTF8BytesWord()

	localRegistry := buildLocalRegistry()
	addDON(localRegistry, dID, uint32(0), uint8(1), false, true, nodes, []string{"zone-a"}, 1, [][32]byte{hashedTriggerID, hashedTargetID})
	addCapabilityToDON(localRegistry, dID, triggerID, capabilities.CapabilityTypeTrigger, nil)
	addCapabilityToDON(localRegistry, dID, targetID, capabilities.CapabilityTypeTarget, nil)

	launcher, err := NewLauncher(
		lggr,
		sharedPeer,
		nil,
		dispatcher,
		registry,
		&mockDonNotifier{}, limits.Factory{},
		false, 0,
	)
	require.NoError(t, err)
	require.NoError(t, launcher.Start(t.Context()))
	defer launcher.Close()

	// If the DON were public, this would fail with two errors:
	// - error fetching the capabilities from the registry since they haven't been added
	// - erroneous calls to dispatcher.SetReceiver, since the call hasn't been registered.
	err = launcher.OnNewRegistry(t.Context(), localRegistry)
	require.NoError(t, err)

	// Finally, assert that no services were added.
	assert.Empty(t, launcher.subServices)
}

func TestLauncher_DonPairsToUpdate(t *testing.T) {
	t.Parallel()
	registry := regpkg.NewRegistry(logger.Test(t))
	dispatcher := remoteMocks.NewDispatcher(t)

	var pid, other ragetypes.PeerID
	require.NoError(t, pid.UnmarshalText([]byte(utils.MustNewPeerID())))
	require.NoError(t, other.UnmarshalText([]byte(utils.MustNewPeerID())))
	sharedPeer := mocks.NewSharedPeer(t)

	fullTriggerCapID := "streams-trigger@1.0.0"
	mt := newMockTrigger(capabilities.MustNewCapabilityInfo(
		fullTriggerCapID,
		capabilities.CapabilityTypeTrigger,
		"streams trigger",
	))
	require.NoError(t, registry.Add(t.Context(), mt))

	workflowDonNodes := newNodes(4)
	capabilityDonNodes := newNodes(4)
	capabilityDonNodes[0] = pid // node belongs to the capability DON
	triggerCapID := RandomUTF8BytesWord()

	wfDONID, capDONID, mixedDONID := regpkg.DonID(7), regpkg.DonID(12), regpkg.DonID(33)
	localRegistry := buildLocalRegistry()
	addDON(localRegistry, uint32(wfDONID), uint32(0), uint8(1), true, true, workflowDonNodes, nil, 1, nil)
	addDON(localRegistry, uint32(capDONID), uint32(0), uint8(1), true, false, capabilityDonNodes, nil, 1, [][32]byte{triggerCapID})
	addCapabilityToDON(localRegistry, uint32(capDONID), fullTriggerCapID, capabilities.CapabilityTypeTrigger, nil)
	addDON(localRegistry, uint32(mixedDONID), uint32(0), uint8(1), true, true, capabilityDonNodes[2:3], nil, 1, [][32]byte{triggerCapID})
	addCapabilityToDON(localRegistry, uint32(mixedDONID), fullTriggerCapID, capabilities.CapabilityTypeTrigger, nil)
	launcher, err := NewLauncher(logger.Test(t), sharedPeer, nil, dispatcher, registry, &mockDonNotifier{}, limits.Factory{}, false, 0)
	require.NoError(t, err)

	sharedPeer.On("IsBootstrap").Return(false).Times(3)
	// capability DON connects to DONs: workflow and mixed
	res := launcher.donPairsToUpdate(capabilityDonNodes[0], localRegistry)
	require.Len(t, res, 2)
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[wfDONID].DON, localRegistry.IDsToDONs[capDONID].DON}, res[0])
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[capDONID].DON, localRegistry.IDsToDONs[mixedDONID].DON}, res[1])

	// workflow DON connects to DONs: capability and mixed
	res = launcher.donPairsToUpdate(workflowDonNodes[0], localRegistry)
	require.Len(t, res, 2)
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[wfDONID].DON, localRegistry.IDsToDONs[capDONID].DON}, res[0])
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[wfDONID].DON, localRegistry.IDsToDONs[mixedDONID].DON}, res[1])

	// peer (not bootstrap) that doesn't belong to any DON connects to nobody
	require.Empty(t, launcher.donPairsToUpdate(other, localRegistry))

	// bootstrap node adds all 3 DON pairs + 3 self-pairs
	sharedPeer.On("IsBootstrap").Return(true).Once()
	res = launcher.donPairsToUpdate(pid, localRegistry)
	require.Len(t, res, 6)
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[wfDONID].DON, localRegistry.IDsToDONs[capDONID].DON}, res[0])
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[wfDONID].DON, localRegistry.IDsToDONs[mixedDONID].DON}, res[1])
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[capDONID].DON, localRegistry.IDsToDONs[mixedDONID].DON}, res[2])
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[wfDONID].DON, localRegistry.IDsToDONs[wfDONID].DON}, res[3])
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[capDONID].DON, localRegistry.IDsToDONs[capDONID].DON}, res[4])
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[mixedDONID].DON, localRegistry.IDsToDONs[mixedDONID].DON}, res[5])

	// bootstrap node adds only allowed DON pairs + 3 self-pairs
	mixedDON := localRegistry.IDsToDONs[mixedDONID]
	mixedDON.AcceptsWorkflows = false
	localRegistry.IDsToDONs[mixedDONID] = mixedDON
	sharedPeer.On("IsBootstrap").Return(true).Once()
	res = launcher.donPairsToUpdate(pid, localRegistry)
	require.Len(t, res, 5)
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[wfDONID].DON, localRegistry.IDsToDONs[capDONID].DON}, res[0])
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[wfDONID].DON, localRegistry.IDsToDONs[mixedDONID].DON}, res[1])
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[wfDONID].DON, localRegistry.IDsToDONs[wfDONID].DON}, res[2])
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[capDONID].DON, localRegistry.IDsToDONs[capDONID].DON}, res[3])
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[mixedDONID].DON, localRegistry.IDsToDONs[mixedDONID].DON}, res[4])
}

func TestLauncher_DonPairsToUpdate_SkipsDifferentFamilies(t *testing.T) {
	t.Parallel()
	registry := regpkg.NewRegistry(logger.Test(t))
	dispatcher := remoteMocks.NewDispatcher(t)

	var pid ragetypes.PeerID
	require.NoError(t, pid.UnmarshalText([]byte(utils.MustNewPeerID())))
	sharedPeer := mocks.NewSharedPeer(t)

	fullTriggerCapID := "streams-trigger@1.0.0"
	mt := newMockTrigger(capabilities.MustNewCapabilityInfo(
		fullTriggerCapID,
		capabilities.CapabilityTypeTrigger,
		"streams trigger",
	))
	require.NoError(t, registry.Add(t.Context(), mt))

	// Create DONs with different families
	workflowDonNodes := newNodes(4)
	capabilityDonNodesZoneA := newNodes(4)
	capabilityDonNodesZoneB := newNodes(4)
	workflowDonNodes[0] = pid // node belongs to workflow DON

	wfDONID := uint32(1)
	capDONZoneAID := uint32(2)
	capDONZoneBID := uint32(3)

	triggerCapID := RandomUTF8BytesWord()
	localRegistry := buildLocalRegistry()

	// Workflow DON in zone-a
	addDON(localRegistry, wfDONID, uint32(0), uint8(1), true, true, workflowDonNodes, []string{"zone-a"}, 1, nil)
	// Capability DON in zone-a (should be included in pairs)
	addDON(localRegistry, capDONZoneAID, uint32(0), uint8(1), true, false, capabilityDonNodesZoneA, []string{"zone-a"}, 1, [][32]byte{triggerCapID})
	addCapabilityToDON(localRegistry, capDONZoneAID, fullTriggerCapID, capabilities.CapabilityTypeTrigger, nil)
	// Capability DON in zone-b (should be filtered out due to family mismatch)
	addDON(localRegistry, capDONZoneBID, uint32(0), uint8(1), true, false, capabilityDonNodesZoneB, []string{"zone-b"}, 1, [][32]byte{triggerCapID})
	addCapabilityToDON(localRegistry, capDONZoneBID, fullTriggerCapID, capabilities.CapabilityTypeTrigger, nil)

	launcher, err := NewLauncher(logger.Test(t), sharedPeer, nil, dispatcher, registry, &mockDonNotifier{}, limits.Factory{}, false, 0)
	require.NoError(t, err)

	sharedPeer.On("IsBootstrap").Return(false).Once()
	// Node belongs to workflow DON, should only connect to capability DON in same family (zone-a)
	res := launcher.donPairsToUpdate(pid, localRegistry)
	require.Len(t, res, 1, "expected only one DON pair (zone-a workflow to zone-a capability)")
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[regpkg.DonID(wfDONID)].DON, localRegistry.IDsToDONs[regpkg.DonID(capDONZoneAID)].DON}, res[0])

	// Bootstrap node should still respect family boundaries, plus add self-pairs for all DONs
	sharedPeer.On("IsBootstrap").Return(true).Once()
	res = launcher.donPairsToUpdate(pid, localRegistry)
	require.Len(t, res, 4, "bootstrap should also filter based on families but add self-pairs")
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[regpkg.DonID(wfDONID)].DON, localRegistry.IDsToDONs[regpkg.DonID(capDONZoneAID)].DON}, res[0])
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[regpkg.DonID(wfDONID)].DON, localRegistry.IDsToDONs[regpkg.DonID(wfDONID)].DON}, res[1])
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[regpkg.DonID(capDONZoneAID)].DON, localRegistry.IDsToDONs[regpkg.DonID(capDONZoneAID)].DON}, res[2])
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[regpkg.DonID(capDONZoneBID)].DON, localRegistry.IDsToDONs[regpkg.DonID(capDONZoneBID)].DON}, res[3])
}

func TestLauncher_ShardedCapabilityRoutingByFamily(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)
	registry := regpkg.NewRegistry(lggr)
	dispatcher := remoteMocks.NewDispatcher(t)

	workflowDonNodes := newNodes(4)
	capShard0Nodes, capShard1Nodes, capShard2Nodes, sharedCapNodes := newNodes(4), newNodes(4), newNodes(4), newNodes(4)
	sharedPeer := mocks.NewSharedPeer(t)
	sharedPeer.On("ID").Return(workflowDonNodes[0])
	sharedPeer.On("IsBootstrap").Return(false)
	sharedPeer.On("UpdateConnectionsByDONs", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	fullShardedTargetID := "write-chain_evm_1@1.0.0"
	fullSharedTargetID := "read-chain_evm_1@1.0.0"
	shardedCapIDHash := RandomUTF8BytesWord()
	sharedCapIDHash := RandomUTF8BytesWord()

	wfDONID := uint32(1)
	capShard0ID := uint32(2)
	capShard1ID := uint32(3)
	capShard2ID := uint32(4)
	sharedCapDONID := uint32(5)

	cfg, err := proto.Marshal(&capabilitiespb.CapabilityConfig{
		MethodConfigs: map[string]*capabilitiespb.CapabilityMethodConfig{
			"Write": {
				RemoteConfig: &capabilitiespb.CapabilityMethodConfig_RemoteExecutableConfig{
					RemoteExecutableConfig: &capabilitiespb.RemoteExecutableConfig{
						RequestTimeout: durationpb.New(30 * time.Second),
					},
				},
			},
		},
	})
	require.NoError(t, err)

	localRegistry := buildLocalRegistry()
	addDON(localRegistry, wfDONID, uint32(0), uint8(1), true, true, workflowDonNodes, []string{"zone-a", "zone-a_shard-0"}, 1, nil)
	addDON(localRegistry, capShard0ID, uint32(0), uint8(1), true, false, capShard0Nodes, []string{"zone-a_shard-0"}, 1, [][32]byte{shardedCapIDHash})
	addCapabilityToDON(localRegistry, capShard0ID, fullShardedTargetID, capabilities.CapabilityTypeTarget, cfg)
	addDON(localRegistry, capShard1ID, uint32(0), uint8(1), true, false, capShard1Nodes, []string{"zone-a_shard-1"}, 1, [][32]byte{shardedCapIDHash})
	addCapabilityToDON(localRegistry, capShard1ID, fullShardedTargetID, capabilities.CapabilityTypeTarget, cfg)
	addDON(localRegistry, capShard2ID, uint32(0), uint8(1), true, false, capShard2Nodes, []string{"zone-a_shard-2"}, 1, [][32]byte{shardedCapIDHash})
	addCapabilityToDON(localRegistry, capShard2ID, fullShardedTargetID, capabilities.CapabilityTypeTarget, cfg)
	addDON(localRegistry, sharedCapDONID, uint32(0), uint8(1), true, false, sharedCapNodes, []string{"zone-a"}, 1, [][32]byte{sharedCapIDHash})
	addCapabilityToDON(localRegistry, sharedCapDONID, fullSharedTargetID, capabilities.CapabilityTypeTarget, cfg)

	launcher, err := NewLauncher(
		lggr,
		sharedPeer,
		nil,
		dispatcher,
		registry,
		&mockDonNotifier{}, limits.Factory{},
		false, 0,
	)
	require.NoError(t, err)
	require.NoError(t, launcher.Start(t.Context()))
	defer launcher.Close()

	dispatcher.On("SetReceiverForMethod", fullShardedTargetID, capShard0ID, "Write", mock.AnythingOfType("*executable.client")).Return(nil)
	dispatcher.On("SetReceiverForMethod", fullSharedTargetID, sharedCapDONID, "Write", mock.AnythingOfType("*executable.client")).Return(nil)

	require.NoError(t, launcher.OnNewRegistry(t.Context(), localRegistry))

	shardedCap, err := registry.Get(t.Context(), fullShardedTargetID)
	require.NoError(t, err)
	shardedInfo, err := shardedCap.Info(t.Context())
	require.NoError(t, err)
	require.NotNil(t, shardedInfo.DON)
	require.Equal(t, capShard0ID, shardedInfo.DON.ID)

	sharedCap, err := registry.Get(t.Context(), fullSharedTargetID)
	require.NoError(t, err)
	sharedInfo, err := sharedCap.Info(t.Context())
	require.NoError(t, err)
	require.NotNil(t, sharedInfo.DON)
	require.Equal(t, sharedCapDONID, sharedInfo.DON.ID)
}

func TestLauncher_DonPairsToUpdate_ShardedFamilies(t *testing.T) {
	t.Parallel()
	registry := regpkg.NewRegistry(logger.Test(t))
	dispatcher := remoteMocks.NewDispatcher(t)

	var pid ragetypes.PeerID
	require.NoError(t, pid.UnmarshalText([]byte(utils.MustNewPeerID())))
	sharedPeer := mocks.NewSharedPeer(t)

	fullTargetID := "write-chain_evm_1@1.0.0"
	capIDHash := RandomUTF8BytesWord()

	workflowDonNodes := newNodes(4)
	capShard0Nodes, capShard1Nodes, sharedCapNodes := newNodes(4), newNodes(4), newNodes(4)
	workflowDonNodes[0] = pid // node belongs to the workflow shard

	wfDONID := uint32(1)
	capShard0ID := uint32(2)
	capShard1ID := uint32(3)
	sharedCapDONID := uint32(4)

	localRegistry := buildLocalRegistry()
	addDON(localRegistry, wfDONID, uint32(0), uint8(1), true, true, workflowDonNodes, []string{"zone-a", "zone-a_shard-0"}, 1, nil)
	addDON(localRegistry, capShard0ID, uint32(0), uint8(1), true, false, capShard0Nodes, []string{"zone-a_shard-0"}, 1, [][32]byte{capIDHash})
	addCapabilityToDON(localRegistry, capShard0ID, fullTargetID, capabilities.CapabilityTypeTarget, nil)
	addDON(localRegistry, capShard1ID, uint32(0), uint8(1), true, false, capShard1Nodes, []string{"zone-a_shard-1"}, 1, [][32]byte{capIDHash})
	addCapabilityToDON(localRegistry, capShard1ID, fullTargetID, capabilities.CapabilityTypeTarget, nil)
	addDON(localRegistry, sharedCapDONID, uint32(0), uint8(1), true, false, sharedCapNodes, []string{"zone-a"}, 1, [][32]byte{capIDHash})
	addCapabilityToDON(localRegistry, sharedCapDONID, fullTargetID, capabilities.CapabilityTypeTarget, nil)

	launcher, err := NewLauncher(logger.Test(t), sharedPeer, nil, dispatcher, registry, &mockDonNotifier{}, limits.Factory{}, false, 0)
	require.NoError(t, err)

	sharedPeer.On("IsBootstrap").Return(false).Once()
	res := launcher.donPairsToUpdate(pid, localRegistry)
	require.Len(t, res, 2, "workflow shard connects only to its shard-family capability DON and the shared-family capability DON")
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[regpkg.DonID(wfDONID)].DON, localRegistry.IDsToDONs[regpkg.DonID(capShard0ID)].DON}, res[0])
	require.Equal(t, p2ptypes.DonPair{localRegistry.IDsToDONs[regpkg.DonID(wfDONID)].DON, localRegistry.IDsToDONs[regpkg.DonID(sharedCapDONID)].DON}, res[1])
}

func TestLauncher_DonPairsToUpdate_CapShardPairsOnlyWithWorkflowShard(t *testing.T) {
	t.Parallel()
	registry := regpkg.NewRegistry(logger.Test(t))
	dispatcher := remoteMocks.NewDispatcher(t)

	var capNodePID ragetypes.PeerID
	require.NoError(t, capNodePID.UnmarshalText([]byte(utils.MustNewPeerID())))
	sharedPeer := mocks.NewSharedPeer(t)

	wfShard0Nodes, wfShard1Nodes, capShard0Nodes := newNodes(4), newNodes(4), newNodes(4)
	capShard0Nodes[0] = capNodePID

	wfShard0ID := uint32(1)
	wfShard1ID := uint32(2)
	capShard0ID := uint32(3)

	localRegistry := buildLocalRegistry()
	addDON(localRegistry, wfShard0ID, uint32(0), uint8(1), true, true, wfShard0Nodes, []string{"zone-a", "zone-a_shard-0"}, 1, nil)
	addDON(localRegistry, wfShard1ID, uint32(0), uint8(1), true, true, wfShard1Nodes, []string{"zone-a", "zone-a_shard-1"}, 1, nil)
	addDON(localRegistry, capShard0ID, uint32(0), uint8(1), true, false, capShard0Nodes, []string{"zone-a_shard-0"}, 1, [][32]byte{RandomUTF8BytesWord()})
	addCapabilityToDON(localRegistry, capShard0ID, "write-chain_evm_1@1.0.0", capabilities.CapabilityTypeTarget, nil)

	launcher, err := NewLauncher(logger.Test(t), sharedPeer, nil, dispatcher, registry, &mockDonNotifier{}, limits.Factory{}, false, 0)
	require.NoError(t, err)

	sharedPeer.On("IsBootstrap").Return(false).Once()
	res := launcher.donPairsToUpdate(capNodePID, localRegistry)
	require.Len(t, res, 1)
	require.Equal(t, p2ptypes.DonPair{
		localRegistry.IDsToDONs[regpkg.DonID(wfShard0ID)].DON,
		localRegistry.IDsToDONs[regpkg.DonID(capShard0ID)].DON,
	}, res[0])
}

// A bootstrap node that belongs to no shard family still wires connectivity for an isolated
// cap shard: the self-pair lets the shard discover its own members and the cross-pair connects
// it to its paired workflow shard. Bootstrap family membership is irrelevant.
func TestLauncher_DonPairsToUpdate_BootstrapConnectsIsolatedCapShard(t *testing.T) {
	t.Parallel()
	registry := regpkg.NewRegistry(logger.Test(t))
	dispatcher := remoteMocks.NewDispatcher(t)

	var bootstrapPID ragetypes.PeerID
	require.NoError(t, bootstrapPID.UnmarshalText([]byte(utils.MustNewPeerID())))
	sharedPeer := mocks.NewSharedPeer(t)

	wfShard0Nodes, wfShard1Nodes, capShard0Nodes, capShard1Nodes := newNodes(4), newNodes(4), newNodes(4), newNodes(4)

	wfShard0ID := uint32(1)
	wfShard1ID := uint32(2)
	capShard0ID := uint32(3)
	capShard1ID := uint32(4)

	localRegistry := buildLocalRegistry()
	addDON(localRegistry, wfShard0ID, uint32(0), uint8(1), true, true, wfShard0Nodes, []string{"zone-a", "zone-a_shard-0"}, 1, nil)
	addDON(localRegistry, wfShard1ID, uint32(0), uint8(1), true, true, wfShard1Nodes, []string{"zone-a", "zone-a_shard-1"}, 1, nil)
	addDON(localRegistry, capShard0ID, uint32(0), uint8(1), true, false, capShard0Nodes, []string{"zone-a_shard-0"}, 1, [][32]byte{RandomUTF8BytesWord()})
	addCapabilityToDON(localRegistry, capShard0ID, "write-chain_evm_1@1.0.0", capabilities.CapabilityTypeTarget, nil)
	addDON(localRegistry, capShard1ID, uint32(0), uint8(1), true, false, capShard1Nodes, []string{"zone-a_shard-1"}, 1, [][32]byte{RandomUTF8BytesWord()})
	addCapabilityToDON(localRegistry, capShard1ID, "write-chain_evm_1@1.0.0", capabilities.CapabilityTypeTarget, nil)

	launcher, err := NewLauncher(logger.Test(t), sharedPeer, nil, dispatcher, registry, &mockDonNotifier{}, limits.Factory{}, false, 0)
	require.NoError(t, err)

	// bootstrapPID is a member of no DON and therefore of no shard family.
	sharedPeer.On("IsBootstrap").Return(true).Once()
	res := launcher.donPairsToUpdate(bootstrapPID, localRegistry)

	capShard0Self := p2ptypes.DonPair{
		localRegistry.IDsToDONs[regpkg.DonID(capShard0ID)].DON,
		localRegistry.IDsToDONs[regpkg.DonID(capShard0ID)].DON,
	}
	shard0Cross := p2ptypes.DonPair{
		localRegistry.IDsToDONs[regpkg.DonID(wfShard0ID)].DON,
		localRegistry.IDsToDONs[regpkg.DonID(capShard0ID)].DON,
	}
	crossShard := p2ptypes.DonPair{
		localRegistry.IDsToDONs[regpkg.DonID(wfShard1ID)].DON,
		localRegistry.IDsToDONs[regpkg.DonID(capShard0ID)].DON,
	}

	require.Contains(t, res, capShard0Self, "isolated cap shard must get a self-pair for member discovery via bootstrap")
	require.Contains(t, res, shard0Cross, "cap shard must connect to its paired workflow shard")
	require.NotContains(t, res, crossShard, "cap shard must not connect to a workflow shard in a different shard family")

	// 2 cross-pairs (shard-0, shard-1) + 1 workflow-to-workflow pair (shard0-shard1) + 4 self-pairs (one per DON).
	require.Len(t, res, 7)
}

func TestLauncher_V2CapabilitiesAddViaCombinedClient(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)
	registry := regpkg.NewRegistry(lggr)
	dispatcher := remoteMocks.NewDispatcher(t)

	workflowDonNodes, capabilityDonNodes, zoneBDonNodes := newNodes(4), newNodes(4), newNodes(4)
	fullTriggerCapID := "streams-trigger@1.0.0"
	fullExecutableCapID := "evm@1.0.0"
	fullLocalCapID := "cron-trigger@1.0.0"
	triggerCapID := RandomUTF8BytesWord()
	executableCapID := RandomUTF8BytesWord()
	wfDonID := uint32(1)
	capDonID := uint32(2)
	zoneBDonID := uint32(4)

	triggerCfg, err := proto.Marshal(&capabilitiespb.CapabilityConfig{
		MethodConfigs: map[string]*capabilitiespb.CapabilityMethodConfig{
			"StreamsTrigger": {
				RemoteConfig: &capabilitiespb.CapabilityMethodConfig_RemoteTriggerConfig{
					RemoteTriggerConfig: &capabilitiespb.RemoteTriggerConfig{
						RegistrationRefresh:     durationpb.New(1 * time.Second),
						MinResponsesToAggregate: 3,
					},
				},
			},
		},
	})
	require.NoError(t, err)

	execCfg, err := proto.Marshal(&capabilitiespb.CapabilityConfig{
		MethodConfigs: map[string]*capabilitiespb.CapabilityMethodConfig{
			"Write": {
				RemoteConfig: &capabilitiespb.CapabilityMethodConfig_RemoteExecutableConfig{
					RemoteExecutableConfig: &capabilitiespb.RemoteExecutableConfig{
						RequestTimeout: durationpb.New(30 * time.Second),
						DeltaStage:     durationpb.New(1 * time.Second),
					},
				},
			},
		},
	})
	require.NoError(t, err)

	localCfg, err := proto.Marshal(&capabilitiespb.CapabilityConfig{
		LocalOnly: true,
	})
	require.NoError(t, err)

	localRegistry := buildLocalRegistry()
	addDON(localRegistry, wfDonID, 0, 1, true, true, workflowDonNodes, []string{"zone-a"}, 1, nil)
	addDON(localRegistry, capDonID, 0, 1, true, false, capabilityDonNodes, []string{"zone-a"}, 1, [][32]byte{triggerCapID, executableCapID})
	addDON(localRegistry, zoneBDonID, 0, 1, true, false, zoneBDonNodes, []string{"zone-b"}, 1, [][32]byte{triggerCapID, executableCapID})
	addCapabilityToDON(localRegistry, capDonID, fullTriggerCapID, capabilities.CapabilityTypeTrigger, triggerCfg)
	addCapabilityToDON(localRegistry, capDonID, fullExecutableCapID, capabilities.CapabilityTypeTarget, execCfg)
	addCapabilityToDON(localRegistry, zoneBDonID, fullExecutableCapID, capabilities.CapabilityTypeTarget, execCfg)
	addCapabilityToDON(localRegistry, capDonID, fullLocalCapID, capabilities.CapabilityTypeAction, localCfg) // should be skipped

	customStreamConfig := p2ptypes.StreamConfig{
		IncomingMessageBufferSize: 999,
		OutgoingMessageBufferSize: 888,
		MaxMessageLenBytes:        777777,
		MessageRateLimiter: ragep2p.TokenBucketParams{
			Rate:     50.0,
			Capacity: 250,
		},
		BytesRateLimiter: ragep2p.TokenBucketParams{
			Rate:     2500000.0,
			Capacity: 5000000,
		},
	}

	sharedPeer := mocks.NewSharedPeer(t)
	sharedPeer.On("ID").Return(workflowDonNodes[0])
	sharedPeer.On("IsBootstrap").Return(false)
	sharedPeer.On("UpdateConnectionsByDONs", mock.Anything, mock.Anything, customStreamConfig).Return(nil)

	launcher, err := NewLauncher(
		lggr,
		sharedPeer,
		nil,
		dispatcher,
		registry,
		&mockDonNotifier{}, limits.Factory{},
		false, 0,
	)
	require.NoError(t, err)
	launcher.p2pStreamConfig = customStreamConfig
	servicetest.Run(t, launcher)

	dispatcher.On("SetReceiverForMethod", fullTriggerCapID, capDonID, "StreamsTrigger", mock.AnythingOfType("*remote.triggerSubscriber")).Return(nil)
	dispatcher.On("SetReceiverForMethod", fullExecutableCapID, capDonID, "Write", mock.AnythingOfType("*executable.client")).Return(nil)

	// first test the initial CombinedClient creation
	err = launcher.OnNewRegistry(t.Context(), localRegistry)
	require.NoError(t, err)

	trigCap, err := registry.Get(t.Context(), fullTriggerCapID)
	require.NoError(t, err)
	atomCC, ok := trigCap.(interface {
		Load() *capabilities.ExecutableAndTriggerCapability
	})
	require.True(t, ok, "expected CombinedClient object but got: %T", atomCC)
	loaded := atomCC.Load()
	require.NotNil(t, loaded)
	trigCC, ok := (*loaded).(remote.CombinedClient)
	require.True(t, ok, "expected CombinedClient object")
	subscriber := trigCC.GetTriggerSubscriber("StreamsTrigger")
	capInfo, err := subscriber.Info(t.Context())
	require.NoError(t, err)
	assert.Equal(t, fullTriggerCapID, capInfo.ID)
	assert.Len(t, capInfo.DON.Members, 4)

	execCap, err := registry.Get(t.Context(), fullExecutableCapID)
	require.NoError(t, err)
	atomCC, ok = execCap.(interface {
		Load() *capabilities.ExecutableAndTriggerCapability
	})
	require.True(t, ok, "expected CombinedClient object but got: %T", atomCC)
	loaded = atomCC.Load()
	require.NotNil(t, loaded)
	execCC, ok := (*loaded).(remote.CombinedClient)
	require.True(t, ok, "expected CombinedClient object")
	require.NotNil(t, execCC.GetExecutableClient("Write"))

	// Now update config for one capability and verify it's propagated correctly (DON size)
	capDon := localRegistry.IDsToDONs[regpkg.DonID(capDonID)]
	capDon.Members = append(capDon.Members, ragetypes.PeerID(RandomUTF8BytesWord()))
	localRegistry.IDsToDONs[regpkg.DonID(capDonID)] = capDon
	err = launcher.OnNewRegistry(t.Context(), localRegistry)
	require.NoError(t, err)

	capInfo, err = subscriber.Info(t.Context())
	require.NoError(t, err)
	assert.Equal(t, fullTriggerCapID, capInfo.ID)
	assert.Len(t, capInfo.DON.Members, 5)

	// The CombinedClient's own Info() (not just the per-method subscriber's) must also reflect
	// the updated DON metadata, even though the DON ID - and therefore the cache key - is unchanged.
	ccInfo, err := trigCC.Info(t.Context())
	require.NoError(t, err)
	assert.Len(t, ccInfo.DON.Members, 5)
}

func TestLauncher_OnNewRegistry_PrunesRemovedRemoteCapability(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)
	reg := regpkg.NewRegistry(lggr)
	dispatcher := remoteMocks.NewDispatcher(t)

	workflowDonNodes, capabilityDonNodes := newNodes(4), newNodes(4)
	fullTriggerCapID := "streams-trigger@1.0.0"
	triggerCapIDHash := RandomUTF8BytesWord()
	wfDonID := uint32(1)
	capDonID := uint32(2)

	triggerCfg, err := proto.Marshal(&capabilitiespb.CapabilityConfig{
		MethodConfigs: map[string]*capabilitiespb.CapabilityMethodConfig{
			"StreamsTrigger": {
				RemoteConfig: &capabilitiespb.CapabilityMethodConfig_RemoteTriggerConfig{
					RemoteTriggerConfig: &capabilitiespb.RemoteTriggerConfig{
						RegistrationRefresh:     durationpb.New(1 * time.Second),
						MinResponsesToAggregate: 3,
					},
				},
			},
		},
	})
	require.NoError(t, err)

	localRegistry := buildLocalRegistry()
	addDON(localRegistry, wfDonID, 0, 1, true, true, workflowDonNodes, []string{"zone-a"}, 1, nil)
	addDON(localRegistry, capDonID, 0, 1, true, false, capabilityDonNodes, []string{"zone-a"}, 1, [][32]byte{triggerCapIDHash})
	addCapabilityToDON(localRegistry, capDonID, fullTriggerCapID, capabilities.CapabilityTypeTrigger, triggerCfg)

	sharedPeer := mocks.NewSharedPeer(t)
	sharedPeer.On("ID").Return(workflowDonNodes[0])
	sharedPeer.On("IsBootstrap").Return(false)
	sharedPeer.On("UpdateConnectionsByDONs", mock.Anything, mock.Anything, mock.Anything).Return(nil)

	launcher, err := NewLauncher(
		lggr,
		sharedPeer,
		nil,
		dispatcher,
		reg,
		&mockDonNotifier{}, limits.Factory{},
		false, 0,
	)
	require.NoError(t, err)
	servicetest.Run(t, launcher)

	dispatcher.On("SetReceiverForMethod", fullTriggerCapID, capDonID, "StreamsTrigger", mock.AnythingOfType("*remote.triggerSubscriber")).Return(nil).Once()

	require.NoError(t, launcher.OnNewRegistry(t.Context(), localRegistry))
	require.Len(t, launcher.cachedShims.triggerSubscribers, 1)
	require.Len(t, launcher.cachedShims.combinedClients, 1)

	capObj, err := reg.Get(t.Context(), fullTriggerCapID)
	require.NoError(t, err)
	_, err = capObj.Info(t.Context())
	require.NoError(t, err)

	// The capability is removed entirely from the remote capability DON's config.
	capDon := localRegistry.IDsToDONs[regpkg.DonID(capDonID)]
	capDon.CapabilityConfigurations = map[string]regpkg.CapabilityConfiguration{}
	localRegistry.IDsToDONs[regpkg.DonID(capDonID)] = capDon
	delete(localRegistry.IDsToCapabilities, fullTriggerCapID)

	dispatcher.On("RemoveReceiverForMethod", fullTriggerCapID, capDonID, "StreamsTrigger").Return().Once()

	require.NoError(t, launcher.OnNewRegistry(t.Context(), localRegistry))

	assert.Empty(t, launcher.cachedShims.triggerSubscribers)
	assert.Empty(t, launcher.cachedShims.combinedClients)
	assert.Empty(t, launcher.subServices)

	// registry.Remove doesn't delete the map entry, it nils out the wrapped capability - so Get
	// still succeeds, but the capability itself is now unavailable.
	capObj, err = reg.Get(t.Context(), fullTriggerCapID)
	require.NoError(t, err)
	_, err = capObj.Info(t.Context())
	require.Error(t, err)
}

func TestLauncher_OnNewRegistry_HandlesCapabilityDONReassignment(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)
	reg := regpkg.NewRegistry(lggr)
	dispatcher := remoteMocks.NewDispatcher(t)

	workflowDonNodes := newNodes(4)
	capabilityDonNodesA, capabilityDonNodesB := newNodes(4), newNodes(4)
	fullTriggerCapID := "streams-trigger@1.0.0"
	triggerCapIDHash := RandomUTF8BytesWord()
	wfDonID := uint32(1)
	capDonIDA := uint32(2)
	capDonIDB := uint32(3)

	triggerCfg, err := proto.Marshal(&capabilitiespb.CapabilityConfig{
		MethodConfigs: map[string]*capabilitiespb.CapabilityMethodConfig{
			"StreamsTrigger": {
				RemoteConfig: &capabilitiespb.CapabilityMethodConfig_RemoteTriggerConfig{
					RemoteTriggerConfig: &capabilitiespb.RemoteTriggerConfig{
						RegistrationRefresh:     durationpb.New(1 * time.Second),
						MinResponsesToAggregate: 3,
					},
				},
			},
		},
	})
	require.NoError(t, err)

	localRegistry := buildLocalRegistry()
	addDON(localRegistry, wfDonID, 0, 1, true, true, workflowDonNodes, []string{"zone-a"}, 1, nil)
	addDON(localRegistry, capDonIDA, 0, 1, true, false, capabilityDonNodesA, []string{"zone-a"}, 1, [][32]byte{triggerCapIDHash})
	addCapabilityToDON(localRegistry, capDonIDA, fullTriggerCapID, capabilities.CapabilityTypeTrigger, triggerCfg)

	sharedPeer := mocks.NewSharedPeer(t)
	sharedPeer.On("ID").Return(workflowDonNodes[0])
	sharedPeer.On("IsBootstrap").Return(false)
	sharedPeer.On("UpdateConnectionsByDONs", mock.Anything, mock.Anything, mock.Anything).Return(nil)

	launcher, err := NewLauncher(
		lggr,
		sharedPeer,
		nil,
		dispatcher,
		reg,
		&mockDonNotifier{}, limits.Factory{},
		false, 0,
	)
	require.NoError(t, err)
	servicetest.Run(t, launcher)

	dispatcher.On("SetReceiverForMethod", fullTriggerCapID, capDonIDA, "StreamsTrigger", mock.AnythingOfType("*remote.triggerSubscriber")).Return(nil).Once()

	require.NoError(t, launcher.OnNewRegistry(t.Context(), localRegistry))
	require.Len(t, launcher.cachedShims.combinedClients, 1)

	// The capability moves from capDonIDA to a brand new capDonIDB, disappearing from A's config
	// entirely in the same registry snapshot.
	capDonA := localRegistry.IDsToDONs[regpkg.DonID(capDonIDA)]
	capDonA.CapabilityConfigurations = map[string]regpkg.CapabilityConfiguration{}
	localRegistry.IDsToDONs[regpkg.DonID(capDonIDA)] = capDonA

	addDON(localRegistry, capDonIDB, 0, 1, true, false, capabilityDonNodesB, []string{"zone-a"}, 1, [][32]byte{triggerCapIDHash})
	addCapabilityToDON(localRegistry, capDonIDB, fullTriggerCapID, capabilities.CapabilityTypeTrigger, triggerCfg)

	dispatcher.On("RemoveReceiverForMethod", fullTriggerCapID, capDonIDA, "StreamsTrigger").Return().Once()
	dispatcher.On("SetReceiverForMethod", fullTriggerCapID, capDonIDB, "StreamsTrigger", mock.AnythingOfType("*remote.triggerSubscriber")).Return(nil).Once()

	// Must not fail with ErrCapabilityAlreadyExists: the stale combinedClient under capDonIDA has
	// to be pruned (and removed from the registry) before the new one under capDonIDB is added.
	require.NoError(t, launcher.OnNewRegistry(t.Context(), localRegistry))

	require.Len(t, launcher.cachedShims.combinedClients, 1)
	for key := range launcher.cachedShims.combinedClients {
		assert.Equal(t, capDonIDB, key.donID)
	}

	capObj, err := reg.Get(t.Context(), fullTriggerCapID)
	require.NoError(t, err)
	info, err := capObj.Info(t.Context())
	require.NoError(t, err)
	assert.Equal(t, capDonIDB, info.DON.ID)
}

func TestLauncher_OnNewRegistry_PrunesRemovedServedCapability(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)
	reg := regpkg.NewRegistry(lggr)
	fullTriggerCapID := "streams-trigger@1.0.0"
	mt := newMockTrigger(capabilities.MustNewCapabilityInfo(
		fullTriggerCapID,
		capabilities.CapabilityTypeTrigger,
		"streams trigger",
	))
	require.NoError(t, reg.Add(t.Context(), mt))

	dispatcher := remoteMocks.NewDispatcher(t)

	workflowDonNodes, capabilityDonNodes := newNodes(4), newNodes(4)
	triggerCapID := RandomUTF8BytesWord()
	wfDonID := uint32(1)
	capDonID := uint32(2)

	triggerCfg, err := proto.Marshal(&capabilitiespb.CapabilityConfig{
		MethodConfigs: map[string]*capabilitiespb.CapabilityMethodConfig{
			"StreamsTrigger": {
				RemoteConfig: &capabilitiespb.CapabilityMethodConfig_RemoteTriggerConfig{
					RemoteTriggerConfig: &capabilitiespb.RemoteTriggerConfig{
						RegistrationRefresh:     durationpb.New(1 * time.Second),
						MinResponsesToAggregate: 3,
					},
				},
			},
		},
	})
	require.NoError(t, err)

	localRegistry := buildLocalRegistry()
	addDON(localRegistry, wfDonID, 0, 1, true, true, workflowDonNodes, []string{"zone-a"}, 1, nil)
	addDON(localRegistry, capDonID, 0, 1, true, false, capabilityDonNodes, []string{"zone-a"}, 1, [][32]byte{triggerCapID})
	addCapabilityToDON(localRegistry, capDonID, fullTriggerCapID, capabilities.CapabilityTypeTrigger, triggerCfg)

	sharedPeer := mocks.NewSharedPeer(t)
	sharedPeer.On("ID").Return(capabilityDonNodes[0])
	sharedPeer.On("IsBootstrap").Return(false)
	sharedPeer.On("UpdateConnectionsByDONs", mock.Anything, mock.Anything, mock.Anything).Return(nil)

	launcher, err := NewLauncher(
		lggr,
		sharedPeer,
		nil,
		dispatcher,
		reg,
		&mockDonNotifier{}, limits.Factory{},
		false, 0,
	)
	require.NoError(t, err)
	require.NoError(t, launcher.Start(t.Context()))
	defer launcher.Close()

	dispatcher.On("SetReceiverForMethod", fullTriggerCapID, capDonID, "StreamsTrigger", mock.AnythingOfType("*remote.triggerPublisher")).Return(nil).Once()

	require.NoError(t, launcher.OnNewRegistry(t.Context(), localRegistry))
	require.Len(t, launcher.cachedShims.triggerPublishers, 1)

	// The method is removed from the capability DON's config (e.g. the capability no longer hosts it).
	capDon := localRegistry.IDsToDONs[regpkg.DonID(capDonID)]
	capDon.CapabilityConfigurations = map[string]regpkg.CapabilityConfiguration{}
	localRegistry.IDsToDONs[regpkg.DonID(capDonID)] = capDon

	dispatcher.On("RemoveReceiverForMethod", fullTriggerCapID, capDonID, "StreamsTrigger").Return().Once()

	require.NoError(t, launcher.OnNewRegistry(t.Context(), localRegistry))

	assert.Empty(t, launcher.cachedShims.triggerPublishers)
	assert.Empty(t, launcher.subServices)
}

// recordingDispatcher records method receivers. Unlike the mockery mock, it doesn't format its
// arguments, which would race with the publishers' own goroutines.
type recordingDispatcher struct {
	remotetypes.Dispatcher // only the methods below are called
	mu                     sync.Mutex
	receivers              map[shimID]remotetypes.Receiver
}

func newRecordingDispatcher() *recordingDispatcher {
	return &recordingDispatcher{receivers: make(map[shimID]remotetypes.Receiver)}
}

func (d *recordingDispatcher) SetReceiverForMethod(capID string, donID uint32, method string, receiver remotetypes.Receiver) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	key := shimID{capID: capID, donID: donID, method: method}
	if _, ok := d.receivers[key]; ok {
		return fmt.Errorf("receiver already exists for %v", key)
	}
	d.receivers[key] = receiver
	return nil
}

func (d *recordingDispatcher) RemoveReceiverForMethod(capID string, donID uint32, method string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.receivers, shimID{capID: capID, donID: donID, method: method})
}

func (d *recordingDispatcher) Send(p2ptypes.PeerID, *remotetypes.MessageBody) error { return nil }

func (d *recordingDispatcher) hasReceiver(key shimID) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.receivers[key]
	return ok
}

// dupRejectingTrigger rejects a trigger ID that is already registered, like the EVM log trigger.
type dupRejectingTrigger struct {
	capabilities.CapabilityInfo
	mu            sync.Mutex
	registered    map[string]chan capabilities.TriggerResponse
	registrations int
	// unregisterGate, if set, holds UnregisterTrigger until it is closed.
	unregisterGate chan struct{}
}

func (d *dupRejectingTrigger) AckEvent(context.Context, string, string, string) error { return nil }

func (d *dupRejectingTrigger) RegisterTrigger(_ context.Context, req capabilities.TriggerRegistrationRequest) (<-chan capabilities.TriggerResponse, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.registered[req.TriggerID]; ok {
		return nil, fmt.Errorf("triggerID %q is already registered", req.TriggerID)
	}
	ch := make(chan capabilities.TriggerResponse)
	d.registered[req.TriggerID] = ch
	d.registrations++
	return ch, nil
}

func (d *dupRejectingTrigger) UnregisterTrigger(ctx context.Context, req capabilities.TriggerRegistrationRequest) error {
	if d.unregisterGate != nil {
		select {
		case <-d.unregisterGate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if ch, ok := d.registered[req.TriggerID]; ok {
		close(ch)
		delete(d.registered, req.TriggerID)
	}
	return nil
}

func (d *dupRejectingTrigger) isRegistered(triggerID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.registered[triggerID]
	return ok
}

func (d *dupRejectingTrigger) successfulRegistrations() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.registrations
}

// A capability moving between two DONs that share this node must release the old DON's trigger
// registrations, otherwise the underlying rejects the new DON's registrations as duplicates.
func TestLauncher_OnNewRegistry_ServedTriggerMovesToDONOnSameNode(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)
	reg := regpkg.NewRegistry(lggr)
	fullTriggerCapID := "streams-trigger@1.0.0"
	underlying := &dupRejectingTrigger{
		CapabilityInfo: capabilities.MustNewCapabilityInfo(fullTriggerCapID, capabilities.CapabilityTypeTrigger, "streams trigger"),
		registered:     make(map[string]chan capabilities.TriggerResponse),
	}
	require.NoError(t, reg.Add(t.Context(), underlying))

	dispatcher := newRecordingDispatcher()

	workflowDonNodes, capabilityDonNodes := newNodes(4), newNodes(4)
	triggerCapIDHash := RandomUTF8BytesWord()
	wfDonID, capDonIDA, capDonIDB := uint32(1), uint32(2), uint32(3)

	triggerCfg, err := proto.Marshal(&capabilitiespb.CapabilityConfig{
		MethodConfigs: map[string]*capabilitiespb.CapabilityMethodConfig{
			"StreamsTrigger": {
				RemoteConfig: &capabilitiespb.CapabilityMethodConfig_RemoteTriggerConfig{
					RemoteTriggerConfig: &capabilitiespb.RemoteTriggerConfig{
						RegistrationRefresh:     durationpb.New(1 * time.Second),
						MinResponsesToAggregate: 1,
					},
				},
			},
		},
	})
	require.NoError(t, err)

	localRegistry := buildLocalRegistry()
	addDON(localRegistry, wfDonID, 0, 0, true, true, workflowDonNodes, []string{"zone-a"}, 1, nil)
	addDON(localRegistry, capDonIDA, 0, 1, true, false, capabilityDonNodes, []string{"zone-a"}, 1, [][32]byte{triggerCapIDHash})
	addCapabilityToDON(localRegistry, capDonIDA, fullTriggerCapID, capabilities.CapabilityTypeTrigger, triggerCfg)
	// DON B is a subset of DON A that includes this node.
	addDON(localRegistry, capDonIDB, 0, 0, true, false, capabilityDonNodes[:3], []string{"zone-a"}, 1, [][32]byte{triggerCapIDHash})

	sharedPeer := mocks.NewSharedPeer(t)
	sharedPeer.On("ID").Return(capabilityDonNodes[0])
	sharedPeer.On("IsBootstrap").Return(false)
	sharedPeer.On("UpdateConnectionsByDONs", mock.Anything, mock.Anything, mock.Anything).Return(nil)

	launcher, err := NewLauncher(lggr, sharedPeer, nil, dispatcher, reg, &mockDonNotifier{}, limits.Factory{}, false, 0)
	require.NoError(t, err)
	servicetest.Run(t, launcher)

	require.NoError(t, launcher.OnNewRegistry(t.Context(), localRegistry))
	keyA := shimID{capID: fullTriggerCapID, donID: capDonIDA, method: "StreamsTrigger"}
	keyB := shimID{capID: fullTriggerCapID, donID: capDonIDB, method: "StreamsTrigger"}
	require.True(t, dispatcher.hasReceiver(keyA))

	triggerID := "trigger_reg_0"
	request, err := capabilitiespb.MarshalTriggerRegistrationRequest(capabilities.TriggerRegistrationRequest{
		TriggerID: triggerID,
		Metadata:  capabilities.RequestMetadata{WorkflowID: strings.Repeat("ab", 32)},
	})
	require.NoError(t, err)
	registerMsg := &remotetypes.MessageBody{
		Sender:      workflowDonNodes[0][:],
		Method:      remotetypes.MethodRegisterTrigger,
		CallerDonId: wfDonID,
		Payload:     request,
	}

	pubA := launcher.cachedShims.triggerPublishers[keyA]
	require.NotNil(t, pubA)
	pubA.Receive(t.Context(), registerMsg)
	require.Eventually(t, func() bool { return underlying.isRegistered(triggerID) }, 5*time.Second, 10*time.Millisecond)

	// Move the capability from DON A to DON B in a single registry update.
	capDonA := localRegistry.IDsToDONs[regpkg.DonID(capDonIDA)]
	capDonA.CapabilityConfigurations = map[string]regpkg.CapabilityConfiguration{}
	localRegistry.IDsToDONs[regpkg.DonID(capDonIDA)] = capDonA
	addCapabilityToDON(localRegistry, capDonIDB, fullTriggerCapID, capabilities.CapabilityTypeTrigger, triggerCfg)

	// Hold the old DON's unregister to check that it doesn't block the registry sync.
	release := make(chan struct{})
	underlying.unregisterGate = release

	require.NoError(t, launcher.OnNewRegistry(t.Context(), localRegistry))
	require.False(t, dispatcher.hasReceiver(keyA))
	require.True(t, dispatcher.hasReceiver(keyB))

	pubB := launcher.cachedShims.triggerPublishers[keyB]
	require.NotNil(t, pubB)
	pubB.Receive(t.Context(), registerMsg)
	require.Never(t, func() bool { return underlying.successfulRegistrations() > 1 }, 200*time.Millisecond, 10*time.Millisecond,
		"new DON must not register while the old DON's registration is being released")
	require.True(t, underlying.isRegistered(triggerID), "old DON's registration is still held")

	close(release)
	require.Eventually(t, func() bool { return underlying.successfulRegistrations() == 2 }, 5*time.Second, 10*time.Millisecond, "new DON must register the same trigger ID")
	require.True(t, underlying.isRegistered(triggerID))
}

func TestLauncher_V2CapabilitiesExposeRemotely(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)
	registry := regpkg.NewRegistry(lggr)
	fullTriggerCapID := "streams-trigger@1.0.0"
	mt := newMockTrigger(capabilities.MustNewCapabilityInfo(
		fullTriggerCapID,
		capabilities.CapabilityTypeTrigger,
		"streams trigger",
	))
	require.NoError(t, registry.Add(t.Context(), mt))

	fullExecutableCapID := "evm@1.0.0"
	mtarg := &mockCapability{
		CapabilityInfo: capabilities.MustNewCapabilityInfo(
			fullExecutableCapID,
			capabilities.CapabilityTypeTarget,
			"evm",
		),
	}
	require.NoError(t, registry.Add(t.Context(), mtarg))

	fullLocalCapID := "cron-trigger@1.0.0"
	mlocal := newMockTrigger(capabilities.MustNewCapabilityInfo(
		fullLocalCapID,
		capabilities.CapabilityTypeTrigger,
		"cron",
	))
	require.NoError(t, registry.Add(t.Context(), mlocal))

	dispatcher := remoteMocks.NewDispatcher(t)

	workflowDonNodes, capabilityDonNodes := newNodes(4), newNodes(4)
	triggerCapID := RandomUTF8BytesWord()
	executableCapID := RandomUTF8BytesWord()
	wfDonID := uint32(1)
	capDonID := uint32(2)

	triggerCfg, err := proto.Marshal(&capabilitiespb.CapabilityConfig{
		MethodConfigs: map[string]*capabilitiespb.CapabilityMethodConfig{
			"StreamsTrigger": {
				RemoteConfig: &capabilitiespb.CapabilityMethodConfig_RemoteTriggerConfig{
					RemoteTriggerConfig: &capabilitiespb.RemoteTriggerConfig{
						RegistrationRefresh:     durationpb.New(1 * time.Second),
						MinResponsesToAggregate: 3,
					},
				},
			},
		},
	})
	require.NoError(t, err)

	execCfg, err := proto.Marshal(&capabilitiespb.CapabilityConfig{
		MethodConfigs: map[string]*capabilitiespb.CapabilityMethodConfig{
			"Write": {
				RemoteConfig: &capabilitiespb.CapabilityMethodConfig_RemoteExecutableConfig{
					RemoteExecutableConfig: &capabilitiespb.RemoteExecutableConfig{
						RequestTimeout:            durationpb.New(30 * time.Second),
						ServerMaxParallelRequests: 10,
						DeltaStage:                durationpb.New(1 * time.Second),
					},
				},
			},
		},
	})
	require.NoError(t, err)

	localCfg, err := proto.Marshal(&capabilitiespb.CapabilityConfig{
		MethodConfigs: map[string]*capabilitiespb.CapabilityMethodConfig{
			"CronTrigger": {
				RemoteConfig: &capabilitiespb.CapabilityMethodConfig_RemoteTriggerConfig{
					RemoteTriggerConfig: &capabilitiespb.RemoteTriggerConfig{
						RegistrationRefresh:     durationpb.New(1 * time.Second),
						MinResponsesToAggregate: 3,
					},
				},
			},
		},
		LocalOnly: true,
	})
	require.NoError(t, err)

	localRegistry := buildLocalRegistry()
	addDON(localRegistry, wfDonID, 0, 1, true, true, workflowDonNodes, []string{"zone-a"}, 1, nil)
	addDON(localRegistry, capDonID, 0, 1, true, false, capabilityDonNodes, []string{"zone-a"}, 1, [][32]byte{triggerCapID, executableCapID})
	addCapabilityToDON(localRegistry, capDonID, fullTriggerCapID, capabilities.CapabilityTypeTrigger, triggerCfg)
	addCapabilityToDON(localRegistry, capDonID, fullExecutableCapID, capabilities.CapabilityTypeTarget, execCfg)
	addCapabilityToDON(localRegistry, capDonID, fullLocalCapID, capabilities.CapabilityTypeAction, localCfg) // should be skipped

	sharedPeer := mocks.NewSharedPeer(t)
	sharedPeer.On("ID").Return(capabilityDonNodes[0])
	sharedPeer.On("IsBootstrap").Return(false)
	sharedPeer.On("UpdateConnectionsByDONs", mock.Anything, mock.Anything, mock.Anything).Return(nil)

	launcher, err := NewLauncher(
		lggr,
		sharedPeer,
		nil,
		dispatcher,
		registry,
		&mockDonNotifier{}, limits.Factory{},
		false, 0,
	)
	require.NoError(t, err)
	require.NoError(t, launcher.Start(t.Context()))
	defer launcher.Close()

	dispatcher.On("SetReceiverForMethod", fullTriggerCapID, capDonID, "StreamsTrigger", mock.AnythingOfType("*remote.triggerPublisher")).Return(nil)
	dispatcher.On("SetReceiverForMethod", fullExecutableCapID, capDonID, "Write", mock.AnythingOfType("*executable.server")).Return(nil)

	err = launcher.OnNewRegistry(t.Context(), localRegistry)
	require.NoError(t, err)
}

// Helper functions for building LocalRegistry
func newNodes(count int) []ragetypes.PeerID {
	nodes := make([]ragetypes.PeerID, count)
	for i := range count {
		nodes[i] = RandomUTF8BytesWord()
	}
	return nodes
}

func buildLocalRegistry() *regpkg.RegistryMetadata {
	return &regpkg.RegistryMetadata{
		IDsToDONs:         make(map[regpkg.DonID]regpkg.DON),
		IDsToCapabilities: make(map[string]regpkg.Capability),
		IDsToNodes:        make(map[ragetypes.PeerID]regpkg.NodeInfo),
	}
}

func addDON(registry *regpkg.RegistryMetadata, donID uint32, configVersion uint32, f uint8, isPublic bool, acceptsWorkflows bool, members []ragetypes.PeerID, families []string, operatorID uint32, hashedCapabilityIDs [][32]byte) {
	registry.IDsToDONs[regpkg.DonID(donID)] = regpkg.DON{
		DON: capabilities.DON{
			ID:               donID,
			ConfigVersion:    configVersion,
			F:                f,
			IsPublic:         isPublic,
			AcceptsWorkflows: acceptsWorkflows,
			Members:          members,
			Families:         families,
		},
		CapabilityConfigurations: make(map[string]regpkg.CapabilityConfiguration),
	}

	// Add each member node to the registry
	for _, peerID := range members {
		registry.IDsToNodes[peerID] = regpkg.NodeInfo{
			NodeOperatorID:      operatorID,
			Signer:              RandomUTF8BytesWord(),
			P2pID:               peerID,
			EncryptionPublicKey: RandomUTF8BytesWord(),
			HashedCapabilityIDs: hashedCapabilityIDs,
		}
	}
}

func addCapabilityToDON(registry *regpkg.RegistryMetadata, donID uint32, capabilityID string, capabilityType capabilities.CapabilityType, config []byte) {
	don := registry.IDsToDONs[regpkg.DonID(donID)]
	don.CapabilityConfigurations[capabilityID] = regpkg.CapabilityConfiguration{
		Config: config,
	}
	registry.IDsToDONs[regpkg.DonID(donID)] = don

	registry.IDsToCapabilities[capabilityID] = regpkg.Capability{
		ID:             capabilityID,
		CapabilityType: capabilityType,
	}
}

func TestLauncher_OnNewRegistry_CallsLocalCapabilityManagerReconcile(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)
	registry := regpkg.NewRegistry(lggr)
	dispatcher := remoteMocks.NewDispatcher(t)

	capabilityDonNodes := newNodes(4)
	sharedPeer := mocks.NewSharedPeer(t)
	sharedPeer.On("ID").Return(capabilityDonNodes[0])
	sharedPeer.On("IsBootstrap").Return(false)
	sharedPeer.On("UpdateConnectionsByDONs", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	fullTriggerCapID := "streams-trigger@1.0.0"
	mt := newMockTrigger(capabilities.MustNewCapabilityInfo(
		fullTriggerCapID,
		capabilities.CapabilityTypeTrigger,
		"streams trigger",
	))
	require.NoError(t, registry.Add(t.Context(), mt))

	triggerCapIDHash := RandomUTF8BytesWord()
	capDonID := uint32(1)

	triggerCfg, err := proto.Marshal(&capabilitiespb.CapabilityConfig{
		MethodConfigs: map[string]*capabilitiespb.CapabilityMethodConfig{
			"StreamsTrigger": {
				RemoteConfig: &capabilitiespb.CapabilityMethodConfig_RemoteTriggerConfig{
					RemoteTriggerConfig: &capabilitiespb.RemoteTriggerConfig{
						RegistrationRefresh:     durationpb.New(1 * time.Second),
						MinResponsesToAggregate: 3,
					},
				},
			},
		},
	})
	require.NoError(t, err)

	localRegistry := buildLocalRegistry()
	addDON(localRegistry, capDonID, uint32(0), uint8(1), true, false, capabilityDonNodes, []string{"zone-a"}, 1, [][32]byte{triggerCapIDHash})
	addCapabilityToDON(localRegistry, capDonID, fullTriggerCapID, capabilities.CapabilityTypeTrigger, triggerCfg)

	reconcileCalled := make(chan struct{}, 1)
	mockLCM := &mockLocalCapabilityManager{
		reconcileFn: func(ctx context.Context, dons []regpkg.DON, _ *capabilitiespb.OffchainCapabilitiesRegistry) error {
			assert.Len(t, dons, 1, "should pass all DONs")
			assert.Equal(t, capDonID, dons[0].ID)
			reconcileCalled <- struct{}{}
			return nil
		},
	}

	dispatcher.On("SetReceiverForMethod", fullTriggerCapID, capDonID, "StreamsTrigger", mock.AnythingOfType("*remote.triggerPublisher")).Return(nil)

	launcher, err := NewLauncher(
		lggr,
		sharedPeer,
		nil,
		dispatcher,
		registry,
		&mockDonNotifier{}, limits.Factory{},
		false, 0,
	)
	require.NoError(t, err)
	launcher.SetLocalCapabilityManager(mockLCM)
	require.NoError(t, launcher.Start(t.Context()))
	defer launcher.Close()

	err = launcher.OnNewRegistry(t.Context(), localRegistry)
	require.NoError(t, err)

	select {
	case <-reconcileCalled:
		// success
	default:
		t.Fatal("Reconcile was not called on LocalCapabilityManager")
	}
}

func TestLauncher_OnNewRegistry_NilLocalCapabilityManager(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)
	registry := regpkg.NewRegistry(lggr)
	dispatcher := remoteMocks.NewDispatcher(t)

	nodes := newNodes(4)
	sharedPeer := mocks.NewSharedPeer(t)
	sharedPeer.On("ID").Return(nodes[0])
	sharedPeer.On("IsBootstrap").Return(false)
	sharedPeer.On("UpdateConnectionsByDONs", mock.Anything, mock.Anything, mock.Anything).Return(nil)
	localRegistry := buildLocalRegistry()
	dID := uint32(1)
	addDON(localRegistry, dID, uint32(0), uint8(1), true, true, nodes, []string{"zone-a"}, 1, nil)

	// Don't set localCapMgr - should not panic.
	launcher, err := NewLauncher(
		lggr,
		sharedPeer,
		nil,
		dispatcher,
		registry,
		&mockDonNotifier{}, limits.Factory{},
		false, 0,
	)
	require.NoError(t, err)
	require.NoError(t, launcher.Start(t.Context()))
	defer launcher.Close()

	err = launcher.OnNewRegistry(t.Context(), localRegistry)
	require.NoError(t, err)
}

func TestLauncher_OffchainRegistryUpdate(t *testing.T) {
	t.Parallel()

	storeVersion := func(t *testing.T, gc *globalconfig.GlobalConfig, v uint64) {
		raw := fmt.Sprintf(`{"domain":"cre","env":"test","version":%d}`, v)
		_, err := gc.Store(raw, raw)
		require.NoError(t, err)
	}
	setup := func(t *testing.T, gate bool) (*launcher, *regpkg.RegistryMetadata, *globalconfig.GlobalConfig, <-chan uint64) {
		lggr := logger.Test(t)
		nodes := newNodes(4)
		sharedPeer := mocks.NewSharedPeer(t)
		sharedPeer.On("ID").Return(nodes[0])
		sharedPeer.On("IsBootstrap").Return(false)
		sharedPeer.On("UpdateConnectionsByDONs", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		localRegistry := buildLocalRegistry()
		addDON(localRegistry, 1, uint32(0), uint8(1), true, true, nodes, []string{"zone-a"}, 1, nil)

		versions := make(chan uint64, 10)
		lcm := &mockLocalCapabilityManager{
			reconcileFn: func(_ context.Context, _ []regpkg.DON, offchainReg *capabilitiespb.OffchainCapabilitiesRegistry) error {
				versions <- offchainReg.GetVersion()
				return nil
			},
		}
		l, err := NewLauncher(lggr, sharedPeer, nil, remoteMocks.NewDispatcher(t), regpkg.NewRegistry(lggr), &mockDonNotifier{}, limits.Factory{}, false, 0)
		require.NoError(t, err)
		gc := globalconfig.New()
		l.SetLocalCapabilityManager(lcm)
		l.SetOffchainRegistry(gc, gate)
		servicetest.Run(t, l)
		return l, localRegistry, gc, versions
	}

	t.Run("gate on: update before first sync is picked up by the sync", func(t *testing.T) {
		t.Parallel()
		l, localRegistry, gc, versions := setup(t, true)
		storeVersion(t, gc, 1)
		require.Never(t, func() bool { return len(versions) > 0 }, 100*time.Millisecond, 10*time.Millisecond)

		require.NoError(t, l.OnNewRegistry(t.Context(), localRegistry))
		assert.Equal(t, uint64(1), <-versions)
	})

	t.Run("gate on: update re-runs with the last registry", func(t *testing.T) {
		t.Parallel()
		l, localRegistry, gc, versions := setup(t, true)
		require.NoError(t, l.OnNewRegistry(t.Context(), localRegistry))
		assert.Equal(t, uint64(0), <-versions)

		storeVersion(t, gc, 2)
		select {
		case v := <-versions:
			assert.Equal(t, uint64(2), v)
		case <-time.After(5 * time.Second):
			t.Fatal("offchain update did not trigger a reconcile")
		}
	})

	t.Run("gate off: snapshot passed, update does not re-run", func(t *testing.T) {
		t.Parallel()
		l, localRegistry, gc, versions := setup(t, false)
		storeVersion(t, gc, 1)
		require.NoError(t, l.OnNewRegistry(t.Context(), localRegistry))
		assert.Equal(t, uint64(1), <-versions)

		storeVersion(t, gc, 2)
		require.Never(t, func() bool { return len(versions) > 0 }, 200*time.Millisecond, 10*time.Millisecond)
	})
}

// Unlike TestLauncher_ShardedCapabilityRoutingByFamily, this test has two capability DONs hosting
// *different* capability IDs. That makes the negative case directly observable in the registry
// rather than relying on the dispatcher mock rejecting an unexpected call.
func TestLauncher_OnNewRegistry_FiltersRemoteCapabilityDONsByFamily(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)
	registry := regpkg.NewRegistry(lggr)
	dispatcher := remoteMocks.NewDispatcher(t)

	workflowDonNodes, capZoneANodes, capZoneBNodes := newNodes(4), newNodes(4), newNodes(4)

	inFamilyCapID := "write-chain_evm_1@1.0.0"
	outOfFamilyCapID := "write-chain_evm_2@1.0.0"

	wfDONID := uint32(1)
	capZoneAID := uint32(2)
	capZoneBID := uint32(3)

	cfg, err := proto.Marshal(&capabilitiespb.CapabilityConfig{
		MethodConfigs: map[string]*capabilitiespb.CapabilityMethodConfig{
			"Write": {
				RemoteConfig: &capabilitiespb.CapabilityMethodConfig_RemoteExecutableConfig{
					RemoteExecutableConfig: &capabilitiespb.RemoteExecutableConfig{
						RequestTimeout: durationpb.New(30 * time.Second),
					},
				},
			},
		},
	})
	require.NoError(t, err)

	localRegistry := buildLocalRegistry()
	// The node under test belongs to the zone-a workflow DON.
	addDON(localRegistry, wfDONID, uint32(0), uint8(1), true, true, workflowDonNodes, []string{"zone-a"}, 1, nil)
	addDON(localRegistry, capZoneAID, uint32(0), uint8(1), true, false, capZoneANodes, []string{"zone-a"}, 1, [][32]byte{RandomUTF8BytesWord()})
	addCapabilityToDON(localRegistry, capZoneAID, inFamilyCapID, capabilities.CapabilityTypeTarget, cfg)
	addDON(localRegistry, capZoneBID, uint32(0), uint8(1), true, false, capZoneBNodes, []string{"zone-b"}, 1, [][32]byte{RandomUTF8BytesWord()})
	addCapabilityToDON(localRegistry, capZoneBID, outOfFamilyCapID, capabilities.CapabilityTypeTarget, cfg)

	var capturedPairs []p2ptypes.DonPair
	sharedPeer := mocks.NewSharedPeer(t)
	sharedPeer.On("ID").Return(workflowDonNodes[0])
	sharedPeer.On("IsBootstrap").Return(false)
	sharedPeer.On("UpdateConnectionsByDONs", mock.Anything, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			pairs, ok := args.Get(1).([]p2ptypes.DonPair)
			require.True(t, ok, "expected []p2ptypes.DonPair as second argument")
			capturedPairs = pairs
		}).Return(nil)

	launcher, err := NewLauncher(
		lggr,
		sharedPeer,
		nil,
		dispatcher,
		registry,
		&mockDonNotifier{}, limits.Factory{},
		false, 0,
	)
	require.NoError(t, err)
	require.NoError(t, launcher.Start(t.Context()))
	defer launcher.Close()

	dispatcher.On("SetReceiverForMethod", inFamilyCapID, capZoneAID, "Write", mock.AnythingOfType("*executable.client")).Return(nil)
	// Catch-all so that a regression surfaces through the explicit assertions below rather than
	// as an "unexpected method call" panic that aborts the test before they run.
	dispatcher.On("SetReceiverForMethod", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()

	require.NoError(t, launcher.OnNewRegistry(t.Context(), localRegistry))

	// addRemoteCapabilities ran for the zone-a DON: the capability is in the local registry and
	// points at that DON.
	inFamilyCap, err := registry.Get(t.Context(), inFamilyCapID)
	require.NoError(t, err, "expected the in-family capability to be added")
	inFamilyInfo, err := inFamilyCap.Info(t.Context())
	require.NoError(t, err)
	require.NotNil(t, inFamilyInfo.DON)
	assert.Equal(t, capZoneAID, inFamilyInfo.DON.ID)

	// It did not run for the zone-b DON: filterDONsByFamilies dropped it before the loop.
	_, err = registry.Get(t.Context(), outOfFamilyCapID)
	require.Error(t, err, "expected the out-of-family capability to never be added to the registry")
	dispatcher.AssertNotCalled(t, "SetReceiverForMethod", outOfFamilyCapID, mock.Anything, mock.Anything, mock.Anything)
	dispatcher.AssertNotCalled(t, "SetReceiverForMethod", mock.Anything, capZoneBID, mock.Anything, mock.Anything)

	// The workflow node is only peered with the capability DON in its own family.
	wfDON := localRegistry.IDsToDONs[regpkg.DonID(wfDONID)].DON
	capZoneADON := localRegistry.IDsToDONs[regpkg.DonID(capZoneAID)].DON
	require.Equal(t, []p2ptypes.DonPair{{wfDON, capZoneADON}}, capturedPairs,
		"workflow node should only be connected to the zone-a capability DON")
}

// executeMsgFrom builds the smallest Execute message that reaches the executable server's
// caller-DON check in core/capabilities/remote/executable/server.go.
func executeMsgFrom(t *testing.T, capID string, capDonID, callerDonID uint32, execID string) *remotetypes.MessageBody {
	t.Helper()
	rawRequest, err := capabilitiespb.MarshalCapabilityRequest(capabilities.CapabilityRequest{
		Metadata: capabilities.RequestMetadata{WorkflowExecutionID: execID},
	})
	require.NoError(t, err)
	return &remotetypes.MessageBody{
		CapabilityId:    capID,
		CapabilityDonId: capDonID,
		CallerDonId:     callerDonID,
		Method:          remotetypes.MethodExecute,
		Payload:         rawRequest,
		MessageId:       []byte(remotetypes.MethodExecute + ":" + execID),
	}
}

// rejectedDonIDs returns the DON IDs the served capability turned away as unregistered callers.
func rejectedDonIDs(observed *observer.ObservedLogs) []uint32 {
	var out []uint32
	for _, entry := range observed.FilterMessage("received request from unregistered don").All() {
		if donID, ok := entry.ContextMap()["donId"].(uint32); ok {
			out = append(out, donID)
		}
	}
	return out
}

// TestLauncher_OnNewRegistry_FiltersRemoteWorkflowDONsByFamily is the serve-side mirror of
// TestLauncher_OnNewRegistry_FiltersRemoteCapabilityDONsByFamily. onNewRegistry runs
// remoteWorkflowDONs through filterDONsByFamilies before handing them to serveCapabilities, so a
// capability DON must only expose itself to workflow DONs in its own family, and must only be
// connected to those workflow DONs' peers.
func TestLauncher_OnNewRegistry_FiltersRemoteWorkflowDONsByFamily(t *testing.T) {
	t.Parallel()
	lggr, observedLogs := logger.TestObserved(t, zapcore.DebugLevel)
	registry := regpkg.NewRegistry(lggr)
	dispatcher := remoteMocks.NewDispatcher(t)

	capDonNodes, wfZoneANodes, wfZoneBNodes := newNodes(4), newNodes(4), newNodes(4)

	servedCapID := "evm@1.0.0"
	require.NoError(t, registry.Add(t.Context(), &mockCapability{
		CapabilityInfo: capabilities.MustNewCapabilityInfo(servedCapID, capabilities.CapabilityTypeTarget, "evm"),
	}))

	capDonID := uint32(1)
	wfZoneAID := uint32(2)
	wfZoneBID := uint32(3)

	execCfg, err := proto.Marshal(&capabilitiespb.CapabilityConfig{
		MethodConfigs: map[string]*capabilitiespb.CapabilityMethodConfig{
			"Write": {
				RemoteConfig: &capabilitiespb.CapabilityMethodConfig_RemoteExecutableConfig{
					RemoteExecutableConfig: &capabilitiespb.RemoteExecutableConfig{
						RequestTimeout: durationpb.New(30 * time.Second),
						// Required by the real executable server's SetConfig validation.
						ServerMaxParallelRequests: 10,
					},
				},
			},
		},
	})
	require.NoError(t, err)

	localRegistry := buildLocalRegistry()
	// The node under test belongs to the zone-a capability DON, and to no workflow DON.
	addDON(localRegistry, capDonID, uint32(0), uint8(1), true, false, capDonNodes, []string{"zone-a"}, 1, [][32]byte{RandomUTF8BytesWord()})
	addCapabilityToDON(localRegistry, capDonID, servedCapID, capabilities.CapabilityTypeTarget, execCfg)
	addDON(localRegistry, wfZoneAID, uint32(0), uint8(1), true, true, wfZoneANodes, []string{"zone-a"}, 1, nil)
	addDON(localRegistry, wfZoneBID, uint32(0), uint8(1), true, true, wfZoneBNodes, []string{"zone-b"}, 1, nil)

	var capturedPairs []p2ptypes.DonPair
	sharedPeer := mocks.NewSharedPeer(t)
	sharedPeer.On("ID").Return(capDonNodes[0])
	sharedPeer.On("IsBootstrap").Return(false)
	sharedPeer.On("UpdateConnectionsByDONs", mock.Anything, mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) {
			pairs, ok := args.Get(1).([]p2ptypes.DonPair)
			require.True(t, ok, "expected []p2ptypes.DonPair as second argument")
			capturedPairs = pairs
		}).Return(nil)

	// Grab the real executable server the launcher serves the capability through.
	var served remotetypes.Receiver
	dispatcher.On("SetReceiverForMethod", servedCapID, capDonID, "Write", mock.Anything).
		Run(func(args mock.Arguments) {
			receiver, ok := args.Get(3).(remotetypes.Receiver)
			require.True(t, ok, "expected a remotetypes.Receiver as fourth argument")
			served = receiver
		}).Return(nil)

	launcher, err := NewLauncher(
		lggr,
		sharedPeer,
		nil,
		dispatcher,
		registry,
		&mockDonNotifier{}, limits.Factory{},
		false, 0,
	)
	require.NoError(t, err)
	require.NoError(t, launcher.Start(t.Context()))
	defer launcher.Close()

	require.NoError(t, launcher.OnNewRegistry(t.Context(), localRegistry))
	require.NotNil(t, served, "capability was never served: no receiver was registered")

	served.Receive(t.Context(), executeMsgFrom(t, servedCapID, capDonID, wfZoneBID, "exec-zone-b"))
	served.Receive(t.Context(), executeMsgFrom(t, servedCapID, capDonID, wfZoneAID, "exec-zone-a"))

	// Both messages were well formed enough to reach the caller-DON check, so the assertions below
	// cannot pass just because a request was dropped earlier for being malformed.
	require.Equal(t, 2, observedLogs.FilterMessage("received request").Len(),
		"expected both Execute requests to reach the caller-DON check")

	// Only the out-of-family caller was turned away.
	assert.Equal(t, []uint32{wfZoneBID}, rejectedDonIDs(observedLogs),
		"expected only the zone-b workflow DON to be rejected as an unregistered caller")

	// The capability node is only peered with the workflow DON in its own family.
	capDON := localRegistry.IDsToDONs[regpkg.DonID(capDonID)].DON
	wfZoneADON := localRegistry.IDsToDONs[regpkg.DonID(wfZoneAID)].DON
	require.Equal(t, []p2ptypes.DonPair{{capDON, wfZoneADON}}, capturedPairs,
		"capability node should only be connected to the zone-a workflow DON")
}

// mockLocalCapabilityManager is a test mock that records calls to Reconcile.
type mockLocalCapabilityManager struct {
	reconcileFn func(ctx context.Context, dons []regpkg.DON, offchainReg *capabilitiespb.OffchainCapabilitiesRegistry) error
}

func (m *mockLocalCapabilityManager) Start(context.Context) error    { return nil }
func (m *mockLocalCapabilityManager) Close() error                   { return nil }
func (m *mockLocalCapabilityManager) Ready() error                   { return nil }
func (m *mockLocalCapabilityManager) HealthReport() map[string]error { return nil }
func (m *mockLocalCapabilityManager) Name() string                   { return "mockLocalCapMgr" }
func (m *mockLocalCapabilityManager) Reconcile(ctx context.Context, dons []regpkg.DON, offchainReg *capabilitiespb.OffchainCapabilitiesRegistry) error {
	if m.reconcileFn != nil {
		return m.reconcileFn(ctx, dons, offchainReg)
	}
	return nil
}

func TestLauncher_ShardIdentityFromConfig(t *testing.T) {
	t.Parallel()

	newTestLauncher := func(t *testing.T, shardingEnabled bool, shardIndex uint16) *launcher {
		t.Helper()
		lggr := logger.Test(t)
		sharedPeer := mocks.NewSharedPeer(t)
		// Only consulted when Start runs, which not every subtest does.
		sharedPeer.On("ID").Return(ragetypes.PeerID(RandomUTF8BytesWord())).Maybe()
		l, err := NewLauncher(
			lggr,
			sharedPeer,
			nil,
			remoteMocks.NewDispatcher(t),
			regpkg.NewRegistry(lggr),
			&mockDonNotifier{},
			limits.Factory{},
			shardingEnabled,
			shardIndex,
		)
		require.NoError(t, err)
		return l
	}

	t.Run("retains the configured shard identity", func(t *testing.T) {
		t.Parallel()
		l := newTestLauncher(t, true, 2)
		require.True(t, l.shardingEnabled)
		require.Equal(t, uint16(2), l.shardIndex)
		require.NoError(t, l.Start(t.Context()))
		require.NoError(t, l.Close())
	})

	t.Run("shard index is retained when sharding is disabled", func(t *testing.T) {
		t.Parallel()
		l := newTestLauncher(t, false, 1)
		require.False(t, l.shardingEnabled)
		require.Equal(t, uint16(1), l.shardIndex)
	})

	t.Run("defaults to unsharded", func(t *testing.T) {
		t.Parallel()
		l := newTestLauncher(t, false, 0)
		require.False(t, l.shardingEnabled)
		require.Zero(t, l.shardIndex)
		require.NoError(t, l.Start(t.Context()))
		require.NoError(t, l.Close())
	})
}

func TestConsensusSignersFor(t *testing.T) {
	t.Parallel()

	ocrCapConfig := func(t *testing.T, signers ...[]byte) regpkg.CapabilityConfiguration {
		cfg, err := proto.Marshal(&capabilitiespb.CapabilityConfig{
			Ocr3Configs: map[string]*capabilitiespb.OCR3Config{
				capabilitiespb.OCR3ConfigDefaultKey: {Signers: signers},
			},
		})
		require.NoError(t, err)
		return regpkg.CapabilityConfiguration{Config: cfg}
	}
	localRegistry := &regpkg.RegistryMetadata{
		IDsToCapabilities: map[string]regpkg.Capability{
			"consensus@1.0.0":       {ID: "consensus@1.0.0", CapabilityType: capabilities.CapabilityTypeConsensus},
			"consensus@2.0.0":       {ID: "consensus@2.0.0", CapabilityType: capabilities.CapabilityTypeConsensus},
			"consensus-queue@1.0.0": {ID: "consensus-queue@1.0.0", CapabilityType: capabilities.CapabilityTypeConsensus},
			"dontime@1.0.0":         {ID: "dontime@1.0.0", CapabilityType: capabilities.CapabilityTypeAction},
			"cron-trigger@1.0.0":    {ID: "cron-trigger@1.0.0", CapabilityType: capabilities.CapabilityTypeTrigger},
		},
	}

	t.Run("returns signers of the consensus capability", func(t *testing.T) {
		t.Parallel()
		don := regpkg.DON{CapabilityConfigurations: map[string]regpkg.CapabilityConfiguration{
			"consensus@1.0.0":    ocrCapConfig(t, []byte("signer0"), []byte("signer1")),
			"dontime@1.0.0":      ocrCapConfig(t, []byte("other")),
			"cron-trigger@1.0.0": {Config: []byte{}},
		}}
		signers, err := consensusSignersFor(don, localRegistry)
		require.NoError(t, err)
		require.Equal(t, []ocrtypes.OnchainPublicKey{[]byte("signer0"), []byte("signer1")}, signers)
	})

	t.Run("ignores consensus-queue OCR3 config", func(t *testing.T) {
		t.Parallel()
		don := regpkg.DON{CapabilityConfigurations: map[string]regpkg.CapabilityConfiguration{
			"consensus@1.0.0":       ocrCapConfig(t, []byte("signer0"), []byte("signer1")),
			"consensus-queue@1.0.0": ocrCapConfig(t, []byte("queue0"), []byte("queue1")),
		}}
		signers, err := consensusSignersFor(don, localRegistry)
		require.NoError(t, err)
		require.Equal(t, []ocrtypes.OnchainPublicKey{[]byte("signer0"), []byte("signer1")}, signers)
	})

	t.Run("fails without a consensus OCR3 config", func(t *testing.T) {
		t.Parallel()
		don := regpkg.DON{CapabilityConfigurations: map[string]regpkg.CapabilityConfiguration{
			"consensus@1.0.0": {Config: []byte{}},
			"dontime@1.0.0":   ocrCapConfig(t, []byte("other")),
		}}
		_, err := consensusSignersFor(don, localRegistry)
		require.ErrorContains(t, err, "no consensus capability")
	})

	t.Run("fails with multiple consensus OCR3 configs", func(t *testing.T) {
		t.Parallel()
		don := regpkg.DON{CapabilityConfigurations: map[string]regpkg.CapabilityConfiguration{
			"consensus@1.0.0": ocrCapConfig(t, []byte("signer0")),
			"consensus@2.0.0": ocrCapConfig(t, []byte("signer1")),
		}}
		_, err := consensusSignersFor(don, localRegistry)
		require.ErrorContains(t, err, "multiple consensus capabilities")
	})
}

func TestLauncher_AddRemoteCapabilities_SkipsCapabilitiesHostedByMyDON(t *testing.T) {
	t.Parallel()

	const localCapID = "evm:ChainSelector:5009297550715157269@1.0.0"
	const remoteCapID = "evm:ChainSelector:16015286601757825753@1.0.0"
	cfg := func() regpkg.CapabilityConfiguration { return regpkg.CapabilityConfiguration{Config: []byte{1}} }
	myDON := regpkg.DON{ID: 2, Name: "mine", CapabilityConfigurations: map[string]regpkg.CapabilityConfiguration{localCapID: cfg()}}
	remote := regpkg.DON{ID: 1, Name: "remote", CapabilityConfigurations: map[string]regpkg.CapabilityConfiguration{localCapID: cfg(), remoteCapID: cfg()}}

	lggr, observedLogs := logger.TestObserved(t, zapcore.WarnLevel)
	launcher, err := NewLauncher(lggr, mocks.NewSharedPeer(t), nil, remoteMocks.NewDispatcher(t), regpkg.NewRegistry(lggr), &mockDonNotifier{}, limits.Factory{}, false, 0)
	require.NoError(t, err)

	// The local registry has no capabilities, so the non-local capability fails its lookup. The locally
	// hosted one must be skipped before any lookup or parsing happens.
	launcher.addRemoteCapabilities(t.Context(), myDON, remote, &regpkg.RegistryMetadata{}, nil)

	skipped := observedLogs.FilterMessage("skipping remote capability hosted locally by my DON").All()
	require.Len(t, skipped, 1)
	assert.Equal(t, localCapID, skipped[0].ContextMap()["capabilityID"])
	for _, e := range observedLogs.FilterLevelExact(zapcore.ErrorLevel).All() {
		assert.NotEqual(t, localCapID, e.ContextMap()["capabilityID"], "locally hosted capability must not be processed as remote")
	}
	assert.Empty(t, launcher.cachedShims.combinedClients)
}

// A chain capability DON mistakenly configured as a workflow DON (AcceptsWorkflows=true) hosts a capability
// locally. When another DON in the same family is later given a config for the same capability, the node must
// keep serving its local capability and must not try to add a remote shim for the duplicate.
func TestLauncher_OnNewRegistry_PrefersLocalCapabilityOverDuplicateInFamily(t *testing.T) {
	t.Parallel()
	lggr, observedLogs := logger.TestObserved(t, zapcore.DebugLevel)
	reg := regpkg.NewRegistry(lggr)
	fullTriggerCapID := "streams-trigger@1.0.0"
	mt := newMockTrigger(capabilities.MustNewCapabilityInfo(
		fullTriggerCapID,
		capabilities.CapabilityTypeTrigger,
		"streams trigger",
	))
	require.NoError(t, reg.Add(t.Context(), mt))

	dispatcher := remoteMocks.NewDispatcher(t)

	misconfiguredDonNodes, remoteWorkflowDonNodes, capabilityDonNodes := newNodes(4), newNodes(4), newNodes(4)
	triggerCapIDHash := RandomUTF8BytesWord()
	misconfiguredDonID := uint32(1)
	remoteWfDonID := uint32(2)
	capDonID := uint32(3)

	triggerCfg, err := proto.Marshal(&capabilitiespb.CapabilityConfig{
		MethodConfigs: map[string]*capabilitiespb.CapabilityMethodConfig{
			"StreamsTrigger": {
				RemoteConfig: &capabilitiespb.CapabilityMethodConfig_RemoteTriggerConfig{
					RemoteTriggerConfig: &capabilitiespb.RemoteTriggerConfig{
						RegistrationRefresh:     durationpb.New(1 * time.Second),
						MinResponsesToAggregate: 3,
					},
				},
			},
		},
	})
	require.NoError(t, err)

	localRegistry := buildLocalRegistry()
	// The misconfigured DON: hosts the capability but also accepts workflows.
	addDON(localRegistry, misconfiguredDonID, 0, 1, true, true, misconfiguredDonNodes, []string{"zone-a"}, 1, [][32]byte{triggerCapIDHash})
	addCapabilityToDON(localRegistry, misconfiguredDonID, fullTriggerCapID, capabilities.CapabilityTypeTrigger, triggerCfg)
	// A genuine remote workflow DON that consumes the capability from this node.
	addDON(localRegistry, remoteWfDonID, 0, 1, true, true, remoteWorkflowDonNodes, []string{"zone-a"}, 1, nil)
	// A second in-family DON gets a config for the same capability.
	addDON(localRegistry, capDonID, 0, 1, true, false, capabilityDonNodes, []string{"zone-a"}, 1, [][32]byte{triggerCapIDHash})
	addCapabilityToDON(localRegistry, capDonID, fullTriggerCapID, capabilities.CapabilityTypeTrigger, triggerCfg)

	sharedPeer := mocks.NewSharedPeer(t)
	sharedPeer.On("ID").Return(misconfiguredDonNodes[0])
	sharedPeer.On("IsBootstrap").Return(false)
	sharedPeer.On("UpdateConnectionsByDONs", mock.Anything, mock.Anything, mock.Anything).Return(nil)

	launcher, err := NewLauncher(
		lggr,
		sharedPeer,
		nil,
		dispatcher,
		reg,
		&mockDonNotifier{}, limits.Factory{},
		false, 0,
	)
	require.NoError(t, err)
	servicetest.Run(t, launcher)

	dispatcher.On("SetReceiverForMethod", fullTriggerCapID, mock.Anything, "StreamsTrigger", mock.Anything).Return(nil).Maybe()
	dispatcher.On("RemoveReceiverForMethod", fullTriggerCapID, mock.Anything, "StreamsTrigger").Return().Maybe()

	require.NoError(t, launcher.OnNewRegistry(t.Context(), localRegistry))

	// addRemoteCapabilities swallows registry.Add failures (OnNewRegistry still returns nil), so check the
	// logged error: a duplicate remote shim fails with "capability already exists" in the registry.
	assert.Empty(t, observedLogs.FilterMessage("failed to add remote capability ").All(),
		"adding a remote shim for a locally hosted capability must not even be attempted")
	assert.Empty(t, observedLogs.FilterLevelExact(zapcore.ErrorLevel).All())
	assert.Empty(t, launcher.cachedShims.combinedClients, "no remote shim for a locally hosted capability")
	assert.Len(t, launcher.cachedShims.triggerPublishers, 1)

	got, err := reg.Get(t.Context(), fullTriggerCapID)
	require.NoError(t, err)
	info, err := got.Info(t.Context())
	require.NoError(t, err)
	assert.True(t, info.IsLocal, "the locally hosted capability must stay registered")
	assert.Nil(t, info.DON)
}

func TestCapabilityProbe_ExposedResult(t *testing.T) {
	t.Parallel()
	now := time.Now()

	t.Run("a capability that answers is exposed", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, resultSuccess, (&capabilityProbe{}).exposedResult(now))
		assert.Equal(t, resultSuccess, (&capabilityProbe{startedAt: now.Add(-time.Second)}).exposedResult(now))
	})
	t.Run("a short failure stays within the grace period", func(t *testing.T) {
		t.Parallel()
		p := &capabilityProbe{failingSince: now.Add(-capabilityUnansweredGrace + time.Second)}
		assert.Equal(t, resultSuccess, p.exposedResult(now))
	})
	t.Run("a failure that lasts is reported", func(t *testing.T) {
		t.Parallel()
		p := &capabilityProbe{failingSince: now.Add(-capabilityUnansweredGrace)}
		assert.Equal(t, resultFailure, p.exposedResult(now))
	})
	t.Run("a call that never returns is reported", func(t *testing.T) {
		t.Parallel()
		p := &capabilityProbe{startedAt: now.Add(-capabilityUnansweredGrace)}
		assert.Equal(t, resultFailure, p.exposedResult(now))
	})
}

// blockedInfoTrigger does not answer Info until release is closed, whatever the context is.
// A call into a hung plugin can wait like this behind other calls on the same capability.
type blockedInfoTrigger struct {
	*mockTrigger
	blocked atomic.Bool
	release chan struct{}
	infoErr atomic.Pointer[error]
}

func (b *blockedInfoTrigger) Info(ctx context.Context) (capabilities.CapabilityInfo, error) {
	if b.blocked.Load() {
		<-b.release
	}
	if err := b.infoErr.Load(); err != nil {
		return capabilities.CapabilityInfo{}, *err
	}
	return b.mockTrigger.Info(ctx)
}

func TestLauncher_CheckProbe(t *testing.T) {
	t.Parallel()
	const capID = "probed@1.0.0"
	newLauncher := func(t *testing.T) (*launcher, *blockedInfoTrigger) {
		lggr := logger.Test(t)
		reg := regpkg.NewRegistry(lggr)
		trigger := &blockedInfoTrigger{
			mockTrigger: newMockTrigger(capabilities.MustNewCapabilityInfo(capID, capabilities.CapabilityTypeTrigger, "probed")),
			release:     make(chan struct{}),
		}
		require.NoError(t, reg.Add(t.Context(), trigger))
		l := &launcher{lggr: logger.Sugared(lggr), registry: reg, stopCh: make(services.StopChan)}
		t.Cleanup(func() {
			close(l.stopCh)
			l.wg.Wait()
		})
		return l, trigger
	}
	// settled waits until no liveness call is in flight.
	settled := func(t *testing.T, l *launcher) {
		require.Eventually(t, func() bool {
			l.probeMu.Lock()
			defer l.probeMu.Unlock()
			return l.probes[capID].startedAt.IsZero()
		}, 5*time.Second, 5*time.Millisecond)
	}

	t.Run("a capability that answers stays exposed", func(t *testing.T) {
		t.Parallel()
		l, _ := newLauncher(t)
		now := time.Now()
		for i := range 3 {
			result, _ := l.checkProbe(capID, now.Add(time.Duration(i)*capabilityUnansweredGrace))
			assert.Equal(t, resultSuccess, result)
			settled(t, l)
		}
	})

	t.Run("a capability that fails is not exposed after the grace period, and is exposed again when it answers", func(t *testing.T) {
		t.Parallel()
		l, trigger := newLauncher(t)
		failure := assert.AnError
		trigger.infoErr.Store(&failure)

		start := time.Now()
		result, _ := l.checkProbe(capID, start)
		assert.Equal(t, resultSuccess, result, "nothing is known before the first call returns")
		settled(t, l)

		result, _ = l.checkProbe(capID, start.Add(capabilityUnansweredGrace-time.Second))
		assert.Equal(t, resultSuccess, result, "within the grace period")
		settled(t, l)

		result, err := l.checkProbe(capID, start.Add(capabilityUnansweredGrace))
		assert.Equal(t, resultFailure, result)
		require.ErrorIs(t, err, assert.AnError)
		settled(t, l)

		trigger.infoErr.Store(nil)
		_, _ = l.checkProbe(capID, start.Add(capabilityUnansweredGrace+time.Second))
		settled(t, l)
		result, _ = l.checkProbe(capID, start.Add(capabilityUnansweredGrace+2*time.Second))
		assert.Equal(t, resultSuccess, result)
	})

	t.Run("a call that does not return never blocks the check, and counts as a failure after the grace period", func(t *testing.T) {
		t.Parallel()
		l, trigger := newLauncher(t)
		trigger.blocked.Store(true)
		t.Cleanup(func() { close(trigger.release) })

		start := time.Now()
		done := make(chan string, 2)
		go func() {
			result, _ := l.checkProbe(capID, start)
			done <- result
			result, _ = l.checkProbe(capID, start.Add(capabilityUnansweredGrace))
			done <- result
		}()
		for _, want := range []string{resultSuccess, resultFailure} {
			select {
			case got := <-done:
				assert.Equal(t, want, got)
			case <-time.After(5 * time.Second):
				t.Fatal("the check waited for a call that does not return")
			}
		}
		l.probeMu.Lock()
		defer l.probeMu.Unlock()
		assert.False(t, l.probes[capID].startedAt.IsZero(), "only one call is in flight")
	})
}

func TestLauncher_ProbeCapability(t *testing.T) {
	t.Parallel()
	const capID = "probed@1.0.0"
	newLauncher := func(t *testing.T) (*launcher, *blockedInfoTrigger, *regpkg.Registry) {
		lggr := logger.Test(t)
		reg := regpkg.NewRegistry(lggr)
		trigger := &blockedInfoTrigger{
			mockTrigger: newMockTrigger(capabilities.MustNewCapabilityInfo(capID, capabilities.CapabilityTypeTrigger, "probed")),
		}
		require.NoError(t, reg.Add(t.Context(), trigger))
		return &launcher{lggr: logger.Sugared(lggr), registry: reg}, trigger, reg
	}

	t.Run("answering capability", func(t *testing.T) {
		t.Parallel()
		l, _, _ := newLauncher(t)
		require.NoError(t, l.probeCapability(t.Context(), capID))
	})
	t.Run("missing capability", func(t *testing.T) {
		t.Parallel()
		l, _, _ := newLauncher(t)
		require.Error(t, l.probeCapability(t.Context(), "missing@1.0.0"))
	})
	t.Run("capability returning an error", func(t *testing.T) {
		t.Parallel()
		l, trigger, _ := newLauncher(t)
		failure := assert.AnError
		trigger.infoErr.Store(&failure)
		require.ErrorIs(t, l.probeCapability(t.Context(), capID), assert.AnError)
	})
	t.Run("removed capability", func(t *testing.T) {
		t.Parallel()
		l, _, reg := newLauncher(t)
		require.NoError(t, reg.Remove(t.Context(), capID))
		require.Error(t, l.probeCapability(t.Context(), capID))
	})
}
