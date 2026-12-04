package jobs

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	chainselectors "github.com/smartcontractkit/chain-selectors"

	cldf "github.com/smartcontractkit/chainlink-deployments-framework/deployment"
	"github.com/smartcontractkit/chainlink/deployment"
	"github.com/smartcontractkit/chainlink/deployment/cre/jobs/pkg"
)

var _ cldf.ChangeSetV2[ProposeSolanaJobSpecInput] = ProposeSolanaJobSpec{}

const solanaNetwork = "solana"

// SolanaOverrideDefaultCfg holds optional per-node overrides for the Solana chain capability JSON config.
// JSON field names match capabilities/chain_capabilities/solana/config.Config.
type SolanaOverrideDefaultCfg struct {
	CREForwarderAddress string        `json:"creForwarderAddress,omitempty" yaml:"creForwarderAddress,omitempty"`
	CREForwarderState   string        `json:"creForwarderState,omitempty" yaml:"creForwarderState,omitempty"`
	Transmitter         string        `json:"transmitter,omitempty" yaml:"transmitter,omitempty"`
	IsLocal             bool          `json:"isLocal,omitempty" yaml:"isLocal,omitempty"`
	Network             string        `json:"network,omitempty" yaml:"network,omitempty"`
	ChainID             string        `json:"chainId,omitempty" yaml:"chainId,omitempty"`
	DeltaStage          time.Duration `json:"deltaStage,omitempty" yaml:"deltaStage,omitempty"`

	ReadsEnabled bool `json:"readsEnabled,omitempty" yaml:"readsEnabled,omitempty"`
	// Optional per-node read poller tuning (same as EVM overrideDefaultCfg). Omitted values use capability defaults at runtime.
	ObservationPollerWorkersCount uint          `json:"observationPollerWorkersCount,omitempty" yaml:"observationPollerWorkersCount,omitempty"`
	ObservationPollPeriod         time.Duration `json:"observationPollPeriod,omitempty" yaml:"observationPollPeriod,omitempty"`
	UnknownRequestsTTL            time.Duration `json:"unknownRequestsTTL,omitempty" yaml:"unknownRequestsTTL,omitempty"`
}

// SolanaCapabilityInput configures one worker node. Transmitter may be omitted when the job
// distributor already lists an OCR2 chain config for chainSelector (same idea as EVM nodeAddress).
type SolanaCapabilityInput struct {
	NodeID             string                   `json:"nodeID" yaml:"nodeID"`
	Transmitter        string                   `json:"transmitter,omitempty" yaml:"transmitter,omitempty"`
	OverrideDefaultCfg SolanaOverrideDefaultCfg `json:"overrideDefaultCfg" yaml:"overrideDefaultCfg"`
}

type ProposeSolanaJobSpecInput struct {
	Environment string `json:"environment" yaml:"environment"`
	Zone        string `json:"zone" yaml:"zone"`
	Domain      string `json:"domain" yaml:"domain"`
	DONName     string `json:"donName" yaml:"donName"`
	// JDDONName overrides the DON name used for JD node lookup. Defaults to DONName.
	JDDONName string `json:"jdDonName,omitempty" yaml:"jdDonName,omitempty"`

	ChainSelector        uint64   `json:"chainSelector" yaml:"chainSelector"`
	BootstrapperOCR3Urls []string `json:"bootstrapperOCR3Urls" yaml:"bootstrapperOCR3Urls"`
	// OCRContractQualifier selects the OCR oracle-factory config source on OCRChainSelector when readsEnabled is
	// true. By default it is a CapabilitiesRegistry@2.0.0 qualifier. When UseStandaloneOCR3Contract is true it is
	// instead a standalone OCR3Capability@1.0.0 qualifier (the legacy OCR3 flow).
	OCRContractQualifier string        `json:"ocrContractQualifier" yaml:"ocrContractQualifier"`
	OCRChainSelector     uint64        `json:"ocrChainSelector" yaml:"ocrChainSelector"`
	ForwardersQualifier  string        `json:"forwardersContractQualifier" yaml:"forwardersContractQualifier"`
	DeltaStage           time.Duration `json:"deltaStage" yaml:"deltaStage,omitempty"`

	// ReadsEnabled turns on Solana read methods and wires the OCR oracle factory (multi-chain signing).
	ReadsEnabled bool `json:"readsEnabled,omitempty" yaml:"readsEnabled,omitempty"`

	// UseStandaloneOCR3Contract sources the oracle-factory OCR3 config from a standalone OCR3Capability@1.0.0
	// contract (named by OCRContractQualifier) instead of the CapabilitiesRegistry. Use when the CapabilitiesRegistry
	// path is unavailable (e.g. capability_registry_update_don is too large to execute within gas limits). Defaults to
	// false (CapReg-backed), preserving existing behavior.
	UseStandaloneOCR3Contract bool `json:"useStandaloneOCR3Contract,omitempty" yaml:"useStandaloneOCR3Contract,omitempty"`

	SolanaCapabilityInputs []SolanaCapabilityInput `json:"solanaCapabilityInputs" yaml:"solanaCapabilityInputs"`
}

type ProposeSolanaJobSpec struct{}

// solanaCapConfig builds the Solana capability config shared by every node: the job-spec changeset
// adds the per-node transmitter to it, and the registry payload entry leaves it out (the node fills
// it at launch). Per-node overrides in base win over the DON-wide values where the changeset allows.
func solanaCapConfig(base SolanaOverrideDefaultCfg, chainID, programAddr, stateAddr string, deltaStage time.Duration, readsEnabled bool) SolanaOverrideDefaultCfg {
	cfg := base
	if cfg.CREForwarderAddress == "" {
		cfg.CREForwarderAddress = programAddr
	}
	if cfg.CREForwarderState == "" {
		cfg.CREForwarderState = stateAddr
	}
	cfg.ChainID = chainID
	cfg.Network = solanaNetwork
	cfg.DeltaStage = deltaStage
	if base.DeltaStage != 0 {
		cfg.DeltaStage = base.DeltaStage
	}
	if readsEnabled {
		cfg.ReadsEnabled = true
	}
	return cfg
}

// resolveSolanaTransmitter returns overrideDefaultCfg.transmitter if set, else top-level transmitter,
// else the node's transmit account for this chain from the job distributor (same pattern as EVM nodeAddress).
func resolveSolanaTransmitter(e cldf.Environment, nodeID string, chainSelector uint64, inputLevel, override string) (string, error) {
	if s := strings.TrimSpace(override); s != "" {
		return s, nil
	}
	if s := strings.TrimSpace(inputLevel); s != "" {
		return s, nil
	}
	if e.Offchain == nil {
		return "", errors.New("offchain client is required to resolve Solana transmitter from the job distributor (set transmitter / overrideDefaultCfg.transmitter or configure the Solana chain on the node in JD)")
	}
	nodeInfos, err := deployment.NodeInfo([]string{nodeID}, e.Offchain)
	if err != nil {
		return "", fmt.Errorf("failed to get node info for node %s: %w", nodeID, err)
	}
	if len(nodeInfos) == 0 {
		return "", fmt.Errorf("no node info for node %s", nodeID)
	}
	solOCR, ok := nodeInfos[0].OCRConfigForChainSelector(chainSelector)
	if !ok {
		return "", fmt.Errorf("no OCR2 chain config for Solana (chain selector %d) for node %s in job distributor; set transmitter in YAML or register this Solana chain on the node", chainSelector, nodeID)
	}
	tx := strings.TrimSpace(string(solOCR.TransmitAccount))
	if tx == "" {
		return "", fmt.Errorf("empty transmit account for node %s and chain selector %d in job distributor", nodeID, chainSelector)
	}
	return tx, nil
}

func validateSolanaJobCommonFields(environment, domain, zone, donName string, chainSelector uint64, deltaStage time.Duration) error {
	if environment == "" {
		return errors.New("environment is required")
	}
	if domain == "" {
		return errors.New("domain is required")
	}
	if zone == "" {
		return errors.New("zone is required")
	}
	if donName == "" {
		return errors.New("donName is required")
	}
	if chainSelector == 0 {
		return errors.New("chain selector is required")
	}
	if deltaStage <= 0 {
		return fmt.Errorf("deltaStage (%s) must be greater than 0", deltaStage)
	}
	return nil
}

// validateSolanaOverride checks one Solana capability override against what the chain, the network and the
// forwarder accounts resolve to. label names the node or chain in error messages. The job-spec changeset
// and the registry payload entry share it, so both accept the same inputs.
func validateSolanaOverride(ov SolanaOverrideDefaultCfg, chainIDStr, programAddr, stateAddr, label string) error {
	if ov.ChainID != "" && ov.ChainID != chainIDStr {
		return fmt.Errorf(
			"chainID in override config (%s) does not match chainID from chain selector (%s) for node %s; "+
				"this field is auto-populated and can be omitted",
			ov.ChainID, chainIDStr, label,
		)
	}
	if err := validateOverrideNetwork(ov.Network, solanaNetwork, label); err != nil {
		return err
	}
	if err := validateOverrideForwarder(ov.CREForwarderAddress, programAddr, label); err != nil {
		return err
	}
	if err := validateOverrideForwarder(ov.CREForwarderState, stateAddr, label); err != nil {
		return err
	}
	return nil
}

func (u ProposeSolanaJobSpec) VerifyPreconditions(e cldf.Environment, input ProposeSolanaJobSpecInput) error {
	if len(input.SolanaCapabilityInputs) == 0 {
		return errors.New("at least one solana capability input is required")
	}
	for i, solIn := range input.SolanaCapabilityInputs {
		if solIn.NodeID == "" {
			return fmt.Errorf("nodeID is required for solana capability input at index %d", i)
		}
		if _, err := resolveSolanaTransmitter(e, solIn.NodeID, input.ChainSelector, solIn.Transmitter, solIn.OverrideDefaultCfg.Transmitter); err != nil {
			return fmt.Errorf("solana capability input at index %d: %w", i, err)
		}
	}

	if err := validateSolanaJobCommonFields(input.Environment, input.Domain, input.Zone, input.DONName, input.ChainSelector, input.DeltaStage); err != nil {
		return err
	}
	if input.ForwardersQualifier == "" {
		return errors.New("cre forwarder qualifier is required")
	}

	if input.ReadsEnabled {
		if err := validateCommonFields(commonCapFields{
			Environment:          input.Environment,
			Domain:               input.Domain,
			Zone:                 input.Zone,
			DONName:              input.DONName,
			ChainSelector:        input.ChainSelector,
			OCRChainSelector:     input.OCRChainSelector,
			BootstrapperOCR3Urls: input.BootstrapperOCR3Urls,
			OCRContractQualifier: input.OCRContractQualifier,
			DeltaStage:           input.DeltaStage,
		}); err != nil {
			return err
		}
		if input.UseStandaloneOCR3Contract {
			if err := resolveOCR3ContractAddress(e, input.OCRChainSelector, input.OCRContractQualifier); err != nil {
				return err
			}
		} else {
			if err := resolveCapRegAddress(e, input.OCRChainSelector, input.OCRContractQualifier); err != nil {
				return err
			}
		}
	}

	family, err := chainselectors.GetSelectorFamily(input.ChainSelector)
	if err != nil {
		return fmt.Errorf("failed to get family for chain selector %d: %w", input.ChainSelector, err)
	}
	if family != chainselectors.FamilySolana {
		return fmt.Errorf("chain selector %d belongs to family %q, expected %q", input.ChainSelector, family, chainselectors.FamilySolana)
	}

	programAddr, stateAddr, err := resolveSolanaForwarderAddresses(e, input.ChainSelector, input.ForwardersQualifier)
	if err != nil {
		return err
	}

	chainIDStr, err := chainselectors.GetChainIDFromSelector(input.ChainSelector)
	if err != nil {
		return fmt.Errorf("failed to get chainID from selector: %w", err)
	}

	for _, solIn := range input.SolanaCapabilityInputs {
		if err := validateSolanaOverride(solIn.OverrideDefaultCfg, chainIDStr, programAddr, stateAddr, solIn.NodeID); err != nil {
			return err
		}
	}

	return nil
}

func (u ProposeSolanaJobSpec) Apply(e cldf.Environment, input ProposeSolanaJobSpecInput) (cldf.ChangesetOutput, error) {
	chainName, err := chainselectors.GetChainNameFromSelector(input.ChainSelector)
	if err != nil {
		return cldf.ChangesetOutput{}, fmt.Errorf("failed to get chain name from selector: %w", err)
	}

	chainIDStr, err := chainselectors.GetChainIDFromSelector(input.ChainSelector)
	if err != nil {
		return cldf.ChangesetOutput{}, fmt.Errorf("failed to get chain ID from selector: %w", err)
	}

	programAddr, stateAddr, err := resolveSolanaForwarderAddresses(e, input.ChainSelector, input.ForwardersQualifier)
	if err != nil {
		return cldf.ChangesetOutput{}, err
	}

	jobName := fmt.Sprintf("solana-cap-v2-%s-%s", chainName, input.Zone)
	job := pkg.StandardCapabilityJob{
		JobName: jobName,
		Command: "/usr/local/bin/solana",
	}

	if input.ReadsEnabled {
		job.GenerateOracleFactory = true
		job.ContractQualifier = input.OCRContractQualifier
		job.OCRSigningStrategy = "multi-chain"
		job.OCRChainSelector = pkg.ChainSelector(input.OCRChainSelector)
		job.ChainSelectorEVM = pkg.ChainSelector(input.OCRChainSelector)
		job.ChainSelectorSolana = pkg.ChainSelector(input.ChainSelector)
		job.BootstrapPeers = input.BootstrapperOCR3Urls
		if input.UseStandaloneOCR3Contract {
			// Legacy OCR3 flow: read oracle config from a standalone OCR3Capability@1.0.0 contract.
			job.UseCapRegOCRConfig = false
		} else {
			job.UseCapRegOCRConfig = true
			job.CapRegVersion = solanaCapRegVersion
		}
	}

	nodeIDToConfig := make(map[string]string, len(input.SolanaCapabilityInputs))
	for _, solIn := range input.SolanaCapabilityInputs {
		if _, exists := nodeIDToConfig[solIn.NodeID]; exists {
			return cldf.ChangesetOutput{}, fmt.Errorf("duplicate nodeID %q in solanaCapabilityInputs", solIn.NodeID)
		}

		cfg := solanaCapConfig(solIn.OverrideDefaultCfg, chainIDStr, programAddr, stateAddr, input.DeltaStage, input.ReadsEnabled)
		tx, err := resolveSolanaTransmitter(e, solIn.NodeID, input.ChainSelector, solIn.Transmitter, solIn.OverrideDefaultCfg.Transmitter)
		if err != nil {
			return cldf.ChangesetOutput{}, fmt.Errorf("node %s: %w", solIn.NodeID, err)
		}
		cfg.Transmitter = tx

		enc, err := json.Marshal(cfg)
		if err != nil {
			return cldf.ChangesetOutput{}, fmt.Errorf("failed to marshal solana cap config: %w", err)
		}

		nodeIDToConfig[solIn.NodeID] = string(enc)
	}

	return proposeAndReportWithJDDON(e, job, nodeIDToConfig, input.Domain, input.Environment, input.DONName, input.JDDONName, input.Zone)
}
