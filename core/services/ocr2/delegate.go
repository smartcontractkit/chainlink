package ocr2

import (
	"context"
	"encoding/hex"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"github.com/jonboulle/clockwork"
	"github.com/pkg/errors"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/grpc"
	"gopkg.in/guregu/null.v4"

	chainselectors "github.com/smartcontractkit/chain-selectors"
	"github.com/smartcontractkit/libocr/commontypes"
	libocr2 "github.com/smartcontractkit/libocr/offchainreporting2plus"
	kvdb "github.com/smartcontractkit/libocr/offchainreporting2plus/keyvaluedatabase"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3shims"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
	"github.com/smartcontractkit/smdkg/dkgocr/oracleargs"

	"github.com/smartcontractkit/chainlink-common/keystore/corekeys"
	"github.com/smartcontractkit/chainlink-common/keystore/corekeys/ocr2key"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/consensus/requests"
	capabilitiespb "github.com/smartcontractkit/chainlink-common/pkg/capabilities/pb"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"
	"github.com/smartcontractkit/chainlink-common/pkg/diskmonitor"
	"github.com/smartcontractkit/chainlink-common/pkg/loop"
	"github.com/smartcontractkit/chainlink-common/pkg/loop/reportingplugins"
	"github.com/smartcontractkit/chainlink-common/pkg/loop/reportingplugins/ocr3"
	"github.com/smartcontractkit/chainlink-common/pkg/services/orgresolver"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink-common/pkg/sqlutil"
	"github.com/smartcontractkit/chainlink-common/pkg/types"
	"github.com/smartcontractkit/chainlink-common/pkg/types/core"
	llotypes "github.com/smartcontractkit/chainlink-common/pkg/types/llo"
	"github.com/smartcontractkit/chainlink-common/pkg/utils/mailbox"
	"github.com/smartcontractkit/chainlink-common/pkg/workflows/dontime"
	lloconfig "github.com/smartcontractkit/chainlink-data-streams/llo/pluginconfig"
	lloprotocol "github.com/smartcontractkit/chainlink-data-streams/llo/protocol"
	"github.com/smartcontractkit/chainlink-data-streams/llo/retirement"
	"github.com/smartcontractkit/chainlink-data-streams/llo/transmitter/dataengine"
	llov30 "github.com/smartcontractkit/chainlink-data-streams/llo/v30"
	"github.com/smartcontractkit/chainlink-evm/pkg/chains/legacyevm"
	"github.com/smartcontractkit/chainlink/v2/core/bridges"
	gatewayconnector "github.com/smartcontractkit/chainlink/v2/core/capabilities/gateway_connector"
	vaultcap "github.com/smartcontractkit/chainlink/v2/core/capabilities/vault"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/vault/vaulttypes"
	coreconfig "github.com/smartcontractkit/chainlink/v2/core/config"
	"github.com/smartcontractkit/chainlink/v2/core/config/env"
	"github.com/smartcontractkit/chainlink/v2/core/logger"
	"github.com/smartcontractkit/chainlink/v2/core/services/arbiter"
	"github.com/smartcontractkit/chainlink/v2/core/services/internal"
	"github.com/smartcontractkit/chainlink/v2/core/services/job"
	"github.com/smartcontractkit/chainlink/v2/core/services/keystore"
	"github.com/smartcontractkit/chainlink/v2/core/services/llo"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocr/capregconfig"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocr2/plugins/generic"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocr2/plugins/median"
	ringconfig "github.com/smartcontractkit/chainlink/v2/core/services/ocr2/plugins/ring/config"
	vaultocrplugin "github.com/smartcontractkit/chainlink/v2/core/services/ocr2/plugins/vault"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocr2/validate"
	ocr3beholderwrapper "github.com/smartcontractkit/chainlink/v2/core/services/ocr3/beholderwrapper"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocr3_1/beholderwrapper"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocr3_1/plugins/queue"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocrcommon"
	"github.com/smartcontractkit/chainlink/v2/core/services/pipeline"
	"github.com/smartcontractkit/chainlink/v2/core/services/relay"
	"github.com/smartcontractkit/chainlink/v2/core/services/ring"
	"github.com/smartcontractkit/chainlink/v2/core/services/shardorchestrator"
	"github.com/smartcontractkit/chainlink/v2/core/services/streams"
	"github.com/smartcontractkit/chainlink/v2/core/services/synchronization"
	"github.com/smartcontractkit/chainlink/v2/core/services/telemetry"
	syncerV2 "github.com/smartcontractkit/chainlink/v2/core/services/workflows/syncer/v2"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/v2/triggers"
	"github.com/smartcontractkit/chainlink/v2/core/utils"
	"github.com/smartcontractkit/chainlink/v2/plugins"
)

const (
	vaultCapabilityID   = internal.VaultCapabilityID
	vaultOCRConfigKey   = "vault"
	dkgOCRConfigKey     = "dkg"
	dontimeCapabilityID = internal.DontimeCapabilityID
	// dontimeCapabilityPrefix matches any dontime version (e.g. "dontime@2.0.0"),
	// so the registry-driven launch guard keeps working if the version changes.
	dontimeCapabilityPrefix      = "dontime"
	gaugeVaultDiskUsageBytes     = "platform_vault_disk_usage_bytes"
	vaultDiskMonitorTickInterval = time.Minute

	gaugeConsensusQueueBytes              = "platform_consensus_queue_usage_bytes"
	consensusQueueDiskMonitorTickInterval = time.Minute
)

type JobSpecNoRelayerError struct {
	PluginName string
	Err        error
}

func (e JobSpecNoRelayerError) Unwrap() error { return e.Err }

func (e JobSpecNoRelayerError) Error() string {
	return fmt.Sprintf("%s services: OCR2 job spec could not get relayer ID: %s", e.PluginName, e.Err)
}

type RelayNotEnabledError struct {
	PluginName string
	Relay      string
	Err        error
}

func (e RelayNotEnabledError) Unwrap() error { return e.Err }

func (e RelayNotEnabledError) Error() string {
	return fmt.Sprintf("%s services: failed to get relay %s, is it enabled? %s", e.PluginName, e.Relay, e.Err)
}

type RelayGetter interface {
	Get(id types.RelayID) (loop.Relayer, error)
	GetIDToRelayerMap() map[types.RelayID]loop.Relayer
}
type Delegate struct {
	ds                    sqlutil.DataSource
	jobORM                job.ORM
	bridgeORM             bridges.ORM
	pipelineRunner        pipeline.Runner
	streamRegistry        streams.Getter
	peerWrapper           *ocrcommon.SingletonPeerWrapper
	monitoringEndpointGen telemetry.MonitoringEndpointGenerator
	cfg                   DelegateConfig
	lggr                  logger.SugaredLogger
	ks                    keystore.OCR2
	ethKs                 keystore.Eth
	csaPublicKey          string
	workflowKs            keystore.Workflow
	dkgRecipientKs        keystore.DKGRecipient
	RelayGetter
	isNewlyCreatedJob     bool // Set to true if this is a new job freshly added, false if job was present already on node boot.
	mailMon               *mailbox.Monitor
	retirementReportCache retirement.RetirementReportCache

	legacyChains                   legacyevm.LegacyChainContainer // legacy: use relayers instead
	capabilitiesRegistry           registry.CapabilitiesRegistry
	dontimeStore                   *dontime.Store
	gatewayConnectorServiceWrapper *gatewayconnector.ServiceWrapper
	WorkflowRegistrySyncer         syncerV2.WorkflowRegistrySyncer
	OrgResolver                    orgresolver.OrgResolver
	limitsFactory                  limits.Factory
	ocrConfigService               capregconfig.OCRConfigService
	triggerCoordinator             triggers.Coordinator
	triggerQueue                   triggers.Queue
	meter                          metric.Meter

	// Registry-driven launch support: when the delegate is used via
	// LocalCapabilityManager (no job spec), these fields provide the
	// defaults that would otherwise come from the job spec.
	defaultBootstrappers []commontypes.BootstrapperLocator
	capRegistryAddress   string
	capRegistryChainID   string
	// localCfg gates registry-driven launch: capabilities in its
	// RegistryBasedLaunchAllowlist are started by LocalCapabilityManager,
	// and ServicesForSpec rejects job specs for them to avoid double launch.
	localCfg coreconfig.LocalCapabilities
	// lloKeyValueDatabaseFactory replaces the on-disk store for LLO v31
	// jobs when set. Tests only.
	lloKeyValueDatabaseFactory ocr3_1types.KeyValueDatabaseFactory
	// lloNetworkEndpointWrapper wraps the network endpoint factories LLO
	// jobs use when set. Tests only.
	lloNetworkEndpointWrapper LLONetworkEndpointWrapper
}

// LLONetworkEndpointWrapper wraps the network endpoint factories LLO jobs
// use, so a test can observe the traffic a DON moves. Tests only.
type LLONetworkEndpointWrapper interface {
	WrapEndpointFactory(ocrtypes.BinaryNetworkEndpointFactory) ocrtypes.BinaryNetworkEndpointFactory
	WrapEndpoint2Factory(ocrtypes.BinaryNetworkEndpoint2Factory) ocrtypes.BinaryNetworkEndpoint2Factory
}

type DelegateConfig interface {
	plugins.RegistrarConfig
	OCR2() ocr2Config
	JobPipeline() jobPipelineConfig
	Insecure() insecureConfig
	Mercury() dataengine.Mercury
	Threshold() coreconfig.Threshold
	Sharding() coreconfig.Sharding
	RingStoreForShard0() *ring.Store
}

// concrete implementation of DelegateConfig so it can be explicitly composed
type delegateConfig struct {
	plugins.RegistrarConfig
	ocr2        ocr2Config
	jobPipeline jobPipelineConfig
	insecure    insecureConfig
	mercury     mercuryConfig
	threshold   thresholdConfig
	sharding    coreconfig.Sharding
	ringStore   *ring.Store
}

func (d *delegateConfig) JobPipeline() jobPipelineConfig {
	return d.jobPipeline
}

func (d *delegateConfig) Insecure() insecureConfig {
	return d.insecure
}

func (d *delegateConfig) Threshold() coreconfig.Threshold {
	return d.threshold
}

func (d *delegateConfig) Mercury() dataengine.Mercury {
	return d.mercury
}

func (d *delegateConfig) OCR2() ocr2Config {
	return d.ocr2
}

func (d *delegateConfig) Sharding() coreconfig.Sharding {
	return d.sharding
}

func (d *delegateConfig) RingStoreForShard0() *ring.Store {
	return d.ringStore
}

type ocr2Config interface {
	BlockchainTimeout() time.Duration
	CaptureEATelemetry() bool
	ContractConfirmations() uint16
	ContractPollInterval() time.Duration
	ContractTransmitterTransmitTimeout() time.Duration
	DatabaseTimeout() time.Duration
	DefaultTransactionQueueDepth() uint32
	KeyBundleID() (string, error)
	SimulateTransactions() bool
	TraceLogging() bool
	SampleTelemetry() bool
	AllowNoBootstrappers() bool
	KeyValueStoreRootDir() string
}

type insecureConfig interface {
	OCRDevelopmentMode() bool
}

type jobPipelineConfig interface {
	MaxSuccessfulRuns() uint64
	ResultWriteQueueDepth() uint64
}

type mercuryConfig interface {
	Credentials(credName string) *types.MercuryCredentials
	Cache() dataengine.MercuryCache
	TLS() dataengine.MercuryTLS
	Transmitter() dataengine.MercuryTransmitter
	VerboseLogging() bool
}

type thresholdConfig interface {
	ThresholdKeyShare() string
}

func NewDelegateConfig(ocr2Cfg ocr2Config, m dataengine.Mercury, t coreconfig.Threshold, i insecureConfig, jp jobPipelineConfig, pluginProcessCfg plugins.RegistrarConfig, s coreconfig.Sharding, ringStore *ring.Store) DelegateConfig {
	return &delegateConfig{
		ocr2:            ocr2Cfg,
		RegistrarConfig: pluginProcessCfg,
		jobPipeline:     jp,
		insecure:        i,
		mercury:         m,
		threshold:       t,
		sharding:        s,
		ringStore:       ringStore,
	}
}

var _ job.Delegate = (*Delegate)(nil)

type DelegateOpts struct {
	Ds                             sqlutil.DataSource
	JobORM                         job.ORM
	BridgeORM                      bridges.ORM
	PipelineRunner                 pipeline.Runner
	StreamRegistry                 streams.Getter
	PeerWrapper                    *ocrcommon.SingletonPeerWrapper
	MonitoringEndpointGen          telemetry.MonitoringEndpointGenerator
	LegacyChains                   legacyevm.LegacyChainContainer
	Lggr                           logger.SugaredLogger
	Ks                             keystore.OCR2
	EthKs                          keystore.Eth
	// CSAPublicKey is this node's CSA public key in hex (from keystore.BuildBeholderAuth). LLO uses it to label the
	// observed value gauge.
	CSAPublicKey                   string
	Relayers                       RelayGetter
	MailMon                        *mailbox.Monitor
	CapabilitiesRegistry           registry.CapabilitiesRegistry
	DonTimeStore                   *dontime.Store
	RetirementReportCache          retirement.RetirementReportCache
	GatewayConnectorServiceWrapper *gatewayconnector.ServiceWrapper
	WorkflowKs                     keystore.Workflow
	DKGRecipientKs                 keystore.DKGRecipient
	WorkflowRegistrySyncer         syncerV2.WorkflowRegistrySyncer
	OrgResolver                    orgresolver.OrgResolver
	LimitsFactory                  limits.Factory
	OCRConfigService               capregconfig.OCRConfigService
	TriggerCoordinator             triggers.Coordinator
	TriggerQueue                   triggers.Queue
	// Meter creates the plugins' metrics.
	Meter metric.Meter

	// Registry-driven launch support: defaults for capabilities launched
	// via LocalCapabilityManager (no job spec).
	DefaultBootstrappers []commontypes.BootstrapperLocator
	CapRegistryAddress   string
	CapRegistryChainID   string
	LocalCfg             coreconfig.LocalCapabilities

	// LLOKeyValueDatabaseFactory replaces the on-disk pebble store LLO v31
	// jobs use when set. Tests only, so a benchmark can run in memory.
	LLOKeyValueDatabaseFactory ocr3_1types.KeyValueDatabaseFactory
	// LLONetworkEndpointWrapper wraps the network endpoint factories LLO
	// jobs use. Tests only, so a benchmark can count bytes on the wire.
	LLONetworkEndpointWrapper LLONetworkEndpointWrapper
}

func NewDelegate(
	opts DelegateOpts,
	cfg DelegateConfig,
) *Delegate {
	if cfg == nil {
		return nil
	}
	return &Delegate{
		ds:                             opts.Ds,
		jobORM:                         opts.JobORM,
		bridgeORM:                      opts.BridgeORM,
		pipelineRunner:                 opts.PipelineRunner,
		streamRegistry:                 opts.StreamRegistry,
		peerWrapper:                    opts.PeerWrapper,
		monitoringEndpointGen:          opts.MonitoringEndpointGen,
		legacyChains:                   opts.LegacyChains,
		cfg:                            cfg,
		lggr:                           logger.Sugared(opts.Lggr.Named("OCR2")),
		ks:                             opts.Ks,
		ethKs:                          opts.EthKs,
		csaPublicKey:                   opts.CSAPublicKey,
		workflowKs:                     opts.WorkflowKs,
		dkgRecipientKs:                 opts.DKGRecipientKs,
		RelayGetter:                    opts.Relayers,
		isNewlyCreatedJob:              false,
		mailMon:                        opts.MailMon,
		capabilitiesRegistry:           opts.CapabilitiesRegistry,
		dontimeStore:                   opts.DonTimeStore,
		retirementReportCache:          opts.RetirementReportCache,
		gatewayConnectorServiceWrapper: opts.GatewayConnectorServiceWrapper,
		WorkflowRegistrySyncer:         opts.WorkflowRegistrySyncer,
		OrgResolver:                    opts.OrgResolver,
		limitsFactory:                  opts.LimitsFactory,
		ocrConfigService:               opts.OCRConfigService,
		triggerCoordinator:             opts.TriggerCoordinator,
		triggerQueue:                   opts.TriggerQueue,
		meter:                          opts.Meter,
		defaultBootstrappers:           opts.DefaultBootstrappers,
		capRegistryAddress:             opts.CapRegistryAddress,
		capRegistryChainID:             opts.CapRegistryChainID,
		localCfg:                       opts.LocalCfg,
		lloKeyValueDatabaseFactory:     opts.LLOKeyValueDatabaseFactory,
		lloNetworkEndpointWrapper:      opts.LLONetworkEndpointWrapper,
	}
}

func (d *Delegate) JobType() job.Type {
	return job.OffchainReporting2
}

func (d *Delegate) BeforeJobCreated(_ job.Job) {
	// This is only called first time the job is created
	d.isNewlyCreatedJob = true
}
func (d *Delegate) AfterJobCreated(_ job.Job)  {}
func (d *Delegate) BeforeJobDeleted(_ job.Job) {}
func (d *Delegate) OnDeleteJob(ctx context.Context, jb job.Job) error {
	// If the job spec is malformed in any way, we report the error but return nil so that
	//  the job deletion itself isn't blocked.

	spec := jb.OCR2OracleSpec
	if spec == nil {
		d.lggr.Errorf("offchainreporting2.Delegate.OnDeleteJob called with wrong job type, ignoring non-OCR2 spec %v", jb)
		return nil
	}

	rid, err := spec.RelayID()
	if err != nil {
		d.lggr.Errorw("DeleteJob", "err", JobSpecNoRelayerError{Err: err, PluginName: string(spec.PluginType)})
		return nil //nolint:nilerr // deletion must not be blocked by a malformed spec
	}
	// we only have clean to do for the EVM
	if rid.Network == relay.NetworkEVM {
		return d.cleanupEVM(ctx, jb, rid)
	}
	return nil
}

// cleanupEVM is a helper for clean up EVM specific state when a job is deleted
func (d *Delegate) cleanupEVM(ctx context.Context, jb job.Job, relayID types.RelayID) error {
	//  If UnregisterFilter returns an
	//  error, that means it failed to remove a valid active filter from the db.  We do abort the job deletion
	//  in that case, since it should be easy for the user to retry and will avoid leaving the db in
	//  an inconsistent state.  This assumes UnregisterFilter will return nil if the filter wasn't found
	//  at all (no rows deleted).
	spec := jb.OCR2OracleSpec
	chainService, err := d.legacyChains.Get(relayID.ChainID)
	if err != nil {
		d.lggr.Errorw("cleanupEVM: failed to get chain id", "chainId", relayID.ChainID, "err", err)
		return nil
	}
	chain, ok := chainService.(legacyevm.Chain)
	if !ok {
		return fmt.Errorf("not available in LOOP Plugin mode: %w", stderrors.ErrUnsupported)
	}
	lp := chain.LogPoller()

	switch spec.PluginType {
	case types.LLO:
		var pluginCfg lloconfig.PluginConfig
		err = json.Unmarshal(spec.PluginConfig.Bytes(), &pluginCfg)
		if err != nil {
			return err
		}
		var chainDetails chainselectors.ChainDetails
		chainDetails, err = chainselectors.GetChainDetailsByChainIDAndFamily(relayID.ChainID, relayID.Network)
		if err != nil {
			return err
		}
		if err = llo.Cleanup(ctx, lp, pluginCfg.ChannelDefinitionsContractAddress, pluginCfg.DonID, d.ds, chainDetails.ChainSelector); err != nil {
			// Cleanup is optimistic. Don't return error here, as we don't want
			// to block job deletion
			d.lggr.Errorw("failed to cleanup llo", "err", err, "spec", spec)
		}
		return nil
	default:
		return nil
	}
}

// ServicesForSpec returns the OCR2 services that need to run for this job
func (d *Delegate) ServicesForSpec(ctx context.Context, jb job.Job) ([]job.ServiceCtx, error) {
	spec := jb.OCR2OracleSpec
	if spec == nil {
		return nil, errors.Errorf("offchainreporting2.Delegate expects an *job.OCR2OracleSpec to be present, got %v", jb)
	}

	// Reject job specs for capabilities that are launched from the on-chain
	// registry, so a capability is never started by both paths at once.
	// Match on the "dontime" prefix rather than a pinned version so future
	// dontime versions are covered too.
	if d.localCfg != nil && spec.PluginType == types.DonTimePlugin {
		for _, pattern := range d.localCfg.RegistryBasedLaunchAllowlist() {
			re, reErr := regexp.Compile(pattern)
			if reErr != nil {
				continue // invalid pattern; config load already flags it
			}
			if re.MatchString(dontimeCapabilityID) || strings.Contains(pattern, dontimeCapabilityPrefix) {
				source := "the on-chain capabilities registry"
				if d.localCfg.UseOffchainRegistry() {
					source = "the offchain capabilities registry (spec_config; [Capabilities.Local] UseOffchainRegistry = true)"
				}
				return nil, fmt.Errorf(
					"job spec not started: capability %q is in [Capabilities.Local] RegistryBasedLaunchAllowlist, so the LocalCapabilityManager launches it from %s; "+
						"this rejection is expected and harmless, and the job spec can be revoked",
					dontimeCapabilityID, source,
				)
			}
		}
	}

	transmitterID := spec.TransmitterID.String
	effectiveTransmitterID := transmitterID

	lggrCtx := loop.ContextValues{
		JobID:   jb.ID,
		JobName: jb.Name.ValueOrZero(),

		ContractID:    spec.ContractID,
		TransmitterID: transmitterID,
	}
	if spec.FeedID != nil && (*spec.FeedID != (common.Hash{})) {
		lggrCtx.FeedID = *spec.FeedID
		spec.RelayConfig["feedID"] = spec.FeedID
	}
	lggr := logger.Sugared(d.lggr.Named(string(jb.Type)).Named(jb.ExternalJobID.String()).With(lggrCtx.Args()...))

	kvStore := job.NewKVStore(jb.ID, d.ds)

	rid, err := spec.RelayID()
	if err != nil {
		return nil, JobSpecNoRelayerError{Err: err, PluginName: string(spec.PluginType)}
	}

	if rid.Network == relay.NetworkEVM {
		lggr = logger.Sugared(lggr.With("evmChainID", rid.ChainID))

		r, err2 := d.Get(rid)
		if err2 != nil {
			return nil, fmt.Errorf("could not get EVM Relayer for chain ID %s: %w", rid.ChainID, err2)
		}
		evm, err2 := r.EVM()
		if err2 != nil {
			return nil, fmt.Errorf("could not get EVMService for chain %s: %w", rid.ChainID, err2)
		}
		effectiveTransmitterID, err2 = GetEVMEffectiveTransmitterID(ctx, &jb, evm, lggr)
		if err2 != nil {
			return nil, fmt.Errorf("ServicesForSpec failed to get evm transmitterID: %w", err2)
		}
	}
	spec.RelayConfig["effectiveTransmitterID"] = effectiveTransmitterID
	spec.RelayConfig.ApplyDefaultsOCR2(d.cfg.OCR2())

	ocrDB := NewDB(d.ds, spec.ID, 0, lggr)
	if d.peerWrapper == nil {
		return nil, errors.New("cannot setup OCR2 job service, libp2p peer was missing")
	} else if !d.peerWrapper.IsStarted() {
		return nil, errors.New("peerWrapper is not started. OCR2 jobs require a started and running p2p v2 peer")
	}

	if d.cfg == nil {
		return nil, errors.New("cannot setup OCR2 job service, delegate config was missing")
	}
	lc, err := validate.ToLocalConfig(d.cfg.OCR2(), d.cfg.Insecure(), *spec)
	if err != nil {
		return nil, err
	}
	if err = libocr2.SanityCheckLocalConfig(lc); err != nil {
		return nil, err
	}
	lggr.Infow("OCR2 job using local config",
		"BlockchainTimeout", lc.BlockchainTimeout,
		"ContractConfigLoadTimeout", lc.ContractConfigLoadTimeout,
		"ContractConfigConfirmations", lc.ContractConfigConfirmations,
		"ContractConfigTrackerPollInterval", lc.ContractConfigTrackerPollInterval,
		"ContractTransmitterTransmitTimeout", lc.ContractTransmitterTransmitTimeout,
		"DatabaseTimeout", lc.DatabaseTimeout,
		"DefaultMaxDurationInitialization", lc.DefaultMaxDurationInitialization,
	)

	bootstrapPeers, err := ocrcommon.GetValidatedBootstrapPeers(spec.P2PV2Bootstrappers, d.peerWrapper.P2PConfig().V2().DefaultBootstrappers(), spec.AllowNoBootstrappers)
	if err != nil {
		return nil, err
	}
	lggr.Debugw("Using bootstrap peers", "peers", bootstrapPeers)
	// Fetch the specified OCR2 key bundle
	var kbID string
	if spec.OCRKeyBundleID.Valid {
		kbID = spec.OCRKeyBundleID.String
	} else if kbID, err = d.cfg.OCR2().KeyBundleID(); err != nil {
		return nil, err
	}
	kb, err := d.ks.Get(kbID)
	if err != nil {
		return nil, err
	}

	spec.CaptureEATelemetry = d.cfg.OCR2().CaptureEATelemetry()

	ctx = lggrCtx.ContextWithValues(ctx)
	switch spec.PluginType {
	case types.LLO:
		return d.newServicesLLO(ctx, lggr, jb, bootstrapPeers, kb, ocrDB, lc)

	case types.Median:
		return d.newServicesMedian(ctx, lggr, jb, bootstrapPeers, kb, kvStore, ocrDB, lc)

	case types.GenericPlugin:
		return d.newServicesGenericPlugin(ctx, lggr, jb, bootstrapPeers, kb, ocrDB, lc, d.capabilitiesRegistry,
			kvStore)

	case types.VaultPlugin:
		return d.newServicesVaultPlugin(ctx, lggr, jb, bootstrapPeers, kb, ocrDB, lc, d.capabilitiesRegistry, d.gatewayConnectorServiceWrapper, d.WorkflowRegistrySyncer, d.limitsFactory)

	case types.DonTimePlugin:
		// The job-spec path carries no registry capability ID, so fall back to
		// the pinned constant; the registry-driven path (NewServices) passes the
		// actual ID from the registry.
		return d.newDonTimePlugin(ctx, lggr, jb, bootstrapPeers, kb, ocrDB, lc, dontimeCapabilityID, d.limitsFactory)

	case types.RingPlugin:
		return d.newServicesRing(ctx, lggr, jb, bootstrapPeers, kb, ocrDB, lc)

	default:
		return nil, errors.Errorf("plugin type %s not supported", spec.PluginType)
	}
}

// NewServices builds OCR2 services for a capability launched via the
// LocalCapabilityManager (registry-driven path, no job spec).
//
// capabilityID is the registry capability ID (e.g. "dontime@1.0.0").
// donID is the on-chain DON ID this plugin process is being spawned for.
// pluginType identifies which OCR2 plugin to create (DonTimePlugin or ConsensusQueue).
// configJSON is the per-capability config from the registry.
// registryOCRConfig is the on-chain OCR3 config from the registry. It is required:
// the node's OCR key bundles and transmitter are taken from its signer in this config.
func (d *Delegate) NewServices(
	ctx context.Context,
	capabilityID string,
	donID uint32,
	pluginType types.OCR2PluginType,
	configJSON string,
	registryOCRConfig *ocrtypes.ContractConfig,
) ([]job.ServiceCtx, error) {
	if d.peerWrapper == nil || !d.peerWrapper.IsStarted() {
		return nil, errors.New("cannot setup OCR2 service, libp2p peer was missing or not started")
	}
	if d.cfg == nil {
		return nil, errors.New("cannot setup OCR2 service, delegate config was missing")
	}

	externalJobID := uuid.New()
	jobID := int32(0)
	lggrCtx := loop.ContextValues{
		JobID:   jobID,
		JobName: capabilityID,
	}
	lggr := logger.Sugared(d.lggr.Named(string(job.OffchainReporting2)).Named(externalJobID.String()).With(lggrCtx.Args()...))
	ctx = lggrCtx.ContextWithValues(ctx)

	// Resolve the OCR key bundles from the registry signer set. The signer may be a
	// multichain key covering several chain families, so all families are matched.
	kbs, signerIndex, err := registryOCRKeyBundles(d.ks, registryOCRConfig)
	if err != nil {
		return nil, err
	}
	kb, err := generic.OffchainEvmKeyBundle(kbs)
	if err != nil {
		return nil, err
	}
	kbID := kb.ID()
	signingConfig := make(map[string]any, len(kbs))
	for family, familyKB := range kbs {
		signingConfig[family] = familyKB.ID()
	}

	// Resolve bootstrap peers from TOML config defaults (P2P.V2.DefaultBootstrappers).
	bootstrapPeers := d.defaultBootstrappers

	// Resolve transmitter paired with this node's signer in the on-chain OCR config,
	// falling back to a keystore round-robin address.
	transmitterID, _ := generic.TransmitterAt(*registryOCRConfig, signerIndex)
	if transmitterID == "" && d.ethKs != nil && d.capRegistryChainID != "" {
		t, tErr := generic.DefaultTransmitterForChain(ctx, d.ethKs, d.capRegistryChainID)
		if tErr != nil {
			return nil, fmt.Errorf("failed to resolve transmitter: %w", tErr)
		}
		transmitterID = t
	}

	// Build a synthetic job spec so the existing plugin service creation can be reused.
	// Keep its relay fields equivalent to the legacy job template: RelayID expects the
	// network and chain ID separately, and the provider still consumes RelayConfig.
	spec := &job.OCR2OracleSpec{
		PluginType:         pluginType,
		ContractID:         d.capRegistryAddress,
		TransmitterID:      null.StringFrom(transmitterID),
		Relay:              relay.NetworkEVM,
		ChainID:            d.capRegistryChainID,
		RelayConfig:        registryOCR2RelayConfig(d.capRegistryChainID, pluginType, transmitterID),
		P2PV2Bootstrappers: bootstrapPeersToStrings(bootstrapPeers),
		OCRKeyBundleID:     null.StringFrom(kbID),
		OnchainSigningStrategy: job.JSONConfig{
			"strategyName": "multi-chain",
			"config":       signingConfig,
		},
		PluginConfig: job.JSONConfig{},
	}
	spec.RelayConfig.ApplyDefaultsOCR2(d.cfg.OCR2())

	// Build local config from delegate defaults.
	lc, err := validate.ToLocalConfig(d.cfg.OCR2(), d.cfg.Insecure(), *spec)
	if err != nil {
		return nil, fmt.Errorf("failed to build local config: %w", err)
	}
	if err = libocr2.SanityCheckLocalConfig(lc); err != nil {
		return nil, fmt.Errorf("local config sanity check failed: %w", err)
	}

	ocrDB := NewDB(d.ds, jobID, 0, lggr)

	jb := job.Job{
		ID:             jobID,
		ExternalJobID:  externalJobID,
		Type:           job.OffchainReporting2,
		OCR2OracleSpec: spec,
	}
	if configJSON != "" {
		jb.OCR2OracleSpec.PluginConfig = job.JSONConfig{}
		if jErr := json.Unmarshal([]byte(configJSON), &jb.OCR2OracleSpec.PluginConfig); jErr != nil {
			return nil, fmt.Errorf("failed to parse plugin config JSON: %w", jErr)
		}
	}

	lggr.Infow("launching OCR2 capability from registry",
		"capabilityID", capabilityID,
		"donID", donID,
		"pluginType", pluginType,
		"transmitterID", transmitterID,
		"ocrKeyBundleID", kbID,
		"capRegistryAddress", d.capRegistryAddress,
		"capRegistryChainID", d.capRegistryChainID,
		"numBootstrapPeers", len(bootstrapPeers),
		"signerIndex", signerIndex)

	switch pluginType {
	case types.DonTimePlugin:
		return d.newDonTimePlugin(ctx, lggr, jb, bootstrapPeers, kb, ocrDB, lc, capabilityID, d.limitsFactory)
	case types.ConsensusQueue:
		// The plugin ignores configJSON. Its limits come from the OCR offchain config, which the digest covers.
		return d.newServicesConsensusQueue(ctx, lggr, jb, bootstrapPeers, kb, ocrDB, lc, capabilityID, registryKVSubPath(capabilityID, donID))
	default:
		return nil, errors.Errorf("plugin type %s not supported for registry-driven launch", pluginType)
	}
}

func registryOCR2RelayConfig(chainID string, pluginType types.OCR2PluginType, transmitterID string) job.JSONConfig {
	return job.JSONConfig{
		"chainID":                chainID,
		"providerType":           string(pluginType),
		"effectiveTransmitterID": transmitterID,
		"sendingKeys":            []string{transmitterID},
	}
}

// registryKVSubPath returns the KV store sub-path for a capability launched from the registry. A registry launch gets
// a fresh ExternalJobID each time, so the path is keyed by the capability ID and DON ID instead, and the plugin's
// on-disk state survives restarts.
func registryKVSubPath(capabilityID string, donID uint32) string {
	safeID := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
			return r
		}
		return '_'
	}, capabilityID)
	return fmt.Sprintf("%s_don%d", safeID, donID)
}

// registryOCRKeyBundles returns the node's OCR key bundles, keyed by chain family, that
// make up its signer in the registry OCR config, along with the signer's index. It
// returns an error when there is no config or none of the node's bundles match a signer.
func registryOCRKeyBundles(ks keystore.OCR2, registryOCRConfig *ocrtypes.ContractConfig) (map[string]ocr2key.KeyBundle, int, error) {
	if registryOCRConfig == nil {
		return nil, -1, errors.New("no OCR config in the Capabilities Registry")
	}

	bundles, err := ks.GetAll()
	if err != nil {
		return nil, -1, fmt.Errorf("failed to get OCR2 key bundles: %w", err)
	}
	kbs, idx, ok := generic.SelectOCRKeyBundlesForConfig(bundles, registryOCRConfig)
	if !ok {
		return nil, -1, fmt.Errorf("none of the node's %d OCR key bundles match the signers in the registry OCR config", len(bundles))
	}
	return kbs, idx, nil
}

// bootstrapPeersToStrings converts BootstrapperLocator slice to string slice
// for the job spec P2PV2Bootstrappers field.
func bootstrapPeersToStrings(peers []commontypes.BootstrapperLocator) []string {
	result := make([]string, 0, len(peers))
	for _, p := range peers {
		for _, addr := range p.Addrs {
			result = append(result, fmt.Sprintf("%s@%s", p.PeerID, addr))
		}
	}
	return result
}

func GetEVMEffectiveTransmitterID(ctx context.Context, jb *job.Job, evm types.EVMService, lggr logger.SugaredLogger) (string, error) {
	spec := jb.OCR2OracleSpec
	if spec.PluginType == types.LLO {
		return spec.TransmitterID.String, nil
	}

	if spec.RelayConfig["sendingKeys"] == nil {
		spec.RelayConfig["sendingKeys"] = []string{spec.TransmitterID.String}
	} else if !spec.TransmitterID.Valid {
		sendingKeys, err := job.SendingKeysForJob(jb.OCR2OracleSpec)
		if err != nil {
			return "", err
		}
		if len(sendingKeys) > 1 {
			return "", errors.New("no plugin should have more than 1 sending key")
		}
		spec.TransmitterID = null.StringFrom(sendingKeys[0])
	}

	// effectiveTransmitterID is the transmitter address registered on the ocr contract. This is by default the EOA account on the node.
	// In the case of forwarding, the transmitter address is the forwarder contract deployed onchain between EOA and OCR contract.
	// ForwardingAllowed cannot be set with Mercury, so this should always be false for mercury jobs
	if jb.ForwardingAllowed {
		if evm == nil {
			return "", errors.New("job forwarding requires non-nil evm service")
		}

		var err error
		var effectiveTransmitterID common.Address
		// Median forwarders need special handling because of OCR2Aggregator transmitters whitelist.
		effectiveTransmitterID, err = evm.GetForwarderForEOA(ctx, common.HexToAddress(spec.TransmitterID.String), common.HexToAddress(spec.ContractID), string(spec.PluginType))
		if err == nil {
			return effectiveTransmitterID.String(), nil
		} else if !spec.TransmitterID.Valid {
			return "", errors.New("failed to get forwarder address and transmitterID is not set")
		}
		lggr.Warnw("Skipping forwarding for job, will fallback to default behavior", "job", jb.Name, "err", err)
	}

	return spec.TransmitterID.String, nil
}

func (d *Delegate) getRelayer(spec *job.OCR2OracleSpec) (types.RelayID, loop.Relayer, error) {
	rid, err := spec.RelayID()
	if err != nil {
		return types.RelayID{}, nil, JobSpecNoRelayerError{PluginName: string(spec.PluginType), Err: err}
	}

	relayer, err := d.Get(rid)
	if err != nil {
		return types.RelayID{}, nil, RelayNotEnabledError{Err: err, Relay: spec.Relay, PluginName: string(spec.PluginType)}
	}
	return rid, relayer, nil
}

func (d *Delegate) newServicesConsensusQueue(
	ctx context.Context,
	lggr logger.SugaredLogger,
	jb job.Job,
	bootstrapPeers []commontypes.BootstrapperLocator,
	kb ocr2key.KeyBundle,
	ocrDB *db,
	lc ocrtypes.LocalConfig,
	capabilityID string,
	kvSubPath string,
) (srvs []job.ServiceCtx, err error) {
	spec := jb.OCR2OracleSpec

	// The plugin reads its limits from the registry's OCR offchain config, not from spec.PluginConfig.
	rid, relayer, err := d.getRelayer(spec)
	if err != nil {
		return nil, err
	}

	provider, err := relayer.NewPluginProvider(ctx, types.RelayArgs{
		ExternalJobID: jb.ExternalJobID,
		JobID:         jb.ID,
		OracleSpecID:  spec.ID,
		ContractID:    spec.ContractID,
		New:           d.isNewlyCreatedJob,
		RelayConfig:   spec.RelayConfig.Bytes(),
		ProviderType:  string(types.OCR3Capability),
	}, types.PluginArgs{
		TransmitterID: spec.TransmitterID.String,
		PluginConfig:  spec.PluginConfig.Bytes(),
	})
	if err != nil {
		return nil, err
	}
	srvs = append(srvs, provider)

	oracleEndpoint := d.monitoringEndpointGen.GenMonitoringEndpoint(
		rid.Network,
		rid.ChainID,
		spec.ContractID,
		synchronization.TelemetryType(types.ConsensusQueue),
	)

	ocrLogger := ocrcommon.NewOCRWrapper(lggr, d.cfg.OCR2().TraceLogging(), func(ctx context.Context, msg string) {
		lggr.ErrorIf(d.jobORM.RecordError(ctx, jb.ID, msg), "unable to record error")
	})
	srvs = append(srvs, ocrLogger)

	dm, err := diskmonitor.NewDiskMonitor(
		lggr,
		d.cfg.OCR2().KeyValueStoreRootDir(),
		gaugeConsensusQueueBytes,
		consensusQueueDiskMonitorTickInterval,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create disk monitor: %w", err)
	}
	srvs = append(srvs, dm)

	fullPath, err := d.ensureKeyValueStorePath(kvSubPath)
	if err != nil {
		return nil, err
	}
	kvFactory := kvdb.NewPebbleKeyValueDatabaseFactory(fullPath)

	keyBundles := map[string]ocr2key.KeyBundle{
		string(corekeys.EVM): kb,
	}
	onchainKeyringAdapter, err := ocrcommon.NewOCR3OnchainKeyringMultiChainAdapter(keyBundles, lggr)
	if err != nil {
		return nil, err
	}

	configTracker, configDigester, lc, err := d.maybeWrapConfigService(capabilityID, capabilitiespb.OCR3ConfigDefaultKey, lggr, provider.ContractConfigTracker(), provider.OffchainConfigDigester(), lc)
	if err != nil {
		return nil, err
	}

	oracleArgs := libocr2.OCR3_1OracleArgs2[[]byte]{
		BinaryNetworkEndpointFactory: d.peerWrapper.Peer3_1,
		V2Bootstrappers:              bootstrapPeers,
		ContractConfigTracker:        configTracker,
		ContractTransmitter:          queue.NewTransmitter(ocrtypes.Account(spec.TransmitterID.String)),
		Database:                     ocrDB,
		KeyValueDatabaseFactory:      kvFactory,
		LocalConfig:                  lc,
		Logger:                       ocrLogger,
		MonitoringEndpoint:           oracleEndpoint,
		OffchainConfigDigester:       configDigester,
		OffchainKeyring:              kb,
		OnchainKeyring:               ocr3shims.OnchainKeyringAsOnchainKeyring2(onchainKeyringAdapter),
		MetricsRegisterer:            prometheus.WrapRegistererWith(map[string]string{"job_name": jb.Name.ValueOrZero()}, prometheus.DefaultRegisterer),
	}

	rpf, err := queue.NewConsensusQueuePluginFactory(lggr, d.limitsFactory, d.triggerCoordinator, d.triggerQueue, d.meter)
	if err != nil {
		return nil, err
	}

	wrappedRpf := beholderwrapper.NewReportingPluginFactory(rpf, lggr, string(types.ConsensusQueue), d.meter)
	oracleArgs.ReportingPluginFactory = wrappedRpf

	oracle, err := libocr2.NewOracle(oracleArgs)
	if err != nil {
		return nil, err
	}
	srvs = append(srvs, job.NewServiceAdapter(oracle))

	return srvs, nil
}

func (d *Delegate) ensureKeyValueStorePath(subPath string) (fullPath string, err error) {
	fullPath = filepath.Join(d.cfg.OCR2().KeyValueStoreRootDir(), subPath)
	if err = utils.EnsureDirAndMaxPerms(fullPath, os.FileMode(0o700)); err != nil {
		err = fmt.Errorf("failed to create key value store directory: %w", err)
	}
	return fullPath, err
}

func (d *Delegate) maybeWrapConfigService(id, key string, lggr logger.Logger, configTracker ocrtypes.ContractConfigTracker, configDigester ocrtypes.OffchainConfigDigester, localConfig ocrtypes.LocalConfig) (ocrtypes.ContractConfigTracker, ocrtypes.OffchainConfigDigester, ocrtypes.LocalConfig, error) {
	if d.ocrConfigService == nil {
		return configTracker, configDigester, localConfig, nil
	}
	var err error
	configTracker, err = d.ocrConfigService.GetConfigTracker(id, key, configTracker)
	if err != nil {
		return nil, nil, ocrtypes.LocalConfig{}, fmt.Errorf("failed to get config tracker from OCRConfigService: %w", err)
	}
	configDigester, err = d.ocrConfigService.GetConfigDigester(id, key, configDigester)
	if err != nil {
		return nil, nil, ocrtypes.LocalConfig{}, fmt.Errorf("failed to get config digester from OCRConfigService: %w", err)
	}
	localConfig = generic.AdjustLocalConfigForRegistryBasedConfig(localConfig)
	lggr.Infow("Using dynamic OCR config from registry", "capabilityID", id, "ocrConfigKey", key)

	return configTracker, configDigester, localConfig, nil
}

func (d *Delegate) newServicesVaultPlugin(
	ctx context.Context,
	lggr logger.SugaredLogger,
	jb job.Job,
	bootstrapPeers []commontypes.BootstrapperLocator,
	kb ocr2key.KeyBundle,
	ocrDB *db,
	lc ocrtypes.LocalConfig,
	capabilitiesRegistry registry.CapabilitiesRegistry,
	wrapper *gatewayconnector.ServiceWrapper,
	syncer syncerV2.WorkflowRegistrySyncer,
	limitsFactory limits.Factory,
) (srvs []job.ServiceCtx, err error) {
	spec := jb.OCR2OracleSpec

	cfg := &vaultocrplugin.Config{}
	err = json.Unmarshal(spec.PluginConfig.Bytes(), cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to instantiate vault plugin: failed to unmarshal plugin config: %w", err)
	}

	if wrapper == nil {
		return nil, errors.New("failed to instantiate vault plugin: gateway service wrapper is not configured")
	}

	dkgRecipientKeys, err := d.dkgRecipientKs.GetAll()
	if err != nil {
		return nil, fmt.Errorf("failed to get DKG recipient keys: %w", err)
	}
	if len(dkgRecipientKeys) == 0 {
		return nil, errors.New("failed to instantiate vault plugin: no DKG recipient keys found")
	}
	dkgRecipientKey := dkgRecipientKeys[0]

	requestLifecycle, err := vaultcap.NewRequestLifecycleTracker(lggr)
	if err != nil {
		return nil, fmt.Errorf("failed to instantiate vault plugin: failed to create request lifecycle tracker: %w", err)
	}

	gwconnector := wrapper.GetGatewayConnector()
	if gwconnector == nil {
		return nil, errors.New("failed to instantiate vault plugin: gateway connector is not set")
	}

	requestStore := requests.NewStore[*vaulttypes.Request]()
	clock := clockwork.NewRealClock()
	expiryDuration := cfg.RequestExpiryDuration.Duration()
	requestStoreHandler := requests.NewHandler(lggr, requestStore, clock, expiryDuration)
	lpk := vaultcap.NewLazyPublicKey()
	directReader := vaultcap.NewLazyDirectSecretsReader()
	vaultCapability, err := vaultcap.NewCapability(lggr, clock, expiryDuration, requestStoreHandler, capabilitiesRegistry, lpk, directReader, limitsFactory, requestLifecycle)
	if err != nil {
		return nil, fmt.Errorf("failed to instantiate vault plugin: failed to create vault capability: %w", err)
	}
	srvs = append(srvs, vaultCapability)

	envelopeSigner, err := vaultcap.NewOCR2KeySigner(kb)
	if err != nil {
		return nil, fmt.Errorf("failed to instantiate vault plugin: failed to create vault envelope signer: %w", err)
	}
	handler, err := vaultcap.NewGatewayHandler(vaultCapability, gwconnector, envelopeSigner, syncer, d.lggr, limitsFactory, nil, cfg.Auth0)
	if err != nil {
		return nil, fmt.Errorf("failed to instantiate vault plugin: failed to create vault handler: %w", err)
	}
	srvs = append(srvs, handler)

	rid, relayer, err := d.getRelayer(spec)
	if err != nil {
		return nil, err
	}

	provider, err := relayer.NewPluginProvider(ctx, types.RelayArgs{
		ExternalJobID: jb.ExternalJobID,
		JobID:         jb.ID,
		OracleSpecID:  spec.ID,
		ContractID:    spec.ContractID,
		New:           d.isNewlyCreatedJob,
		RelayConfig:   spec.RelayConfig.Bytes(),
		ProviderType:  string(types.OCR3Capability),
	}, types.PluginArgs{
		TransmitterID: spec.TransmitterID.String,
		PluginConfig:  spec.PluginConfig.Bytes(),
	})
	if err != nil {
		return nil, err
	}
	srvs = append(srvs, provider)

	oracleEndpoint := d.monitoringEndpointGen.GenMonitoringEndpoint(
		rid.Network,
		rid.ChainID,
		spec.ContractID,
		synchronization.TelemetryType(types.VaultPlugin),
	)

	ocrLogger := ocrcommon.NewOCRWrapper(lggr, d.cfg.OCR2().TraceLogging(), func(ctx context.Context, msg string) {
		lggr.ErrorIf(d.jobORM.RecordError(ctx, jb.ID, msg), "unable to record error")
	})
	srvs = append(srvs, ocrLogger)

	dm, err := diskmonitor.NewDiskMonitor(
		lggr,
		d.cfg.OCR2().KeyValueStoreRootDir(),
		gaugeVaultDiskUsageBytes,
		vaultDiskMonitorTickInterval,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to instantiate vault plugin: failed to create disk monitor: %w", err)
	}
	srvs = append(srvs, dm)

	fullPath, err := d.ensureKeyValueStorePath(jb.ExternalJobID.String())
	if err != nil {
		return nil, err
	}
	kvFactory := kvdb.NewPebbleKeyValueDatabaseFactory(fullPath)

	keyBundles := map[string]ocr2key.KeyBundle{
		string(corekeys.EVM): kb,
	}
	onchainKeyringAdapter, err := ocrcommon.NewOCR3OnchainKeyringMultiChainAdapter(keyBundles, lggr)
	if err != nil {
		return nil, err
	}

	// Get config tracker and digester, optionally wrapping with OCRConfigService
	configTracker, configDigester, vaultPluginLocalConfig, err := d.maybeWrapConfigService(vaultCapabilityID, vaultOCRConfigKey, lggr, provider.ContractConfigTracker(), provider.OffchainConfigDigester(), lc)
	if err != nil {
		return nil, err
	}

	oracleArgs := libocr2.OCR3_1OracleArgs3[[]byte]{
		BinaryNetworkEndpointFactory: d.peerWrapper.Peer3_1,
		V2Bootstrappers:              bootstrapPeers,
		ContractConfigTracker:        configTracker,
		ContractTransmitter: vaultocrplugin.NewTransmitter(
			lggr,
			ocrtypes.Account(spec.TransmitterID.String),
			requestStoreHandler,
			requestLifecycle,
		),
		Database:                ocrDB,
		KeyValueDatabaseFactory: kvFactory,
		LocalConfig:             vaultPluginLocalConfig,
		Logger:                  ocrLogger,
		MonitoringEndpoint:      oracleEndpoint,
		OffchainConfigDigester:  configDigester,
		OffchainKeyring:         kb,
		OnchainKeyring:          ocr3shims.OnchainKeyringAsOnchainKeyring2(onchainKeyringAdapter),
		MetricsRegisterer:       prometheus.WrapRegistererWith(map[string]string{"job_name": jb.Name.ValueOrZero()}, prometheus.DefaultRegisterer),
	}
	rpf, err := vaultocrplugin.NewReportingPluginFactory(
		lggr,
		requestStore,
		vaultocrplugin.NewVaultORM(d.ds),
		&dkgRecipientKey,
		lpk,
		directReader,
		limitsFactory,
		requestLifecycle,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to instantiate vault plugin: failed to create reporting plugin factory: %w", err)
	}
	wrappedRpf := beholderwrapper.NewReportingPluginFactory2(
		rpf,
		lggr,
		"vault",
		d.meter,
	)
	oracleArgs.ReportingPluginFactory = wrappedRpf

	oracle, err := libocr2.NewOracle(oracleArgs)
	if err != nil {
		return nil, err
	}
	srvs = append(srvs, job.NewServiceAdapter(oracle))

	// Add a DKG oracle in-parallel to populate key shares.
	dkgLogger := logger.Sugared(lggr.With("vaultDependency", "dkg", "dkgContractID", cfg.DKG.ContractID))
	dkgOcrLogger := ocrcommon.NewOCRWrapper(dkgLogger, d.cfg.OCR2().TraceLogging(), func(ctx context.Context, msg string) {
		dkgLogger.ErrorIf(d.jobORM.RecordError(ctx, jb.ID, msg), "unable to record error")
	})
	srvs = append(srvs, dkgOcrLogger)

	dkgProvider, err := relayer.NewPluginProvider(ctx, types.RelayArgs{
		ExternalJobID: jb.ExternalJobID,
		JobID:         jb.ID,
		OracleSpecID:  spec.ID,
		ContractID:    cfg.DKG.ContractID,
		New:           d.isNewlyCreatedJob,
		RelayConfig:   spec.RelayConfig.Bytes(),
		ProviderType:  string(types.OCR3Capability),
	}, types.PluginArgs{
		TransmitterID: spec.TransmitterID.String,
		PluginConfig:  []byte{},
	})
	if err != nil {
		return nil, err
	}
	srvs = append(srvs, dkgProvider)

	fullPathDKG := filepath.Join(d.cfg.OCR2().KeyValueStoreRootDir(), jb.ExternalJobID.String(), "_dkg")
	err = utils.EnsureDirAndMaxPerms(fullPathDKG, os.FileMode(0o700))
	if err != nil {
		return nil, fmt.Errorf("failed to create key value store directory: %w", err)
	}
	dkgOracleEndpoint := d.monitoringEndpointGen.GenMonitoringEndpoint(
		rid.Network,
		rid.ChainID,
		cfg.DKG.ContractID,
		synchronization.TelemetryType(types.DKG),
	)

	// Get DKG config tracker and digester, optionally wrapping with OCRConfigService
	dkgConfigTracker, dkgConfigDigester, dkgPluginLocalConfig, err := d.maybeWrapConfigService(vaultCapabilityID, dkgOCRConfigKey, lggr, dkgProvider.ContractConfigTracker(), dkgProvider.OffchainConfigDigester(), lc)
	if err != nil {
		return nil, err
	}

	dkgOracleArgs := oracleargs.OCR3_1OracleArgsForSanMarinoDKG(
		d.peerWrapper.Peer3_1,
		bootstrapPeers,
		dkgConfigTracker,
		ocrDB,
		kvdb.NewPebbleKeyValueDatabaseFactory(fullPathDKG),
		dkgPluginLocalConfig,
		dkgOcrLogger,
		prometheus.WrapRegistererWith(map[string]string{"job_name": string(types.DKG)}, prometheus.DefaultRegisterer),
		dkgOracleEndpoint,
		dkgConfigDigester,
		kb,
		dkgRecipientKey,
		vaultocrplugin.NewVaultORM(d.ds),
		common.HexToAddress(cfg.DKG.ContractID),
	)
	dkgOracle, err := libocr2.NewOracle(dkgOracleArgs)
	if err != nil {
		return nil, err
	}
	srvs = append(srvs, job.NewServiceAdapter(dkgOracle))

	return srvs, nil
}

func (d *Delegate) newDonTimePlugin(
	ctx context.Context,
	lggr logger.SugaredLogger,
	jb job.Job,
	bootstrapPeers []commontypes.BootstrapperLocator,
	kb ocr2key.KeyBundle,
	ocrDB *db,
	lc ocrtypes.LocalConfig,
	capabilityID string,
	limitsFactory limits.Factory,
) (srvs []job.ServiceCtx, err error) {
	spec := jb.OCR2OracleSpec

	rid, relayer, err := d.getRelayer(spec)
	if err != nil {
		return nil, err
	}

	provider, err := relayer.NewPluginProvider(ctx, types.RelayArgs{
		ExternalJobID: jb.ExternalJobID,
		JobID:         jb.ID,
		OracleSpecID:  spec.ID,
		ContractID:    spec.ContractID,
		New:           d.isNewlyCreatedJob,
		RelayConfig:   spec.RelayConfig.Bytes(),
		ProviderType:  string(types.DonTimePlugin),
	}, types.PluginArgs{
		TransmitterID: spec.TransmitterID.String,
		PluginConfig:  spec.PluginConfig.Bytes(),
	})
	if err != nil {
		return nil, err
	}
	srvs = append(srvs, provider)

	oracleEndpoint := d.monitoringEndpointGen.GenMonitoringEndpoint(
		rid.Network,
		rid.ChainID,
		spec.ContractID,
		synchronization.TelemetryType(types.DonTimePlugin),
	)

	transmitter := dontime.NewTransmitter(lggr, d.dontimeStore, ocrtypes.Account(spec.TransmitterID.String))

	ocrLogger := ocrcommon.NewOCRWrapper(lggr, d.cfg.OCR2().TraceLogging(), func(ctx context.Context, msg string) {
		lggr.ErrorIf(d.jobORM.RecordError(ctx, jb.ID, msg), "unable to record error")
	})
	srvs = append(srvs, ocrLogger)

	onchainSigningStrategy := validate.OCR2OnchainSigningStrategy{}
	err = json.Unmarshal(spec.OnchainSigningStrategy.Bytes(), &onchainSigningStrategy)
	if err != nil {
		return nil, err
	}

	var onchainKeyringAdapter ocr3types.OnchainKeyring[[]byte]
	if onchainSigningStrategy.IsMultiChain() {
		// We are extracting the config beforehand
		keyBundles := map[string]ocr2key.KeyBundle{}
		for name := range onchainSigningStrategy.ConfigCopy() {
			kbID, ostErr := onchainSigningStrategy.KeyBundleID(name)
			if ostErr != nil {
				return nil, ostErr
			}
			os, ostErr := d.ks.Get(kbID)
			if ostErr != nil {
				return nil, ostErr
			}
			keyBundles[name] = os
		}
		onchainKeyringAdapter, err = ocrcommon.NewOCR3OnchainKeyringMultiChainAdapter(keyBundles, lggr)
		if err != nil {
			return nil, err
		}
	} else {
		onchainKeyringAdapter = ocrcommon.NewOCR3OnchainKeyringAdapter(kb)
	}

	// Get config tracker and digester, optionally wrapping with OCRConfigService.
	// capabilityID is the registry capability ID (e.g. "dontime@1.0.0"); it keys
	// the OCRConfigService cache, so it must match the ID the registry carries.
	configTracker, configDigester, lc, err := d.maybeWrapConfigService(capabilityID, capabilitiespb.OCR3ConfigDefaultKey, lggr, provider.ContractConfigTracker(), provider.OffchainConfigDigester(), lc)
	if err != nil {
		return nil, err
	}

	oracleArgs := libocr2.OCR3OracleArgs2[[]byte]{
		BinaryNetworkEndpointFactory: d.peerWrapper.Peer2,
		V2Bootstrappers:              bootstrapPeers,
		ContractConfigTracker:        configTracker,
		ContractTransmitter:          transmitter,
		Database:                     ocrDB,
		LocalConfig:                  generic.AdjustLocalConfigForRegistryBasedConfig(lc),
		Logger:                       ocrLogger,
		MonitoringEndpoint:           oracleEndpoint,
		OffchainConfigDigester:       configDigester,
		OffchainKeyring:              kb,
		OnchainKeyring:               ocr3shims.OnchainKeyringAsOnchainKeyring2(onchainKeyringAdapter),
		MetricsRegisterer:            prometheus.WrapRegistererWith(map[string]string{"job_name": jb.Name.ValueOrZero()}, prometheus.DefaultRegisterer),
	}
	baseFactory, err := dontime.NewFactory(d.dontimeStore, lggr.Named("DonTimePluginFactory"))
	if err != nil {
		return nil, err
	}
	err = baseFactory.InitLimits(limitsFactory)
	if err != nil {
		return nil, err
	}
	oracleArgs.ReportingPluginFactory = ocr3beholderwrapper.NewReportingPluginFactory(
		baseFactory,
		lggr,
		"dontime",
	)

	oracle, err := libocr2.NewOracle(oracleArgs)
	if err != nil {
		return nil, err
	}
	srvs = append(srvs, job.NewServiceAdapter(oracle))
	return srvs, nil
}

func (d *Delegate) newServicesRing(
	ctx context.Context,
	lggr logger.SugaredLogger,
	jb job.Job,
	bootstrapPeers []commontypes.BootstrapperLocator,
	kb ocr2key.KeyBundle,
	ocrDB *db,
	lc ocrtypes.LocalConfig,
) (srvs []job.ServiceCtx, err error) {
	spec := jb.OCR2OracleSpec

	rid, relayer, err := d.getRelayer(spec)
	if err != nil {
		return nil, err
	}

	provider, err := relayer.NewPluginProvider(ctx, types.RelayArgs{
		ExternalJobID: jb.ExternalJobID,
		JobID:         jb.ID,
		OracleSpecID:  spec.ID,
		ContractID:    spec.ContractID,
		New:           d.isNewlyCreatedJob,
		RelayConfig:   spec.RelayConfig.Bytes(),
		ProviderType:  string(types.RingPlugin),
	}, types.PluginArgs{
		TransmitterID: spec.TransmitterID.String,
		PluginConfig:  spec.PluginConfig.Bytes(),
	})
	if err != nil {
		return nil, err
	}
	srvs = append(srvs, provider)

	oracleEndpoint := d.monitoringEndpointGen.GenMonitoringEndpoint(
		rid.Network,
		rid.ChainID,
		spec.ContractID,
		synchronization.TelemetryType(types.RingPlugin),
	)

	// Get sharding config
	shardingCfg := d.cfg.Sharding()

	// Ring jobs only run on shard 0, where the Arbiter and ShardOrchestrator are created
	if shardingCfg.ShardIndex() != 0 {
		return nil, fmt.Errorf("ring jobs can only run on shard 0, current shard index: %d", shardingCfg.ShardIndex())
	}

	// Get ContractReaderFactory from relayer for shard config reading
	contractReaderFactory := func(ctx context.Context, cfg []byte) (types.ContractReader, error) {
		return relayer.NewContractReader(ctx, cfg)
	}

	// Parse and validate Ring plugin configuration
	var ringPluginConfig ringconfig.PluginConfig
	if err = ringPluginConfig.Unmarshal(spec.PluginConfig.Bytes()); err != nil {
		return nil, fmt.Errorf("failed to parse Ring plugin config: %w", err)
	}
	if err = ringPluginConfig.Validate(); err != nil {
		return nil, fmt.Errorf("invalid Ring plugin config: %w", err)
	}
	shardConfigAddr := ringPluginConfig.ShardConfigAddr

	arbiterSvc, arbiterErr := arbiter.New(
		lggr,
		contractReaderFactory,
		shardConfigAddr,
		shardingCfg.ArbiterPort(),
		shardingCfg.ArbiterPollInterval(),
		shardingCfg.ArbiterRetryInterval(),
	)
	if arbiterErr != nil {
		return nil, fmt.Errorf("failed to create arbiter: %w", arbiterErr)
	}
	srvs = append(srvs, arbiterSvc)
	lggr.Info("Arbiter service created")

	ringStore := d.cfg.RingStoreForShard0()
	if ringStore == nil {
		ringStore = ring.NewStore()
	}
	orchestratorSvc := shardorchestrator.New(
		int(shardingCfg.ShardOrchestratorPort()),
		ringStore,
		lggr,
	)
	srvs = append(srvs, orchestratorSvc)
	lggr.Infow("ShardOrchestrator service created", "shardIndex", shardingCfg.ShardIndex())

	// Create RingArbiterClient that calls the Arbiter directly (no gRPC network)
	arbiterScalerClient := arbiter.NewRingArbiterClient(arbiterSvc.ArbiterScalerServer(), lggr)

	transmitter := ring.NewTransmitter(lggr, ringStore, arbiterScalerClient, ocrtypes.Account(spec.TransmitterID.String))

	ocrLogger := ocrcommon.NewOCRWrapper(lggr, d.cfg.OCR2().TraceLogging(), func(ctx context.Context, msg string) {
		lggr.ErrorIf(d.jobORM.RecordError(ctx, jb.ID, msg), "unable to record error")
	})
	srvs = append(srvs, ocrLogger)

	onchainSigningStrategy := validate.OCR2OnchainSigningStrategy{}
	err = json.Unmarshal(spec.OnchainSigningStrategy.Bytes(), &onchainSigningStrategy)
	if err != nil {
		return nil, err
	}

	var onchainKeyringAdapter ocr3types.OnchainKeyring[[]byte]
	if onchainSigningStrategy.IsMultiChain() {
		keyBundles := map[string]ocr2key.KeyBundle{}
		for name := range onchainSigningStrategy.ConfigCopy() {
			kbID, ostErr := onchainSigningStrategy.KeyBundleID(name)
			if ostErr != nil {
				return nil, ostErr
			}
			os, ostErr := d.ks.Get(kbID)
			if ostErr != nil {
				return nil, ostErr
			}
			keyBundles[name] = os
		}
		onchainKeyringAdapter, err = ocrcommon.NewOCR3OnchainKeyringMultiChainAdapter(keyBundles, lggr)
		if err != nil {
			return nil, err
		}
	} else {
		onchainKeyringAdapter = ocrcommon.NewOCR3OnchainKeyringAdapter(kb)
	}

	oracleArgs := libocr2.OCR3OracleArgs2[[]byte]{
		BinaryNetworkEndpointFactory: d.peerWrapper.Peer2,
		V2Bootstrappers:              bootstrapPeers,
		ContractConfigTracker:        provider.ContractConfigTracker(),
		ContractTransmitter:          transmitter,
		Database:                     ocrDB,
		LocalConfig:                  lc,
		Logger:                       ocrLogger,
		MonitoringEndpoint:           oracleEndpoint,
		OffchainConfigDigester:       provider.OffchainConfigDigester(),
		OffchainKeyring:              kb,
		OnchainKeyring:               ocr3shims.OnchainKeyringAsOnchainKeyring2(onchainKeyringAdapter),
		MetricsRegisterer:            prometheus.WrapRegistererWith(map[string]string{"job_name": jb.Name.ValueOrZero()}, prometheus.DefaultRegisterer),
	}
	oracleArgs.ReportingPluginFactory, err = ring.NewFactory(ringStore, arbiterScalerClient, lggr.Named("RingPluginFactory"), &ring.ConsensusConfig{
		BatchSize:  100,         // Default batch size
		TimeToSync: time.Second, // Default sync time
	})
	if err != nil {
		return nil, err
	}

	oracle, err := libocr2.NewOracle(oracleArgs)
	if err != nil {
		return nil, err
	}

	srvs = append(srvs, job.NewServiceAdapter(oracle))
	return srvs, nil
}

type connProvider interface {
	ClientConn() grpc.ClientConnInterface
}

func (d *Delegate) newServicesGenericPlugin(
	ctx context.Context,
	lggr logger.SugaredLogger,
	jb job.Job,
	bootstrapPeers []commontypes.BootstrapperLocator,
	kb ocr2key.KeyBundle,
	ocrDB *db,
	lc ocrtypes.LocalConfig,
	capabilitiesRegistry registry.CapabilitiesRegistry,
	keyValueStore core.KeyValueStore,
) (srvs []job.ServiceCtx, err error) {
	spec := jb.OCR2OracleSpec
	// NOTE: we don't need to validate this config, since that happens as part of creating the job.
	// See: validate/validate.go's `validateSpec`.
	pCfg := validate.OCR2GenericPluginConfig{}
	err = json.Unmarshal(spec.PluginConfig.Bytes(), &pCfg)
	if err != nil {
		return nil, err
	}
	// NOTE: we don't need to validate the strategy, since that happens as part of creating the job.
	// See: validate/validate.go's `validateSpec`.
	onchainSigningStrategy := validate.OCR2OnchainSigningStrategy{}
	err = json.Unmarshal(spec.OnchainSigningStrategy.Bytes(), &onchainSigningStrategy)
	if err != nil {
		return nil, err
	}

	plugEnv := env.NewPlugin(pCfg.PluginName)

	command := pCfg.Command
	if command == "" {
		command = plugEnv.Cmd.Get()
	}

	// Add the default pipeline to the pluginConfig
	pCfg.Pipelines = append(
		pCfg.Pipelines,
		validate.PipelineSpec{Name: "__DEFAULT_PIPELINE__", Spec: jb.Pipeline.Source},
	)

	rid, relayer, err := d.getRelayer(spec)
	if err != nil {
		return nil, err
	}

	relayerSet, err := generic.NewRelayerSet(d.RelayGetter, jb.ExternalJobID, jb.ID, d.isNewlyCreatedJob)
	if err != nil {
		return nil, fmt.Errorf("failed to create relayer set: %w", err)
	}

	provider, err := relayer.NewPluginProvider(ctx, types.RelayArgs{
		ExternalJobID: jb.ExternalJobID,
		JobID:         jb.ID,
		OracleSpecID:  spec.ID,
		ContractID:    spec.ContractID,
		New:           d.isNewlyCreatedJob,
		RelayConfig:   spec.RelayConfig.Bytes(),
		ProviderType:  pCfg.ProviderType,
	}, types.PluginArgs{
		TransmitterID: spec.TransmitterID.String,
		PluginConfig:  spec.PluginConfig.Bytes(),
	})
	if err != nil {
		return nil, err
	}
	srvs = append(srvs, provider)

	envVars, err := plugins.ParseEnvFile(plugEnv.Env.Get())
	if err != nil {
		return nil, fmt.Errorf("failed to parse median env file: %w", err)
	}
	if len(pCfg.EnvVars) > 0 {
		for k, v := range pCfg.EnvVars {
			envVars = append(envVars, k+"="+v)
		}
	}

	pluginLggr := lggr.Named(pCfg.PluginName).Named(spec.ContractID).Named(spec.GetID())
	cmdFn, grpcOpts, err := d.cfg.RegisterLOOP(plugins.CmdConfig{
		ID:  fmt.Sprintf("%s-%s-%s", pCfg.PluginName, spec.ContractID, spec.GetID()),
		Cmd: command,
		Env: envVars,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to register loop: %w", err)
	}

	errorLog := &errorLog{jobID: jb.ID, recordError: d.jobORM.RecordError}
	var providerClientConn grpc.ClientConnInterface
	providerConn, ok := provider.(connProvider)
	if ok {
		providerClientConn = providerConn.ClientConn()
	} else {
		// We chose to deal with the difference between a LOOP provider and an embedded provider here rather than
		// in NewServerAdapter because this has a smaller blast radius, as the scope of this workaround is to
		// enable the medianpoc for EVM and not touch the other providers.
		// TODO: remove this workaround when the EVM relayer is running inside of an LOOPP
		d.lggr.Info("provider is not a LOOPP provider, switching to provider server")

		ps, err2 := loop.NewProviderServer(provider, types.OCR2PluginType(pCfg.ProviderType), d.lggr)
		if err2 != nil {
			return nil, fmt.Errorf("cannot start EVM provider server: %w", err2)
		}
		providerClientConn, err2 = ps.GetConn()
		if err2 != nil {
			return nil, fmt.Errorf("cannot connect to EVM provider server: %w", err)
		}
		srvs = append(srvs, ps)
	}

	pc, err := json.Marshal(pCfg.Config)
	if err != nil {
		return nil, fmt.Errorf("cannot dump plugin config to string before sending to plugin: %w", err)
	}

	pluginConfig := core.ReportingPluginServiceConfig{
		PluginName:    pCfg.PluginName,
		Command:       command,
		ProviderType:  pCfg.ProviderType,
		TelemetryType: pCfg.TelemetryType,
		PluginConfig:  string(pc),
	}

	pr := generic.NewPipelineRunnerAdapter(pluginLggr, jb, d.pipelineRunner)
	ta := generic.NewTelemetryAdapter(d.monitoringEndpointGen)

	oracleEndpoint := d.monitoringEndpointGen.GenMonitoringEndpoint(
		rid.Network,
		rid.ChainID,
		spec.ContractID,
		synchronization.TelemetryType(pCfg.TelemetryType),
	)

	ocrLogger := ocrcommon.NewOCRWrapper(lggr, d.cfg.OCR2().TraceLogging(), func(ctx context.Context, msg string) {
		lggr.ErrorIf(d.jobORM.RecordError(ctx, jb.ID, msg), "unable to record error")
	})
	srvs = append(srvs, ocrLogger)

	switch pCfg.OCRVersion {
	case 2:
		plugin := reportingplugins.NewLOOPPService(pluginLggr, grpcOpts, cmdFn, pluginConfig, providerClientConn, pr, ta,
			errorLog, keyValueStore, relayerSet)
		oracleArgs := libocr2.OCR2OracleArgs{
			BinaryNetworkEndpointFactory: d.peerWrapper.Peer2,
			V2Bootstrappers:              bootstrapPeers,
			Database:                     ocrDB,
			LocalConfig:                  lc,
			Logger:                       ocrLogger,
			MonitoringEndpoint:           oracleEndpoint,
			OffchainKeyring:              kb,
			OnchainKeyring:               kb,
			ContractTransmitter:          provider.ContractTransmitter(),
			ContractConfigTracker:        provider.ContractConfigTracker(),
			OffchainConfigDigester:       provider.OffchainConfigDigester(),
			MetricsRegisterer:            prometheus.WrapRegistererWith(map[string]string{"job_name": jb.Name.ValueOrZero()}, prometheus.DefaultRegisterer),
		}
		oracleArgs.ReportingPluginFactory = plugin
		srvs = append(srvs, plugin)
		oracle, oracleErr := libocr2.NewOracle(oracleArgs)
		if oracleErr != nil {
			return nil, oracleErr
		}
		srvs = append(srvs, job.NewServiceAdapter(oracle))

	case 3:
		// OCR3 with OCR2 OnchainKeyring and ContractTransmitter
		plugin := ocr3.NewLOOPPService(
			pluginLggr,
			grpcOpts,
			cmdFn,
			pluginConfig,
			providerClientConn,
			pr,
			ta,
			errorLog,
			capabilitiesRegistry,
			keyValueStore,
			relayerSet,
		)

		// Adapt the provider's contract transmitter for OCR3, unless
		// the provider exposes an OCR3ContractTransmitter interface, in which case
		// we'll use that instead.
		contractTransmitter := ocr3types.ContractTransmitter[[]byte](
			ocrcommon.NewOCR3ContractTransmitterAdapter(provider.ContractTransmitter()),
		)
		if ocr3Provider, ok := provider.(types.OCR3ContractTransmitter); ok {
			contractTransmitter = ocr3Provider.OCR3ContractTransmitter()
		}
		var onchainKeyringAdapter ocr3types.OnchainKeyring[[]byte]
		if onchainSigningStrategy.IsMultiChain() {
			// We are extracting the config beforehand
			keyBundles := map[string]ocr2key.KeyBundle{}
			for name := range onchainSigningStrategy.ConfigCopy() {
				kbID, ostErr := onchainSigningStrategy.KeyBundleID(name)
				if ostErr != nil {
					return nil, ostErr
				}
				os, ostErr := d.ks.Get(kbID)
				if ostErr != nil {
					return nil, ostErr
				}
				keyBundles[name] = os
			}
			onchainKeyringAdapter, err = ocrcommon.NewOCR3OnchainKeyringMultiChainAdapter(keyBundles, lggr)
			if err != nil {
				return nil, err
			}
		} else {
			onchainKeyringAdapter = ocrcommon.NewOCR3OnchainKeyringAdapter(kb)
		}
		oracleArgs := libocr2.OCR3OracleArgs2[[]byte]{
			BinaryNetworkEndpointFactory: d.peerWrapper.Peer2,
			V2Bootstrappers:              bootstrapPeers,
			ContractConfigTracker:        provider.ContractConfigTracker(),
			ContractTransmitter:          contractTransmitter,
			Database:                     ocrDB,
			LocalConfig:                  lc,
			Logger:                       ocrLogger,
			MonitoringEndpoint:           oracleEndpoint,
			OffchainConfigDigester:       provider.OffchainConfigDigester(),
			OffchainKeyring:              kb,
			OnchainKeyring:               ocr3shims.OnchainKeyringAsOnchainKeyring2(onchainKeyringAdapter),
			MetricsRegisterer:            prometheus.WrapRegistererWith(map[string]string{"job_name": jb.Name.ValueOrZero()}, prometheus.DefaultRegisterer),
		}
		oracleArgs.ReportingPluginFactory = plugin
		srvs = append(srvs, plugin)
		oracle, err := libocr2.NewOracle(oracleArgs)
		if err != nil {
			return nil, err
		}
		srvs = append(srvs, job.NewServiceAdapter(oracle))

	default:
		return nil, fmt.Errorf("unknown OCR version: %d", pCfg.OCRVersion)
	}

	return srvs, nil
}

func (d *Delegate) newServicesLLO(
	ctx context.Context,
	lggr logger.SugaredLogger,
	jb job.Job,
	bootstrapPeers []commontypes.BootstrapperLocator,
	kb ocr2key.KeyBundle,
	ocrDB *db,
	lc ocrtypes.LocalConfig,
) ([]job.ServiceCtx, error) {
	spec := jb.OCR2OracleSpec
	transmitterID := spec.TransmitterID.String
	if len(transmitterID) != 64 {
		return nil, errors.Errorf("ServicesForSpec: streams job type requires transmitter ID to be a 32-byte hex string, got: %q", transmitterID)
	}
	if _, err := hex.DecodeString(transmitterID); err != nil {
		return nil, errors.Wrapf(err, "ServicesForSpec: streams job type requires transmitter ID to be a 32-byte hex string, got: %q", transmitterID)
	}

	rid, relayer, err := d.getRelayer(spec)
	if err != nil {
		return nil, err
	}

	provider, err2 := relayer.NewLLOProvider(ctx,
		types.RelayArgs{
			ExternalJobID: jb.ExternalJobID,
			JobID:         jb.ID,
			ContractID:    spec.ContractID,
			New:           d.isNewlyCreatedJob,
			RelayConfig:   spec.RelayConfig.Bytes(),
			ProviderType:  string(spec.PluginType),
		}, types.PluginArgs{
			TransmitterID: transmitterID,
			PluginConfig:  spec.PluginConfig.Bytes(),
		})
	if err2 != nil {
		return nil, err2
	}

	var pluginCfg lloconfig.PluginConfig
	if err = json.Unmarshal(spec.PluginConfig.Bytes(), &pluginCfg); err != nil {
		return nil, err
	}
	lggr = logger.Sugared(lggr.Named("LLO").With("donID", pluginCfg.DonID, "channelDefinitionsContractAddress", pluginCfg.ChannelDefinitionsContractAddress))

	// Handle key bundle IDs explicitly specified in job spec
	kbm := make(map[llotypes.ReportFormat]llo.Key)
	for rfStr, kbid := range pluginCfg.KeyBundleIDs {
		k, err3 := d.ks.Get(kbid)
		if err3 != nil {
			return nil, fmt.Errorf("job %d (%s) specified key bundle ID %q for report format %s, but got error trying to load it: %w", jb.ID, jb.Name.ValueOrZero(), kbid, rfStr, err3)
		}
		rf, err4 := llotypes.ReportFormatFromString(rfStr)
		if err4 != nil {
			return nil, fmt.Errorf("job %d (%s) specified key bundle ID %q for report format %s, but it is not a recognized report format: %w", jb.ID, jb.Name.ValueOrZero(), kbid, rfStr, err4)
		}
		kbm[rf] = k
	}

	// Use the default key bundle if not specified
	// TODO: MERC-3594
	evmKeySignedFormats := []llotypes.ReportFormat{
		// NOTE: Just use EVM key for signing everything. This isn't
		// necessarily required, just seems easiest since it's the only key
		// type available for now.
		llotypes.ReportFormatJSON,
		llotypes.ReportFormatEVMPremiumLegacy,
		llotypes.ReportFormatRetirement,
		llotypes.ReportFormatEVMABIEncodeUnpacked,
		llotypes.ReportFormatEVMABIEncodeUnpackedExpr,
		llotypes.ReportFormatCapabilityTrigger,
		llotypes.ReportFormatEVMStreamlined,
	}
	for _, rf := range evmKeySignedFormats {
		if _, exists := kbm[rf]; !exists {
			// Use the first if unspecified
			kbs, err3 := d.ks.GetAllOfType("evm")
			if err3 != nil {
				return nil, err3
			}
			if len(kbs) == 0 {
				return nil, fmt.Errorf("no on-chain signing keys found for report format %s", "evm")
			} else if len(kbs) > 1 {
				lggr.Debugf("Multiple on-chain signing keys found for report format %s, using the first", rf.String())
			}
			kbm[rf] = kbs[0]
		}
	}

	// FIXME: This is a bit confusing because the OCR2 key bundle actually
	// includes an EVM on-chain key... but LLO only uses the key bundle for the
	// offchain keys and the supported onchain keys are defined in the plugin
	// config on the job spec instead.
	// https://smartcontract-it.atlassian.net/browse/MERC-3594
	lggr.Infof("Using on-chain signing keys for LLO job %d (%s): %v", jb.ID, jb.Name.ValueOrZero(), kbm)
	kr := llo.NewOnchainKeyring(lggr, kbm, pluginCfg.DonID)

	telemetryContractID := fmt.Sprintf("%s/%d", spec.ContractID, pluginCfg.DonID)

	// The plugin version is a property of the protocol instance, not of the
	// job: a v30 -> v31 blue/green handover runs one of each.
	pluginVersions := make([]lloconfig.PluginVersion, len(provider.ContractConfigTrackers()))
	for i := range pluginVersions {
		pluginVersions[i] = pluginCfg.PluginVersionForInstance(i)
	}

	cfg := llo.DelegateConfig{
		Logger:     lggr,
		DataSource: d.ds,
		Runner:     d.pipelineRunner,
		Registry:   d.streamRegistry,

		JobName:            jb.Name,
		CaptureEATelemetry: jb.OCR2OracleSpec.CaptureEATelemetry,
		// NOTE: These can be turned off/on, or made configurable in future if
		// necessary
		CaptureObservationTelemetry: false,
		CaptureOutcomeTelemetry:     jb.OCR2OracleSpec.CaptureEATelemetry,
		CaptureReportTelemetry:      false,

		ChannelDefinitionCache:   provider.ChannelDefinitionCache(),
		RetirementReportCache:    d.retirementReportCache,
		ShouldRetireCache:        provider.ShouldRetireCache(),
		RetirementReportCodec:    lloprotocol.StandardRetirementReportCodec{},
		PluginMonitoringEndpoint: d.monitoringEndpointGen.GenMultitypeMonitoringEndpoint(rid.Network, rid.ChainID, telemetryContractID),
		DonID:                    pluginCfg.DonID,
		ChainID:                  rid.ChainID,
		CSAPublicKey:             d.csaPublicKey,

		TraceLogging:                 d.cfg.OCR2().TraceLogging(),
		SampleTelemetry:              d.cfg.OCR2().SampleTelemetry(),
		BinaryNetworkEndpointFactory: d.lloEndpointFactory(),
		V2Bootstrappers:              bootstrapPeers,
		ContractTransmitter:          provider.ContractTransmitter(),
		ContractConfigTrackers:       provider.ContractConfigTrackers(),
		LocalConfig:                  lc,
		OCR3MonitoringEndpoint:       d.monitoringEndpointGen.GenMonitoringEndpoint(rid.Network, rid.ChainID, telemetryContractID, synchronization.OCR3Mercury),
		OCR3_1MonitoringEndpoint:     d.monitoringEndpointGen.GenMonitoringEndpoint(rid.Network, rid.ChainID, telemetryContractID, synchronization.OCR3_1Mercury),
		OffchainConfigDigester:       provider.OffchainConfigDigester(),
		OffchainKeyring:              kb,
		OnchainKeyring:               kr,

		// Enable verbose logging if either Mercury.VerboseLogging is on or OCR2.TraceLogging is on
		ReportingPluginConfig: llov30.Config{VerboseLogging: d.cfg.Mercury().VerboseLogging() || d.cfg.OCR2().TraceLogging()},
		NewOCR3DB: func(pluginID int32) ocr3types.Database {
			return NewDB(d.ds, spec.ID, pluginID, lggr)
		},

		PluginVersions: pluginVersions,
		V31Config:      pluginCfg.V31,
	}

	// The v31 plugin additionally requires the "2" network endpoint factory and
	// a persistent replicated key-value store, wired here the same way the vault
	// and DKG OCR3.1 plugins are (pebble under OCR2().KeyValueStoreRootDir()).
	// They are built whenever any instance is v31: during a v30 -> v31 handover
	// only the staging instance needs them, but they are per job. The store
	// directory stays per job too, since the key-value database is created per
	// config digest and so the instances cannot collide inside it.
	// The disk monitor only runs for the on-disk pebble store. An injected
	// factory has no directory to measure.
	var diskMonitor *llo.KeyValueStoreDiskMonitor
	if pluginCfg.AnyV31() {
		cfg.BinaryNetworkEndpoint2Factory = d.lloEndpoint2Factory()
		cfg.KeyValueDatabaseFactory = d.lloKeyValueDatabaseFactory
		if cfg.KeyValueDatabaseFactory == nil {
			fullPath := filepath.Join(d.cfg.OCR2().KeyValueStoreRootDir(), jb.ExternalJobID.String())
			if err = utils.EnsureDirAndMaxPerms(fullPath, os.FileMode(0o700)); err != nil {
				return nil, fmt.Errorf("failed to create LLO key value store directory: %w", err)
			}
			cfg.KeyValueDatabaseFactory = kvdb.NewPebbleKeyValueDatabaseFactory(fullPath)
			if diskMonitor, err = llo.NewKeyValueStoreDiskMonitor(lggr, d.meter, fullPath, jb.ExternalJobID.String()); err != nil {
				return nil, fmt.Errorf("failed to create LLO key value store disk monitor: %w", err)
			}
		}
	}

	oracle, err := llo.NewDelegate(cfg)
	if err != nil {
		return nil, err
	}
	if diskMonitor != nil {
		return []job.ServiceCtx{provider, oracle, diskMonitor}, nil
	}
	return []job.ServiceCtx{provider, oracle}, nil
}

func (d *Delegate) newServicesMedian(
	ctx context.Context,
	lggr logger.SugaredLogger,
	jb job.Job,
	bootstrapPeers []commontypes.BootstrapperLocator,
	kb ocr2key.KeyBundle,
	kvStore job.KVStore,
	ocrDB *db,
	lc ocrtypes.LocalConfig,
) ([]job.ServiceCtx, error) {
	spec := jb.OCR2OracleSpec

	rid, relayer, err := d.getRelayer(spec)
	if err != nil {
		return nil, err
	}

	ocrLogger := ocrcommon.NewOCRWrapper(lggr, d.cfg.OCR2().TraceLogging(), func(ctx context.Context, msg string) {
		lggr.ErrorIf(d.jobORM.RecordError(ctx, jb.ID, msg), "unable to record error")
	})

	lc.EnableTransmissionTelemetry = true
	oracleArgsNoPlugin := libocr2.OCR2OracleArgs{
		BinaryNetworkEndpointFactory: d.peerWrapper.Peer2,
		V2Bootstrappers:              bootstrapPeers,
		Database:                     ocrDB,
		LocalConfig:                  lc,
		Logger:                       ocrLogger,
		MonitoringEndpoint:           d.monitoringEndpointGen.GenMonitoringEndpoint(rid.Network, rid.ChainID, spec.ContractID, synchronization.OCR2Median),
		OffchainKeyring:              kb,
		OnchainKeyring:               kb,
		MetricsRegisterer:            prometheus.WrapRegistererWith(map[string]string{"job_name": jb.Name.ValueOrZero()}, prometheus.DefaultRegisterer),
	}
	errorLog := &errorLog{jobID: jb.ID, recordError: d.jobORM.RecordError}
	enhancedTelemChan := make(chan ocrcommon.EnhancedTelemetryData, 100)
	mConfig := median.NewMedianConfig(
		d.cfg.JobPipeline().MaxSuccessfulRuns(),
		d.cfg.JobPipeline().ResultWriteQueueDepth(),
		d.cfg,
	)

	medianServices, err2 := median.NewMedianServices(ctx, jb, d.isNewlyCreatedJob, relayer, kvStore, d.pipelineRunner, lggr, oracleArgsNoPlugin, mConfig, enhancedTelemChan, errorLog)

	if ocrcommon.ShouldCollectEnhancedTelemetry(&jb) {
		enhancedTelemService := ocrcommon.NewEnhancedTelemetryService(&jb, enhancedTelemChan, make(chan struct{}), d.monitoringEndpointGen.GenMonitoringEndpoint(rid.Network, rid.ChainID, spec.ContractID, synchronization.EnhancedEA), lggr.Named("EnhancedTelemetry"))
		medianServices = append(medianServices, enhancedTelemService)
	} else {
		lggr.Infow("Enhanced telemetry is disabled for job", "job", jb.Name)
	}

	medianServices = append(medianServices, ocrLogger)

	return medianServices, err2
}

// errorLog implements [loop.ErrorLog]
type errorLog struct {
	jobID       int32
	recordError func(ctx context.Context, jobID int32, description string) error
}

func (l *errorLog) SaveError(ctx context.Context, msg string) error {
	return l.recordError(ctx, l.jobID, msg)
}

// lloEndpointFactory returns the OCR3 network endpoint factory for LLO jobs,
// wrapped for testing and benchmarking.
func (d *Delegate) lloEndpointFactory() ocrtypes.BinaryNetworkEndpointFactory {
	if d.lloNetworkEndpointWrapper != nil {
		return d.lloNetworkEndpointWrapper.WrapEndpointFactory(d.peerWrapper.Peer2)
	}
	return d.peerWrapper.Peer2
}

// lloEndpoint2Factory is lloEndpointFactory for the OCR3.1 endpoint.
func (d *Delegate) lloEndpoint2Factory() ocrtypes.BinaryNetworkEndpoint2Factory {
	if d.lloNetworkEndpointWrapper != nil {
		return d.lloNetworkEndpointWrapper.WrapEndpoint2Factory(d.peerWrapper.Peer3_1)
	}
	return d.peerWrapper.Peer3_1
}
