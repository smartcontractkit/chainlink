package v2_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/keystore/corekeys/workflowkey"
	commoncaps "github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	commonconfig "github.com/smartcontractkit/chainlink-common/pkg/config"
	"github.com/smartcontractkit/chainlink-common/pkg/contexts"
	"github.com/smartcontractkit/chainlink-common/pkg/custmsg"
	"github.com/smartcontractkit/chainlink-common/pkg/settings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/cresettings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	regmocks "github.com/smartcontractkit/chainlink-common/pkg/types/core/mocks"
	"github.com/smartcontractkit/chainlink-common/pkg/workflows/dontime"
	modulemocks "github.com/smartcontractkit/chainlink-common/pkg/workflows/wasm/host/mocks"
	capmocks "github.com/smartcontractkit/chainlink/v2/core/capabilities/mocks"
	"github.com/smartcontractkit/chainlink/v2/core/logger"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/store"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/syncerlimiter"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/types"
	v2 "github.com/smartcontractkit/chainlink/v2/core/services/workflows/v2"
	"github.com/smartcontractkit/chainlink/v2/core/utils/matches"
)

const (
	testWorkflowID = "ffffaabbccddeeff00112233aabbccddeeff00112233aabbccddeeff00112233"

	testWorkflowOwnerA = "1100000000000000000000000000000000000000"
	testWorkflowOwnerB = "2200000000000000000000000000000000000000"
	testWorkflowOwnerC = "3300000000000000000000000000000000000000"

	testWorkflowNameA       = "my-best-workflow"
	hashedTestWorkflowNameA = "36363037306133663637"
	testWorkflowTagA        = "test-tag"
)

func TestEngineConfig_Validate(t *testing.T) {
	t.Parallel()
	cfg := defaultTestConfig(t, nil)

	t.Run("nil module", func(t *testing.T) { //nolint:paralleltest // subtests mutate shared config
		cfg.Module = nil
		require.Error(t, cfg.Validate())
	})

	t.Run("success", func(t *testing.T) { //nolint:paralleltest // subtests mutate shared config
		cfg.Module = modulemocks.NewModuleV2(t)
		require.NoError(t, cfg.Validate())
		require.NotEqual(t, 0, cfg.LocalLimits.HeartbeatFrequencyMs)
		require.NotEqual(t, 0, cfg.LocalLimits.ShutdownTimeoutMs)
		require.NotNil(t, cfg.Hooks.OnInitialized)
	})

	t.Run("empty workflow tag is allowed", func(t *testing.T) { //nolint:paralleltest // subtests mutate shared config
		cfg.Module = modulemocks.NewModuleV2(t)
		cfg.WorkflowTag = "" // V1 workflows don't have tags
		require.NoError(t, cfg.Validate())
	})
}

// TestNewLimiters_CentralTriggerQueue asserts shadow mode is off by default and on for a window covering now.
// The queue limit and drain interval use their setting defaults.
func TestNewLimiters_CentralTriggerQueue(t *testing.T) {
	t.Parallel()
	// Shadow mode is per workflow, so the check needs a tenant.
	ctx := contexts.WithCRE(t.Context(), contexts.CRE{Org: "org-1", Owner: testWorkflowOwnerA, Workflow: testWorkflowID})
	now := time.Now()
	newLimiters := func(t *testing.T, cfgFn func(*cresettings.Workflows)) *v2.EngineLimiters {
		t.Helper()
		l, err := v2.NewLimiters(limits.Factory{Logger: logger.TestLogger(t)}, cfgFn)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, l.Close()) })
		return l
	}

	t.Run("shadow mode is off by default", func(t *testing.T) {
		t.Parallel()
		l := newLimiters(t, nil)
		require.NotNil(t, l.ShadowTriggerMode)
		err := l.ShadowTriggerMode.Check(ctx, commonconfig.NewTimestamp(now))
		_, outside := errors.AsType[limits.ErrorRangeLimited[commonconfig.Timestamp]](err)
		assert.True(t, outside, "shadow mode must be off by default, got %v", err)
	})

	t.Run("shadow mode is on inside a configured window", func(t *testing.T) {
		t.Parallel()
		l := newLimiters(t, func(w *cresettings.Workflows) {
			w.FeatureShadowTriggerModeActivePeriod.DefaultValue = settings.Range[commonconfig.Timestamp]{
				Lower: commonconfig.NewTimestamp(now.Add(-time.Hour)),
				Upper: commonconfig.NewTimestamp(now.Add(time.Hour)),
			}
		})
		require.NotNil(t, l.ShadowTriggerMode)
		assert.NoError(t, l.ShadowTriggerMode.Check(ctx, commonconfig.NewTimestamp(now)))
	})

	t.Run("queue limit uses its default", func(t *testing.T) {
		t.Parallel()
		l := newLimiters(t, nil)
		require.NotNil(t, l.CentralTriggerEventQueue)
		queueLimit, err := l.CentralTriggerEventQueue.Limit(ctx)
		require.NoError(t, err)
		assert.Equal(t, 1000, queueLimit)
	})

	t.Run("drain interval uses its default", func(t *testing.T) {
		t.Parallel()
		l := newLimiters(t, nil)
		require.NotNil(t, l.CentralTriggerQueueDrainInterval)
		interval, err := l.CentralTriggerQueueDrainInterval.Limit(ctx)
		require.NoError(t, err)
		assert.Equal(t, 500*time.Millisecond, interval)
	})
}

// TestNewLimiters_TriggerConsensusMode asserts consensus mode is off by default and that its window resolves from the
// most specific of the workflow, owner, org and global scopes.
func TestNewLimiters_TriggerConsensusMode(t *testing.T) {
	t.Parallel()
	const (
		orgOn = "org-on"
		wfOn  = "1111111111111111111111111111111111111111111111111111111111111111"
		wfOff = "2222222222222222222222222222222222222222222222222222222222222222"
	)
	now := time.Now()
	open := fmt.Sprintf("[%s,%s]", commonconfig.NewTimestamp(now.Add(-time.Hour)), commonconfig.NewTimestamp(now.Add(time.Hour)))
	closed := fmt.Sprintf("[%s,%s]", commonconfig.NewTimestamp(now.Add(time.Hour)), commonconfig.NewTimestamp(now.Add(2*time.Hour)))
	perWorkflow := func(window string) string {
		return `{"PerWorkflow":{"FeatureTriggerConsensusEnabledActivePeriod":"` + window + `"}}`
	}
	settingsJSON := `{
		"org":{"` + orgOn + `":` + perWorkflow(open) + `},
		"owner":{"` + testWorkflowOwnerA + `":` + perWorkflow(open) + `},
		"workflow":{"` + wfOn + `":` + perWorkflow(open) + `,"` + wfOff + `":` + perWorkflow(closed) + `}
	}`
	getter, err := settings.NewJSONGetter([]byte(settingsJSON))
	require.NoError(t, err)
	l, err := v2.NewLimiters(limits.Factory{Logger: logger.TestLogger(t), Settings: getter}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, l.Close()) })
	require.NotNil(t, l.TriggerConsensusMode)

	for _, tc := range []struct {
		name string
		cre  contexts.CRE
		want bool
	}{
		{name: "off by default", cre: contexts.CRE{Org: "org-other", Owner: testWorkflowOwnerB, Workflow: testWorkflowID}},
		{name: "workflow override", cre: contexts.CRE{Org: "org-other", Owner: testWorkflowOwnerB, Workflow: wfOn}, want: true},
		{name: "owner override", cre: contexts.CRE{Org: "org-other", Owner: testWorkflowOwnerA, Workflow: testWorkflowID}, want: true},
		{name: "org override", cre: contexts.CRE{Org: orgOn, Owner: testWorkflowOwnerB, Workflow: testWorkflowID}, want: true},
		{name: "closed workflow window beats open org and owner", cre: contexts.CRE{Org: orgOn, Owner: testWorkflowOwnerA, Workflow: wfOff}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := l.TriggerConsensusMode.Check(contexts.WithCRE(t.Context(), tc.cre), commonconfig.NewTimestamp(now))
			if tc.want {
				assert.NoError(t, err)
				return
			}
			_, outside := errors.AsType[limits.ErrorRangeLimited[commonconfig.Timestamp]](err)
			assert.True(t, outside, "TriggerConsensusMode.Check() = %v, want ErrorRangeLimited", err)
		})
	}
}

// TestNewLimiters_ExecutionResponseSizeEnforced asserts response size enforcement is off by default and follows its setting.
func TestNewLimiters_ExecutionResponseSizeEnforced(t *testing.T) {
	t.Parallel()
	ctx := contexts.WithCRE(t.Context(), contexts.CRE{Org: "org-1", Owner: testWorkflowOwnerA, Workflow: testWorkflowID})
	for _, enforced := range []bool{false, true} {
		l, err := v2.NewLimiters(limits.Factory{Logger: logger.TestLogger(t)}, func(w *cresettings.Workflows) {
			if enforced {
				w.ExecutionResponseLimitEnforced.DefaultValue = true
			}
		})
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, l.Close()) })
		require.NotNil(t, l.ExecutionResponseSizeEnforced)
		open, err := l.ExecutionResponseSizeEnforced.IsOpen(ctx)
		require.NoError(t, err)
		assert.Equal(t, enforced, open)
	}
}

// TestNewLimiters_WASMAwaitBatch asserts the await batch limiters have their defaults and follow their settings.
func TestNewLimiters_WASMAwaitBatch(t *testing.T) {
	t.Parallel()
	ctx := contexts.WithCRE(t.Context(), contexts.CRE{Org: "org-1", Owner: testWorkflowOwnerA, Workflow: testWorkflowID})
	for _, tc := range []struct {
		name                          string
		cfgFn                         func(*cresettings.Workflows)
		wantCapabilities, wantSecrets int
	}{
		{name: "defaults", wantCapabilities: 100, wantSecrets: 10},
		{name: "overridden", cfgFn: func(w *cresettings.Workflows) {
			w.CapabilityAwaitBatchLimit.DefaultValue = 7
			w.SecretsAwaitBatchLimit.DefaultValue = 3
		}, wantCapabilities: 7, wantSecrets: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			l, err := v2.NewLimiters(limits.Factory{Logger: logger.TestLogger(t)}, tc.cfgFn)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, l.Close()) })

			got, err := l.WASMAwaitCapabilitiesBatch.Limit(ctx)
			require.NoError(t, err)
			assert.Equal(t, tc.wantCapabilities, got)

			got, err = l.WASMAwaitSecretsBatch.Limit(ctx)
			require.NoError(t, err)
			assert.Equal(t, tc.wantSecrets, got)
		})
	}
}

// TestNewLimiters_WASMSecretsRequest asserts the get_secrets limiters default to the Vault DON's limits.
func TestNewLimiters_WASMSecretsRequest(t *testing.T) {
	t.Parallel()
	ctx := contexts.WithCRE(t.Context(), contexts.CRE{Org: "org-1", Owner: testWorkflowOwnerA, Workflow: testWorkflowID})
	l, err := v2.NewLimiters(limits.Factory{Logger: logger.TestLogger(t)}, nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, l.Close()) })

	batch, err := l.WASMSecretsBatch.Limit(ctx)
	require.NoError(t, err)
	assert.Equal(t, cresettings.Default.VaultRequestBatchSizeLimit.DefaultValue, batch)

	for name, tc := range map[string]struct {
		limiter limits.BoundLimiter[commonconfig.Size]
		want    commonconfig.Size
	}{
		"key":       {l.WASMSecretKeySize, cresettings.Default.VaultIdentifierKeySizeLimit.DefaultValue},
		"namespace": {l.WASMSecretNamespaceSize, cresettings.Default.VaultIdentifierNamespaceSizeLimit.DefaultValue},
		"owner":     {l.WASMSecretOwnerSize, cresettings.Default.VaultIdentifierOwnerSizeLimit.DefaultValue},
	} {
		got, err := tc.limiter.Limit(ctx)
		require.NoError(t, err, name)
		assert.Equal(t, tc.want, got, name)
	}
}

// defaultTestConfig returns a default v2.EngineConfig. CRE settings can optionally be configured by cfgFn.
func defaultTestConfig(t *testing.T, cfgFn func(*cresettings.Workflows)) *v2.EngineConfig {
	lf := limits.Factory{Logger: logger.TestLogger(t)}
	name, err := types.NewWorkflowName(testWorkflowNameA)
	require.NoError(t, err)
	lggr := logger.TestLogger(t)
	sLimiter, err := syncerlimiter.NewWorkflowLimits(lggr, syncerlimiter.Config{}, lf)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, sLimiter.Close()) })
	limiters, err := v2.NewLimiters(lf, cfgFn)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, limiters.Close()) })
	featureFlags, err := v2.NewFeatureFlags(lf, cfgFn)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, featureFlags.Close()) })
	subscriberMock := capmocks.NewDonSubscriber(t)
	subscriberMock.EXPECT().Subscribe(matches.AnyContext).Return(make(<-chan commoncaps.DON), func() {}, nil).Maybe()

	return &v2.EngineConfig{
		Lggr:                          lggr,
		Module:                        modulemocks.NewModuleV2(t),
		CapRegistry:                   regmocks.NewCapabilitiesRegistry(t),
		DonTimeStore:                  dontime.NewStore(dontime.DefaultRequestTimeout),
		UseLocalTimeProvider:          true,
		DonSubscriber:                 subscriberMock,
		ExecutionsStore:               store.NewInMemoryStore(lggr, clockwork.NewRealClock()),
		WorkflowID:                    testWorkflowID,
		WorkflowOwner:                 testWorkflowOwnerA,
		WorkflowName:                  name,
		WorkflowTag:                   testWorkflowTagA,
		WorkflowEncryptionKey:         workflowkey.MustNewXXXTestingOnly(big.NewInt(1)),
		LocalLimits:                   v2.EngineLimits{},
		LocalLimiters:                 limiters,
		FeatureFlags:                  featureFlags,
		GlobalWorkflowLimit:           sLimiter,
		BeholderEmitter:               &noopBeholderEmitter{},
		WorkflowRegistryAddress:       "0x123",
		WorkflowRegistryChainSelector: "11155111", // Sepolia chain ID
	}
}

type noopBeholderEmitter struct{}

func (m *noopBeholderEmitter) Emit(_ context.Context, _ string) error {
	return nil
}

func (m *noopBeholderEmitter) WithMapLabels(labels map[string]string) custmsg.MessageEmitter {
	return m
}

func (m *noopBeholderEmitter) With(kvs ...string) custmsg.MessageEmitter {
	return m
}

func (m *noopBeholderEmitter) Labels() map[string]string {
	return map[string]string{}
}
