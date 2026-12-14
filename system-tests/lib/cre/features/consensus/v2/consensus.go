package v2

import (
	"context"
	"fmt"

	"github.com/rs/zerolog"

	capabilitiespb "github.com/smartcontractkit/chainlink-common/pkg/capabilities/pb"
	kcr "github.com/smartcontractkit/chainlink-evm/gethwrappers/keystone/generated/capabilities_registry_1_1_0"
	"github.com/smartcontractkit/chainlink-protos/cre/go/values"
	"github.com/smartcontractkit/chainlink/deployment/cre/ocr3"
	keystone_changeset "github.com/smartcontractkit/chainlink/deployment/keystone/changeset"
	"github.com/smartcontractkit/chainlink/system-tests/lib/cre"
	"github.com/smartcontractkit/chainlink/system-tests/lib/cre/contracts"
)

const flag = cre.ConsensusCapability
const consensusLabelledName = "consensus"

type Consensus struct{}

func (c *Consensus) Flag() cre.CapabilityFlag {
	return flag
}

func (c *Consensus) PreEnvStartup(
	ctx context.Context,
	testLogger zerolog.Logger,
	don *cre.DonMetadata,
	topology *cre.Topology,
	creEnv *cre.Environment,
) (*cre.PreEnvStartupOutput, error) {
	registryConfig, err := BuildCapabilityConfig(don.CapabilityConfigs[flag].Values, don.HasOnlyLocalCapabilities())
	if err != nil {
		return nil, err
	}

	capabilities := []keystone_changeset.DONCapabilityWithConfig{{
		Capability: kcr.CapabilitiesRegistryCapability{
			LabelledName:   consensusLabelledName,
			Version:        "1.0.0-alpha",
			CapabilityType: 2, // CONSENSUS
			ResponseType:   0, // REPORT
		},
		Config:             registryConfig,
		UseCapRegOCRConfig: true,
	}}

	return &cre.PreEnvStartupOutput{
		DONCapabilityWithConfig: capabilities,
		CapabilityToOCR3Config: map[string]*ocr3.OracleConfig{
			consensusLabelledName: contracts.DefaultOCR3Config(),
		},
		CapabilityToExtraSignerFamilies: cre.CapabilityToExtraSignerFamilies(
			cre.OCRExtraSignerFamilies(creEnv.Blockchains),
			consensusLabelledName,
		),
	}, nil
}

// BuildCapabilityConfig supplies service configuration through registry spec_config. With no overrides
// the capability uses its hardcoded defaults and spec_config stays empty.
func BuildCapabilityConfig(input map[string]any, localOnly bool) (*capabilitiespb.CapabilityConfig, error) {
	cfg := &capabilitiespb.CapabilityConfig{LocalOnly: localOnly}
	if len(input) == 0 {
		return cfg, nil
	}
	specConfig, err := values.NewMap(input)
	if err != nil {
		return nil, fmt.Errorf("build consensus spec_config: %w", err)
	}
	cfg.SpecConfig = values.ProtoMap(specConfig)
	return cfg, nil
}

// PostEnvStartup does nothing. Nodes start consensus from the Capabilities Registry once the DON has the
// capability, because Local CRE adds it to their RegistryBasedLaunchAllowlist. There is no job spec. The OCR
// contract, chain, key bundles and transmitter come from the registry's OCR config and the node's keystore,
// and the bootstrap peers from the node's P2P.V2.DefaultBootstrappers.
func (c *Consensus) PostEnvStartup(
	_ context.Context,
	_ zerolog.Logger,
	_ *cre.Don,
	_ *cre.Dons,
	_ *cre.Environment,
) error {
	return nil
}
