package capabilities

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
	"github.com/smartcontractkit/libocr/ragep2p"
	ragetypes "github.com/smartcontractkit/libocr/ragep2p/types"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	vaultcommon "github.com/smartcontractkit/chainlink-common/pkg/capabilities/actions/vault"
	capabilitiespb "github.com/smartcontractkit/chainlink-common/pkg/capabilities/pb"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"
	commonconfig "github.com/smartcontractkit/chainlink-common/pkg/config"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/cresettings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/globalconfig"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/localcapmgr"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/remote"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/remote/aggregation"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/remote/executable"
	remotetypes "github.com/smartcontractkit/chainlink/v2/core/capabilities/remote/types"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/vault/directread"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/vault/vaulttypes"
	coreconfig "github.com/smartcontractkit/chainlink/v2/core/config"
	p2ptypes "github.com/smartcontractkit/chainlink/v2/core/services/p2p/types"
)

var defaultStreamConfig = p2ptypes.StreamConfig{
	IncomingMessageBufferSize: 500,
	OutgoingMessageBufferSize: 500,
	MaxMessageLenBytes:        500000, // 500 KB;  max capacity = 500 * 500000 = 250 MB
	MessageRateLimiter: ragep2p.TokenBucketParams{
		Rate:     100.0,
		Capacity: 500,
	},
	BytesRateLimiter: ragep2p.TokenBucketParams{
		Rate:     5000000.0, // 5 MB/s
		Capacity: 10000000,  // 10 MB
	},
}

type launcher struct {
	services.StateMachine
	lggr                logger.SugaredLogger
	myPeerID            p2ptypes.PeerID
	dispatcher          remotetypes.Dispatcher
	cachedShims         cachedShims
	registry            *registry.Registry
	workflowDonNotifier DonNotifier
	don2donSharedPeer   p2ptypes.SharedPeer
	p2pStreamConfig     p2ptypes.StreamConfig
	metrics             *launcherMetrics
	localCapMgr         localcapmgr.LocalCapabilityManager

	// shardingEnabled and shardIndex carry this node's local shard identity,
	// taken from the [Sharding] config section. shardIndex is only meaningful
	// when shardingEnabled is true; it is 0 for unsharded deployments.
	shardingEnabled bool
	shardIndex      uint16

	// workflowDONBindingGate is shared by all executable capability servers; when
	// open they reject requests whose Metadata.WorkflowDonID does not match the
	// authenticated calling DON.
	workflowDONBindingGate limits.GateLimiter

	// workflowTagHashFlag controls whether WorkflowTag is included in the
	// request hash. ON by default to match current prod behavior; can be
	// deactivated after rollout to exclude WorkflowTag from the requestID.
	workflowTagHashFlag limits.RangeLimiter[commonconfig.Timestamp]

	propagateOrgIDGate limits.GateLimiter

	// vaultShareSizeLimit caps the size of each decryption share in direct GetSecrets responses.
	vaultShareSizeLimit limits.BoundLimiter[commonconfig.Size]

	muSubServices sync.Mutex
	subServices   []services.Service

	// offchainRegistry is the offchain capabilities registry delivered via the cresettings job;
	// nil when not wired. With useOffchainRegistry, a new payload re-runs onNewRegistry.
	offchainRegistry    *globalconfig.GlobalConfig
	useOffchainRegistry bool

	// reconcileMu serializes onNewRegistry between registry syncs and offchain updates.
	reconcileMu sync.Mutex
	// lastRegistry is the registry from the most recent sync. Guarded by reconcileMu.
	lastRegistry *registry.RegistryMetadata
	// probes holds, per served capability ID, the state of its liveness calls. Guarded by probeMu.
	probeMu sync.Mutex
	probes  map[string]*capabilityProbe

	stopCh services.StopChan
	wg     sync.WaitGroup

	// triggerCleanupMu guards pendingTriggerCleanups and triggerCleanupsClosed.
	triggerCleanupMu sync.Mutex
	// pendingTriggerCleanups holds, per capability ID, pruned trigger publishers still unregistering
	// from the underlying. See closeTriggerPublisherAsync.
	pendingTriggerCleanups map[string]*triggerCleanup
	triggerCleanupsClosed  bool
	triggerCleanupWg       sync.WaitGroup
}

// For V2 capabilities, shims are created once and their config is updated dynamically.
type cachedShims struct {
	combinedClients    map[shimID]remote.CombinedClient
	triggerSubscribers map[shimID]remote.TriggerSubscriber
	triggerPublishers  map[shimID]remote.TriggerPublisher
	executableClients  map[shimID]executable.Client
	executableServers  map[shimID]executable.Server
}

// shimID identifies a single per-method remote shim. combinedClients are keyed with method == "",
// since a CombinedClient covers every method of a capability.
type shimID struct {
	capID  string
	donID  uint32
	method string
}

// TODO: add metric handler and instrument all the internal log.Error calls

// NewLauncher creates a new capabilities launcher.
// don2donSharedPeer is required; it provides the node's peer ID and manages DON-to-DON connections.
func NewLauncher(
	lggr logger.Logger,
	don2donSharedPeer p2ptypes.SharedPeer,
	streamConfig coreconfig.StreamConfig,
	dispatcher remotetypes.Dispatcher,
	registry *registry.Registry,
	workflowDonNotifier DonNotifier,
	limitsFactory limits.Factory,
	shardingEnabled bool,
	shardIndex uint16,
) (*launcher, error) {
	if don2donSharedPeer == nil {
		return nil, errors.New("don2donSharedPeer is required")
	}
	p2pStreamConfig := defaultStreamConfig
	if streamConfig != nil {
		p2pStreamConfig.IncomingMessageBufferSize = streamConfig.IncomingMessageBufferSize()
		p2pStreamConfig.OutgoingMessageBufferSize = streamConfig.OutgoingMessageBufferSize()
		p2pStreamConfig.MaxMessageLenBytes = streamConfig.MaxMessageLenBytes()
		p2pStreamConfig.MessageRateLimiter = ragep2p.TokenBucketParams{
			Rate:     streamConfig.MessageRateLimiterRate(),
			Capacity: streamConfig.MessageRateLimiterCapacity(),
		}
		p2pStreamConfig.BytesRateLimiter = ragep2p.TokenBucketParams{
			Rate:     streamConfig.BytesRateLimiterRate(),
			Capacity: streamConfig.BytesRateLimiterCapacity(),
		}
	}
	metrics, err := newLauncherMetrics()
	if err != nil {
		return nil, fmt.Errorf("failed to create launcher metrics: %w", err)
	}
	workflowDONBindingGate, err := limits.MakeGateLimiter(limitsFactory, cresettings.Default.RemoteExecutableWorkflowDONBindingEnabled)
	if err != nil {
		return nil, fmt.Errorf("failed to create workflow DON binding gate limiter: %w", err)
	}
	workflowTagHashFlag, err := limits.MakeRangeLimiter(limitsFactory, cresettings.Default.PerWorkflow.FeatureRequestHashIncludeWorkflowTagActivePeriod)
	if err != nil {
		return nil, fmt.Errorf("failed to create workflow tag hash flag limiter: %w", err)
	}
	propagateOrgIDGate, err := limits.MakeGateLimiter(limitsFactory, cresettings.Default.PropagateOrgIDInRequestMetadata)
	if err != nil {
		return nil, fmt.Errorf("failed to create propagate org ID gate limiter: %w", err)
	}
	vaultShareSizeLimit, err := limits.MakeUpperBoundLimiter(limitsFactory, cresettings.Default.VaultShareSizeLimit)
	if err != nil {
		return nil, fmt.Errorf("failed to create vault share size limit limiter: %w", err)
	}
	l := &launcher{
		lggr:       logger.Sugared(lggr).Named("CapabilitiesLauncher"),
		dispatcher: dispatcher,
		cachedShims: cachedShims{
			combinedClients:    make(map[shimID]remote.CombinedClient),
			triggerSubscribers: make(map[shimID]remote.TriggerSubscriber),
			triggerPublishers:  make(map[shimID]remote.TriggerPublisher),
			executableClients:  make(map[shimID]executable.Client),
			executableServers:  make(map[shimID]executable.Server),
		},
		registry:               registry,
		workflowDonNotifier:    workflowDonNotifier,
		don2donSharedPeer:      don2donSharedPeer,
		p2pStreamConfig:        p2pStreamConfig,
		metrics:                metrics,
		workflowDONBindingGate: workflowDONBindingGate,
		workflowTagHashFlag:    workflowTagHashFlag,
		propagateOrgIDGate:     propagateOrgIDGate,
		vaultShareSizeLimit:    vaultShareSizeLimit,
		shardingEnabled:        shardingEnabled,
		shardIndex:             shardIndex,
		stopCh:                 make(services.StopChan),
	}
	return l, nil
}

func (w *launcher) publicDONs(
	allDONIDs []registry.DonID,
	localRegistry *registry.RegistryMetadata,
) []registry.DON {
	publicDONs := make([]registry.DON, 0)
	for _, id := range allDONIDs {
		candidatePeerDON := localRegistry.IDsToDONs[id]
		if !candidatePeerDON.IsPublic {
			continue
		}
		publicDONs = append(publicDONs, candidatePeerDON)
	}
	return publicDONs
}

func (w *launcher) allDONs(localRegistry *registry.RegistryMetadata) []registry.DonID {
	allDONIDs := make([]registry.DonID, 0)
	for id, don := range localRegistry.IDsToDONs {
		if len(don.Members) > 0 {
			// only non-empty DONs
			allDONIDs = append(allDONIDs, id)
		}
	}
	slices.Sort(allDONIDs) // ensure deterministic order
	return allDONIDs
}

func (w *launcher) Start(ctx context.Context) error {
	return w.StartOnce("CapabilitiesLauncher", func() error {
		w.myPeerID = w.don2donSharedPeer.ID()
		if w.useOffchainRegistry && w.offchainRegistry != nil {
			updates, unsubscribe := w.offchainRegistry.Subscribe()
			w.wg.Go(func() {
				defer unsubscribe()
				w.watchOffchainUpdates(updates)
			})
		}
		return nil
	})
}

// watchOffchainUpdates re-runs onNewRegistry whenever a new offchain payload is applied, so an
// offchain-only change takes effect without waiting for the next registry sync.
func (w *launcher) watchOffchainUpdates(updates <-chan struct{}) {
	ctx, cancel := w.stopCh.NewCtx()
	defer cancel()
	for {
		select {
		case <-w.stopCh:
			return
		case <-updates:
			w.onOffchainUpdate(ctx)
		}
	}
}

func (w *launcher) onOffchainUpdate(ctx context.Context) {
	w.reconcileMu.Lock()
	defer w.reconcileMu.Unlock()
	if w.lastRegistry == nil {
		return // the first registry sync reads the latest offchain snapshot anyway
	}
	w.lggr.Info("Offchain capabilities registry updated, re-running launcher")
	if err := w.onNewRegistry(ctx, w.lastRegistry); err != nil {
		w.lggr.Errorw("Failed to apply offchain capabilities registry update", "error", err)
	}
}

func (w *launcher) Close() error {
	return w.StopOnce("CapabilitiesLauncher", func() error {
		close(w.stopCh)
		w.wg.Wait()
		w.closeTriggerCleanups()
		for _, s := range w.subServices {
			if err := s.Close(); err != nil {
				w.lggr.Errorw("failed to close a sub-service", "name", s.Name(), "error", err)
			}
		}
		if w.workflowDONBindingGate != nil {
			if err := w.workflowDONBindingGate.Close(); err != nil {
				w.lggr.Errorw("failed to close workflow DON binding gate limiter", "error", err)
			}
		}
		if w.workflowTagHashFlag != nil {
			if err := w.workflowTagHashFlag.Close(); err != nil {
				w.lggr.Errorw("failed to close workflow tag hash flag limiter", "error", err)
			}
		}
		if w.propagateOrgIDGate != nil {
			if err := w.propagateOrgIDGate.Close(); err != nil {
				w.lggr.Errorw("failed to close propagate org ID gate limiter", "error", err)
			}
		}
		if w.vaultShareSizeLimit != nil {
			if err := w.vaultShareSizeLimit.Close(); err != nil {
				w.lggr.Errorw("failed to close vault share size limit limiter", "error", err)
			}
		}
		return nil
	})
}

// LocalCapabilityManager is initialized after the Launcher is created
func (w *launcher) SetLocalCapabilityManager(lcm localcapmgr.LocalCapabilityManager) {
	w.localCapMgr = lcm
}

// SetOffchainRegistry wires the offchain capabilities registry. Must be called before Start.
// useOffchainRegistry is the cutover gate; when false the registry is used for telemetry only.
func (w *launcher) SetOffchainRegistry(reg *globalconfig.GlobalConfig, useOffchainRegistry bool) {
	w.offchainRegistry = reg
	w.useOffchainRegistry = useOffchainRegistry
}

// loadOffchainRegistry returns a snapshot of the offchain registry, or nil when none is applied.
func (w *launcher) loadOffchainRegistry() *capabilitiespb.OffchainCapabilitiesRegistry {
	if w.offchainRegistry == nil {
		return nil
	}
	return w.offchainRegistry.LoadParsed()
}

func (w *launcher) HealthReport() map[string]error {
	return map[string]error{w.Name(): w.Healthy()}
}

func (w *launcher) Name() string {
	return w.lggr.Name()
}

func (w *launcher) donPairsToUpdate(myID ragetypes.PeerID, localRegistry *registry.RegistryMetadata) []p2ptypes.DonPair {
	allDONIds := w.allDONs(localRegistry)
	donPairs := []p2ptypes.DonPair{}
	isBootstrap := w.don2donSharedPeer.IsBootstrap()
	for i, idA := range allDONIds {
		donA := localRegistry.IDsToDONs[idA]
		nodeBelongsToA := slices.Contains(donA.Members, myID)
		for _, idB := range allDONIds[i+1:] {
			donB := localRegistry.IDsToDONs[idB]
			pairAB := p2ptypes.DonPair{donA.DON, donB.DON}
			nodeBelongsToB := slices.Contains(donB.Members, myID)
			if !nodeBelongsToA && !nodeBelongsToB && !isBootstrap { // bootstrap adds all allowed DON pairs
				continue // skip if node doesn't belong to either DON
			}
			if donA.AcceptsWorkflows && len(donB.CapabilityConfigurations) > 0 || // add DON pair if A is workflow and B is capability
				donB.AcceptsWorkflows && len(donA.CapabilityConfigurations) > 0 || // add DON pair if B is workflow and A is capability
				donA.AcceptsWorkflows && donB.AcceptsWorkflows { // shard-to-shard for ExecutionStatusUpdate failover delivery
				if !donFamiliesOverlap(donA.Families, donB.Families) {
					w.lggr.Debugw("donPairsToUpdate: filtering out DON pair due to family mismatch", "donA.ID", donA.ID, "donB.ID", donB.ID, "donA.Families", donA.Families, "donB.Families", donB.Families)
					continue
				}
				donPairs = append(donPairs, pairAB)
			}
		}
	}
	if isBootstrap {
		// Add self-pairs [A,A] for all DONs to make sure that isolated DONs can still discover their own members and run OCR.
		// This is only useful for environments without don2don connectivity (e.g. single-DON Local CRE) or temporary
		// isolated DONs (e.g. first DON in a new DON family).
		for _, id := range allDONIds {
			don := localRegistry.IDsToDONs[id]
			donPairs = append(donPairs, p2ptypes.DonPair{don.DON, don.DON})
		}
	}
	return donPairs
}

func (w *launcher) OnNewRegistry(ctx context.Context, metadataRegistry *registry.RegistryMetadata) (err error) {
	if !w.IfNotStopped(func() {
		w.reconcileMu.Lock()
		defer w.reconcileMu.Unlock()
		w.lastRegistry = metadataRegistry
		err = w.onNewRegistry(ctx, metadataRegistry)
	}) {
		return errors.New("service has been stopped")
	}
	return err
}

func (w *launcher) onNewRegistry(ctx context.Context, metadataRegistry *registry.RegistryMetadata) error {
	w.lggr.Debug("CapabilitiesLauncher triggered...")
	w.registry.SetRegistryMetadata(metadataRegistry)
	// One offchain snapshot for the whole pass.
	offchainReg := w.loadOffchainRegistry()

	allDONIDs := w.allDONs(metadataRegistry)
	w.lggr.Debugw("All DONs in the local registry", "allDONIDs", allDONIDs)

	// Let's start by identifying public DONs
	publicDONs := w.publicDONs(allDONIDs, metadataRegistry)

	// Next, we need to split the DONs into the following:
	// - workflow DONs the current node is a part of.
	// These will need remote shims to all remote capabilities on other DONs.
	//
	// We'll also construct a set to record what DONs the current node is a part of,
	// regardless of any modifiers (public/acceptsWorkflows etc).
	myWorkflowDONs := []registry.DON{}
	remoteWorkflowDONs := []registry.DON{}
	myDONs := map[uint32]bool{}
	myDONFamiliesSet := map[string]bool{}
	for _, id := range allDONIDs {
		d := metadataRegistry.IDsToDONs[id]
		for _, peerID := range d.Members {
			if peerID == w.myPeerID {
				myDONs[d.ID] = true
				for _, family := range d.Families {
					myDONFamiliesSet[family] = true
				}
			}
		}

		if d.AcceptsWorkflows {
			if myDONs[d.ID] {
				myWorkflowDONs = append(myWorkflowDONs, d)
			} else {
				remoteWorkflowDONs = append(remoteWorkflowDONs, d)
			}
		}
	}
	myDONFamilies := make([]string, 0, len(myDONFamiliesSet))
	for family := range myDONFamiliesSet {
		myDONFamilies = append(myDONFamilies, family)
	}
	w.lggr.Debugw("Found my DON families", "count", len(myDONFamilies))
	w.lggr.Tracew("My DON families", "myDONFamilies", myDONFamilies)
	w.lggr.Debugw("Found my workflow DONs", "count", len(myWorkflowDONs))
	w.lggr.Tracew("My workflow DONs", "myWorkflowDONs", myWorkflowDONs)
	w.lggr.Debugw("Found all remote workflow DONs", "count", len(remoteWorkflowDONs))
	w.lggr.Tracew("All remote workflow DONs", "remoteWorkflowDONs", remoteWorkflowDONs)

	// Capability DONs (with IsPublic = true) the current node is a part of.
	// These need server-side shims to expose my own capabilities externally.
	myCapabilityDONs := []registry.DON{}
	remoteCapabilityDONs := []registry.DON{}
	for _, d := range publicDONs {
		if len(d.CapabilityConfigurations) > 0 {
			if myDONs[d.ID] {
				myCapabilityDONs = append(myCapabilityDONs, d)
			} else {
				remoteCapabilityDONs = append(remoteCapabilityDONs, d)
			}
		}
	}
	w.lggr.Debugw("Found my capability DONs", "count", len(myCapabilityDONs))
	w.lggr.Tracew("My capability DONs", "myCapabilityDONs", myCapabilityDONs)
	w.lggr.Debugw("Found all remote capability DONs", "count", len(remoteCapabilityDONs))
	w.lggr.Tracew("All remote capability DONs", "remoteCapabilityDONs", remoteCapabilityDONs)

	if len(myDONFamilies) > 0 {
		remoteWorkflowDONs = filterDONsByFamilies(remoteWorkflowDONs, myDONFamilies)
		remoteCapabilityDONs = filterDONsByFamilies(remoteCapabilityDONs, myDONFamilies)
		w.lggr.Debugw("Filtered remote workflow DONs to my families", "count", len(remoteWorkflowDONs))
		w.lggr.Tracew("Filtered remote workflow DONs to my families", "remoteWorkflowDONs", remoteWorkflowDONs)
		w.lggr.Debugw("Filtered remote capability DONs to my families", "count", len(remoteCapabilityDONs))
		w.lggr.Tracew("Filtered remote capability DONs to my families", "remoteCapabilityDONs", remoteCapabilityDONs)
	} else {
		w.lggr.Warn("My node doesn't belong to any DON families. No filtering will be applied.")
	}

	belongsToAWorkflowDON := len(myWorkflowDONs) > 0
	belongsToACapabilityDON := len(myCapabilityDONs) > 0

	// Prune shims for capabilities/methods/DONs that are no longer wanted, before the create/update
	// loops below run. This must happen first: if a capability moved to a different DON ID, its old
	// CombinedClient must be removed from the registry before the replacement is added under the new
	// DON ID (registry.Add errors if an entry for the same capability ID is still present).
	var wantedClientDONs, wantedServerDONs []registry.DON
	if belongsToAWorkflowDON {
		wantedClientDONs = remoteCapabilityDONs
	}
	if belongsToACapabilityDON {
		wantedServerDONs = myCapabilityDONs
	}

	// Build the offchain method_configs snapshot from the same offchainReg loaded above, so
	// pruning and the client/server shim wiring all see the same payload. Gate on only.
	var offchainMC *offchainMethodConfigs
	if w.useOffchainRegistry && offchainReg != nil {
		allDONs := make([]registry.DON, 0, len(allDONIDs))
		for _, id := range allDONIDs {
			allDONs = append(allDONs, metadataRegistry.IDsToDONs[id])
		}
		offchainMC = newOffchainMethodConfigs(offchainReg, allDONs)
	}
	w.pruneStaleShims(ctx, computeWantedShimKeys(wantedClientDONs, wantedServerDONs, offchainMC))

	// Reconcile local capabilities: start/stop/restart capabilities based on registry state.
	if w.localCapMgr != nil {
		myDONs := make([]registry.DON, 0, len(myCapabilityDONs)+len(myWorkflowDONs))
		myDONs = append(myDONs, myCapabilityDONs...)
		myDONs = append(myDONs, myWorkflowDONs...)
		if err := w.localCapMgr.Reconcile(ctx, myDONs, offchainReg); err != nil {
			w.lggr.Errorw("Failed to reconcile local capabilities", "error", err)
		}
	}

	if belongsToAWorkflowDON {
		myDON := myWorkflowDONs[0]

		// NOTE: this is enforced on-chain and so should never happen.
		if len(myWorkflowDONs) > 1 {
			return errors.New("invariant violation: node is part of more than one workflowDON")
		}

		w.lggr.Debug("Notifying DON set...")
		w.workflowDonNotifier.NotifyDonSet(myDON.DON)

		w.warnOnDuplicateInFamilyCapabilities(ctx, remoteCapabilityDONs)
		for _, rcd := range remoteCapabilityDONs {
			w.addRemoteCapabilities(ctx, myDON, rcd, metadataRegistry, offchainMC)
		}
	}

	if belongsToACapabilityDON {
		for _, myDON := range myCapabilityDONs {
			w.serveCapabilities(ctx, w.myPeerID, myDON, remoteWorkflowDONs, offchainMC, metadataRegistry)
		}
	}

	w.lggr.Debugw("My shard config",
		"shardingEnabled", w.shardingEnabled,
		"shardIndex", w.shardIndex,
	)

	// Lastly, we identify peers to connect to, based on their DONs functions
	w.lggr.Debug("Updating peer connections")
	donPairs := w.donPairsToUpdate(w.myPeerID, metadataRegistry)
	if err := w.don2donSharedPeer.UpdateConnectionsByDONs(ctx, donPairs, w.p2pStreamConfig); err != nil {
		return fmt.Errorf("failed to update peer connections: %w", err)
	}
	w.metrics.incrementCompletedUpdates(ctx)
	return nil
}

func filterDONsByFamilies(donList []registry.DON, myDONFamilies []string) []registry.DON {
	filteredDONs := []registry.DON{}
	for _, d := range donList {
		if donFamiliesOverlap(d.Families, myDONFamilies) {
			filteredDONs = append(filteredDONs, d)
		}
	}
	return filteredDONs
}

func (w *launcher) warnOnDuplicateInFamilyCapabilities(ctx context.Context, remoteCapabilityDONs []registry.DON) {
	donIDsByCapability := map[string][]uint32{}
	for _, d := range remoteCapabilityDONs {
		for capID := range d.CapabilityConfigurations {
			donIDsByCapability[capID] = append(donIDsByCapability[capID], d.ID)
		}
	}
	for capID, donIDs := range donIDsByCapability {
		if len(donIDs) > 1 {
			slices.Sort(donIDs)
			w.lggr.Warnw("multiple in-family capability DONs host the same capability; only the lowest DON ID will be routed to, check DON family configuration",
				"capabilityID", capID, "donIDs", donIDs)
		}
		w.metrics.recordCapabilityHostingDONs(ctx, capID, int64(len(donIDs)))
	}
}

func donFamiliesOverlap(donA, donB []string) bool {
	if len(donA) == 0 && len(donB) == 0 {
		return true // legacy setting with empty families - ignore filtering
	}
	for _, family := range donA {
		if slices.Contains(donB, family) {
			return true
		}
	}
	return false
}

// addRemoteCapabilities adds remote capabilities from a remote DON to the local node,
// allowing the local node to use these capabilities in its workflows.
// it is best effort to ensure that valid capabilities are added even if some fail
func (w *launcher) addRemoteCapabilities(ctx context.Context, myDON, remoteDON registry.DON, localRegistry *registry.RegistryMetadata, offchainMC *offchainMethodConfigs) {
	for cid, c := range remoteDON.CapabilityConfigurations {
		// Prefer capabilities hosted by my own DON over remote ones, so a duplicate remote shim can
		// never replace or collide with the local capability.
		if _, isLocal := myDON.CapabilityConfigurations[cid]; isLocal {
			w.lggr.Warnw("skipping remote capability hosted locally by my DON", "myDON", myDON, "remoteDON", remoteDON, "capabilityID", cid)
			w.metrics.recordRemoteCapabilityAdded(ctx, cid, remoteDON.Name, resultSkipped)
			continue
		}
		capabilityConfig, err := offchainMC.configuration(cid, remoteDON, c)
		if err != nil {
			w.lggr.Errorw("could not unmarshal capability config", "myDON", myDON, "remoteDON", remoteDON, "capabilityID", cid, "error", err)
			w.metrics.recordRemoteCapabilityAdded(ctx, cid, remoteDON.Name, resultFailure)
			continue
		}
		if capabilityConfig.LocalOnly {
			w.lggr.Debugw("skipping local-only capability", "myDONName", myDON.Name, "remoteDONName", remoteDON.Name, "capabilityID", cid)
			w.metrics.recordRemoteCapabilityAdded(ctx, cid, remoteDON.Name, resultSkipped)
			continue
		}
		methodConfig := capabilityConfig.CapabilityMethodConfig
		if methodConfig == nil {
			w.lggr.Errorw("capability method config is nil", "myDON", myDON, "remoteDON", remoteDON, "capabilityID", cid)
			w.metrics.recordRemoteCapabilityAdded(ctx, cid, remoteDON.Name, resultFailure)
			continue
		}
		capability, ok := localRegistry.IDsToCapabilities[cid]
		if !ok {
			w.lggr.Errorw("could not find capability in local registry", "myDON", myDON, "remoteDON", remoteDON, "capabilityID", cid)
			w.metrics.recordRemoteCapabilityAdded(ctx, cid, remoteDON.Name, resultFailure)
			continue
		}

		err = w.addRemoteCapabilityV2(ctx, capability.ID, methodConfig, myDON, remoteDON, localRegistry)
		if err != nil {
			w.lggr.Errorw("failed to add remote capability ", "myDON", myDON, "remoteDON", remoteDON, "capabilityID", cid, "err", err)
			w.metrics.recordRemoteCapabilityAdded(ctx, cid, remoteDON.Name, resultFailure)
			continue
		}
		w.metrics.recordRemoteCapabilityAdded(ctx, cid, remoteDON.Name, resultSuccess)
	}
}

// serveCapabilities exposes capabilities that are available on this node, as part of the given DON.
// It is best effort, ensuring that valid capabilities are exposed even if some fail
func (w *launcher) serveCapabilities(ctx context.Context, myPeerID p2ptypes.PeerID, don registry.DON, remoteWorkflowDONs []registry.DON, offchainMC *offchainMethodConfigs,
	metadataRegistry *registry.RegistryMetadata) {
	idsToDONs := map[uint32]capabilities.DON{}
	workflowDONSigners := map[uint32][]ocrtypes.OnchainPublicKey{}
	for _, d := range remoteWorkflowDONs {
		idsToDONs[d.ID] = d.DON
		signers, err := consensusSignersFor(d, metadataRegistry)
		if err != nil {
			w.lggr.Warnw("failed to get consensus signers for workflow DON, its report signatures will not be verified", "workflowDON", d.ID, "error", err)
			continue
		}
		workflowDONSigners[d.ID] = signers
	}

	var served []string
	for cid, c := range don.CapabilityConfigurations {
		capabilityConfig, err := offchainMC.configuration(cid, don, c)
		if err != nil {
			w.lggr.Errorw("could not unmarshal capability config", "localDON", don, "capabilityID", cid, "error", err)
			w.metrics.recordLocalCapabilityExposed(ctx, cid, resultFailure)
			continue
		}
		if capabilityConfig.LocalOnly {
			w.lggr.Debugw("skipping local-only capability", "localDON", don, "capabilityID", cid)
			w.metrics.recordLocalCapabilityExposed(ctx, cid, resultSkipped)
			continue
		}
		methodConfig := capabilityConfig.CapabilityMethodConfig
		if methodConfig == nil {
			w.lggr.Errorw("capability method config is nil", "localDON", don, "capabilityID", cid, "error", err)
			w.metrics.recordLocalCapabilityExposed(ctx, cid, resultFailure)
			continue
		}

		err = w.serveCapabilityV2(ctx, cid, methodConfig, myPeerID, don, idsToDONs, workflowDONSigners)
		if err != nil {
			w.lggr.Errorw("failed to serve capability", "myPeerID", myPeerID, "localDON", don, "capabilityID", cid, "err", err)
			w.metrics.recordLocalCapabilityExposed(ctx, cid, resultFailure)
			continue
		}
		served = append(served, cid)
	}
	w.recordServedCapabilities(ctx, served)
}

const (
	// capabilityProbeTimeout bounds the liveness call to one capability.
	capabilityProbeTimeout = 2 * time.Second
	// capabilityUnansweredGrace is how long a capability may fail the liveness call before it counts as not exposed.
	// It rides out a plugin relaunch and a single slow reply.
	capabilityUnansweredGrace = 15 * time.Second
)

// capabilityProbe is the state of the liveness calls to one served capability.
type capabilityProbe struct {
	// startedAt is when the call in flight started. It is zero when no call is in flight.
	startedAt time.Time
	// failingSince is when the capability first failed to answer. It is zero while it answers.
	failingSince time.Time
	// lastErr is the error of the last call that failed.
	lastErr error
}

// exposedResult returns the exposed result of the capability at now. The capability counts as not
// exposed when it has failed to answer, or has kept one call waiting, for [capabilityUnansweredGrace].
func (p *capabilityProbe) exposedResult(now time.Time) string {
	if !p.failingSince.IsZero() && now.Sub(p.failingSince) >= capabilityUnansweredGrace {
		return resultFailure
	}
	if !p.startedAt.IsZero() && now.Sub(p.startedAt) >= capabilityUnansweredGrace {
		return resultFailure
	}
	return resultSuccess
}

// recordServedCapabilities reports the capabilities that were served without error.
// A capability counts as exposed only while its registry entry still answers.
//
// The liveness calls run in the background, and a sync reports what the earlier calls found.
// A sync never waits for a capability: a call into a hung plugin can wait behind other calls
// on that capability, whatever its timeout is.
func (w *launcher) recordServedCapabilities(ctx context.Context, served []string) {
	now := time.Now()
	for _, cid := range served {
		result, lastErr := w.checkProbe(cid, now)
		if result == resultFailure {
			w.lggr.Errorw("capability does not answer, it is not exposed", "capabilityID", cid, "err", lastErr)
		}
		w.metrics.recordLocalCapabilityExposed(ctx, cid, result)
	}
}

// checkProbe returns the exposed result of the capability at now, and starts a liveness call
// unless one is in flight.
func (w *launcher) checkProbe(capID string, now time.Time) (string, error) {
	w.probeMu.Lock()
	defer w.probeMu.Unlock()
	if w.probes == nil {
		w.probes = map[string]*capabilityProbe{}
	}
	p, ok := w.probes[capID]
	if !ok {
		p = &capabilityProbe{}
		w.probes[capID] = p
	}
	result := p.exposedResult(now)
	if p.startedAt.IsZero() {
		p.startedAt = now
		w.wg.Go(func() { w.runProbe(capID, p) })
	}
	return result, p.lastErr
}

// runProbe makes one liveness call and stores its outcome.
func (w *launcher) runProbe(capID string, p *capabilityProbe) {
	ctx, cancel := w.stopCh.CtxWithTimeout(capabilityProbeTimeout)
	defer cancel()
	err := w.probeCapability(ctx, capID)

	w.probeMu.Lock()
	defer w.probeMu.Unlock()
	if err == nil {
		p.failingSince, p.lastErr = time.Time{}, nil
	} else {
		if p.failingSince.IsZero() {
			p.failingSince = p.startedAt
		}
		p.lastErr = err
	}
	p.startedAt = time.Time{}
}

// probeCapability asks the registry entry for its info. For a capability served by a LOOP plugin
// this is a call into the plugin process, so it fails when the plugin is down, relaunching or hung.
func (w *launcher) probeCapability(ctx context.Context, capID string) error {
	c, err := w.registry.Get(ctx, capID)
	if err != nil {
		return err
	}
	_, err = c.Info(ctx)
	return err
}

func signersFor(don registry.DON, localRegistry *registry.RegistryMetadata) ([][]byte, error) {
	s := [][]byte{}
	for _, nodeID := range don.Members {
		node, ok := localRegistry.IDsToNodes[nodeID]
		if !ok {
			return nil, fmt.Errorf("could not find node for id %s", nodeID)
		}

		// NOTE: the capability registry stores signers as [32]byte,
		// but we only need the first [20], as the rest is padded.
		s = append(s, node.Signer[0:20])
	}

	return s, nil
}

// consensusSignersFor returns the signers of the OCR3 config of the consensus capability running
// on the given workflow DON, ordered by oracle index. A workflow DON is expected to run a single
// consensus capability.
// The name must match exactly. Other OCR capabilities such as consensus-queue share the prefix
// but don't sign reports.
func consensusSignersFor(don registry.DON, localRegistry *registry.RegistryMetadata) ([]ocrtypes.OnchainPublicKey, error) {
	var signers []ocrtypes.OnchainPublicKey
	var found []string
	for capID, capConfig := range don.CapabilityConfigurations {
		c, ok := localRegistry.IDsToCapabilities[capID]
		if !ok {
			continue
		}
		if name, _, _ := strings.Cut(c.ID, "@"); name != "consensus" {
			continue
		}

		cfg := &capabilitiespb.CapabilityConfig{}
		if err := proto.Unmarshal(capConfig.Config, cfg); err != nil {
			return nil, fmt.Errorf("failed to unmarshal config of capability %s: %w", capID, err)
		}
		ocrConfig, ok := cfg.Ocr3Configs[capabilitiespb.OCR3ConfigDefaultKey]
		if !ok || ocrConfig == nil {
			continue
		}
		found = append(found, capID)
		signers = make([]ocrtypes.OnchainPublicKey, len(ocrConfig.Signers))
		for i, s := range ocrConfig.Signers {
			signers[i] = s
		}
	}

	switch len(found) {
	case 0:
		return nil, errors.New("no consensus capability with an OCR3 config found")
	case 1:
		return signers, nil
	default:
		slices.Sort(found)
		return nil, fmt.Errorf("multiple consensus capabilities with an OCR3 config found: %v", found)
	}
}

// Add a V2 capability with multiple methods, using CombinedClient.
func (w *launcher) addRemoteCapabilityV2(ctx context.Context, capID string, methodConfig map[string]capabilities.CapabilityMethodConfig, myDON, remoteDON registry.DON, metadataRegistry *registry.RegistryMetadata) error {
	info, err := capabilities.NewRemoteCapabilityInfo(
		capID,
		capabilities.CapabilityTypeCombined,
		"Remote Capability for "+capID,
		&remoteDON.DON,
	)
	if err != nil {
		return fmt.Errorf("failed to create remote capability info: %w", err)
	}

	cc, isNewCC := w.getCombinedClient(info)
	for method, config := range methodConfig {
		if config.RemoteTriggerConfig == nil && config.RemoteExecutableConfig == nil {
			// TODO CRE-1021 metrics
			w.lggr.Errorw("no remote config found", "method", method, "capID", capID)
			continue
		}

		key := shimID{capID: capID, donID: remoteDON.ID, method: method}
		if config.RemoteTriggerConfig != nil { // trigger
			sub, alreadyExists := w.cachedShims.triggerSubscribers[key]
			if !alreadyExists {
				sub = remote.NewTriggerSubscriber(capID, method, w.dispatcher, w.propagateOrgIDGate, w.lggr)
				cc.SetTriggerSubscriber(method, sub)
				// add to cachedShims later, only after startNewShim succeeds
			}
			// TODO(CRE-590): add support for SignedReportAggregator (needed by LLO Streams Trigger V2)
			agg := aggregation.NewDefaultModeAggregator(config.RemoteTriggerConfig.MinResponsesToAggregate)
			if errCfg := sub.SetConfig(config.RemoteTriggerConfig, info, myDON.ID, remoteDON.DON, agg); errCfg != nil {
				return fmt.Errorf("failed to set trigger config: %w", errCfg)
			}

			if !alreadyExists {
				if err2 := w.startNewShim(ctx, sub.(remotetypes.ReceiverService), capID, remoteDON.ID, method); err2 != nil {
					// TODO CRE-1021 metrics
					w.lggr.Errorw("failed to start receiver", "capID", capID, "method", method, "error", err2)
					continue
				}
				w.cachedShims.triggerSubscribers[key] = sub
				w.lggr.Infow("added new remote trigger subscriber", "capID", capID, "method", method)
			}
		} else { // executable
			client, alreadyExists := w.cachedShims.executableClients[key]
			if !alreadyExists {
				client = executable.NewClient(info.ID, method, w.dispatcher, w.lggr, w.executableClientOpts(capID, method)...)
				cc.SetExecutableClient(method, client)
				// add to cachedShims later, only after startNewShim succeeds
			}
			// Update existing client config
			signers, err := signersFor(remoteDON, metadataRegistry)
			if err != nil {
				return fmt.Errorf("failed to get signers for executable client: %w", err)
			}
			err = client.SetConfig(info, myDON.DON, config.RemoteExecutableConfig.RequestTimeout, signers, config.RemoteExecutableConfig.MinResponsesToAggregate)
			if err != nil {
				w.lggr.Errorw("failed to update client config", "capID", capID, "method", method, "error", err)
				continue
			}

			if !alreadyExists {
				if err2 := w.startNewShim(ctx, client.(remotetypes.ReceiverService), capID, remoteDON.ID, method); err2 != nil {
					// TODO CRE-1021 metrics
					w.lggr.Errorw("failed to start receiver", "capID", capID, "method", method, "error", err2)
					continue
				}
				w.cachedShims.executableClients[key] = client
				w.lggr.Infow("added new remote executable client", "capID", capID, "method", method)
			}
		}
	}

	if isNewCC { // add new CombinedClient to registry, only after all methods are configured
		if err2 := w.registry.Add(ctx, cc); err2 != nil {
			return fmt.Errorf("failed to add CombinedClient for capability %s to registry: %w", capID, err2)
		}
	}
	return nil
}

// Vault direct GetSecrets responses carry a different share from each node, so
// they can't use the identical-response quorum.
func (w *launcher) executableClientOpts(capID, method string) []executable.ClientOption {
	var opts []executable.ClientOption
	// NewAggregatorFactory checks if the request has GetSecretsDirectly set so the new aggregator
	// is behind a feature flag
	if capID == vaultcommon.CapabilityID && method == vaulttypes.MethodSecretsGet {
		opts = append(opts, executable.WithAggregatorFactory(directread.NewAggregatorFactory(w.vaultShareSizeLimit)))
	}
	return opts
}

func (w *launcher) startNewShim(ctx context.Context, receiver remotetypes.ReceiverService, capID string, donID uint32, method string) error {
	w.lggr.Debugw("Starting new remote shim for capability method", "id", capID, "method", method, "donID", donID)
	if err := receiver.Start(ctx); err != nil {
		return fmt.Errorf("failed to start receiver for capability %s, method %s: %w", capID, method, err)
	}
	if err := w.dispatcher.SetReceiverForMethod(capID, donID, method, receiver); err != nil {
		_ = receiver.Close()
		return fmt.Errorf("failed to register receiver for capability %s, method %s: %w", capID, method, err)
	}
	w.lggr.Debugw("New remote shim started successfully for capability method", "id", capID, "method", method, "donID", donID)
	w.muSubServices.Lock()
	defer w.muSubServices.Unlock()
	w.subServices = append(w.subServices, receiver)
	return nil
}

func (w *launcher) serveCapabilityV2(ctx context.Context, capID string, methodConfig map[string]capabilities.CapabilityMethodConfig, myPeerID p2ptypes.PeerID, myDON registry.DON, idsToDONs map[uint32]capabilities.DON, workflowDONSigners map[uint32][]ocrtypes.OnchainPublicKey) error {
	info, err := capabilities.NewRemoteCapabilityInfo(
		capID,
		capabilities.CapabilityTypeCombined,
		"Remote Capability for "+capID,
		&myDON.DON,
	)
	if err != nil {
		return fmt.Errorf("failed to create remote capability info: %w", err)
	}
	underlying, err := w.registry.Get(ctx, capID)
	if err != nil {
		return fmt.Errorf("failed to get capability %s from registry: %w", capID, err)
	}
	for method, config := range methodConfig {
		if config.RemoteTriggerConfig == nil && config.RemoteExecutableConfig == nil {
			// Invalid entries are rejected at ingestion; skip defensively.
			continue
		}
		if config.RemoteTriggerConfig != nil { // trigger
			underlyingTriggerCapability, ok := underlying.(capabilities.TriggerCapability)
			if !ok {
				return fmt.Errorf("capability %s does not implement TriggerCapability", capID)
			}
			key := shimID{capID: capID, donID: myDON.ID, method: method}
			publisher, alreadyExists := w.cachedShims.triggerPublishers[key]
			if !alreadyExists {
				publisher = remote.NewTriggerPublisher(
					capID,
					method,
					w.dispatcher,
					w.lggr,
				)
				// add to cachedShims later, only after startNewShim succeeds
			}
			gated := gatedTriggerCapability{TriggerCapability: underlyingTriggerCapability, capID: capID, launcher: w}
			if errCfg := publisher.SetConfig(config.RemoteTriggerConfig, gated, myDON.DON, idsToDONs); errCfg != nil {
				return fmt.Errorf("failed to set config for trigger publisher: %w", errCfg)
			}

			if !alreadyExists {
				if err2 := w.startNewShim(ctx, publisher.(remotetypes.ReceiverService), capID, myDON.ID, method); err2 != nil {
					// TODO CRE-1021 metrics
					w.lggr.Errorw("failed to start receiver", "capID", capID, "method", method, "error", err2)
					continue
				}
				w.cachedShims.triggerPublishers[key] = publisher
				w.lggr.Infow("added new remote trigger publisher", "capID", capID, "method", method)
			}
		} else { // executable
			underlyingExecutableCapability, ok := underlying.(capabilities.ExecutableCapability)
			if !ok {
				return fmt.Errorf("capability %s does not implement ExecutableCapability", capID)
			}

			key := shimID{capID: capID, donID: myDON.ID, method: method}
			server, alreadyExists := w.cachedShims.executableServers[key]
			if !alreadyExists {
				server = executable.NewServer(
					info.ID,
					method,
					myPeerID,
					w.dispatcher,
					w.workflowDONBindingGate,
					w.lggr,
				)
				// add to cachedShims later, only after startNewShim succeeds
			}

			var requestHasher remotetypes.MessageHasher
			var accumulatorFactory remotetypes.RequestAccumulatorFactory
			optInCfg := executable.OptInHasherConfig{IncludeWorkflowTag: w.workflowTagHashFlag}
			switch config.RemoteExecutableConfig.RequestHasherType {
			case capabilities.RequestHasherType_Simple:
				requestHasher = executable.NewSimpleHasher(optInCfg)
			case capabilities.RequestHasherType_WriteReportExcludeSignatures:
				requestHasher = executable.NewWriteReportExcludeSignaturesHasher(optInCfg)
				var aggErr error
				accumulatorFactory, aggErr = executable.NewWriteReportSignatureAggregator(workflowDONSigners, w.lggr)
				if aggErr != nil {
					return fmt.Errorf("failed to create write report signature aggregator: %w", aggErr)
				}
			default:
				requestHasher = executable.NewSimpleHasher(optInCfg)
			}

			err := server.SetConfig(
				config.RemoteExecutableConfig,
				underlyingExecutableCapability,
				info,
				myDON.DON,
				idsToDONs,
				requestHasher,
				accumulatorFactory,
			)
			if err != nil {
				return fmt.Errorf("failed to set server config: %w", err)
			}

			if !alreadyExists {
				if err2 := w.startNewShim(ctx, server.(remotetypes.ReceiverService), capID, myDON.ID, method); err2 != nil {
					// TODO CRE-1021 metrics
					w.lggr.Errorw("failed to start receiver", "capID", capID, "method", method, "error", err2)
					continue
				}
				w.cachedShims.executableServers[key] = server
				w.lggr.Infow("added new remote executable server", "capID", capID, "method", method)
			}
		}
	}
	return nil
}

// retrieve or create a CombinedClient for the given capability
func (w *launcher) getCombinedClient(info capabilities.CapabilityInfo) (remote.CombinedClient, bool) {
	key := shimID{capID: info.ID, donID: info.DON.ID} // empty method name - CombinedClient covers all methods
	cc, exists := w.cachedShims.combinedClients[key]
	if !exists { // create a new combined client and cache it
		cc = remote.NewCombinedClient(info)
		w.cachedShims.combinedClients[key] = cc
		return cc, true
	}
	// DON ID is unchanged (same key), but other DON metadata (members, families, name, IsPublic)
	// may have changed - refresh it so the CombinedClient's Info() doesn't go stale.
	cc.SetInfo(info)
	return cc, false
}

// wantedShimKeys is the set of shim keys expected to exist after a reconcile pass.
type wantedShimKeys struct {
	combinedClients    map[shimID]struct{}
	triggerSubscribers map[shimID]struct{}
	executableClients  map[shimID]struct{}
	triggerPublishers  map[shimID]struct{}
	executableServers  map[shimID]struct{}
}

// computeWantedShimKeys determines every shim key this reconcile pass will create or refresh, so
// pruneStaleShims can remove stale cache entries before the create/update loops in onNewRegistry
// run. It mirrors the filtering addRemoteCapabilities/serveCapabilities apply (unmarshal errors,
// LocalOnly, missing method config) but only collects keys - it never creates or mutates anything.
// Pass nil for remoteCapabilityDONs/myCapabilityDONs when the node doesn't currently belong to a
// workflow/capability DON, matching the gating in onNewRegistry. offchainMC is the same per-pass
// offchain method_configs snapshot the create/update loops use, so the wanted set reflects the
// post-overlay method maps (a method added or changed offchain-only is kept, not pruned).
func computeWantedShimKeys(remoteCapabilityDONs, myCapabilityDONs []registry.DON, offchainMC *offchainMethodConfigs) wantedShimKeys {
	wanted := wantedShimKeys{
		combinedClients:    map[shimID]struct{}{},
		triggerSubscribers: map[shimID]struct{}{},
		executableClients:  map[shimID]struct{}{},
		triggerPublishers:  map[shimID]struct{}{},
		executableServers:  map[shimID]struct{}{},
	}
	for _, remoteDON := range remoteCapabilityDONs {
		for cid, c := range remoteDON.CapabilityConfigurations {
			methodConfig, ok := unmarshalWantedMethodConfig(c, cid, remoteDON, offchainMC)
			if !ok {
				continue
			}
			wanted.combinedClients[shimID{capID: cid, donID: remoteDON.ID}] = struct{}{}
			for method, cfg := range methodConfig {
				key := shimID{capID: cid, donID: remoteDON.ID, method: method}
				switch {
				case cfg.RemoteTriggerConfig != nil:
					wanted.triggerSubscribers[key] = struct{}{}
				case cfg.RemoteExecutableConfig != nil:
					wanted.executableClients[key] = struct{}{}
				}
			}
		}
	}
	for _, myDON := range myCapabilityDONs {
		for cid, c := range myDON.CapabilityConfigurations {
			methodConfig, ok := unmarshalWantedMethodConfig(c, cid, myDON, offchainMC)
			if !ok {
				continue
			}
			for method, cfg := range methodConfig {
				key := shimID{capID: cid, donID: myDON.ID, method: method}
				switch {
				case cfg.RemoteTriggerConfig != nil:
					wanted.triggerPublishers[key] = struct{}{}
				case cfg.RemoteExecutableConfig != nil:
					wanted.executableServers[key] = struct{}{}
				}
			}
		}
	}
	return wanted
}

func unmarshalWantedMethodConfig(c registry.CapabilityConfiguration, cid string, don registry.DON, offchainMC *offchainMethodConfigs) (map[string]capabilities.CapabilityMethodConfig, bool) {
	capabilityConfig, err := offchainMC.configuration(cid, don, c)
	if err != nil || capabilityConfig.LocalOnly || capabilityConfig.CapabilityMethodConfig == nil {
		return nil, false
	}
	return capabilityConfig.CapabilityMethodConfig, true
}

// pruneStaleShims tears down cached shims that are no longer in the wanted set: capabilities or
// methods removed from a DON's config, DONs that disappeared from the registry, or capabilities
// that moved to a different DON ID. It must run before the create/update loops in onNewRegistry -
// see computeWantedShimKeys.
func (w *launcher) pruneStaleShims(ctx context.Context, wanted wantedShimKeys) {
	for key := range w.cachedShims.combinedClients {
		if _, ok := wanted.combinedClients[key]; ok {
			continue
		}
		if err := w.registry.Remove(ctx, key.capID); err != nil {
			w.lggr.Errorw("failed to remove stale combined client from registry", "capabilityID", key.capID, "donID", key.donID, "error", err)
		}
		delete(w.cachedShims.combinedClients, key)
	}

	for key, sub := range w.cachedShims.triggerSubscribers {
		if _, ok := wanted.triggerSubscribers[key]; ok {
			continue
		}
		if cc := w.cachedShims.combinedClients[shimID{capID: key.capID, donID: key.donID}]; cc != nil {
			cc.SetTriggerSubscriber(key.method, nil)
		}
		w.closeStaleShim(key, sub)
		delete(w.cachedShims.triggerSubscribers, key)
	}
	for key, client := range w.cachedShims.executableClients {
		if _, ok := wanted.executableClients[key]; ok {
			continue
		}
		if cc := w.cachedShims.combinedClients[shimID{capID: key.capID, donID: key.donID}]; cc != nil {
			cc.SetExecutableClient(key.method, nil)
		}
		w.closeStaleShim(key, client)
		delete(w.cachedShims.executableClients, key)
	}
	for key, pub := range w.cachedShims.triggerPublishers {
		if _, ok := wanted.triggerPublishers[key]; ok {
			continue
		}
		w.closeStaleShim(key, pub)
		delete(w.cachedShims.triggerPublishers, key)
	}
	for key, server := range w.cachedShims.executableServers {
		if _, ok := wanted.executableServers[key]; ok {
			continue
		}
		w.closeStaleShim(key, server)
		delete(w.cachedShims.executableServers, key)
	}
}

// closeStaleShim deregisters a pruned shim from the dispatcher and closes it, removing it from
// w.subServices so the launcher's own Close() doesn't close it a second time. Trigger publishers
// are closed asynchronously, together with unregistering their triggers.
func (w *launcher) closeStaleShim(key shimID, shim any) {
	w.dispatcher.RemoveReceiverForMethod(key.capID, key.donID, key.method)
	switch s := shim.(type) {
	case remote.TriggerPublisher:
		w.closeTriggerPublisherAsync(key, s)
	case interface{ Close() error }:
		if err := s.Close(); err != nil {
			w.lggr.Errorw("failed to close stale shim", "capabilityID", key.capID, "donID", key.donID, "method", key.method, "error", err)
		}
	}

	w.muSubServices.Lock()
	defer w.muSubServices.Unlock()
	for i, s := range w.subServices {
		if any(s) == shim {
			w.subServices = slices.Delete(w.subServices, i, i+1)
			break
		}
	}
}
