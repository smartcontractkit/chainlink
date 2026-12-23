package cre

import (
	"context"

	tomlser "github.com/pelletier/go-toml/v2"
	"github.com/rs/zerolog"

	capabilitiespb "github.com/smartcontractkit/chainlink-common/pkg/capabilities/pb"
)

// OffchainPayloadContributor is implemented by features whose capability launches from the offchain
// capabilities registry payload (spec_config only, no job spec). Only DONs whose nodes run with
// [Capabilities.Local] UseOffchainRegistry = true get a payload; for the others the capability keeps
// launching from its on-chain config or job spec.
//
// A DON may have only one active capabilities_registry payload, so the environment collects the entries
// of every contributing feature of the DON and delivers them as one payload after all features'
// PostEnvStartup ran.
type OffchainPayloadContributor interface {
	Feature
	// OffchainPayloadEntries returns capability ID -> config for the capabilities of don that this
	// feature launches from the payload.
	OffchainPayloadEntries(
		ctx context.Context,
		testLogger zerolog.Logger,
		don *Don,
		dons *Dons,
		creEnv *Environment,
	) (map[string]*capabilitiespb.CapabilityConfig, error)
}

// UsesOffchainRegistry reports whether the nodes of the node set run with the offchain registry gate on
// ([Capabilities.Local] UseOffchainRegistry = true in their user config overrides). The gate is per node:
// it is on for the node set only when every node has it on.
func (c *NodeSet) UsesOffchainRegistry() bool {
	if len(c.NodeSpecs) == 0 {
		return false
	}

	for _, spec := range c.NodeSpecs {
		if spec == nil || spec.Input == nil || spec.Node == nil || !userConfigEnablesOffchainRegistry(spec.Node.UserConfigOverrides) {
			return false
		}
	}

	return true
}

// UsesOffchainRegistry reports whether the DON's nodes run with the offchain registry gate on.
func (m *DonMetadata) UsesOffchainRegistry() bool {
	if m.ns == nil {
		return false
	}

	return m.ns.UsesOffchainRegistry()
}

func userConfigEnablesOffchainRegistry(userConfig string) bool {
	if userConfig == "" {
		return false
	}

	var parsed struct {
		Capabilities struct {
			Local struct {
				UseOffchainRegistry *bool
			}
		}
	}
	if err := tomlser.Unmarshal([]byte(userConfig), &parsed); err != nil {
		return false
	}

	return parsed.Capabilities.Local.UseOffchainRegistry != nil && *parsed.Capabilities.Local.UseOffchainRegistry
}
