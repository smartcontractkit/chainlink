package conversions

import (
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"

	chainselectors "github.com/smartcontractkit/chain-selectors"
)

const (
	CronCmd                  = "cron"
	CronV2Cmd                = "cronv2"
	ConsensusCmd             = "consensus"
	ConsensusV2Cmd           = "consensusv2"
	Counter31Cmd             = "counter31"
	ConfidentialHTTPCmd      = "confidential-http"
	ConfidentialWorkflowsCmd = "confidential-workflows"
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
	case ConsensusCmd:
		return "consensus@1.0.0-alpha"
	case Counter31Cmd:
		return "counter-ocr31@1.0.0"
	case CronCmd:
		return "cron-trigger@1.0.0"
	case "http_trigger":
		return "http-trigger@1.0.0-alpha"
	case "http_action":
		return "http-actions@1.0.0-alpha" // plural "actions"
	case ConfidentialHTTPCmd:
		return "confidential-http@1.0.0-alpha"
	case ConfidentialWorkflowsCmd:
		return "confidential-workflows@1.0.0-alpha"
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
		return ConsensusCmd
	case strings.HasPrefix(capabilityID, "counter-ocr31"):
		return Counter31Cmd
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
	case strings.HasPrefix(capabilityID, "confidential-http@"):
		return ConfidentialHTTPCmd
	case strings.HasPrefix(capabilityID, "confidential-workflows@"):
		return ConfidentialWorkflowsCmd
	case strings.HasPrefix(capabilityID, "mock"):
		return "mock"
	default:
		return ""
	}
}
