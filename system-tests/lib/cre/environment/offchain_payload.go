package environment

import (
	"context"
	"fmt"
	"time"

	"github.com/rs/zerolog"

	capabilitiespb "github.com/smartcontractkit/chainlink-common/pkg/capabilities/pb"
	"github.com/smartcontractkit/chainlink/system-tests/lib/cre"
	"github.com/smartcontractkit/chainlink/system-tests/lib/cre/don/jobs"
)

// deliverOffchainRegistryPayloads delivers, to every DON whose nodes run with the offchain registry gate
// on, one capabilities_registry payload with the entries of all the features that contribute to it. A DON
// accepts only one active payload, so contributions are collected here and not delivered per feature.
// DONs without contributing features get no payload: their tests deliver their own.
func deliverOffchainRegistryPayloads(
	ctx context.Context,
	testLogger zerolog.Logger,
	features []cre.Feature,
	nodeSets []*cre.NodeSet,
	dons *cre.Dons,
	creEnv *cre.Environment,
) error {
	gated := make(map[string]bool, len(nodeSets))
	for _, nodeSet := range nodeSets {
		if nodeSet.UsesOffchainRegistry() {
			gated[nodeSet.GetName()] = true
		}
	}
	if len(gated) == 0 {
		return nil
	}

	for _, don := range dons.Dons {
		if !gated[don.Name] {
			continue
		}

		entries := make(map[string]*capabilitiespb.CapabilityConfig)
		for _, feature := range features {
			contributor, ok := feature.(cre.OffchainPayloadContributor)
			if !ok || !don.HasFlag(feature.Flag()) {
				continue
			}

			contribution, err := contributor.OffchainPayloadEntries(ctx, testLogger, don, dons, creEnv)
			if err != nil {
				return fmt.Errorf("feature %s failed to build its offchain payload entries for DON %s: %w", feature.Flag(), don.Name, err)
			}
			for id, config := range contribution {
				if _, dup := entries[id]; dup {
					return fmt.Errorf("capability %s of DON %s is contributed to the offchain payload by more than one feature", id, don.Name)
				}
				entries[id] = config
			}
		}
		if len(entries) == 0 {
			continue
		}

		// Versions must strictly increase; tests that deliver a later payload use a later timestamp.
		version := uint64(time.Now().Unix()) //nolint:gosec // G115: positive
		payload, err := jobs.CapabilitiesRegistryPayload(creEnv.CldfEnvironment, version, map[string]map[string]*capabilitiespb.CapabilityConfig{
			don.Name: entries,
		})
		if err != nil {
			return fmt.Errorf("failed to build the offchain capabilities registry payload of DON %s: %w", don.Name, err)
		}
		if err = jobs.ProposeAndApproveCapabilitiesRegistry(ctx, creEnv.CldfEnvironment, dons, don, payload); err != nil {
			return err
		}
		testLogger.Info().Str("don", don.Name).Int("capabilities", len(entries)).Msg("Delivered the offchain capabilities registry payload")
	}

	return nil
}
