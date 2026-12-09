package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
)

// The capability adds itself to the registry on Start, as both a trigger and
// an executable, and removes itself on Close. Remove keeps the registry entry
// but empties it, so the entry then reports the capability as unavailable.
func TestCapability_RegistryAddOnStartRemoveOnClose(t *testing.T) {
	ctx := context.Background()
	lggr := logger.Test(t)
	reg := registry.NewRegistry(lggr)
	cap := New(lggr, NewLocalBackend(lggr, clockwork.NewFakeClock(), time.Second))
	cap.SetRegistry(reg)

	require.NoError(t, cap.Start(ctx))
	_, err := reg.GetTrigger(ctx, CapabilityID)
	require.NoError(t, err)
	_, err = reg.GetExecutable(ctx, CapabilityID)
	require.NoError(t, err)

	got, err := reg.Get(ctx, CapabilityID)
	require.NoError(t, err)
	_, err = got.Info(ctx)
	require.NoError(t, err)

	require.NoError(t, cap.Close())
	_, err = got.Info(ctx)
	assert.ErrorContains(t, err, "capability unavailable")
}
