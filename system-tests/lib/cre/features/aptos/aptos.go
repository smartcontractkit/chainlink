package aptos

import (
	"context"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	pkgerrors "github.com/pkg/errors"
	"github.com/rs/zerolog"

	chainselectors "github.com/smartcontractkit/chain-selectors"

	capabilitiespb "github.com/smartcontractkit/chainlink-common/pkg/capabilities/pb"
	kcr "github.com/smartcontractkit/chainlink-evm/gethwrappers/keystone/generated/capabilities_registry_1_1_0"
	"github.com/smartcontractkit/chainlink/deployment/cre/ocr3"
	keystone_changeset "github.com/smartcontractkit/chainlink/deployment/keystone/changeset"
	"github.com/smartcontractkit/chainlink/system-tests/lib/cre"
	crecontracts "github.com/smartcontractkit/chainlink/system-tests/lib/cre/contracts"
	creblockchains "github.com/smartcontractkit/chainlink/system-tests/lib/cre/environment/blockchains"
)

const (
	flag                    = cre.AptosCapability
	forwarderContractType   = "AptosForwarder"
	forwarderConfigVersion  = 1
	capabilityVersion       = "1.0.0"
	capabilityLabelPrefix   = "aptos:ChainSelector:"
	specConfigP2PMapKey     = "p2pToTransmitterMap"
	specConfigScheduleKey   = "transmissionSchedule"
	specConfigDeltaStageKey = "deltaStage"
	legacyTransmittersKey   = "aptosTransmitters"
	requestTimeoutKey       = "RequestTimeout"
	deltaStageKey           = "DeltaStage"
	transmissionScheduleKey = "TransmissionSchedule"
	forwarderQualifier      = ""
	defaultWriteDeltaStage  = 500*time.Millisecond + 1*time.Second
	defaultRequestTimeout   = 30 * time.Second
)

var forwarderContractVersion = semver.MustParse("1.0.0")

type Aptos struct{}

type methodConfigSettings struct {
	RequestTimeout       time.Duration
	DeltaStage           time.Duration
	TransmissionSchedule capabilitiespb.TransmissionSchedule
}

func (a *Aptos) Flag() cre.CapabilityFlag {
	return flag
}

func CapabilityLabel(chainSelector uint64) string {
	return capabilityLabelPrefix + strconv.FormatUint(chainSelector, 10)
}

func (a *Aptos) PreEnvStartup(
	ctx context.Context,
	testLogger zerolog.Logger,
	don *cre.DonMetadata,
	_ *cre.Topology,
	creEnv *cre.Environment,
) (*cre.PreEnvStartupOutput, error) {
	enabledChainIDs, err := don.MustNodeSet().GetEnabledChainIDsForCapability(flag)
	if err != nil {
		return nil, fmt.Errorf("could not find enabled chainIDs for '%s' in don '%s': %w", flag, don.Name, err)
	}
	if len(enabledChainIDs) == 0 {
		return nil, nil
	}

	forwardersByChainID, err := ensureForwardersForChains(ctx, testLogger, creEnv, enabledChainIDs)
	if err != nil {
		return nil, err
	}
	err = patchNodeTOML(don, forwardersByChainID)
	if err != nil {
		return nil, err
	}

	workers, err := don.Workers()
	if err != nil {
		return nil, err
	}
	p2pToTransmitterMap, err := p2pToTransmitterMapForWorkers(workers)
	if err != nil {
		return nil, fmt.Errorf("failed to collect Aptos worker transmitters for DON %q from metadata: %w", don.Name, err)
	}

	caps, capabilityToOCR3Config, capabilityLabels, err := buildCapabilityRegistrations(don, creEnv.Blockchains, enabledChainIDs, p2pToTransmitterMap, forwardersByChainID)
	if err != nil {
		return nil, err
	}

	return &cre.PreEnvStartupOutput{
		DONCapabilityWithConfig: caps,
		CapabilityToOCR3Config:  capabilityToOCR3Config,
		CapabilityToExtraSignerFamilies: cre.CapabilityToExtraSignerFamilies(
			cre.OCRExtraSignerFamiliesForFamily(chainselectors.FamilyAptos),
			capabilityLabels...,
		),
	}, nil
}

func (a *Aptos) PostEnvStartup(
	ctx context.Context,
	testLogger zerolog.Logger,
	don *cre.Don,
	dons *cre.Dons,
	creEnv *cre.Environment,
) error {
	nodeSet, err := nodeSetForDON(dons, don.Name)
	if err != nil {
		return err
	}

	enabledChainIDs, err := nodeSet.GetEnabledChainIDsForCapability(flag)
	if err != nil {
		return fmt.Errorf("could not find enabled chainIDs for '%s' in don '%s': %w", flag, don.Name, err)
	}
	if len(enabledChainIDs) == 0 {
		return nil
	}

	// The Aptos capability is launched by the node from its registry spec_config
	// (see buildCapabilityRegistrations), so no worker job spec is proposed here.
	return configureForwarders(ctx, testLogger, don, creEnv, enabledChainIDs)
}

func buildCapabilityRegistrations(
	don *cre.DonMetadata,
	blockchains []creblockchains.Blockchain,
	enabledChainIDs []uint64,
	p2pToTransmitterMap map[string]string,
	forwardersByChainID map[uint64]string,
) ([]keystone_changeset.DONCapabilityWithConfig, map[string]*ocr3.OracleConfig, []string, error) {
	caps := make([]keystone_changeset.DONCapabilityWithConfig, 0, len(enabledChainIDs))
	capabilityToOCR3Config := make(map[string]*ocr3.OracleConfig, len(enabledChainIDs))
	capabilityLabels := make([]string, 0, len(enabledChainIDs))

	for _, chainID := range enabledChainIDs {
		aptosChain, err := findAptosChainByChainID(blockchains, chainID)
		if err != nil {
			return nil, nil, nil, err
		}

		labelledName := CapabilityLabel(aptosChain.ChainSelector())
		capabilityConfig, err := cre.ResolveCapabilityConfig(don.MustNodeSet(), flag, cre.ChainCapabilityScope(chainID))
		if err != nil {
			return nil, nil, nil, fmt.Errorf("could not resolve capability config for '%s' on chain %d: %w", flag, chainID, err)
		}
		capConfig, err := BuildCapabilityConfig(capabilityConfig.Values, p2pToTransmitterMap, don.HasOnlyLocalCapabilities())
		if err != nil {
			return nil, nil, nil, fmt.Errorf("failed to build Aptos capability config for capability %s: %w", labelledName, err)
		}
		forwarderAddress, ok := forwardersByChainID[chainID]
		if !ok || forwarderAddress == "" {
			return nil, nil, nil, fmt.Errorf("missing Aptos forwarder address for chain %d", chainID)
		}
		if err := setChainSpecConfig(capConfig, chainID, forwarderAddress, true); err != nil {
			return nil, nil, nil, fmt.Errorf("failed to set Aptos chain spec config for capability %s: %w", labelledName, err)
		}

		caps = append(caps, keystone_changeset.DONCapabilityWithConfig{
			Capability: kcr.CapabilitiesRegistryCapability{
				LabelledName:   labelledName,
				Version:        capabilityVersion,
				CapabilityType: 1,
			},
			Config:             capConfig,
			UseCapRegOCRConfig: true,
		})
		capabilityLabels = append(capabilityLabels, labelledName)
		capabilityToOCR3Config[labelledName] = crecontracts.DefaultChainCapabilityOCR3Config()
	}

	return caps, capabilityToOCR3Config, capabilityLabels, nil
}

func nodeSetForDON(dons *cre.Dons, donName string) (cre.NodeSetWithCapabilityConfigs, error) {
	for _, ns := range dons.AsNodeSetWithChainCapabilities() {
		if ns.GetName() == donName {
			return ns, nil
		}
	}
	return nil, fmt.Errorf("could not find node set for Don named '%s'", donName)
}

func donOraclePublicKeys(ctx context.Context, don *cre.Don) ([][]byte, error) {
	workers, err := don.Workers()
	if err != nil {
		return nil, fmt.Errorf("failed to list worker nodes for DON %q: %w", don.Name, err)
	}

	oracles := make([][]byte, 0, len(workers))
	for _, worker := range workers {
		ocr2ID := ""
		if worker.Keys != nil && worker.Keys.OCR2BundleIDs != nil {
			ocr2ID = worker.Keys.OCR2BundleIDs[chainselectors.FamilyAptos]
		}
		if ocr2ID == "" {
			fetchedID, err := worker.Clients.GQLClient.FetchOCR2KeyBundleID(ctx, strings.ToUpper(chainselectors.FamilyAptos))
			if err != nil {
				return nil, fmt.Errorf("missing Aptos OCR2 bundle id for worker %q in DON %q and fallback fetch failed: %w", worker.Name, don.Name, err)
			}
			if fetchedID == "" {
				return nil, fmt.Errorf("missing Aptos OCR2 bundle id for worker %q in DON %q", worker.Name, don.Name)
			}
			ocr2ID = fetchedID
			if worker.Keys != nil {
				if worker.Keys.OCR2BundleIDs == nil {
					worker.Keys.OCR2BundleIDs = make(map[string]string)
				}
				worker.Keys.OCR2BundleIDs[chainselectors.FamilyAptos] = ocr2ID
			}
		}

		exported, err := worker.ExportOCR2Keys(ocr2ID)
		if err != nil {
			return nil, fmt.Errorf("failed to export Aptos OCR2 key for worker %q (bundle %s): %w", worker.Name, ocr2ID, err)
		}
		pubkey, err := parseOCR2OnchainPublicKey(exported.OnchainPublicKey)
		if err != nil {
			return nil, fmt.Errorf("invalid Aptos OCR2 onchain public key for worker %q: %w", worker.Name, err)
		}
		oracles = append(oracles, pubkey)
	}

	return oracles, nil
}

func p2pToTransmitterMapForWorkers(workers []*cre.NodeMetadata) (map[string]string, error) {
	if len(workers) == 0 {
		return nil, pkgerrors.New("no DON worker nodes provided")
	}

	p2pToTransmitterMap := make(map[string]string)
	for _, worker := range workers {
		if worker.Keys == nil || worker.Keys.P2PKey == nil {
			return nil, fmt.Errorf("missing P2P key for worker index %d", worker.Index)
		}

		account := ""
		if worker.Keys.Aptos != nil {
			account = worker.Keys.Aptos.Account
		}
		if account == "" {
			return nil, fmt.Errorf("missing Aptos account for worker index %d", worker.Index)
		}

		transmitter, err := normalizeTransmitter(account)
		if err != nil {
			return nil, fmt.Errorf("invalid Aptos transmitter for worker index %d: %w", worker.Index, err)
		}

		peerKey := hex.EncodeToString(worker.Keys.P2PKey.PeerID[:])
		p2pToTransmitterMap[peerKey] = transmitter
	}

	if len(p2pToTransmitterMap) == 0 {
		return nil, pkgerrors.New("no Aptos transmitters found for DON workers")
	}

	return p2pToTransmitterMap, nil
}

func aptosDonIDUint32(donID uint64) (uint32, error) {
	if donID > uint64(^uint32(0)) {
		return 0, fmt.Errorf("don id %d exceeds u32", donID)
	}
	return uint32(donID), nil
}

func parseOCR2OnchainPublicKey(hexValue string) ([]byte, error) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(hexValue), "ocr2on_aptos_")
	decoded, err := hex.DecodeString(trimmed)
	if err != nil {
		return nil, err
	}
	return decoded, nil
}

var (
	_ cre.Feature = (*Aptos)(nil)
)
