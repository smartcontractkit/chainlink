package standardcapabilities

import (
	"context"
	"crypto"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/pelletier/go-toml"
	"github.com/pkg/errors"

	capkeystore "github.com/smartcontractkit/capabilities/libs/capability/keystore"
	ocrcommontypes "github.com/smartcontractkit/libocr/commontypes"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-common/keystore/corekeys"
	"github.com/smartcontractkit/chainlink-common/keystore/corekeys/ocr2key"
	"github.com/smartcontractkit/chainlink-common/keystore/corekeys/p2pkey"
	"github.com/smartcontractkit/chainlink-common/keystore/corekeys/solkey"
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
	p2ptypes "github.com/smartcontractkit/chainlink/v2/core/services/p2p/types"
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
	getPeerID               func() (p2ptypes.PeerID, error)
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
	getPeerID func() (p2ptypes.PeerID, error),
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
			return nil, fmt.Errorf(
				"capability %q is in the RegistryBasedLaunchAllowlist and will be started from the on-chain registry; "+
					"remove the job spec and let the LocalCapabilityManager handle it via [Capabilities.Local] TOML config",
				capabilityID,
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

	if filepath.Base(command) == conversions.CronCmd && d.cronV2Active(ctx) {
		v2cmd := filepath.Join(filepath.Dir(command), conversions.CronV2Cmd)
		return d.newServicesV2(ctx, log, v2cmd, conversions.CronCmd, configJSON, capabilityDonID)
	}

	// Warn when neither the job spec nor the TOML config provide bootstrap peers.
	// The oracle factory will fail at startup if it can't find peers, so the error
	// surfaces anyway — but logging here gives an earlier, clearer signal.
	if oracleFactoryConfig != nil && oracleFactoryConfig.Enabled && len(oracleFactoryConfig.BootstrapPeers) == 0 && len(d.defaultBootstrappers) == 0 {
		log.Warnw("no bootstrap peers found in job spec or P2P.V2.DefaultBootstrappers; the oracle factory may fail to start")
	}

	kvStore := job.NewKVStore(jobID, d.ds)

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

	// Registry-launched EVM capabilities share one spec_config across the DON, so the per-node
	// nodeAddress monitoring label is filled in here from this node's OCR3 transmitter.
	configJSON, err = launchConfigWithNodeAddress(configJSON, capabilityID, ocrContractConfig, signerIndex)
	if err != nil {
		return nil, fmt.Errorf("failed to set EVM nodeAddress: %w", err)
	}

	// Likewise the Solana transmitter is per node: it is this node's Solana key.
	if strings.HasPrefix(capabilityID, "solana:") && d.ks != nil {
		var solKeys []solkey.Key
		solKeys, err = d.ks.Solana().GetAll()
		if err != nil {
			return nil, fmt.Errorf("failed to list Solana keys: %w", err)
		}
		pubKeys := make([]string, 0, len(solKeys))
		for _, k := range solKeys {
			pubKeys = append(pubKeys, k.PublicKeyStr())
		}
		configJSON, err = withSolanaTransmitter(configJSON, capabilityID, pubKeys)
		if err != nil {
			return nil, err
		}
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

// launchConfigWithNodeAddress returns the config a capability is launched with: configJSON with the
// EVM nodeAddress filled from the transmitter paired with this node's signer in the registry OCR
// config (checksummed, as generic.TransmitterAt returns it). It is the seam NewServices uses, so the
// launch-path behavior can be tested without building the keystores and relayers NewServices needs.
// With no OCR config or an unknown signer the config is returned unchanged.
func launchConfigWithNodeAddress(configJSON, capabilityID string, ocrContractConfig *ocrtypes.ContractConfig, signerIndex int) (string, error) {
	if ocrContractConfig == nil {
		return configJSON, nil
	}
	transmitter, ok := generic.TransmitterAt(*ocrContractConfig, signerIndex)
	if !ok {
		return configJSON, nil
	}
	return withEVMNodeAddress(configJSON, capabilityID, transmitter)
}

// withEVMNodeAddress sets "nodeAddress" in an EVM capability's config JSON to transmitter when the
// config does not already provide one. It is a no-op for other capabilities, an empty transmitter,
// empty config, or an explicitly configured nodeAddress. Other keys are preserved untouched.
func withEVMNodeAddress(configJSON, capabilityID, transmitter string) (string, error) {
	if !strings.HasPrefix(capabilityID, "evm:") || transmitter == "" {
		return configJSON, nil
	}
	return withConfigDefault(configJSON, "nodeAddress", transmitter)
}

// withSolanaTransmitter sets "transmitter" in a Solana capability's config JSON to this node's Solana
// key when the config does not already provide one. The transmitter is the account the capability
// writes reports from; it is per node, so the shared registry spec_config cannot carry it. CRE sets
// up exactly one Solana key per node, so the single key is the transmitter; with zero or several
// keys it fails instead of guessing, because a wrong key makes transactions fail. It is a no-op for
// other capabilities and for an explicitly configured transmitter.
func withSolanaTransmitter(configJSON, capabilityID string, solanaKeys []string) (string, error) {
	if !strings.HasPrefix(capabilityID, "solana:") {
		return configJSON, nil
	}
	if configHasString(configJSON, "transmitter") {
		return configJSON, nil
	}
	if len(solanaKeys) != 1 {
		return "", fmt.Errorf("solana capability %s needs exactly one Solana key on the node to use as its transmitter, found %d", capabilityID, len(solanaKeys))
	}
	return withConfigDefault(configJSON, "transmitter", solanaKeys[0])
}

// configHasString reports whether configJSON has a non-empty string under key.
func configHasString(configJSON, key string) bool {
	cfg := map[string]json.RawMessage{}
	if json.Unmarshal([]byte(configJSON), &cfg) != nil {
		return false
	}
	var existing string
	raw, ok := cfg[key]
	return ok && json.Unmarshal(raw, &existing) == nil && existing != ""
}

// withConfigDefault sets key in a config JSON object to value unless it already has a non-empty
// string there. Other keys are preserved untouched.
func withConfigDefault(configJSON, key, value string) (string, error) {
	cfg := map[string]json.RawMessage{}
	if strings.TrimSpace(configJSON) != "" {
		if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
			return "", fmt.Errorf("config is not a JSON object: %w", err)
		}
	}
	var existing string
	if raw, ok := cfg[key]; ok && json.Unmarshal(raw, &existing) == nil && existing != "" {
		return configJSON, nil
	}

	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	cfg[key] = encoded
	out, err := json.Marshal(cfg)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func (d *Delegate) newServicesV2(ctx context.Context, log logger.Logger, command, app, configJSON string, capabilityDonID uint32) ([]job.ServiceCtx, error) {
	// The capability ID depends on the capability, not on how it runs, so look it up by app name.
	capabilityID := conversions.GetCapabilityIDFromCommand(app, configJSON)

	idResolver := d.newCapDonIDResolver(log, capabilityID, capabilityDonID)

	s, err := NewV2(V2Params{
		Log:              log,
		Command:          command,
		App:              app,
		ConfigJSON:       configJSON,
		CapDonIDResolver: idResolver,
		PluginRegistrar:  d.cfg,
		Registry:         d.registry,
		CRESettings:      d.creSettings,
		Keystores:        d.keystoresForV2(),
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
	flag, err := limits.MakeRangeLimiter(d.limitsFactory, cresettings.Default.CRONV2ActivePeriod)
	if err != nil {
		d.logger.Errorw("Failed to create cron v2 flag; using cron v1", "err", err)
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
