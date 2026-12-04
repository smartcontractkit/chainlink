package jobs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	chainselectors "github.com/smartcontractkit/chain-selectors"

	capabilitiespb "github.com/smartcontractkit/chainlink-common/pkg/capabilities/pb"
	"github.com/smartcontractkit/chainlink-protos/cre/go/values"
	valuespb "github.com/smartcontractkit/chainlink-protos/cre/go/values/pb"
)

// chainCapabilityVersion is the version of the registry-launched chain capabilities.
const chainCapabilityVersion = "1.0.0"

// ChainCapabilityEntry is one chain capability of a DON in the offchain capabilities registry
// payload: its capability ID and the config the nodes launch it with. The config carries the shared
// (DON-wide) spec_config and an unset localOnly, which is false and matches the onchain value.
type ChainCapabilityEntry struct {
	CapabilityID string
	Config       *capabilitiespb.CapabilityConfig
}

// ChainCapabilityID returns the capability ID of a chain capability, for example
// "evm:ChainSelector:3379446385462418246@1.0.0". family is "evm", "aptos", "stellar" or "solana".
func ChainCapabilityID(family string, chainSelector uint64) string {
	return fmt.Sprintf("%s:ChainSelector:%d@%s", family, chainSelector, chainCapabilityVersion)
}

// EVMCapabilityEntryInput holds what the EVM job-spec changeset takes for one chain, minus the nodes:
// the registry payload carries one shared config per DON, so the per-node nodeAddress is not part of it
// (the node fills it from its OCR3 transmitter at launch).
type EVMCapabilityEntryInput struct {
	ChainSelector    uint64
	ForwarderAddress string
	DeltaStage       time.Duration
	// ForwarderLookbackBlocks is the DON-wide default; a non-zero Override value wins.
	ForwarderLookbackBlocks int64
	Override                OverrideDefaultCfg
}

// EVMCapabilityEntry builds the payload entry of an EVM chain, with the same derivation and defaults as
// ProposeEVMCapJobSpec (both use evmCapConfig), except for the per-node nodeAddress and the chainId and
// network, which the node derives at launch.
func EVMCapabilityEntry(in EVMCapabilityEntryInput) (ChainCapabilityEntry, error) {
	chainID, err := chainselectors.GetChainIDFromSelector(in.ChainSelector)
	if err != nil {
		return ChainCapabilityEntry{}, fmt.Errorf("failed to get chain ID from selector %d: %w", in.ChainSelector, err)
	}
	numericChainID, err := strconv.ParseUint(chainID, 10, 64)
	if err != nil {
		return ChainCapabilityEntry{}, fmt.Errorf("failed to parse chain ID %s: %w", chainID, err)
	}
	if in.ForwarderAddress == "" {
		return ChainCapabilityEntry{}, fmt.Errorf("evm chain selector %d: forwarder address is required", in.ChainSelector)
	}
	// The same checks as the job-spec changeset (VerifyPreconditions), so both paths accept the same inputs.
	if in.DeltaStage <= 0 {
		return ChainCapabilityEntry{}, fmt.Errorf("evm chain selector %d: deltaStage (%s) must be greater than 0", in.ChainSelector, in.DeltaStage)
	}
	if err = validateEVMOverride(in.Override, chainID, in.ForwarderAddress, fmt.Sprintf("(registry entry, selector %d)", in.ChainSelector)); err != nil {
		return ChainCapabilityEntry{}, fmt.Errorf("evm chain selector %d: %w", in.ChainSelector, err)
	}

	cfg := evmCapConfig(in.Override, numericChainID, in.ForwarderAddress, in.DeltaStage, in.ForwarderLookbackBlocks)
	cfg.NodeAddress = "" // per node; filled at launch
	// The node derives the chain ID and the network from the capability ID, so the shared config omits them.
	cfg.ChainID = 0
	cfg.Network = ""
	specConfig, err := specConfigFromStruct(cfg)
	if err != nil {
		return ChainCapabilityEntry{}, fmt.Errorf("evm chain selector %d: %w", in.ChainSelector, err)
	}
	return ChainCapabilityEntry{
		CapabilityID: ChainCapabilityID("evm", in.ChainSelector),
		Config:       &capabilitiespb.CapabilityConfig{SpecConfig: specConfig},
	}, nil
}

// SolanaCapabilityEntryInput holds what the Solana job-spec changeset takes for one chain, minus the
// nodes: the per-node transmitter is not part of the shared payload entry (the node fills it from its
// Solana key at launch).
type SolanaCapabilityEntryInput struct {
	ChainSelector  uint64
	ProgramAddress string // CRE forwarder program
	StateAddress   string // CRE forwarder state
	DeltaStage     time.Duration
	ReadsEnabled   bool
	Override       SolanaOverrideDefaultCfg
}

// SolanaCapabilityEntry builds the payload entry of a Solana chain, with the same derivation and
// defaults as ProposeSolanaJobSpec (both use solanaCapConfig).
func SolanaCapabilityEntry(in SolanaCapabilityEntryInput) (ChainCapabilityEntry, error) {
	chainID, err := chainselectors.GetChainIDFromSelector(in.ChainSelector)
	if err != nil {
		return ChainCapabilityEntry{}, fmt.Errorf("failed to get chain ID from selector %d: %w", in.ChainSelector, err)
	}
	if in.ProgramAddress == "" || in.StateAddress == "" {
		return ChainCapabilityEntry{}, fmt.Errorf("solana chain selector %d: forwarder program and state addresses are required", in.ChainSelector)
	}

	// The same checks as the job-spec changeset (VerifyPreconditions), so both paths accept the same inputs.
	if in.DeltaStage <= 0 {
		return ChainCapabilityEntry{}, fmt.Errorf("solana chain selector %d: deltaStage (%s) must be greater than 0", in.ChainSelector, in.DeltaStage)
	}
	if err = validateSolanaOverride(in.Override, chainID, in.ProgramAddress, in.StateAddress, fmt.Sprintf("(registry entry, selector %d)", in.ChainSelector)); err != nil {
		return ChainCapabilityEntry{}, fmt.Errorf("solana chain selector %d: %w", in.ChainSelector, err)
	}

	cfg := solanaCapConfig(in.Override, chainID, in.ProgramAddress, in.StateAddress, in.DeltaStage, in.ReadsEnabled)
	cfg.Transmitter = "" // per node; filled at launch
	// The node derives the chain ID and the network from the capability ID, so the shared config omits them.
	cfg.ChainID = ""
	cfg.Network = ""
	specConfig, err := specConfigFromStruct(cfg)
	if err != nil {
		return ChainCapabilityEntry{}, fmt.Errorf("solana chain selector %d: %w", in.ChainSelector, err)
	}
	return ChainCapabilityEntry{
		CapabilityID: ChainCapabilityID("solana", in.ChainSelector),
		Config:       &capabilitiespb.CapabilityConfig{SpecConfig: specConfig},
	}, nil
}

// specConfigFromStruct converts a capability config struct to registry spec_config. It goes through the
// struct's JSON form, so the keys and omitted-when-empty fields are exactly those of the job-spec config
// the node used to receive. Integral numbers stay integral (int64) and are not widened through float64.
func specConfigFromStruct(cfg any) (*valuespb.Map, error) {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal capability config: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var generic map[string]any
	if err = dec.Decode(&generic); err != nil {
		return nil, fmt.Errorf("failed to decode capability config: %w", err)
	}
	for key, v := range generic {
		generic[key], err = numberValue(v)
		if err != nil {
			return nil, fmt.Errorf("key %q: %w", key, err)
		}
	}
	wrapped, err := values.NewMap(generic)
	if err != nil {
		return nil, fmt.Errorf("failed to wrap capability config: %w", err)
	}
	return values.ProtoMap(wrapped), nil
}

func numberValue(v any) (any, error) {
	switch n := v.(type) {
	case json.Number:
		if i, err := n.Int64(); err == nil {
			return i, nil
		}
		f, err := n.Float64()
		if err != nil {
			return nil, fmt.Errorf("invalid number %q: %w", n.String(), err)
		}
		return f, nil
	case map[string]any:
		for k, el := range n {
			converted, err := numberValue(el)
			if err != nil {
				return nil, err
			}
			n[k] = converted
		}
		return n, nil
	default:
		return v, nil
	}
}
