package standardcapabilities

import (
	"context"
	"crypto"
	"fmt"
	"path/filepath"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/pelletier/go-toml"
	"github.com/pkg/errors"

	capkeystore "github.com/smartcontractkit/capabilities/libs/capability/keystore"
	ocrcommontypes "github.com/smartcontractkit/libocr/commontypes"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
	ragetypes "github.com/smartcontractkit/libocr/ragep2p/types"

	"github.com/smartcontractkit/chainlink-common/keystore/corekeys"
	"github.com/smartcontractkit/chainlink-common/keystore/corekeys/ocr2key"
	"github.com/smartcontractkit/chainlink-common/keystore/corekeys/p2pkey"
	capabilitiespb "github.com/smartcontractkit/chainlink-common/pkg/capabilities/pb"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"
	commonconfig "github.com/smartcontractkit/chainlink-common/pkg/config"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/loop"
	"github.com/smartcontractkit/chainlink-common/pkg/services/orgresolver"
	"github.com/smartcontractkit/chainlink-common/pkg/settings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/cresettings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink-common/pkg/sqlutil"
	"github.com/smartcontractkit/chainlink-common/pkg/types"
	"github.com/smartcontractkit/chainlink-common/pkg/types/core"
	gatewayconnector "github.com/smartcontractkit/chainlink/v2/core/capabilities/gateway_connector"
	triggercap "github.com/smartcontractkit/chainlink/v2/core/capabilities/triggers"
	coreconfig "github.com/smartcontractkit/chainlink/v2/core/config"
	"github.com/smartcontractkit/chainlink/v2/core/services/gateway/connector"
	"github.com/smartcontractkit/chainlink/v2/core/services/job"
	"github.com/smartcontractkit/chainlink/v2/core/services/keystore"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocr/capregconfig"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocr2/plugins/generic"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocrcommon"
	"github.com/smartcontractkit/chainlink/v2/core/services/standardcapabilities/conversions"
	"github.com/smartcontractkit/chainlink/v2/plugins"
)

type RelayGetter interface {
	Get(id types.RelayID) (loop.Relayer, error)
	GetIDToRelayerMap() map[types.RelayID]loop.Relayer
}

type Delegate struct {
	logger                  logger.Logger
	ds                      sqlutil.DataSource
	jobORM                  job.ORM
	registry                registry.CapabilitiesRegistry
	cfg                     plugins.RegistrarConfig
	relayers                RelayGetter
	gatewayConnectorWrapper *gatewayconnector.ServiceWrapper
	ks                      keystore.Master
	getPeerID               func() (ragetypes.PeerID, error)
	ocrPeerWrapper          *ocrcommon.SingletonPeerWrapper
	newOracleFactoryFn      NewOracleFactoryFn
	orgResolver             orgresolver.OrgResolver
	creSettings             settings.Broadcaster
	ocrConfigService        capregconfig.OCRConfigService
	localCfg                coreconfig.LocalCapabilities
	defaultBootstrappers    []ocrcommontypes.BootstrapperLocator
	capRegistryAddress      string
	capRegistryChainID      string
	shardIndex              uint32
	limitsFactory           limits.Factory
	// configDir is where v2 processes' config files are written. See NewConfigDir.
	configDir string

	isNewlyCreatedJob bool
}

type NewOracleFactoryFn func(generic.OracleFactoryParams) (core.OracleFactory, error)

func NewDelegate(
	logger logger.Logger,
	ds sqlutil.DataSource,
	jobORM job.ORM,
	registry registry.CapabilitiesRegistry,
	cfg plugins.RegistrarConfig,
	relayers RelayGetter,
	gatewayConnectorWrapper *gatewayconnector.ServiceWrapper,
	ks keystore.Master,
	getPeerID func() (ragetypes.PeerID, error),
	ocrPeerWrapper *ocrcommon.SingletonPeerWrapper,
	newOracleFactoryFn NewOracleFactoryFn,
	orgResolver orgresolver.OrgResolver,
	creSettings settings.Broadcaster,
	ocrConfigService capregconfig.OCRConfigService,
	localCfg coreconfig.LocalCapabilities,
	defaultBootstrappers []ocrcommontypes.BootstrapperLocator,
	capRegistryAddress string,
	capRegistryChainID string,
	shardIndex uint32,
	limitsFactory limits.Factory,
	configDir string,
) (*Delegate, error) {
	if registry == nil {
		return nil, errors.New("capabilities registry must not be nil")
	}
	if getPeerID == nil {
		return nil, errors.New("getPeerID must not be nil")
	}
	return &Delegate{
		logger:                  logger,
		ds:                      ds,
		jobORM:                  jobORM,
		registry:                registry,
		cfg:                     cfg,
		relayers:                relayers,
		isNewlyCreatedJob:       false,
		gatewayConnectorWrapper: gatewayConnectorWrapper,
		ks:                      ks,
		getPeerID:               getPeerID,
		ocrPeerWrapper:          ocrPeerWrapper,
		newOracleFactoryFn:      newOracleFactoryFn,
		orgResolver:             orgResolver,
		creSettings:             creSettings,
		ocrConfigService:        ocrConfigService,
		localCfg:                localCfg,
		defaultBootstrappers:    defaultBootstrappers,
		capRegistryAddress:      capRegistryAddress,
		capRegistryChainID:      capRegistryChainID,
		shardIndex:              shardIndex,
		limitsFactory:           limitsFactory,
		configDir:               configDir,
	}, nil
}

func (d *Delegate) JobType() job.Type {
	return job.StandardCapabilities
}

func (d *Delegate) BeforeJobCreated(job job.Job) {
	// This is only called first time the job is created
	d.isNewlyCreatedJob = true
}

func (d *Delegate) ServicesForSpec(ctx context.Context, spec job.Job) ([]job.ServiceCtx, error) {
	command := spec.StandardCapabilitiesSpec.Command
	configJSON := spec.StandardCapabilitiesSpec.Config

	if d.localCfg != nil {
		capabilityID := conversions.GetCapabilityIDFromCommand(command, configJSON)
		if capabilityID != "" && d.localCfg.IsAllowlisted(capabilityID) {
			source := "the on-chain capabilities registry"
			if d.localCfg.UseOffchainRegistry() {
				source = "the offchain capabilities registry (spec_config; [Capabilities.Local] UseOffchainRegistry = true)"
			}
			return nil, fmt.Errorf(
				"job spec not started: capability %q is in [Capabilities.Local] RegistryBasedLaunchAllowlist, so the LocalCapabilityManager launches it from %s; "+
					"this rejection is expected and harmless, and the job spec can be revoked",
				capabilityID, source,
			)
		}
	}

	// Job-spec boot path: capability DON ID is not carried in the spec, so the
	// host best-effort resolves it from the capability registry inside NewServices.
	// On a node that belongs to multiple DONs running the same capability, the
	// registry lookup cannot disambiguate which DON this plugin serves, so it
	// resolves to 0 and the plugin falls back to the consumer workflow's DON ID
	// for event labeling. Carrying the DON ID in the job spec would close that
	// gap; tracked as a follow-up. See CRE-4409.
	// The job-spec launch path has no registry OCR3 config to thread; NewServices falls
	// back to the cached OCRConfigService when available.
	return d.NewServices(ctx, command, configJSON, spec.ID, spec.Name.ValueOrZero(), spec.ExternalJobID, &spec.StandardCapabilitiesSpec.OracleFactory, 0, nil)
}

// NewServices builds the per-job services for a Standard Capabilities LOOP.
//
// capabilityDonID is the on-chain DON ID this plugin process is being spawned
// for, when known by the caller. Pass 0 from the job-spec boot path (NewServices
// will resolve it from the capability registry); pass a nonzero value from the
// LocalCapabilityManager boot path where the (capID, donID) pairing is already
// known. The resolved value is plumbed to the plugin via
// StandardCapabilitiesDependencies.CapabilityDonID at Initialise time.
func (d *Delegate) NewServices(
	ctx context.Context,
	command string,
	configJSON string,
	jobID int32,
	jobName string,
	externalJobID uuid.UUID,
	oracleFactoryConfig *job.OracleFactoryConfig,
	capabilityDonID uint32,
	registryOCRConfig *ocrtypes.ContractConfig,
) ([]job.ServiceCtx, error) {
	log := logger.Sugared(logger.Named(d.logger, "StandardCapabilities")).Named(strconv.Itoa(int(jobID))).Named(jobName)

	if v2Cmd, ok := d.v2Command(ctx, command); ok {
		return d.newServicesV2(ctx, log, v2Cmd, filepath.Base(command), configJSON, capabilityDonID)
	}

	// Warn when neither the job spec nor the TOML config provide bootstrap peers.
	// The oracle factory will fail at startup if it can't find peers, so the error
	// surfaces anyway — but logging here gives an earlier, clearer signal.
	if oracleFactoryConfig != nil && oracleFactoryConfig.Enabled && len(oracleFactoryConfig.BootstrapPeers) == 0 && len(d.defaultBootstrappers) == 0 {
		log.Warnw("no bootstrap peers found in job spec or P2P.V2.DefaultBootstrappers; the oracle factory may fail to start")
	}

	// Standard capabilities get a process-local KV store, never the Postgres-backed one:
	// registry-launched capabilities have no jobs row (jobID == 0), so job_kv_store's
	// job_id foreign key would reject every write. Only the HTTP trigger uses the store,
	// as a short-lived request cache; losing it on restart is acceptable.
	kvStore := job.NewInMemoryKVStore()

	// Enable signing and decryption for the capability, if available.
	var ks core.Keystore
	var decrypter core.Decrypter
	var signer crypto.Signer
	if d.ks.Workflow() != nil {
		workflowKeys, err := d.ks.Workflow().GetAll()
		if err != nil {
			return nil, fmt.Errorf("failed to get workflow keys: %w", err)
		}
		if len(workflowKeys) > 0 {
			decrypter = &workflowKeys[0]
		}
	}
	if d.ks.P2P() != nil && d.getPeerID != nil {
		peerID, err := d.getPeerID()
		if err != nil {
			log.Warnw("getPeerID() failed, will extract default peerID from Keystore", "error", err)
		}
		p2pKey, err := d.ks.P2P().GetOrFirst(p2pkey.PeerID(peerID))
		if err != nil {
			return nil, fmt.Errorf("external peer wrapper does not pertain to a valid P2P key %x: %w", peerID, err)
		}
		signer = p2pKey
	}
	ks, err := core.NewSignerDecrypter(core.StandardCapabilityAccount, signer, decrypter)
	if err != nil {
		return nil, fmt.Errorf("failed to create signer decrypter: %w", err)
	}

	relayerSet, err := generic.NewRelayerSet(d.relayers, externalJobID, jobID, d.isNewlyCreatedJob)
	if err != nil {
		return nil, fmt.Errorf("failed to create relayer set: %w", err)
	}

	capabilityID := conversions.GetCapabilityIDFromCommand(command, configJSON)
	if d.ocrConfigService != nil && capabilityID == "" {
		log.Warnw("No capability ID mapping for command, using legacy config only",
			"command", command)
	}

	// Resolve the on-chain OCR config for this capability so we can align this node's
	// signing key and transmitter with what the registry expects. The registry-driven
	// launch path (LocalCapabilityManager) threads it in directly; the job-spec launch
	// path falls back to the cached OCRConfigService. Nil means no config is available
	// yet, in which case local defaults are used.
	ocrContractConfig := registryOCRConfig
	if ocrContractConfig == nil && d.ocrConfigService != nil && capabilityID != "" {
		if cc, ok := d.ocrConfigService.GetContractConfig(capabilityID, capabilitiespb.OCR3ConfigDefaultKey); ok {
			ocrContractConfig = &cc
		}
	}

	// ocrKeyBundles holds the bundles, keyed by chain family, that sign reports for this
	// node. offchainKB provides the offchain keyring for OCR (the EVM bundle).
	var ocrKeyBundles map[string]ocr2key.KeyBundle
	var offchainKB ocr2key.KeyBundle
	// signerIndex is this node's position in the on-chain OCR config, or -1 if unknown.
	signerIndex := -1
	if ocrContractConfig != nil {
		// Select the bundles matching this node's signer in the on-chain OCR config from
		// the Capabilities Registry. The signer may be a multichain key covering several
		// chain families, so match against all of the node's OCR key bundles.
		var allBundles []ocr2key.KeyBundle
		allBundles, err = d.ks.OCR2().GetAll()
		if err != nil {
			return nil, err
		}
		kbs, idx, ok := generic.SelectOCRKeyBundlesForConfig(allBundles, ocrContractConfig)
		if !ok {
			return nil, fmt.Errorf("none of the node's %d OCR key bundles match the signers in the on-chain OCR config", len(allBundles))
		}
		ocrKeyBundles = kbs
		signerIndex = idx
		offchainKB, err = generic.OffchainEvmKeyBundle(kbs)
		if err != nil {
			return nil, err
		}
	}
	if offchainKB == nil {
		var ocrEvmKeyBundles []ocr2key.KeyBundle
		ocrEvmKeyBundles, err = d.ks.OCR2().GetAllOfType(corekeys.EVM)
		if err != nil {
			return nil, err
		}
		if len(ocrEvmKeyBundles) == 0 {
			offchainKB, err = d.ks.OCR2().Create(ctx, corekeys.EVM)
			if err != nil {
				return nil, errors.Wrap(err, "failed to create OCR key bundle")
			}
		} else {
			// Use the first bundle as a fallback, which may cause unexpected behavior
			// if using the OracleFactory.
			offchainKB = ocrEvmKeyBundles[0]
		}
		ocrKeyBundles = map[string]ocr2key.KeyBundle{string(corekeys.EVM): offchainKB}
	}

	// Extract the transmitter paired with this node's signer from the on-chain OCR config.
	// The caller passes it to ResolveOracleFactoryConfig so the node uses exactly the
	// transmitter the OCR config expects. Empty when no registry config is available.
	var transmitter string
	if ocrContractConfig != nil {
		if t, ok := generic.TransmitterAt(*ocrContractConfig, signerIndex); ok {
			transmitter = t
		} else {
			log.Warnw("node signer not found in on-chain OCR config; falling back to round-robin transmitter",
				"ocrKeyBundleID", offchainKB.ID())
		}
	}

	// Registry-launched chain capabilities share one spec_config across the DON; fill the per-node values.
	configJSON, err = d.withChainNodeFills(configJSON, capabilityID, transmitter)
	if err != nil {
		return nil, err
	}

	// Always resolve the oracle factory config to fill in any missing fields
	// (contract address, chain ID, key bundle, transmitter, signing strategy).
	// Job spec values take precedence; empty fields are resolved from the
	// Capabilities Registry and node keystore.
	var oracleFactoryCfg job.OracleFactoryConfig
	var resolvedSigning job.OnchainSigningStrategy
	var resolveErr error
	if oracleFactoryConfig != nil {
		oracleFactoryCfg = *oracleFactoryConfig
		resolvedSigning = oracleFactoryConfig.OnchainSigning
	}
	log.Infow("resolving oracle factory config",
		"capabilityID", capabilityID,
		"hasJobSpecConfig", oracleFactoryConfig != nil,
		"capRegistryAddress", d.capRegistryAddress,
		"capRegistryChainID", d.capRegistryChainID,
		"transmitter", transmitter,
		"hasOCRContractConfig", ocrContractConfig != nil)
	oracleFactoryCfg, resolvedSigning, resolveErr = generic.ResolveOracleFactoryConfig(ctx, generic.ResolveOracleFactoryConfigParams{
		Config:             oracleFactoryCfg,
		OnchainSigning:     resolvedSigning,
		CapRegistryAddress: d.capRegistryAddress,
		CapRegistryChainID: d.capRegistryChainID,
		OCRKeyBundles:      ocrKeyBundles,
		Transmitter:        transmitter,
		EthKeystore:        d.ks.Eth(),
		Logger:             log,
	})
	if resolveErr != nil {
		return nil, fmt.Errorf("failed to resolve oracle factory config: %w", resolveErr)
	}

	var oracleFactory core.OracleFactory
	// NOTE: special case for custom Oracle Factory for use in tests
	if d.newOracleFactoryFn != nil {
		oracleFactory, err = d.newOracleFactoryFn(generic.OracleFactoryParams{
			Logger:                 log,
			JobORM:                 d.jobORM,
			JobID:                  jobID,
			JobName:                jobName,
			KB:                     offchainKB,
			Config:                 oracleFactoryCfg,
			OnchainSigningStrategy: resolvedSigning,
			PeerWrapper:            d.ocrPeerWrapper,
			RelayerSet:             relayerSet,
			OCRConfigService:       d.ocrConfigService,
			CapabilityID:           capabilityID,
			DefaultBootstrappers:   d.defaultBootstrappers,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create oracle factory from function: %w", err)
		}
	} else {
		if oracleFactoryCfg.Enabled && d.ocrPeerWrapper == nil {
			return nil, errors.New("P2P stack required for Oracle Factory")
		}

		oracleFactory, err = generic.NewOracleFactory(generic.OracleFactoryParams{
			Logger:                 log,
			JobORM:                 d.jobORM,
			JobID:                  jobID,
			JobName:                jobName,
			KB:                     offchainKB,
			Config:                 oracleFactoryCfg,
			OnchainSigningStrategy: resolvedSigning,
			PeerWrapper:            d.ocrPeerWrapper,
			RelayerSet:             relayerSet,
			OcrKeystore:            d.ks.OCR2(),
			EthKeystore:            d.ks.Eth(),
			OCRConfigService:       d.ocrConfigService,
			CapabilityID:           capabilityID,
			DefaultBootstrappers:   d.defaultBootstrappers,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create oracle factory: %w", err)
		}
	}
	var cntor connector.GatewayConnector
	if d.gatewayConnectorWrapper != nil {
		cntor = d.gatewayConnectorWrapper.GetGatewayConnector()
	}

	dependencies := core.StandardCapabilitiesDependencies{
		Config:             configJSON,
		Store:              kvStore,
		CapabilityRegistry: d.registry,
		RelayerSet:         relayerSet,
		OracleFactory:      oracleFactory,
		GatewayConnector:   cntor,
		P2PKeystore:        ks,
		OrgResolver:        d.orgResolver,
		CRESettings:        d.creSettings,
		TriggerEventStore:  triggercap.NewTriggerEventStore(d.ds),
		CapabilityDonID:    capabilityDonID,
		ShardIndex:         d.shardIndex,
	}
	idResolver := d.newCapDonIDResolver(log, capabilityID, capabilityDonID)
	standardCapability := NewStandardCapabilities(log, command, configJSON, d.cfg, idResolver, dependencies)

	return []job.ServiceCtx{standardCapability}, nil
}

// v2Command is the v2 binary to run command's capability with, if its v2 is active.
func (d *Delegate) v2Command(ctx context.Context, command string) (string, bool) {
	var v2Cmd string
	var active bool
	switch filepath.Base(command) {
	case conversions.CronCmd:
		v2Cmd = conversions.CronV2Cmd
		active = d.cronV2Active(ctx)
	case conversions.ConsensusCmd:
		v2Cmd = conversions.ConsensusV2Cmd
		active = d.consensusV2Active(ctx)
	default:
		return "", false
	}

	return filepath.Join(filepath.Dir(command), v2Cmd), active
}

// ocrForV2 is the node's OCR networking as every v2 process is lent it. A process finds its keys and transmitter in
// its capability's OCR config itself, and one that runs no oracle ignores it.
func (d *Delegate) ocrForV2() (*OCR, error) {
	peerID, err := d.getPeerID()
	if err != nil {
		return nil, fmt.Errorf("failed to get the node's peer ID: %w", err)
	}

	return &OCR{
		Network:       generic.NewOCRNetwork(d.ocrPeerWrapper),
		PeerID:        peerID.String(),
		Bootstrappers: d.defaultBootstrappers,
	}, nil
}

func (d *Delegate) newServicesV2(ctx context.Context, log logger.Logger, command, app, configJSON string,
	capabilityDonID uint32) ([]job.ServiceCtx, error) {
	var ocr *OCR
	if d.ocrPeerWrapper != nil {
		var err error
		if ocr, err = d.ocrForV2(); err != nil {
			return nil, err
		}
	}

	// The capability ID depends on the capability, not on how it runs, so look it up by app name.
	capabilityID := conversions.GetCapabilityIDFromCommand(app, configJSON)

	idResolver := d.newCapDonIDResolver(log, capabilityID, capabilityDonID)

	s, err := NewV2(V2Params{
		Log:              log,
		Command:          command,
		App:              app,
		ConfigJSON:       configJSON,
		ConfigDir:        d.configDir,
		CapDonIDResolver: idResolver,
		PluginRegistrar:  d.cfg,
		Registry:         d.registryForV2(),
		CRESettings:      d.creSettings,
		Keystores:        d.keystoresForV2(),
		OCR:              ocr,
	})
	if err != nil {
		return nil, err
	}
	return []job.ServiceCtx{s}, nil
}

func (d *Delegate) keystoresForV2() capkeystore.Keystores {
	if d.ks == nil {
		return capkeystore.Keystores{}
	}

	return capkeystore.Keystores{OCR: ocrKeystore{ks: d.ks.OCR2()}}
}

// registryForV2 is the registry a v2 process is served: OCR3 configs come as the node's oracles run them, digest
// included, since only the node knows the registry's chain and address the digest is computed from.
func (d *Delegate) registryForV2() registry.CapabilitiesRegistry {
	if d.registry == nil || d.ocrConfigService == nil {
		return d.registry
	}

	return ocrConfigRegistry{CapabilitiesRegistry: d.registry, ocrConfigs: d.ocrConfigService}
}

// newCapDonIDResolver picks how the capability DON ID is obtained. On the job-spec
// boot path it is resolved at Start rather than here, since the registry may not
// have synced yet right after node start. Resolution is skipped without an
// external registry, which would never sync, or without a known capability ID.
// See CRE-4409.
func (d *Delegate) newCapDonIDResolver(log logger.Logger, capabilityID string, capabilityDonID uint32) CapDonIDResolver {
	if capabilityDonID != 0 || capabilityID == "" || d.capRegistryAddress == "" {
		return &staticCapDonIDResolver{donID: capabilityDonID}
	}
	return newDynamicCapDonIDResolver(capabilityID, d.registry, d.getPeerID, log)
}

func (d *Delegate) cronV2Active(ctx context.Context) bool {
	return d.v2Active(ctx, "cron", cresettings.Default.CRONV2ActivePeriod)
}

func (d *Delegate) consensusV2Active(ctx context.Context) bool {
	return d.v2Active(ctx, "consensus", cresettings.Default.ConsensusV2ActivePeriod)
}

func (d *Delegate) v2Active(ctx context.Context, name string, period settings.IsSetting[settings.Range[commonconfig.Timestamp]]) bool {
	flag, err := limits.MakeRangeLimiter(d.limitsFactory, period)
	if err != nil {
		d.logger.Errorw("Failed to create "+name+" v2 flag; using "+name+" v1", "err", err)
		return false
	}
	defer flag.Close()
	return flag.Check(ctx, commonconfig.Timestamp(time.Now().Unix())) == nil
}

func (d *Delegate) AfterJobCreated(job job.Job) {}

func (d *Delegate) BeforeJobDeleted(job job.Job) {}

func (d *Delegate) OnDeleteJob(ctx context.Context, jb job.Job) error { return nil }

func ValidatedStandardCapabilitiesSpec(tomlString string) (job.Job, error) {
	jb := job.Job{ExternalJobID: uuid.New()}

	tree, err := toml.Load(tomlString)
	if err != nil {
		return jb, errors.Wrap(err, "toml error on load standard capabilities")
	}

	err = tree.Unmarshal(&jb)
	if err != nil {
		return jb, errors.Wrap(err, "toml unmarshal error on standard capabilities spec")
	}

	var spec job.StandardCapabilitiesSpec
	err = tree.Unmarshal(&spec)
	if err != nil {
		return jb, errors.Wrap(err, "toml unmarshal error on standard capabilities job")
	}

	jb.StandardCapabilitiesSpec = &spec
	if jb.Type != job.StandardCapabilities {
		return jb, errors.Errorf("standard capabilities unsupported job type %s", jb.Type)
	}

	if len(jb.StandardCapabilitiesSpec.Command) == 0 {
		return jb, errors.Errorf("standard capabilities command must be set")
	}
	// Skip validation if Oracle Factory is not enabled
	if !jb.StandardCapabilitiesSpec.OracleFactory.Enabled {
		return jb, nil
	}

	// Bootstrap peers may be omitted from the job spec; they are resolved at runtime
	// from P2P.V2.DefaultBootstrappers when not set here.
	if len(jb.StandardCapabilitiesSpec.OracleFactory.BootstrapPeers) > 0 {
		_, err = ocrcommon.ParseBootstrapPeers(jb.StandardCapabilitiesSpec.OracleFactory.BootstrapPeers)
		if err != nil {
			return jb, errors.Wrap(err, "failed to parse bootstrap peers")
		}
	}

	return jb, nil
}
