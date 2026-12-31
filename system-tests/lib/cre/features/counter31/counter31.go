package counter31

import (
	"context"
	"fmt"
	"time"

	"github.com/rs/zerolog"

	capabilitiespb "github.com/smartcontractkit/chainlink-common/pkg/capabilities/pb"
	kcr "github.com/smartcontractkit/chainlink-evm/gethwrappers/keystone/generated/capabilities_registry_1_1_0"
	"github.com/smartcontractkit/chainlink/deployment/cre/ocr3/ocr3_1"
	keystone_changeset "github.com/smartcontractkit/chainlink/deployment/keystone/changeset"
	"github.com/smartcontractkit/chainlink/system-tests/lib/cre"
	"github.com/smartcontractkit/chainlink/system-tests/lib/cre/contracts"
)

const flag = cre.Counter31Capability

const counter31LabelledName = "counter-ocr31"

// Counter31 is the demo capability that runs an OCR 3.1 oracle in its own PSB process. Its plugin reports a count
// that goes up by one every round, and its transmitter logs every report, so OCR 3.1 is visible to watch.
type Counter31 struct{}

func (c *Counter31) Flag() cre.CapabilityFlag { return flag }

func (c *Counter31) PreEnvStartup(
	ctx context.Context,
	testLogger zerolog.Logger,
	don *cre.DonMetadata,
	topology *cre.Topology,
	creEnv *cre.Environment,
) (*cre.PreEnvStartupOutput, error) {
	if !don.HasFlag(flag) {
		return nil, nil
	}

	workers, err := don.Workers()
	if err != nil {
		return nil, fmt.Errorf("failed to get workers for DON %s: %w", don.Name, err)
	}

	ocrConfig := contracts.DefaultOCR3_1Config(len(workers))
	// Generating an OCR 3.1 config needs a plugin config, and the counter plugin reads none, so it gets the
	// consensus queue's and ignores it.
	ocrConfig.ConsensusQueueOffchainConfig = ocr3_1.DefaultConsensusQueueOffchainConfigForRoundInterval(
		time.Duration(ocrConfig.DeltaRoundMillis) * time.Millisecond)

	return &cre.PreEnvStartupOutput{
		DONCapabilityWithConfig: []keystone_changeset.DONCapabilityWithConfig{{
			Capability: kcr.CapabilitiesRegistryCapability{
				LabelledName:   counter31LabelledName,
				Version:        "1.0.0",
				CapabilityType: 2, // CONSENSUS
				ResponseType:   0, // REPORT (not used)
			},
			Config: &capabilitiespb.CapabilityConfig{
				LocalOnly: don.HasOnlyLocalCapabilities(),
			},
			UseCapRegOCRConfig: true,
		}},
		// The plugin runs on the OCR 3.1 oracle, which rejects OCR3 (version 30) offchain configs.
		CapabilityToOCR3_1Config: map[string]*ocr3_1.V3_1OracleConfig{
			counter31LabelledName: ocrConfig,
		},
	}, nil
}

func (c *Counter31) PostEnvStartup(
	_ context.Context,
	_ zerolog.Logger,
	_ *cre.Don,
	_ *cre.Dons,
	_ *cre.Environment,
) error {
	return nil
}
