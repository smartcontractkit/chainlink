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

// The capability adds the action and the trigger to the registry on Start and
// removes both on Close. Remove keeps the registry entry but empties it, so
// the entry then reports the capability as unavailable.
func TestCapability_RegistryAddOnStartRemoveOnClose(t *testing.T) {
	ctx := context.Background()
	lggr := logger.Test(t)
	reg := registry.NewRegistry(lggr)
	clock := clockwork.NewFakeClock()
	cap := New(lggr, NewLocalBackend(lggr, clock, time.Second, DefaultStateConfig()), Options{Clock: clock})
	cap.SetRegistry(reg)

	require.NoError(t, cap.Start(ctx))
	_, err := reg.GetExecutable(ctx, SchedulerID)
	require.NoError(t, err)
	_, err = reg.GetTrigger(ctx, ScheduledTriggerID)
	require.NoError(t, err)

	action, err := reg.Get(ctx, SchedulerID)
	require.NoError(t, err)
	trigger, err := reg.Get(ctx, ScheduledTriggerID)
	require.NoError(t, err)
	actionInfo, err := action.Info(ctx)
	require.NoError(t, err)
	triggerInfo, err := trigger.Info(ctx)
	require.NoError(t, err)
	assert.Equal(t, SchedulerID, actionInfo.ID)
	assert.Equal(t, ScheduledTriggerID, triggerInfo.ID)
	assert.NotEqual(t, actionInfo.Description, triggerInfo.Description)

	require.NoError(t, cap.Close())
	_, err = action.Info(ctx)
	assert.ErrorContains(t, err, "capability unavailable")
	_, err = trigger.Info(ctx)
	assert.ErrorContains(t, err, "capability unavailable")
}
