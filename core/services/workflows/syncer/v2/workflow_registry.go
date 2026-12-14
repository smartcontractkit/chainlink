package v2

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	nodeauthjwt "github.com/smartcontractkit/chainlink-common/pkg/nodeauth/jwt"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	"github.com/smartcontractkit/chainlink-common/pkg/settings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink-common/pkg/types"
	"github.com/smartcontractkit/chainlink-common/pkg/types/query/primitives"
	"github.com/smartcontractkit/chainlink-evm/gethwrappers/workflow/generated/workflow_registry_wrapper_v2"
	"github.com/smartcontractkit/chainlink-evm/pkg/config"
	ringpb "github.com/smartcontractkit/chainlink-protos/ring/go"
	eventsv2 "github.com/smartcontractkit/chainlink-protos/workflows/go/v2"
	"github.com/smartcontractkit/chainlink/v2/core/services/job"
	"github.com/smartcontractkit/chainlink/v2/core/services/shardorchestrator"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/shardownership"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/syncer/versioning"
	wftypes "github.com/smartcontractkit/chainlink/v2/core/services/workflows/types"
)

const name = "WorkflowRegistrySyncer"

var (
	defaultTickInterval          = 12 * time.Second
	defaultRetryInterval         = 12 * time.Second
	defaultMaxRetryInterval      = 5 * time.Minute
	defaultMaxConcurrency        = 12
	defaultMaxActivationRetries  = 100
	WorkflowRegistryContractName = "WorkflowRegistry"

	GetWorkflowsByDONMethodName                   = "getWorkflowListByDON"
	GetActiveAllowlistedRequestsReverseMethodName = "getActiveAllowlistedRequestsReverse"
	TotalAllowlistedRequestsMethodName            = "totalAllowlistedRequests"

	defaultTickIntervalForAllowlistedRequests = 5 * time.Second

	// MaxResultsPerQuery defines the maximum number of results that can be queried in a single request.
	// getWorkflowListByDON costs roughly 50k gas per returned workflow, so the page size must keep a
	// single eth_call well under the RPC node's gas cap (commonly 16,777,216). At 1,000 the call needs
	// >30M gas once ~600 workflows are indexed and is rejected outright; 250 keeps a page around 12.5M.
	MaxResultsPerQuery = int64(250)
)

// WorkflowRegistrySyncer is the public interface of the package.
type WorkflowRegistrySyncer interface {
	services.Service

	// GetAllowlistedRequests returns the latest list of allowlisted requests. This list is fetched periodically
	// from the workflow registry contract.
	GetAllowlistedRequests(ctx context.Context) []workflow_registry_wrapper_v2.WorkflowRegistryOwnerAllowlistedRequest
}

// workflowRegistry is the implementation of the WorkflowRegistrySyncer interface.
type workflowRegistry struct {
	services.StateMachine

	// close stopCh to stop the workflowRegistry.
	stopCh services.StopChan

	// all goroutines are waited on with wg.
	wg sync.WaitGroup

	// ticker is the interval at which the workflowRegistry will
	// poll the contract for events, and poll the contract for the latest workflow metadata.
	ticker <-chan time.Time

	lggr                    logger.Logger
	workflowRegistryAddress string
	chainSelector           string

	// lastSeenAllowlistedRequestsCount tracks the last seen allowlisted requests count to avoid fetching the same allowlisted requests multiple times.
	// This value is stored in memory and not persisted to the database.
	lastSeenAllowlistedRequestsCount *big.Int
	allowListedRequests              []workflow_registry_wrapper_v2.WorkflowRegistryOwnerAllowlistedRequest
	allowListedMu                    sync.RWMutex

	contractReaderFn versioning.ContractReaderFactory

	// contractReader is used exclusively for fetching allowlisted requests from the WorkflowRegistry
	// contract. This data is consumed by Vault DON nodes to authorize incoming vault requests.
	// Workflow metadata is fetched separately via workflowSources (see below).
	contractReader types.ContractReader

	// workflowSources holds workflow metadata sources (contract, file, gRPC).
	workflowSources []WorkflowMetadataSource

	config Config

	handler evtHandler

	workflowDonNotifier donNotifier

	metrics *metrics

	engineRegistry *EngineRegistry

	retryInterval        time.Duration
	maxRetryInterval     time.Duration
	maxActivationRetries int
	maxConcurrency       int
	clock                clockwork.Clock
	startedAt            time.Time
	syncTickInterval     time.Duration

	hooks Hooks

	shardOrchestratorClient shardorchestrator.ClientInterface
	shardRoutingSteady      shardRoutingSteadyObserver
	shardResolver           shardownership.ShardResolver

	// myDonID is the DON ID of the shard this syncer belongs to.
	// Set from don.ID after WaitForDon resolves. Used to filter workflows.
	myDonID              uint32
	shardingEnabled      bool
	shardingFailoverGate limits.GateLimiter

	centralizedOwnerVerificationEnabled limits.GateLimiter
	settingsGetter                      settings.Getter
}

type shardRoutingSteadyObserver interface {
	ObserveRoutingSteady(steady bool)
	Invalidate()
}

type Hooks struct {
	OnStartFailure func(error)
}

type evtHandler interface {
	io.Closer
	Start(context.Context) error

	Handle(ctx context.Context, event Event) error
	EmitActivationAbandoned(ctx context.Context, event Event, reason eventsv2.ActivationAbandonReason, activationErr error, retryCount int32) error
	ListWorkflowSpecs(ctx context.Context) ([]*job.WorkflowSpec, error)
	SetWorkflowDon(don capabilities.DON)
}

type donNotifier interface {
	WaitForDon(ctx context.Context) (capabilities.DON, error)
}

// WithTicker allows external callers to provide a ticker to the workflowRegistry.  This is useful
// for overriding the default tick interval.
func WithTicker(ticker <-chan time.Time) func(*workflowRegistry) {
	return func(wr *workflowRegistry) {
		wr.ticker = ticker
	}
}

func WithRetryInterval(retryInterval time.Duration) func(*workflowRegistry) {
	return func(wr *workflowRegistry) {
		wr.retryInterval = retryInterval
	}
}

// WithSyncTickInterval overrides the default 12s reconciliation/init polling interval.
// Intended for tests where waiting 12s per cycle is unacceptable.
func WithSyncTickInterval(d time.Duration) func(*workflowRegistry) {
	return func(wr *workflowRegistry) {
		if d > 0 {
			wr.syncTickInterval = d
		}
	}
}

func WithMaxConcurrency(maxConcurrency int) func(*workflowRegistry) {
	return func(wr *workflowRegistry) {
		if maxConcurrency > 0 {
			wr.maxConcurrency = maxConcurrency
		}
	}
}

func WithMaxActivationRetries(maxActivationRetries int) func(*workflowRegistry) {
	return func(wr *workflowRegistry) {
		if maxActivationRetries >= 0 {
			wr.maxActivationRetries = maxActivationRetries
		}
	}
}

// AdditionalSourceConfig holds configuration for an additional workflow source.
type AdditionalSourceConfig struct {
	URL          string
	Name         string
	TLSEnabled   bool
	JWTGenerator nodeauthjwt.JWTGenerator
}

// WithCentralizedOwnerVerification configures centralized workflow owner/org verification for GRPC sources.
func WithCentralizedOwnerVerification(gate limits.GateLimiter, getter settings.Getter) Option {
	return func(wr *workflowRegistry) {
		wr.centralizedOwnerVerificationEnabled = gate
		wr.settingsGetter = getter
	}
}

// WithAdditionalSources adds additional workflow sources to the registry.
// Sources are detected by URL scheme:
//   - file:// prefix -> FileWorkflowSource (reads from local JSON file)
//   - Otherwise -> GRPCWorkflowSource (connects to GRPC server)
//
// These sources supplement or replace the primary contract source.
func WithAdditionalSources(sources []AdditionalSourceConfig) Option {
	return func(wr *workflowRegistry) {
		successCount := 0
		failedSources := []string{}

		for _, src := range sources {
			// Detect source type by URL scheme
			if after, ok := strings.CutPrefix(src.URL, "file://"); ok {
				// File source - extract path from file:// URL
				filePath := after
				fileSource, err := NewFileWorkflowSourceWithPath(wr.lggr, src.Name, filePath)
				if err != nil {
					wr.lggr.Errorw("Failed to create file workflow source",
						"name", src.Name,
						"path", filePath,
						"error", err)
					failedSources = append(failedSources, src.Name)
					continue
				}
				wr.workflowSources = append(wr.workflowSources, fileSource)
				successCount++
				wr.lggr.Infow("Added file workflow source",
					"name", src.Name,
					"path", filePath)
			} else {
				// GRPC source (default)
				grpcSource, err := NewGRPCWorkflowSource(wr.lggr, GRPCWorkflowSourceConfig{
					URL:                                 src.URL,
					TLSEnabled:                          src.TLSEnabled,
					Name:                                src.Name,
					JWTGenerator:                        src.JWTGenerator,
					CentralizedOwnerVerificationEnabled: wr.centralizedOwnerVerificationEnabled,
					SettingsGetter:                      wr.settingsGetter,
				})
				if err != nil {
					wr.lggr.Errorw("Failed to create GRPC workflow source",
						"name", src.Name,
						"url", src.URL,
						"error", err)
					failedSources = append(failedSources, src.Name)
					continue
				}
				wr.workflowSources = append(wr.workflowSources, grpcSource)
				successCount++
				wr.lggr.Infow("Added GRPC workflow source",
					"name", src.Name,
					"url", src.URL,
					"tls", src.TLSEnabled)
			}
		}

		// Log summary if any sources failed to initialize
		if len(failedSources) > 0 {
			wr.lggr.Warnw("Some additional sources failed to initialize",
				"expected", len(sources),
				"active", successCount,
				"failed", failedSources)
		}
	}
}

// Option is a functional option for configuring a workflowRegistry.
type Option func(*workflowRegistry)

func WithShardOrchestratorClient(client shardorchestrator.ClientInterface) Option {
	return func(wr *workflowRegistry) {
		wr.shardOrchestratorClient = client
		if wr.shardResolver == nil && client != nil {
			wr.shardResolver = shardownership.NewRingOCRShardResolver(client, wr.lggr)
		}
	}
}

func WithShardEnabled(shardingEnabled bool) Option {
	return func(wr *workflowRegistry) {
		wr.shardingEnabled = shardingEnabled
	}
}

func WithShardFailoverEnabled(gate limits.GateLimiter) Option {
	return func(wr *workflowRegistry) {
		wr.shardingFailoverGate = gate
	}
}

func WithRegistryShardRoutingObserver(signal shardRoutingSteadyObserver) Option {
	return func(wr *workflowRegistry) {
		wr.shardRoutingSteady = signal
	}
}

func WithRegistryShardResolver(resolver shardownership.ShardResolver) Option {
	return func(wr *workflowRegistry) {
		wr.shardResolver = resolver
	}
}

// NewWorkflowRegistry returns a new v2 workflowRegistry.
// The addr parameter is optional - if empty, no contract source will be created,
// enabling pure GRPC-only or file-only workflow deployments.
// The chainSelector parameter identifies the chain where the workflow registry contract is deployed.
func NewWorkflowRegistry(
	lggr logger.Logger,
	contractReaderFn versioning.ContractReaderFactory,
	addr string,
	chainSelector string,
	config Config,
	handler evtHandler,
	workflowDonNotifier donNotifier,
	engineRegistry *EngineRegistry,
	opts ...Option,
) (*workflowRegistry, error) {
	if engineRegistry == nil {
		return nil, errors.New("engine registry must be provided")
	}

	m, err := newMetrics()
	if err != nil {
		return nil, err
	}

	var workflowSources []WorkflowMetadataSource

	// Only add contract source if address is configured
	if addr != "" {
		contractSource := NewContractWorkflowSource(lggr, contractReaderFn, addr, chainSelector)
		workflowSources = append(workflowSources, contractSource)
		lggr.Infow("Added contract workflow source",
			"contractAddress", addr,
			"chainSelector", chainSelector)
	} else {
		lggr.Infow("No contract address configured, skipping contract workflow source")
	}

	wr := &workflowRegistry{
		lggr:                             lggr,
		contractReaderFn:                 contractReaderFn,
		workflowRegistryAddress:          addr,
		chainSelector:                    chainSelector,
		lastSeenAllowlistedRequestsCount: big.NewInt(0),
		config:                           config,
		stopCh:                           make(services.StopChan),
		handler:                          handler,
		workflowDonNotifier:              workflowDonNotifier,
		metrics:                          m,
		engineRegistry:                   engineRegistry,
		retryInterval:                    defaultRetryInterval,
		maxRetryInterval:                 defaultMaxRetryInterval,
		maxActivationRetries:             defaultMaxActivationRetries,
		maxConcurrency:                   defaultMaxConcurrency,
		clock:                            clockwork.NewRealClock(),
		syncTickInterval:                 defaultTickInterval,
		hooks: Hooks{
			OnStartFailure: func(_ error) {},
		},
		workflowSources: workflowSources,
	}

	for _, opt := range opts {
		opt(wr)
	}

	lggr.Infow("Initialized workflow registry with multi-source support",
		"sourceCount", len(wr.workflowSources),
		"hasContractSource", addr != "")

	switch wr.config.SyncStrategy {
	case SyncStrategyReconciliation:
		break
	default:
		return nil, fmt.Errorf("WorkflowRegistry v2 contracts must use a SyncStrategy of: %s", SyncStrategyReconciliation)
	}

	return wr, nil
}

// Start begins the workflowRegistry service.
func (w *workflowRegistry) Start(_ context.Context) error {
	return w.StartOnce(w.Name(), func() error {
		w.startedAt = w.clock.Now()
		ctx, cancel := w.stopCh.NewCtx()
		initDoneCh := make(chan struct{})

		w.wg.Go(func() {
			defer w.lggr.Debugw("Successfully set ContractReader")
			defer close(initDoneCh)

			ticker := w.getTicker(w.syncTickInterval)
			for w.contractReader == nil {
				select {
				case <-ctx.Done():
					w.lggr.Debug("shutting down workflowregistry, %s", ctx.Err())
					return
				case <-ticker:
					// Async initialization of contract reader for allowlisted requests.
					// There is an on-chain call dependency that would cause a deadlock if we block.
					// Instead, we poll until the contract reader is ready.
					reader, err := w.newAllowlistedRequestsContractReader(ctx)
					if err != nil {
						w.lggr.Infow("contract reader unavailable", "error", err.Error())
						break
					}
					w.contractReader = reader
				}
			}
		})

		w.wg.Go(func() {
			defer cancel()
			// Start goroutines to gather changes from Workflow Registry contract
			select {
			case <-initDoneCh:
			case <-ctx.Done():
				return
			}
			w.lggr.Debugw("read from don received channel while waiting to start reconciliation sync")
			don, err := w.workflowDonNotifier.WaitForDon(ctx)
			if err != nil {
				w.hooks.OnStartFailure(fmt.Errorf("failed to start workflow sync strategy: %w", err))
				return
			}
			w.myDonID = don.ID
			w.handler.SetWorkflowDon(don)
			w.syncUsingReconciliationStrategy(ctx)
		})

		w.wg.Go(func() {
			defer cancel()
			// Start goroutines to gather allowlisted requests from Workflow Registry contract
			select {
			case <-initDoneCh:
			case <-ctx.Done():
				return
			}
			w.syncAllowlistedRequests(ctx)
		})

		return w.handler.Start(ctx)
	})
}

func (w *workflowRegistry) Close() error {
	return w.StopOnce(w.Name(), func() error {
		close(w.stopCh)
		w.wg.Wait()
		svcs := []io.Closer{w.handler}
		if w.shardOrchestratorClient != nil {
			svcs = append(svcs, w.shardOrchestratorClient)
		}
		return services.CloseAll(svcs...)
	})
}

func (w *workflowRegistry) Ready() error {
	return nil
}

func (w *workflowRegistry) HealthReport() map[string]error {
	return map[string]error{w.Name(): w.Healthy()}
}

func (w *workflowRegistry) Name() string {
	return name
}

func (w *workflowRegistry) handleWithMetrics(ctx context.Context, event Event) error {
	start := time.Now()
	err := w.handler.Handle(ctx, event)
	totalDuration := time.Since(start)
	w.metrics.recordHandleDuration(ctx, totalDuration, string(event.Name), err == nil)
	return err
}

// abandonActivation reports a failed activation the tracker has given up on. Abandoned state
// is in memory only, so a node restart gives the workflow a fresh retry budget.
func (w *workflowRegistry) abandonActivation(
	ctx context.Context,
	sourceName string,
	a *action,
	retries int,
	reason eventsv2.ActivationAbandonReason,
	activationErr error,
) {
	reasonLabel := activationAbandonReasonMetricLabel(reason)
	w.metrics.incrementActivationDropped(ctx, sourceName, reasonLabel)
	w.metrics.incrementActivationAbandoned(ctx, sourceName, reasonLabel)
	w.lggr.Errorw("abandoning workflow activation",
		"reason", reasonLabel,
		"retryCount", retries,
		"maxActivationRetries", w.maxActivationRetries,
		"type", a.event.Name,
		"id", a.key.id,
		"workflowInfo", a.event.Info,
		"err", activationErr,
	)
	if err := w.handler.EmitActivationAbandoned(ctx, a.event, reason, activationErr, activationRetryCountAsInt32(retries)); err != nil {
		w.lggr.Errorw("failed to emit activation abandoned event", "err", err)
	}
}

// toLocalHead converts a chainlink-common Head to our local Head struct
func toLocalHead(head *types.Head) Head {
	return Head{
		Hash:      string(head.Hash),
		Height:    head.Height,
		Timestamp: head.Timestamp,
	}
}

func (w *workflowRegistry) syncAllowlistedRequests(ctx context.Context) {
	ticker := w.getTicker(defaultTickIntervalForAllowlistedRequests)
	w.lggr.Debug("starting syncAllowlistedRequests")
	for {
		select {
		case <-ctx.Done():
			w.lggr.Debug("shutting down syncAllowlistedRequests, %s", ctx.Err())
			return
		case <-ticker:
			newAllowListedRequests, totalAllowlistedRequests, head, err := w.getAllowlistedRequests(ctx, w.contractReader)
			if err != nil {
				w.lggr.Errorw("failed to call getAllowlistedRequests", "err", err)
				continue
			}
			w.allowListedMu.Lock()
			// Prune expired requests
			activeAllowlistedRequests := []workflow_registry_wrapper_v2.WorkflowRegistryOwnerAllowlistedRequest{}
			expiredRequestsCount := 0
			for _, request := range w.allowListedRequests {
				if int64(request.ExpiryTimestamp) > time.Now().Unix() {
					activeAllowlistedRequests = append(activeAllowlistedRequests, request)
				} else {
					expiredRequestsCount++
				}
			}

			// Add new requests
			activeAllowlistedRequests = append(activeAllowlistedRequests, newAllowListedRequests...)
			w.allowListedRequests = activeAllowlistedRequests
			w.lastSeenAllowlistedRequestsCount = totalAllowlistedRequests
			w.lggr.Debugw("synced allowlisted requests",
				"newRequestsNum", len(newAllowListedRequests),
				"expiredRequestsNum", expiredRequestsCount,
				"activeRequestsNum", len(w.allowListedRequests),
				"lastSeenOnchainRequestsNum", w.lastSeenAllowlistedRequestsCount,
				"blockHeight", head.Height,
			)
			w.allowListedMu.Unlock()
		}
	}
}

func (w *workflowRegistry) filterWorkflowsByShard(ctx context.Context, workflows []WorkflowMetadataView) ([]WorkflowMetadataView, error) {
	if w.shardResolver == nil {
		return workflows, nil
	}
	if len(workflows) == 0 {
		return workflows, nil
	}
	workflowIDs := make([]string, 0, len(workflows))
	ownerHexes := make([]string, 0, len(workflows))
	for _, wf := range workflows {
		workflowIDs = append(workflowIDs, wf.WorkflowID.Hex())
		ownerHexes = append(ownerHexes, hex.EncodeToString(wf.Owner))
	}
	mappings, err := w.shardResolver.ResolveShards(ctx, workflowIDs, ownerHexes)
	if err != nil {
		if w.shardRoutingSteady != nil {
			w.shardRoutingSteady.Invalidate()
		}
		return nil, fmt.Errorf("shard mapping unavailable: %w", err)
	}
	if w.shardRoutingSteady != nil {
		if rr, ok := w.shardResolver.(interface {
			GetRoutingResponse(ctx context.Context, workflowIDs []string) (*ringpb.GetWorkflowShardMappingResponse, error)
		}); ok {
			if resp, rErr := rr.GetRoutingResponse(ctx, workflowIDs); rErr == nil && resp != nil {
				w.shardRoutingSteady.ObserveRoutingSteady(resp.GetRoutingSteady())
			}
		}
	}
	filtered := make([]WorkflowMetadataView, 0, len(workflows))
	failoverEnabled := w.shardingFailoverGate != nil && w.shardingFailoverGate.AllowErr(ctx) == nil
	shardFailoverMetrics().SetFailoverEnabled(ctx, failoverEnabled)
	for _, wf := range workflows {
		id := wf.WorkflowID.Hex()
		if failoverEnabled {
			if allResolver, ok := w.shardResolver.(shardownership.AllShardsResolver); ok {
				shards, found, err := allResolver.ResolveAllShards(ctx, id, hex.EncodeToString(wf.Owner))
				if err != nil || !found {
					continue
				}
				if slices.Contains(shards, w.myDonID) {
					filtered = append(filtered, wf)
				}
			} else {
				if shardID, ok := mappings[id]; ok && shardID == w.myDonID {
					filtered = append(filtered, wf)
				}
			}
		} else {
			if shardID, ok := mappings[id]; ok && shardID == w.myDonID {
				filtered = append(filtered, wf)
			}
		}
	}
	return filtered, nil
}

// engineCounts is the per-tick breakdown of the engines in the registry.
// coordinated + legacy always equals the number of engines; draining overlaps
// with both.
type engineCounts struct {
	draining    int
	coordinated int
	legacy      int
}

func countEngines(engines []ServiceWithMetadata) engineCounts {
	var c engineCounts
	for _, e := range engines {
		if e.Coordinated() {
			c.coordinated++
		} else {
			c.legacy++
		}
		drainable, isDrainable := e.Service.(DrainableService)
		if !isDrainable {
			continue
		}
		if _, draining := drainable.DrainStartedAt(); draining {
			c.draining++
		}
	}
	return c
}

// reconcileOrphanedSpecs releases persisted specs whose workflow ID is absent
// from all sources' metadata, catching workflows deleted while the node was
// down — no engine exists at the next tick, so engine reconciliation can't
// generate the delete event. Liveness is checked against the union of all
// sources (not per-source) because workflow IDs are content-addressed and a row
// is live if any source lists it. The caller guarantees all sources succeeded;
// if any source errored, the sweep is skipped entirely. A spec whose workflow a
// source still lists before the shard filter (unfilteredIDs) was moved to
// another shard, not deleted, so its event is marked as reassigned. That
// also holds when the filter dropped the workflow for any other reason.
func (w *workflowRegistry) reconcileOrphanedSpecs(ctx context.Context, specs []*job.WorkflowSpec, metadataUnion, unfilteredIDs map[string]struct{}) {
	if len(specs) == 0 {
		return
	}
	for _, spec := range specs {
		if spec == nil || spec.WorkflowID == "" {
			continue
		}
		if _, live := metadataUnion[spec.WorkflowID]; live {
			continue
		}
		wfIDBytes, derr := hex.DecodeString(spec.WorkflowID)
		if derr != nil || len(wfIDBytes) != len(wftypes.WorkflowID{}) {
			w.lggr.Warnw("orphaned-spec reconciliation: skipping unparseable persisted workflow_id", "workflowID", spec.WorkflowID, "err", derr)
			continue
		}
		var wfID wftypes.WorkflowID
		copy(wfID[:], wfIDBytes)
		if _, engineFound := w.engineRegistry.Get(wfID); engineFound {
			// Engine-owned: per-source reconciliation deletes it with drain
			// machinery; this path only handles engine-less leftovers.
			continue
		}
		w.lggr.Debugw("orphaned workflow spec absent from all sources' metadata; releasing",
			"workflowID", spec.WorkflowID, "owner", spec.WorkflowOwner)
		cause := CauseUserChange
		if _, inRegistry := unfilteredIDs[spec.WorkflowID]; inRegistry {
			cause = CauseReassigned
		}
		if herr := w.handleWithMetrics(ctx, Event{
			Name:  WorkflowDeleted,
			Data:  WorkflowDeletedEvent{WorkflowID: wfID},
			Cause: cause,
		}); herr != nil {
			w.lggr.Warnw("failed to release orphaned workflow spec", "workflowID", spec.WorkflowID, "err", herr)
		}
	}
}

// getTicker returns the ticker that the workflowRegistry will use to poll for events.  If the ticker
// is nil, then a default ticker is returned.
func (w *workflowRegistry) getTicker(d time.Duration) <-chan time.Time {
	if w.ticker == nil {
		if d <= 0 {
			d = defaultTickInterval
		}
		return time.NewTicker(d).C
	}

	return w.ticker
}

// isEmptyWorkflowID checks if a WorkflowID is empty (all zeros)
func isEmptyWorkflowID(wfID [32]byte) bool {
	emptyID := [32]byte{}
	return wfID == emptyID
}

// isZeroOwner checks if a workflow owner address is the zero address (all zeros).
// This can indicate stale metadata from deleted workflows in the contract - there's a known
// bug where deleted workflows aren't always fully removed from the contract state.
func isZeroOwner(owner []byte) bool {
	// does not contain non-zero bytes
	return !slices.ContainsFunc(owner, func(b byte) bool { return b != 0 })
}

// newAllowlistedRequestsContractReader creates a contract reader specifically for fetching
// allowlisted requests from the WorkflowRegistry contract. This is used by Vault DON nodes
// to verify that incoming vault requests have been pre-authorized on-chain by workflow owners.
//
// Note: Workflow metadata is fetched separately via ContractWorkflowSource, which maintains
// its own contract reader. The two concerns are separated because:
//   - Allowlisted requests: Used by Vault DON for request authorization
//   - Workflow metadata: Used by workflow engine for deployment/reconciliation
func (w *workflowRegistry) newAllowlistedRequestsContractReader(
	ctx context.Context,
) (types.ContractReader, error) {
	contractReaderCfg := config.ChainReaderConfig{
		Contracts: map[string]config.ChainContractReader{
			WorkflowRegistryContractName: {
				ContractABI: workflow_registry_wrapper_v2.WorkflowRegistryABI,
				Configs: map[string]*config.ChainReaderDefinition{
					GetActiveAllowlistedRequestsReverseMethodName: {
						ChainSpecificName: GetActiveAllowlistedRequestsReverseMethodName,
						ReadType:          config.Method,
					},
					TotalAllowlistedRequestsMethodName: {
						ChainSpecificName: TotalAllowlistedRequestsMethodName,
						ReadType:          config.Method,
					},
				},
			},
		},
	}

	marshalledCfg, err := json.Marshal(contractReaderCfg)
	if err != nil {
		return nil, err
	}

	reader, err := w.contractReaderFn(ctx, marshalledCfg)
	if err != nil {
		return nil, err
	}

	bc := types.BoundContract{
		Name:    WorkflowRegistryContractName,
		Address: w.workflowRegistryAddress,
	}

	// bind contract to contract reader
	if err := reader.Bind(ctx, []types.BoundContract{bc}); err != nil {
		return nil, err
	}

	if err := reader.Start(ctx); err != nil {
		return nil, err
	}

	return reader, nil
}

func (w *workflowRegistry) GetAllowlistedRequests(_ context.Context) []workflow_registry_wrapper_v2.WorkflowRegistryOwnerAllowlistedRequest {
	w.allowListedMu.RLock()
	defer w.allowListedMu.RUnlock()
	allowListedRequests := make([]workflow_registry_wrapper_v2.WorkflowRegistryOwnerAllowlistedRequest, len(w.allowListedRequests))
	copy(allowListedRequests, w.allowListedRequests)
	return allowListedRequests
}

func (w *workflowRegistry) GetLastSeenOnchainAllowlistedRequestsCount(_ context.Context) *big.Int {
	w.allowListedMu.RLock()
	defer w.allowListedMu.RUnlock()
	if w.lastSeenAllowlistedRequestsCount == nil {
		return nil
	}
	return new(big.Int).Set(w.lastSeenAllowlistedRequestsCount)
}

// GetAllowlistedRequests uses contract reader to query the contract for all allowlisted requests
func (w *workflowRegistry) getAllowlistedRequests(ctx context.Context, contractReader types.ContractReader) ([]workflow_registry_wrapper_v2.WorkflowRegistryOwnerAllowlistedRequest, *big.Int, *types.Head, error) {
	if contractReader == nil {
		return nil, nil, nil, errors.New("cannot fetch allow listed requests: nil contract reader")
	}
	contractBinding := types.BoundContract{
		Address: w.workflowRegistryAddress,
		Name:    WorkflowRegistryContractName,
	}

	// Read current total allowlisted requests
	var headAtLastRead *types.Head
	var totalAllowlistedRequestsResult *big.Int
	readIdentifier := contractBinding.ReadIdentifier(TotalAllowlistedRequestsMethodName)
	headAtLastRead, err := contractReader.GetLatestValueWithHeadData(
		ctx, readIdentifier, primitives.Unconfirmed, nil, &totalAllowlistedRequestsResult,
	)
	if err != nil {
		return []workflow_registry_wrapper_v2.WorkflowRegistryOwnerAllowlistedRequest{}, w.lastSeenAllowlistedRequestsCount, &types.Head{Height: "0"}, errors.New("failed to get latest value with head data. error: " + err.Error())
	}

	if w.lastSeenAllowlistedRequestsCount.Cmp(totalAllowlistedRequestsResult) == 0 {
		return []workflow_registry_wrapper_v2.WorkflowRegistryOwnerAllowlistedRequest{}, totalAllowlistedRequestsResult, headAtLastRead, nil
	}

	var newAllowlistedRequests []workflow_registry_wrapper_v2.WorkflowRegistryOwnerAllowlistedRequest
	readIdentifier = contractBinding.ReadIdentifier(GetActiveAllowlistedRequestsReverseMethodName)
	endIndex := new(big.Int).Sub(totalAllowlistedRequestsResult, big.NewInt(1))
	var startIndex *big.Int

	for {
		var err error
		var response struct {
			AllowlistedRequests []workflow_registry_wrapper_v2.WorkflowRegistryOwnerAllowlistedRequest
			SearchComplete      bool
			err                 error
		}

		// Start index should be no more than MaxResultsPerQuery away from end index
		startIndex = new(big.Int).Sub(endIndex, big.NewInt(MaxResultsPerQuery-1))
		// If start index is less than last seen allowlisted requests count, set it to last seen allowlisted requests
		// count to avoid duplicate requests
		if startIndex.Cmp(w.lastSeenAllowlistedRequestsCount) < 0 {
			startIndex = w.lastSeenAllowlistedRequestsCount
		}

		params := GetActiveAllowlistedRequestsReverseParams{
			EndIndex:   endIndex,
			StartIndex: startIndex,
		}
		w.lggr.Debugw("getting active allowlisted requests",
			"endIndex", endIndex,
			"startIndex", startIndex,
		)
		headAtLastRead, err = contractReader.GetLatestValueWithHeadData(
			ctx, readIdentifier, primitives.Unconfirmed, params, &response,
		)
		if err != nil {
			return []workflow_registry_wrapper_v2.WorkflowRegistryOwnerAllowlistedRequest{}, w.lastSeenAllowlistedRequestsCount, &types.Head{Height: "0"}, errors.New("failed to get latest value with head data. error: " + err.Error())
		}

		w.lggr.Debugw("contract call response",
			"fetchedAllowlistedRequestsNum", len(response.AllowlistedRequests),
			"searchComplete", response.SearchComplete,
			"error", response.err,
			"blockHeight", headAtLastRead.Height)

		for _, request := range response.AllowlistedRequests {
			newAllowlistedRequests = append(newAllowlistedRequests, workflow_registry_wrapper_v2.WorkflowRegistryOwnerAllowlistedRequest{
				RequestDigest:   request.RequestDigest,
				Owner:           request.Owner,
				ExpiryTimestamp: request.ExpiryTimestamp,
			})
		}

		// We can break early if the search is complete even if we haven't
		// looked at all the allowlisted requests. This is because the contract
		// method determines if there are more allowlisted requests to fetch.
		if response.SearchComplete {
			break
		}

		// If search is not complete, set the end index to the start index minus MaxResultsPerQuery
		// to continue fetching the next batch of allowlisted requests
		endIndex = endIndex.Sub(endIndex, big.NewInt(MaxResultsPerQuery))
		// Ensure endIndex doesn't go below zero
		if endIndex.Cmp(big.NewInt(0)) < 0 {
			endIndex = big.NewInt(0)
		}
	}

	return newAllowlistedRequests, totalAllowlistedRequestsResult, headAtLastRead, nil
}
