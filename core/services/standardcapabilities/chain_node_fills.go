package standardcapabilities

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Chain capabilities launched from the offchain registry share one spec_config across the DON, so the
// values that are per node cannot live there. The node fills them in at launch; this file holds that
// chain-specific logic.

// withChainNodeFills fills the per-node values of a chain capability's config: the EVM nodeAddress from
// this node's OCR3 transmitter, and the Solana transmitter from this node's Solana key. It is a no-op
// for other capabilities.
func (d *Delegate) withChainNodeFills(configJSON, capabilityID, transmitter string) (string, error) {
	configJSON, err := withEVMNodeAddress(configJSON, capabilityID, transmitter)
	if err != nil {
		return "", fmt.Errorf("failed to set EVM nodeAddress: %w", err)
	}

	if strings.HasPrefix(capabilityID, "solana:") && d.ks != nil {
		solKeys, err := d.ks.Solana().GetAll()
		if err != nil {
			return "", fmt.Errorf("failed to list Solana keys: %w", err)
		}
		pubKeys := make([]string, 0, len(solKeys))
		for _, k := range solKeys {
			pubKeys = append(pubKeys, k.PublicKeyStr())
		}
		configJSON, err = withSolanaTransmitter(configJSON, capabilityID, pubKeys)
		if err != nil {
			return "", err
		}
	}

	return configJSON, nil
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
