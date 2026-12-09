package scheduler

import (
	"context"

	tomlser "github.com/pelletier/go-toml/v2"
	"github.com/pkg/errors"
	"github.com/rs/zerolog"

	"github.com/smartcontractkit/chainlink/system-tests/lib/cre"
	coretoml "github.com/smartcontractkit/chainlink/v2/core/config/toml"
	corechainlink "github.com/smartcontractkit/chainlink/v2/core/services/chainlink"
)

const flag = cre.SchedulerCapability

// Scheduler turns on the workflow scheduler capability on the DON's nodes by
// setting [CRE.Scheduler] Enabled. It needs no gateway handlers, on-chain
// registration or jobs, because the node adds the capability to its local
// registry itself.
type Scheduler struct{}

func (o *Scheduler) Flag() cre.CapabilityFlag {
	return flag
}

func (o *Scheduler) PreEnvStartup(
	ctx context.Context,
	testLogger zerolog.Logger,
	don *cre.DonMetadata,
	topology *cre.Topology,
	creEnv *cre.Environment,
) (*cre.PreEnvStartupOutput, error) {
	// Set [CRE.Scheduler] Enabled on each node of the DON whenever the flag is
	// on the DON, without requiring capability_configs values.
	ns := don.MustNodeSet()
	for i := range ns.NodeSpecs {
		currentConfig := ns.NodeSpecs[i].Node.TestConfigOverrides
		var typedConfig corechainlink.Config
		if currentConfig != "" {
			if err := tomlser.Unmarshal([]byte(currentConfig), &typedConfig); err != nil {
				return nil, errors.Wrapf(err, "failed to unmarshal node TOML config for node %d", i)
			}
		}

		enabled := true
		typedConfig.CRE.Scheduler = &coretoml.SchedulerConfig{Enabled: &enabled}

		out, err := tomlser.Marshal(typedConfig)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to marshal node TOML config for node %d", i)
		}
		ns.NodeSpecs[i].Node.TestConfigOverrides = string(out)
	}

	return &cre.PreEnvStartupOutput{}, nil
}

func (o *Scheduler) PostEnvStartup(
	ctx context.Context,
	testLogger zerolog.Logger,
	don *cre.Don,
	dons *cre.Dons,
	creEnv *cre.Environment,
) error {
	return nil
}
