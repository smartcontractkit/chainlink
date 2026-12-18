package v2

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jonboulle/clockwork"
	"go.opentelemetry.io/otel/metric"

	"github.com/smartcontractkit/chainlink-common/keystore/corekeys/workflowkey"
	commoncap "github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"
	commonconfig "github.com/smartcontractkit/chainlink-common/pkg/config"
	"github.com/smartcontractkit/chainlink-common/pkg/contexts"
	"github.com/smartcontractkit/chainlink-common/pkg/custmsg"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/resourcemanager"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	"github.com/smartcontractkit/chainlink-common/pkg/services/orgresolver"
	"github.com/smartcontractkit/chainlink-common/pkg/settings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/cresettings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink-common/pkg/workflows/dontime"
	"github.com/smartcontractkit/chainlink-common/pkg/workflows/wasm/host"
	sdkpb "github.com/smartcontractkit/chainlink-protos/cre/go/sdk"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities"
	"github.com/smartcontractkit/chainlink/v2/core/services/shardorchestrator"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/events"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/shardownership"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/store"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/types"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/v2/triggers"
)

type EngineConfig struct {
	Lggr                 logger.Logger
	Module               host.ModuleV2
	WorkflowConfig       []byte // workflow author provided config
	CapRegistry          registry.CapabilitiesRegistry
	DonTimeStore         *dontime.Store
	UseLocalTimeProvider bool // Set true when DON Time Plugin is not running
	ExecutionsStore      store.Store
	Clock                clockwork.Clock
	SecretsFetcher       SecretsFetcher
	OverrideFetcher      SecretsFetcher // Optional local secrets overrides
	DonSubscriber        capabilities.DonSubscriber

	WorkflowID            string // hex-encoded [32]byte, no "0x" prefix
	WorkflowOwner         string // hex-encoded [20]byte, no "0x" prefix
	WorkflowName          types.WorkflowName
	WorkflowTag           string // workflow tag is required during workflow registration. owner + name + tag uniquely identifies a workflow.
	WorkflowEncryptionKey workflowkey.Key

	LocalLimits         EngineLimits
	LocalLimiters       *EngineLimiters
	FeatureFlags        *EngineFeatureFlags
	GlobalWorkflowLimit limits.ResourceLimiter[int] // global + PerOwner.WorkflowLimit

	BeholderEmitter custmsg.MessageEmitter

	// EventEmitter emits workflow platform events. Defaults to events.DefaultEmitter().
	EventEmitter *events.Emitter

	// Meter is the OTel meter the engine registers its metrics on. If nil,
	// newBaseEngine falls back to beholder.GetMeter() at engine construction
	// time, preserving the default read timing. It is deliberately NOT
	// resolved in Validate.
	Meter metric.Meter

	Hooks LifecycleHooks

	// WorkflowRegistryAddress is the address of the workflow registry contract
	WorkflowRegistryAddress string
	// WorkflowRegistryChainSelector is the chain selector for the workflow registry
	WorkflowRegistryChainSelector string

	// OrgResolver is used to resolve organization IDs from workflow owners
	OrgResolver orgresolver.OrgResolver

	// MeterRecordsEnabled emits a cre:workflow:compute usage record per execution.
	MeterRecordsEnabled bool
	// MeteringIdentity is the node's [Metering] deployment dimensions; the engine adds service, pool and DON.
	MeteringIdentity resourcemanager.DeploymentIdentity
	// UsageEmitter delivers compute usage records; required when MeterRecordsEnabled.
	UsageEmitter resourcemanager.Emitter

	// includes additional logging of events internal to user workflows
	DebugMode bool

	// SdkName is the name of the SDK used to build the workflow binary, discovered during module creation.
	SdkName string

	ShardOrchestratorClient shardorchestrator.ClientInterface
	ShardingEnabled         bool
	MyDonID                 uint32
	ShardIndex              uint32
	ShardRoutingSteady      *shardownership.SteadySignal
	ShardResolver           shardownership.ShardResolver

	TriggerAcknowledger triggers.Acknowledger

	CachedTriggerSubscriptions        []*sdkpb.TriggerSubscription
	CachedTriggerSubscriptionsEnabled bool
}

type EngineLimiters struct {
	// Settings is the CRE dynamic settings getter from [limits.Factory.Settings] (optional).
	Settings settings.Getter

	ExecutionResponse             limits.BoundLimiter[commonconfig.Size]
	ExecutionResponseSizeEnforced limits.GateLimiter
	TriggerSubscriptionTime       limits.TimeLimiter
	TriggerRegistrationsTime      limits.TimeLimiter
	TriggerSubscription           limits.BoundLimiter[int]
	TriggerEventQueue             limits.QueueLimiter[triggers.CoordinatedEvent]
	TriggerEventQueueTimeout      limits.BoundLimiter[time.Duration]
	ExecutionConcurrency          limits.ResourcePoolLimiter[int]
	// TriggerEventQueueLimit reads the setting TriggerEventQueue is built from. The shard
	// failover cache uses it as its per-workflow cap.
	TriggerEventQueueLimit limits.BoundLimiter[int]

	WASMBinarySize           limits.BoundLimiter[commonconfig.Size]
	WASMCompressedBinarySize limits.BoundLimiter[commonconfig.Size]
	WASMMemorySize           limits.BoundLimiter[commonconfig.Size]

	CapabilityConcurrency limits.ResourcePoolLimiter[int]
	SecretsConcurrency    limits.ResourcePoolLimiter[int]
	ExecutionTime         limits.TimeLimiter
	CapabilityCallTime    limits.TimeLimiter
	LogEvent              limits.BoundLimiter[int]
	LogLine               limits.BoundLimiter[commonconfig.Size]
	ChainAllowed          limits.GateLimiter

	WASMModulePendingCalls     limits.ResourcePoolLimiter[int]
	WASMAwaitCapabilitiesBatch limits.BoundLimiter[int]
	WASMAwaitSecretsBatch      limits.BoundLimiter[int]

	// Bound the size of a get_secrets request from a guest; the same Vault limits the Vault DON enforces.
	WASMSecretsBatch        limits.BoundLimiter[int]
	WASMSecretKeySize       limits.BoundLimiter[commonconfig.Size]
	WASMSecretNamespaceSize limits.BoundLimiter[commonconfig.Size]
	WASMSecretOwnerSize     limits.BoundLimiter[commonconfig.Size]

	ChainWriteTargets     limits.BoundLimiter[int]
	ChainReadCalls        limits.BoundLimiter[int]
	ConsensusCalls        limits.BoundLimiter[int]
	HTTPActionCalls       limits.BoundLimiter[int]
	ConfidentialHTTPCalls limits.BoundLimiter[int]
	SecretsCalls          limits.BoundLimiter[int]

	UserMetricEnabled          limits.GateLimiter
	UserMetricPayload          limits.BoundLimiter[commonconfig.Size]
	UserMetricNameLength       limits.BoundLimiter[int]
	UserMetricLabelsPerMetric  limits.BoundLimiter[int]
	UserMetricLabelValueLength limits.BoundLimiter[int]

	ExecutionTimestampsEnabled                  limits.GateLimiter
	ConfidentialWorkflowsEnabled                limits.GateLimiter
	CentralizedWorkflowOwnerVerificationEnabled limits.GateLimiter
	ShardingFailoverEnabled                     limits.GateLimiter
	TimeoutBasedFailover                        limits.GateLimiter
	TimeoutBasedFailoverWindow                  limits.TimeLimiter
	ShardOwnershipCheckTimeout                  limits.TimeLimiter
	DONTimeRequestTimeout                       limits.TimeLimiter

	// ShadowTriggerMode is open while a coordinated trigger event's observed time is inside the
	// FeatureShadowTriggerModeActivePeriod window, resolved per workflow, owner, org or global.
	ShadowTriggerMode limits.RangeLimiter[commonconfig.Timestamp]
	// TriggerConsensusMode is open while a coordinated trigger event's observed time is inside the
	// FeatureTriggerConsensusEnabledActivePeriod window, resolved per workflow, owner, org or global.
	// Inside it, only the consensus queue plugin starts the event. It takes precedence over ShadowTriggerMode.
	TriggerConsensusMode limits.RangeLimiter[commonconfig.Timestamp]
	// ExecutionMetadata is open while an execution's timestamp is inside the
	// FeatureExecutionMetadataActivePeriod window, resolved per workflow, owner, org or global.
	// While closed, the engine sends no WorkflowExecutionMetadata in the ExecuteRequest.
	ExecutionMetadata limits.RangeLimiter[commonconfig.Timestamp]
	// CentralTriggerEventQueue is the node-wide capacity of the central trigger queue.
	CentralTriggerEventQueue limits.BoundLimiter[int]
	// CentralTriggerQueueDrainInterval is how often the central trigger queue is drained.
	CentralTriggerQueueDrainInterval limits.BoundLimiter[time.Duration]

	// newTriggerEventQueue builds a trigger event queue from the same factory and
	// setting as TriggerEventQueue, for a coordinator's trigger registration to own.
	newTriggerEventQueue func() (limits.QueueLimiter[triggers.CoordinatedEvent], error)
}

// NewLimiters returns a new set of EngineLimiters based on the default configuration, and optionally modified by cfgFn.
func NewLimiters(lf limits.Factory, cfgFn func(*cresettings.Workflows)) (*EngineLimiters, error) {
	l := &EngineLimiters{}
	err := l.init(lf, cfgFn)
	return l, err
}

func (l *EngineLimiters) init(lf limits.Factory, cfgFn func(*cresettings.Workflows)) (err error) {
	l.Settings = lf.Settings

	cfg := cresettings.Default.PerWorkflow // make copy
	if cfgFn != nil {
		cfgFn(&cfg)
	}
	l.ExecutionResponse, err = limits.MakeUpperBoundLimiter(lf, cfg.ExecutionResponseLimit)
	if err != nil {
		return err
	}
	l.ExecutionResponseSizeEnforced, err = limits.MakeGateLimiter(lf, cfg.ExecutionResponseLimitEnforced)
	if err != nil {
		return err
	}
	l.TriggerSubscriptionTime, err = lf.MakeTimeLimiter(cfg.TriggerSubscriptionTimeout)
	if err != nil {
		return err
	}
	l.TriggerRegistrationsTime, err = lf.MakeTimeLimiter(cfg.TriggerRegistrationsTimeout)
	if err != nil {
		return err
	}
	l.TriggerSubscription, err = limits.MakeUpperBoundLimiter(lf, cfg.TriggerSubscriptionLimit)
	if err != nil {
		return err
	}
	l.TriggerEventQueue, err = limits.MakeQueueLimiter[triggers.CoordinatedEvent](lf, cfg.TriggerEventQueueLimit)
	if err != nil {
		return err
	}
	l.TriggerEventQueueLimit, err = limits.MakeUpperBoundLimiter(lf, cfg.TriggerEventQueueLimit)
	if err != nil {
		return err
	}
	l.newTriggerEventQueue = func() (limits.QueueLimiter[triggers.CoordinatedEvent], error) {
		return limits.MakeQueueLimiter[triggers.CoordinatedEvent](lf, cfg.TriggerEventQueueLimit)
	}
	l.TriggerEventQueueTimeout, err = limits.MakeUpperBoundLimiter(lf, cfg.TriggerEventQueueTimeout)
	if err != nil {
		return err
	}

	globalExec, err := limits.MakeResourcePoolLimiter(lf, cresettings.Default.WorkflowExecutionConcurrencyLimit)
	if err != nil {
		return err
	}
	orgExec, err := limits.MakeResourcePoolLimiter(lf, cresettings.Default.PerOrg.WorkflowExecutionConcurrencyLimit)
	if err != nil {
		return err
	}
	ownerExec, err := limits.MakeResourcePoolLimiter(lf, cresettings.Default.PerOwner.WorkflowExecutionConcurrencyLimit)
	if err != nil {
		return err
	}
	wfExec, err := limits.MakeResourcePoolLimiter(lf, cfg.ExecutionConcurrencyLimit)
	if err != nil {
		return err
	}
	l.ExecutionConcurrency = limits.MultiResourcePoolLimiter[int]{wfExec, ownerExec, orgExec, globalExec}

	l.WASMBinarySize, err = limits.MakeUpperBoundLimiter(lf, cfg.WASMBinarySizeLimit)
	if err != nil {
		return err
	}
	l.WASMMemorySize, err = limits.MakeUpperBoundLimiter(lf, cfg.WASMMemoryLimit)
	if err != nil {
		return err
	}
	l.WASMCompressedBinarySize, err = limits.MakeUpperBoundLimiter(lf, cfg.WASMCompressedBinarySizeLimit)
	if err != nil {
		return err
	}

	// Capability call concurrency is enforced both in the WASM module and in the Engine.
	// Each uses its own pool so that a single call takes one slot from each, not two from the same pool.
	l.CapabilityConcurrency, err = limits.MakeResourcePoolLimiter(lf, cfg.CapabilityConcurrencyLimit)
	if err != nil {
		return err
	}

	// No meter: the same setting key would duplicate CapabilityConcurrency's gauges.
	lfNoMetrics := lf
	lfNoMetrics.Meter = nil
	l.WASMModulePendingCalls, err = limits.MakeResourcePoolLimiter(lfNoMetrics, cfg.CapabilityConcurrencyLimit)
	if err != nil {
		return err
	}
	l.SecretsConcurrency, err = limits.MakeResourcePoolLimiter(lf, cfg.SecretsConcurrencyLimit)
	if err != nil {
		return err
	}
	l.WASMAwaitCapabilitiesBatch, err = limits.MakeUpperBoundLimiter(lf, cfg.CapabilityAwaitBatchLimit)
	if err != nil {
		return err
	}
	l.WASMAwaitSecretsBatch, err = limits.MakeUpperBoundLimiter(lf, cfg.SecretsAwaitBatchLimit)
	if err != nil {
		return err
	}
	l.WASMSecretsBatch, err = limits.MakeUpperBoundLimiter(lf, cresettings.Default.VaultRequestBatchSizeLimit)
	if err != nil {
		return err
	}
	l.WASMSecretKeySize, err = limits.MakeUpperBoundLimiter(lf, cresettings.Default.VaultIdentifierKeySizeLimit)
	if err != nil {
		return err
	}
	l.WASMSecretNamespaceSize, err = limits.MakeUpperBoundLimiter(lf, cresettings.Default.VaultIdentifierNamespaceSizeLimit)
	if err != nil {
		return err
	}
	l.WASMSecretOwnerSize, err = limits.MakeUpperBoundLimiter(lf, cresettings.Default.VaultIdentifierOwnerSizeLimit)
	if err != nil {
		return err
	}
	l.ExecutionTime, err = lf.MakeTimeLimiter(cfg.ExecutionTimeout)
	if err != nil {
		return err
	}
	l.CapabilityCallTime, err = lf.MakeTimeLimiter(cfg.CapabilityCallTimeout)
	if err != nil {
		return err
	}
	l.LogEvent, err = limits.MakeUpperBoundLimiter(lf, cfg.LogEventLimit)
	if err != nil {
		return err
	}
	l.LogLine, err = limits.MakeUpperBoundLimiter(lf, cfg.LogLineLimit)
	if err != nil {
		return err
	}
	l.UserMetricEnabled, err = limits.MakeGateLimiter(lf, cfg.UserMetricEnabled)
	if err != nil {
		return err
	}
	l.UserMetricPayload, err = limits.MakeUpperBoundLimiter(lf, cfg.UserMetricPayloadLimit)
	if err != nil {
		return err
	}
	l.UserMetricNameLength, err = limits.MakeUpperBoundLimiter(lf, cfg.UserMetricNameLengthLimit)
	if err != nil {
		return err
	}
	l.UserMetricLabelsPerMetric, err = limits.MakeUpperBoundLimiter(lf, cfg.UserMetricLabelsPerMetric)
	if err != nil {
		return err
	}
	l.UserMetricLabelValueLength, err = limits.MakeUpperBoundLimiter(lf, cfg.UserMetricLabelValueLength)
	if err != nil {
		return err
	}
	l.ChainAllowed, err = limits.MakeGateLimiter(lf, cfg.ChainAllowed)
	if err != nil {
		return err
	}
	l.ChainWriteTargets, err = limits.MakeUpperBoundLimiter(lf, cfg.ChainWrite.TargetsLimit)
	if err != nil {
		return err
	}
	l.ChainReadCalls, err = limits.MakeUpperBoundLimiter(lf, cfg.ChainRead.CallLimit)
	if err != nil {
		return err
	}
	l.ConsensusCalls, err = limits.MakeUpperBoundLimiter(lf, cfg.Consensus.CallLimit)
	if err != nil {
		return err
	}
	l.HTTPActionCalls, err = limits.MakeUpperBoundLimiter(lf, cfg.HTTPAction.CallLimit)
	if err != nil {
		return err
	}
	l.ConfidentialHTTPCalls, err = limits.MakeUpperBoundLimiter(lf, cfg.ConfidentialHTTP.CallLimit)
	if err != nil {
		return err
	}
	l.SecretsCalls, err = limits.MakeUpperBoundLimiter(lf, cfg.Secrets.CallLimit)
	if err != nil {
		return err
	}
	l.ExecutionTimestampsEnabled, err = limits.MakeGateLimiter(lf, cfg.ExecutionTimestampsEnabled)
	if err != nil {
		return err
	}
	l.ConfidentialWorkflowsEnabled, err = limits.MakeGateLimiter(lf, cfg.ConfidentialWorkflows.Enabled)
	if err != nil {
		return err
	}
	l.CentralizedWorkflowOwnerVerificationEnabled, err = limits.MakeGateLimiter(lf, cresettings.Default.CentralizedWorkflowOwnerVerificationEnabled)
	if err != nil {
		return err
	}
	l.ShardingFailoverEnabled, err = limits.MakeGateLimiter(lf, cresettings.Default.ShardingFailoverEnabled)
	if err != nil {
		return err
	}
	l.TimeoutBasedFailover, err = limits.MakeGateLimiter(lf, cresettings.Default.TimeoutBasedFailover)
	if err != nil {
		return err
	}
	l.TimeoutBasedFailoverWindow, err = lf.MakeTimeLimiter(cresettings.Default.TimeoutBasedFailoverWindow)
	if err != nil {
		return err
	}
	l.ShardOwnershipCheckTimeout, err = lf.MakeTimeLimiter(cresettings.Default.ShardOwnershipCheckTimeout)
	if err != nil {
		return err
	}
	l.DONTimeRequestTimeout, err = lf.MakeTimeLimiter(cfg.DONTime.RequestTimeout)
	if err != nil {
		return err
	}
	// From cfg, so cfgFn overrides apply.
	l.ShadowTriggerMode, err = limits.MakeRangeLimiter[commonconfig.Timestamp](lf, cfg.FeatureShadowTriggerModeActivePeriod)
	if err != nil {
		return err
	}
	l.TriggerConsensusMode, err = limits.MakeRangeLimiter[commonconfig.Timestamp](lf, cfg.FeatureTriggerConsensusEnabledActivePeriod)
	if err != nil {
		return err
	}
	l.ExecutionMetadata, err = limits.MakeRangeLimiter[commonconfig.Timestamp](lf, cfg.FeatureExecutionMetadataActivePeriod)
	if err != nil {
		return err
	}
	l.CentralTriggerEventQueue, err = limits.MakeUpperBoundLimiter(lf, cresettings.Default.CentralTriggerEventQueueLimit)
	if err != nil {
		return err
	}
	l.CentralTriggerQueueDrainInterval, err = limits.MakeUpperBoundLimiter(lf, cresettings.Default.CentralTriggerQueueDrainInterval)
	if err != nil {
		return err
	}
	return err
}

// EvictWorkflow removes per-workflow scoped state (background goroutines,
// queues, semaphores) from all limiters for the given workflow ID.  This
// prevents leaked goroutines and map entries from accumulating after workflows
// are deleted.
func (l *EngineLimiters) EvictWorkflow(workflowID string) error {
	evictables := []any{
		l.ExecutionResponse,
		l.ExecutionResponseSizeEnforced,
		l.TriggerSubscriptionTime,
		l.TriggerRegistrationsTime,
		l.TriggerSubscription,
		l.TriggerEventQueue,
		l.TriggerEventQueueLimit,
		l.TriggerEventQueueTimeout,
		l.ExecutionConcurrency,
		l.WASMBinarySize,
		l.WASMMemorySize,
		l.WASMCompressedBinarySize,
		l.CapabilityConcurrency,
		l.WASMModulePendingCalls,
		l.WASMAwaitCapabilitiesBatch,
		l.WASMAwaitSecretsBatch,
		l.WASMSecretsBatch,
		l.WASMSecretKeySize,
		l.WASMSecretNamespaceSize,
		l.WASMSecretOwnerSize,
		l.SecretsConcurrency,
		l.ExecutionTime,
		l.CapabilityCallTime,
		l.LogEvent,
		l.LogLine,
		l.UserMetricEnabled,
		l.UserMetricPayload,
		l.UserMetricNameLength,
		l.UserMetricLabelsPerMetric,
		l.UserMetricLabelValueLength,
		l.ChainAllowed,
		l.ChainWriteTargets,
		l.ChainReadCalls,
		l.ConsensusCalls,
		l.HTTPActionCalls,
		l.ConfidentialHTTPCalls,
		l.SecretsCalls,
		l.ExecutionTimestampsEnabled,
		l.ConfidentialWorkflowsEnabled,
		l.CentralizedWorkflowOwnerVerificationEnabled,
		l.DONTimeRequestTimeout,
		l.ShadowTriggerMode,
		l.TriggerConsensusMode,
		l.ExecutionMetadata,
	}
	var errs error
	for _, e := range evictables {
		if err := limits.TryEvictTenant(e, workflowID); err != nil {
			errs = errors.Join(errs, err)
		}
	}
	return errs
}

func (l *EngineLimiters) Close() error {
	return services.CloseAll(
		l.ExecutionResponse,
		l.ExecutionResponseSizeEnforced,
		l.TriggerSubscriptionTime,
		l.TriggerRegistrationsTime,
		l.TriggerSubscription,
		l.TriggerEventQueue,
		l.TriggerEventQueueLimit,
		l.TriggerEventQueueTimeout,
		l.ExecutionConcurrency,
		l.WASMBinarySize,
		l.WASMMemorySize,
		l.WASMCompressedBinarySize,
		l.CapabilityConcurrency,
		l.WASMModulePendingCalls,
		l.WASMAwaitCapabilitiesBatch,
		l.WASMAwaitSecretsBatch,
		l.WASMSecretsBatch,
		l.WASMSecretKeySize,
		l.WASMSecretNamespaceSize,
		l.WASMSecretOwnerSize,
		l.SecretsConcurrency,
		l.ExecutionTime,
		l.CapabilityCallTime,
		l.LogEvent,
		l.LogLine,
		l.UserMetricEnabled,
		l.UserMetricPayload,
		l.UserMetricNameLength,
		l.UserMetricLabelsPerMetric,
		l.UserMetricLabelValueLength,
		l.ChainAllowed,
		l.ChainWriteTargets,
		l.ChainReadCalls,
		l.ConsensusCalls,
		l.HTTPActionCalls,
		l.ConfidentialHTTPCalls,
		l.SecretsCalls,
		l.ExecutionTimestampsEnabled,
		l.ConfidentialWorkflowsEnabled,
		l.CentralizedWorkflowOwnerVerificationEnabled,
		l.DONTimeRequestTimeout,
		l.ShadowTriggerMode,
		l.TriggerConsensusMode,
		l.ExecutionMetadata,
		l.CentralTriggerEventQueue,
		l.CentralTriggerQueueDrainInterval,
	)
}

// Admission returns the limiters a trigger coordinator admits events with.
// ExecutionConcurrency is this same instance, so coordinated and legacy
// executions share every concurrency limit. Each registration gets its own
// trigger event queue, built from the same setting as TriggerEventQueue, so an
// engine evicting its workflow from these limiters never touches it.
func (l *EngineLimiters) Admission() triggers.AdmissionLimiters {
	return triggers.AdmissionLimiters{
		NewTriggerEventQueue:     l.newTriggerEventQueue,
		TriggerEventQueueTimeout: l.TriggerEventQueueTimeout,
		ExecutionConcurrency:     l.ExecutionConcurrency,
	}
}

type EngineFeatureFlags struct {
	// WorkflowTagBackfill gates the reconciler backfill of workflow_specs_v2.workflow_tag.
	// The Check succeeds only when time.Now() is inside the configured active period,
	// which lets ops schedule a healing window across the DON via cresettings.
	// Nil when construction fails; call sites must nil-check.
	WorkflowTagBackfill limits.RangeLimiter[commonconfig.Timestamp]

	// CoordinatedEngine selects the coordinatedEngine over the legacy trigger-owning
	// Engine for newly created workflows. It is read per workflow
	// (PerWorkflow.CoordinatedEngineEnabled), so it can be set for one workflow, owner or org.
	// Nil when construction fails; call sites must nil-check.
	CoordinatedEngine limits.GateLimiter

	// CoordinatedEngineGlobal reads the deprecated node-wide CoordinatedEngineEnabled
	// setting, so environments that still set it keep their behavior. While it is open,
	// every newly created workflow uses the coordinatedEngine, whatever CoordinatedEngine
	// says for it. Remove it once no environment sets the global key. Nil when
	// construction fails; call sites must nil-check.
	CoordinatedEngineGlobal limits.GateLimiter
}

func NewFeatureFlags(lf limits.Factory, cfgFn func(*cresettings.Workflows)) (*EngineFeatureFlags, error) {
	cfg := cresettings.Default.PerWorkflow
	if cfgFn != nil {
		cfgFn(&cfg)
	}
	workflowTagBackfill, err := limits.MakeRangeLimiter[commonconfig.Timestamp](lf, cfg.FeatureWorkflowTagBackfillActivePeriod)
	if err != nil {
		return nil, fmt.Errorf("workflow tag backfill flag: %w", err)
	}

	coordinatedEngine, err := limits.MakeGateLimiter(lf, cfg.CoordinatedEngineEnabled)
	if err != nil {
		return nil, fmt.Errorf("coordinated engine flag: %w", err)
	}
	coordinatedEngineGlobal, err := limits.MakeGateLimiter(lf, cresettings.Default.CoordinatedEngineEnabled) //nolint:staticcheck // SA1019: read until no environment sets it
	if err != nil {
		return nil, fmt.Errorf("global coordinated engine flag: %w", err)
	}
	return &EngineFeatureFlags{
		WorkflowTagBackfill:     workflowTagBackfill,
		CoordinatedEngine:       coordinatedEngine,
		CoordinatedEngineGlobal: coordinatedEngineGlobal,
	}, nil
}

// EvictWorkflow removes the per-workflow state (one background goroutine per tenant) that
// the workflow-scoped flags keep for workflowID. The next read for it starts afresh.
func (e *EngineFeatureFlags) EvictWorkflow(workflowID string) error {
	if e == nil {
		return nil
	}
	return errors.Join(
		limits.TryEvictTenant(e.WorkflowTagBackfill, workflowID),
		limits.TryEvictTenant(e.CoordinatedEngine, workflowID),
	)
}

func (e *EngineFeatureFlags) Close() error {
	if e == nil {
		return nil
	}
	var errs error
	if e.WorkflowTagBackfill != nil {
		errs = errors.Join(errs, e.WorkflowTagBackfill.Close())
	}
	if e.CoordinatedEngine != nil {
		errs = errors.Join(errs, e.CoordinatedEngine.Close())
	}
	if e.CoordinatedEngineGlobal != nil {
		errs = errors.Join(errs, e.CoordinatedEngineGlobal.Close())
	}
	return errs
}

const (
	defaultHeartbeatFrequencyMs = 1000 * 60 // 1 minute
	defaultShutdownTimeoutMs    = 5000
	defaultLocalNodeTimeoutMs   = 100
)

type EngineLimits struct {
	HeartbeatFrequencyMs uint32
	ShutdownTimeoutMs    uint32
	LocalNodeTimeoutMs   uint32
}

type LifecycleHooks struct {
	// OnInitialized is used to emit a workflowActivated event after the engine
	// has completed initialization. It is also helpful for testing.
	OnInitialized func(err error)

	// OnSubscriptionsReady is called once trigger subscriptions are available,
	// whether freshly computed by the WASM Subscribe call or returned from
	// EngineConfig.CachedTriggerSubscriptions; fromCache distinguishes the two
	OnSubscriptionsReady func(subs []*sdkpb.TriggerSubscription, cre contexts.CRE, fromCache bool) error

	OnSubscribedToTriggers  func(triggerIDs []string)
	OnTriggerEventDropped   func(triggerID, eventID, reason string)
	OnExecutionFinished     func(executionID, status string)
	OnExecutionError        func(msg string)
	OnExecutionStatusUpdate func(workflowID, executionID, triggerEventID string, triggerIndex int, status string, errClass events.ErrorClassification)
	OnResultReceived        func(*sdkpb.ExecutionResult)
	OnRateLimited           func(executionID string)
	OnNodeSynced            func(node commoncap.Node, err error)

	// OnTriggerAdmission is called before a trigger event is enqueued for
	// execution. It allows an external management layer (e.g. the
	// ShardFailoverManager) to decide whether the engine should process the
	// event.  Return values:
	//   - nil: the event is allowed; the engine enqueues and executes it.
	//   - ErrAdmissionCache: the event was cached by the admission layer;
	//     the engine drops it without ACKing.
	//   - any other error while ctx is still live: the event is denied; the
	//     engine ACKs and drops it.
	//   - any error once ctx is done: the check was cut short; the engine drops
	//     the event without ACKing.
	OnTriggerAdmission func(ctx context.Context, event triggers.CoordinatedEvent) error

	// Used by the standalone engine
	OnRequirementsSet func(executionId string, requirements *sdkpb.Requirements)
}

func (c *EngineConfig) Validate() error {
	if c.Lggr == nil {
		return errors.New("logger not set")
	}
	if c.Module == nil {
		return errors.New("module not set")
	}
	if c.CapRegistry == nil {
		return errors.New("capabilities registry not set")
	}
	if c.DonTimeStore == nil && !c.UseLocalTimeProvider {
		return errors.New("dontime store not set")
	}
	if c.ExecutionsStore == nil {
		return errors.New("executions store not set")
	}
	if c.Clock == nil {
		c.Clock = clockwork.NewRealClock()
	}
	if c.MeterRecordsEnabled && c.UsageEmitter == nil {
		return errors.New("usage emitter not set")
	}

	_, err := types.WorkflowIDFromHex(c.WorkflowID)
	if err != nil {
		return fmt.Errorf("invalid workflowID: %w", err)
	}
	err = types.ValidateWorkflowOwner(c.WorkflowOwner)
	if err != nil {
		return fmt.Errorf("invalid workflowOwner: %w", err)
	}
	if c.WorkflowName == nil {
		return errors.New("workflowName not set")
	}

	c.LocalLimits.setDefaultLimits()
	if c.GlobalWorkflowLimit == nil {
		return errors.New("execution concurrency limiter not set")
	}

	if c.BeholderEmitter == nil {
		return errors.New("beholder emitter not set")
	}

	if c.EventEmitter == nil {
		c.EventEmitter = events.DefaultEmitter()
	}

	if c.FeatureFlags == nil {
		return errors.New("engine feature flags not set")
	}

	c.Hooks.setDefaultHooks()
	return nil
}

func (l *EngineLimits) setDefaultLimits() {
	if l.HeartbeatFrequencyMs == 0 {
		l.HeartbeatFrequencyMs = defaultHeartbeatFrequencyMs
	}
	if l.ShutdownTimeoutMs == 0 {
		l.ShutdownTimeoutMs = defaultShutdownTimeoutMs
	}
	if l.LocalNodeTimeoutMs == 0 {
		l.LocalNodeTimeoutMs = defaultLocalNodeTimeoutMs
	}
}

// set all to non-nil so the Engine doesn't have to check before each call
func (h *LifecycleHooks) setDefaultHooks() {
	if h.OnInitialized == nil {
		h.OnInitialized = func(err error) {}
	}
	if h.OnSubscriptionsReady == nil {
		h.OnSubscriptionsReady = func(_ []*sdkpb.TriggerSubscription, _ contexts.CRE, _ bool) error { return nil }
	}
	if h.OnSubscribedToTriggers == nil {
		h.OnSubscribedToTriggers = func(triggerIDs []string) {}
	}
	if h.OnTriggerEventDropped == nil {
		h.OnTriggerEventDropped = func(triggerID, eventID, reason string) {}
	}
	if h.OnResultReceived == nil {
		h.OnResultReceived = func(res *sdkpb.ExecutionResult) {}
	}
	if h.OnExecutionError == nil {
		h.OnExecutionError = func(msg string) {}
	}
	if h.OnExecutionFinished == nil {
		h.OnExecutionFinished = func(executionID, status string) {}
	}
	if h.OnExecutionStatusUpdate == nil {
		h.OnExecutionStatusUpdate = func(workflowID, executionID, triggerEventID string, triggerIndex int, status string, errClass events.ErrorClassification) {
		}
	}
	if h.OnTriggerAdmission == nil {
		h.OnTriggerAdmission = func(_ context.Context, _ triggers.CoordinatedEvent) error { return nil }
	}
	if h.OnRateLimited == nil {
		h.OnRateLimited = func(executionID string) {}
	}
	if h.OnNodeSynced == nil {
		h.OnNodeSynced = func(_ commoncap.Node, _ error) {}
	}
}
