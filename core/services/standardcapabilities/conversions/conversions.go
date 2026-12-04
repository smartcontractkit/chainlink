package conversions

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	chainselectors "github.com/smartcontractkit/chain-selectors"
)

const (
	CronCmd   = "cron"
	CronV2Cmd = "cronv2"
)

// WARNING: Hacky and brittle - used during the current std-capability transition to map
// job commands back to capability IDs. The standard-capability delegate still needs this
// for registry-based launch allowlisting and OCR config wiring, including remote caps like Aptos.
func GetCapabilityIDFromCommand(command string, config string) string {
	switch filepath.Base(command) {
	case "evm":
		var cfg struct {
			ChainID uint64 `json:"chainId"`
		}
		if err := json.Unmarshal([]byte(config), &cfg); err != nil {
			return ""
		}
		selector, err := chainselectors.SelectorFromChainId(cfg.ChainID)
		if err != nil {
			return ""
		}
		return "evm:ChainSelector:" + strconv.FormatUint(selector, 10) + "@1.0.0"
	case "aptos":
		var cfg struct {
			ChainID string `json:"chainId"`
		}
		if err := json.Unmarshal([]byte(config), &cfg); err != nil {
			return ""
		}
		chainID, err := strconv.ParseUint(cfg.ChainID, 10, 64)
		if err != nil {
			return ""
		}
		selector, ok := chainselectors.AptosChainIdToChainSelector()[chainID]
		if !ok {
			return ""
		}
		return "aptos:ChainSelector:" + strconv.FormatUint(selector, 10) + "@1.0.0"
	case "solana":
		var cfg struct {
			ChainID string `json:"chainId"`
		}
		if err := json.Unmarshal([]byte(config), &cfg); err != nil {
			return ""
		}
		selector, ok := chainselectors.SolanaChainIdToChainSelector()[cfg.ChainID]
		if !ok {
			return ""
		}
		return "solana:ChainSelector:" + strconv.FormatUint(selector, 10) + "@1.0.0"
	case "stellar":
		var cfg struct {
			ChainID string `json:"chainId"`
		}
		if err := json.Unmarshal([]byte(config), &cfg); err != nil {
			return ""
		}
		selector, ok := chainselectors.StellarChainIdToChainSelector()[cfg.ChainID]
		if !ok {
			return ""
		}
		return "stellar:ChainSelector:" + strconv.FormatUint(selector, 10) + "@1.0.0"
	case "consensus":
		return "consensus@1.0.0-alpha"
	case CronCmd:
		return "cron-trigger@1.0.0"
	case "http_trigger":
		return "http-trigger@1.0.0-alpha"
	case "http_action":
		return "http-actions@1.0.0-alpha" // plural "actions"
	case "mock":
		return "mock@1.0.0"
	default:
		return ""
	}
}

// GetCommandFromCapabilityID is the inverse of GetCapabilityIDFromCommand: it maps a capability ID
// back to the base command name (e.g. "evm", "consensus"). Returns "" for unrecognized IDs.
func GetCommandFromCapabilityID(capabilityID string) string {
	switch {
	case strings.HasPrefix(capabilityID, "evm"):
		return "evm"
	case strings.HasPrefix(capabilityID, "aptos:ChainSelector:"):
		return "aptos"
	case strings.HasPrefix(capabilityID, "solana:ChainSelector:"):
		return "solana"
	case strings.HasPrefix(capabilityID, "stellar:ChainSelector:"):
		return "stellar"
	case strings.HasPrefix(capabilityID, "consensus"):
		return "consensus"
	case strings.HasPrefix(capabilityID, "dontime"):
		// dontime is an OCR2 plugin (pluginType = "dontime"), not a standard
		// capability binary; it runs in-process via the OCR2 delegate. The
		// mapping exists for completeness of the conversion table.
		return "dontime"
	case strings.HasPrefix(capabilityID, "cron-trigger"):
		return CronCmd
	case strings.HasPrefix(capabilityID, "http-trigger"):
		return "http_trigger"
	case strings.HasPrefix(capabilityID, "http-actions"):
		return "http_action"
	case strings.HasPrefix(capabilityID, "mock"):
		return "mock"
	default:
		return ""
	}
}

// chainCapabilityIDPattern matches chain capability IDs, for example "evm:ChainSelector:3379446385462418246@1.0.0".
// The groups are the family and the chain selector.
var chainCapabilityIDPattern = regexp.MustCompile(`^(evm|aptos|stellar|solana):ChainSelector:([0-9]+)@`)

// ChainIdentityFromCapabilityID returns the "chainId" and "network" config values of a chain capability
// from its ID: the chain ID of the selector and the family name. The EVM chain ID is a number and the
// others are strings, as the capabilities read them. ok is false for other capabilities and for a
// selector chain-selectors does not know.
func ChainIdentityFromCapabilityID(capabilityID string) (chainID any, network string, ok bool) {
	match := chainCapabilityIDPattern.FindStringSubmatch(capabilityID)
	if match == nil {
		return nil, "", false
	}
	selector, err := strconv.ParseUint(match[2], 10, 64)
	if err != nil {
		return nil, "", false
	}
	family := match[1]
	switch family {
	case "evm":
		id, idErr := chainselectors.GetChainIDFromSelector(selector)
		if idErr != nil {
			return nil, "", false
		}
		n, parseErr := strconv.ParseUint(id, 10, 64)
		if parseErr != nil {
			return nil, "", false
		}
		return n, family, true
	case "aptos":
		for id, sel := range chainselectors.AptosChainIdToChainSelector() {
			if sel == selector {
				return strconv.FormatUint(id, 10), family, true
			}
		}
	case "stellar":
		for id, sel := range chainselectors.StellarChainIdToChainSelector() {
			if sel == selector {
				return id, family, true
			}
		}
	case "solana":
		for id, sel := range chainselectors.SolanaChainIdToChainSelector() {
			if sel == selector {
				return id, family, true
			}
		}
	}
	return nil, "", false
}
