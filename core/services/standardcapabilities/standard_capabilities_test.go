package standardcapabilities

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/grpc/connectivity"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"
	jsonrpc "github.com/smartcontractkit/chainlink-common/pkg/jsonrpc2"
	"github.com/smartcontractkit/chainlink-common/pkg/loop"
	"github.com/smartcontractkit/chainlink-common/pkg/types"
	"github.com/smartcontractkit/chainlink-common/pkg/types/core"
	"github.com/smartcontractkit/chainlink-common/pkg/types/core/mocks"
	"github.com/smartcontractkit/chainlink-common/pkg/utils/tests"
	"github.com/smartcontractkit/chainlink/v2/core/config/env"
	"github.com/smartcontractkit/chainlink/v2/core/logger"
	"github.com/smartcontractkit/chainlink/v2/core/services/job"
	"github.com/smartcontractkit/chainlink/v2/plugins"
)

// TestStandardCapabilities_ForwardsPluginEnvFile tests that the standard capabilities
// LOOPP launcher reads the env file referenced by CL_CAPABILITIES_ENV and forwards
// its contents to the plugin. This is how operator-supplied env vars (e.g. chain-selector's
// EXTRA_SELECTORS_FILE) make it into the LOOPP subprocess despite plugins.NewCmdFactory
// not inheriting os.Environ().
func TestStandardCapabilities_ForwardsPluginEnvFile(t *testing.T) {
	writeEnvFile := func(t *testing.T, contents string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "capabilities.env")
		require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
		return path
	}

	startAndCapture := func(t *testing.T) (plugins.CmdConfig, error) {
		t.Helper()
		var captured plugins.CmdConfig
		registrar := &capturingRegistrar{
			onRegister: func(cfg plugins.CmdConfig) { captured = cfg },
		}
		std := NewStandardCapabilities(
			logger.TestLogger(t),
			"not/found/path/to/binary",
			"{}",
			registrar,
			&staticCapDonIDResolver{},
			core.StandardCapabilitiesDependencies{},
		)
		// Start runs RegisterLOOP synchronously; the capturingRegistrar
		// returns an error so Start unwinds before any LOOPP lifecycle code
		// runs. The returned error from Start is propagated to the caller so
		// each sub-test can assert on it as appropriate.
		return captured, std.Start(t.Context())
	}

	t.Run("env file is parsed and forwarded via CmdConfig.Env", func(t *testing.T) {
		envFile := writeEnvFile(t, "EXTRA_SELECTORS_FILE=/extraConfig/extra-selectors.yaml\nFOO=bar\n")
		t.Setenv(string(env.CapabilitiesPlugin.Env), envFile)

		cfg, err := startAndCapture(t)
		require.Error(t, err, "expected synthetic Start failure from capturingRegistrar")
		require.Contains(t, err.Error(), capturingRegistrarErr)

		require.Contains(t, cfg.Env, "EXTRA_SELECTORS_FILE=/extraConfig/extra-selectors.yaml",
			"standard-capability LOOPP launcher should forward EXTRA_SELECTORS_FILE from the operator-supplied env file so chain-selectors' init() in the LOOPP can read operator-provided selectors")
		require.Contains(t, cfg.Env, "FOO=bar",
			"all entries in the operator-supplied env file should be forwarded, not just well-known ones")
	})

	t.Run("env file unset results in empty CmdConfig.Env", func(t *testing.T) {
		t.Setenv(string(env.CapabilitiesPlugin.Env), "")

		cfg, err := startAndCapture(t)
		require.Error(t, err, "expected synthetic Start failure from capturingRegistrar")
		require.Contains(t, err.Error(), capturingRegistrarErr)

		require.Empty(t, cfg.Env,
			"no operator-provided env vars should be forwarded when CL_CAPABILITIES_ENV is unset")
	})

	t.Run("missing env file fails Start before RegisterLOOP", func(t *testing.T) {
		missingPath := filepath.Join(t.TempDir(), "does-not-exist.env")
		t.Setenv(string(env.CapabilitiesPlugin.Env), missingPath)

		var registerCalled bool
		registrar := &capturingRegistrar{
			onRegister: func(plugins.CmdConfig) { registerCalled = true },
		}
		std := NewStandardCapabilities(
			logger.TestLogger(t),
			"not/found/path/to/binary",
			"{}",
			registrar,
			&staticCapDonIDResolver{},
			core.StandardCapabilitiesDependencies{},
		)

		err := std.Start(t.Context())
		require.Error(t, err, "Start should fail when the env file is missing")
		require.Contains(t, err.Error(), "failed to parse capabilities env file")
		require.False(t, registerCalled, "RegisterLOOP must not be called when env-file parsing fails")
	})
}

func TestStandardCapabilities_InitialiseDependenciesRoundTrip(t *testing.T) {
	t.Parallel()
	want := core.StandardCapabilitiesDependencies{
		Config: "test-config",
	}

	std := NewStandardCapabilities(
		logger.TestLogger(t),
		"not/found/path/to/binary",
		want.Config,
		&capturingRegistrar{},
		&staticCapDonIDResolver{},
		want,
	)

	got := std.initialiseDependencies(0)

	require.Equal(t, want.Config, got.Config, "config should be re-delivered to LOOP Initialise dependencies")
}

func TestStandardCapabilities_ShardIndexDeliveredToLOOP(t *testing.T) {
	t.Parallel()
	std := NewStandardCapabilities(
		logger.TestLogger(t),
		"not/found/path/to/binary",
		"{}",
		&capturingRegistrar{},
		&staticCapDonIDResolver{},
		core.StandardCapabilitiesDependencies{ShardIndex: 3},
	)

	require.Equal(t, uint32(3), std.initialiseDependencies(0).ShardIndex)
}

// Without this, a trigger producer silently falls back to the consumer workflow's
// DON for metering identity and event labels even when the node knows which DON
// it is serving.
func TestStandardCapabilities_CapabilityDonIDDeliveredToLOOP(t *testing.T) {
	t.Parallel()
	std := NewStandardCapabilities(logger.TestLogger(t), "not/found/path/to/binary", "{}", &capturingRegistrar{}, &staticCapDonIDResolver{}, core.StandardCapabilitiesDependencies{})

	require.Equal(t, uint32(42), std.initialiseDependencies(42).CapabilityDonID)
}

const capturingRegistrarErr = "capturingRegistrar: stop after capture"

// capturingRegistrar records the CmdConfig handed to RegisterLOOP and then
// returns a sentinel error so the caller's Start flow exits before any
// LOOPP lifecycle code runs.
type capturingRegistrar struct {
	onRegister func(plugins.CmdConfig)
}

func (c *capturingRegistrar) RegisterLOOP(cfg plugins.CmdConfig) (func() *exec.Cmd, loop.GRPCOpts, error) {
	if c.onRegister != nil {
		c.onRegister(cfg)
	}
	return nil, loop.GRPCOpts{}, errors.New(capturingRegistrarErr)
}

func (c *capturingRegistrar) UnregisterLOOP(string) {}

// TestStandardCapabilities_CloseUnregistersLOOP checks that a capability can be
// restarted with the same LOOP ID, as LocalCapabilityManager does on a config
// change. Before the fix, Close left the ID registered and the second Start
// failed with plugins.ErrExists ("plugin already registered").
func TestStandardCapabilities_CloseUnregistersLOOP(t *testing.T) {
	t.Parallel()
	registered := map[string]bool{}
	pluginRegistrar := plugins.NewRegistrarConfig(loop.GRPCOpts{},
		func(id string) (*plugins.RegisteredLoop, error) {
			if registered[id] {
				return nil, plugins.ErrExists
			}
			registered[id] = true
			return &plugins.RegisteredLoop{}, nil
		},
		func(id string) { delete(registered, id) },
	)
	lggr := logger.TestLogger(t).Named("consensus@1.0.0-alpha")

	newStd := func() *StandardCapabilities {
		std := NewStandardCapabilities(lggr, "not/found/path/to/binary", "{}", pluginRegistrar, &staticCapDonIDResolver{}, core.StandardCapabilitiesDependencies{})
		std.startTimeout = time.Second
		return std
	}

	first := newStd()
	require.NoError(t, first.Start(t.Context()))
	require.True(t, registered[lggr.Name()])
	require.NoError(t, first.Close())
	require.Empty(t, registered, "Close must unregister the LOOP")

	second := newStd()
	require.NoError(t, second.Start(t.Context()), "restart with the same LOOP ID must succeed")
	require.NoError(t, second.Close())
	require.Empty(t, registered)
}

// A registry entry that outlives its plugin blocks the registration of a
// replacement, so Close must remove what the plugin added while the plugin is
// still up.
func TestStandardCapabilities_CloseRemovesCapabilitiesFromRegistry(t *testing.T) {
	t.Parallel()
	const capabilityID = "evm:ChainSelector:16015286601757825753@1.0.0"
	newInstance := func() capabilities.ExecutableCapability {
		return readyCapability{CapabilityInfo: capabilities.MustNewCapabilityInfo(capabilityID, capabilities.CapabilityTypeAction, "test")}
	}

	newStarted := func(t *testing.T, reg core.CapabilitiesRegistry) *StandardCapabilities {
		t.Helper()
		pluginRegistrar := plugins.NewRegistrarConfig(loop.GRPCOpts{},
			func(string) (*plugins.RegisteredLoop, error) { return &plugins.RegisteredLoop{}, nil },
			func(string) {},
		)
		std := NewStandardCapabilities(logger.TestLogger(t), "not/found/path/to/binary", "{}", pluginRegistrar,
			&staticCapDonIDResolver{}, core.StandardCapabilitiesDependencies{CapabilityRegistry: reg})
		std.startTimeout = time.Second
		require.NoError(t, std.Start(t.Context()))
		return std
	}
	// pluginState is the state of the plugin supervisor. These tests use the real one.
	pluginState := func(std *StandardCapabilities) string {
		return std.capabilitiesLoop.(standardCapabilitiesLoop).State()
	}
	// pluginAdds adds a capability the way the plugin does: through the registry it is
	// given in Initialise. The binary does not exist, so no plugin runs in these tests.
	pluginRegistry := func(std *StandardCapabilities) core.CapabilitiesRegistry {
		return std.initialiseDependencies(0).CapabilityRegistry
	}

	t.Run("before the plugin is stopped", func(t *testing.T) {
		t.Parallel()
		reg := mocks.NewCapabilitiesRegistry(t)
		std := newStarted(t, reg)
		reg.EXPECT().Add(mock.Anything, mock.Anything).Return(nil).Once()
		require.NoError(t, pluginRegistry(std).Add(t.Context(), newInstance()))

		var pluginStateAtRemove string
		reg.EXPECT().Get(mock.Anything, registryProbeID).Return(nil, nil).Once()
		reg.EXPECT().Remove(mock.Anything, capabilityID).RunAndReturn(func(context.Context, string) error {
			pluginStateAtRemove = pluginState(std)
			return nil
		}).Once()

		require.NoError(t, std.Close())
		require.Equal(t, "Started", pluginStateAtRemove)
		require.Equal(t, "Stopped", pluginState(std))
	})

	// The registry the node uses does not replace an entry that is still live, so
	// without the removal the next instance of the capability cannot be added.
	t.Run("a new instance can be added to the registry after Close", func(t *testing.T) {
		t.Parallel()
		reg := registry.NewRegistry(logger.TestLogger(t))
		std := newStarted(t, reg)
		require.NoError(t, pluginRegistry(std).Add(t.Context(), newInstance()))
		require.ErrorIs(t, reg.Add(t.Context(), newInstance()), registry.ErrCapabilityAlreadyExists)

		require.NoError(t, std.Close())

		require.NoError(t, reg.Add(t.Context(), newInstance()))
	})

	// In the next two cases the mock fails the test if Close sends a Get or a Remove.
	t.Run("not what the registry refused to add", func(t *testing.T) {
		t.Parallel()
		reg := mocks.NewCapabilitiesRegistry(t)
		std := newStarted(t, reg)
		refused := errors.New("refused")
		reg.EXPECT().Add(mock.Anything, mock.Anything).Return(refused).Once()
		require.ErrorIs(t, pluginRegistry(std).Add(t.Context(), newInstance()), refused)

		require.NoError(t, std.Close())
	})

	t.Run("not what the plugin removed itself", func(t *testing.T) {
		t.Parallel()
		reg := mocks.NewCapabilitiesRegistry(t)
		std := newStarted(t, reg)
		reg.EXPECT().Add(mock.Anything, mock.Anything).Return(nil).Once()
		require.NoError(t, pluginRegistry(std).Add(t.Context(), newInstance()))
		reg.EXPECT().Remove(mock.Anything, capabilityID).Return(nil).Once()
		require.NoError(t, pluginRegistry(std).Remove(t.Context(), capabilityID))

		require.NoError(t, std.Close())
	})

	t.Run("a capability that is not in the registry does not fail Close", func(t *testing.T) {
		t.Parallel()
		reg := mocks.NewCapabilitiesRegistry(t)
		std := newStarted(t, reg)
		reg.EXPECT().Add(mock.Anything, mock.Anything).Return(nil).Once()
		require.NoError(t, pluginRegistry(std).Add(t.Context(), newInstance()))

		notFound := errors.New("capability not found")
		reg.EXPECT().Get(mock.Anything, registryProbeID).Return(nil, notFound).Once()
		reg.EXPECT().Remove(mock.Anything, capabilityID).Return(notFound).Once()

		require.NoError(t, std.Close())
		require.Equal(t, "Stopped", pluginState(std))
	})

	// A registry that does not observe a context cannot abandon a Remove that waits
	// for a lock, and a Remove that completes after Close could remove the
	// replacement. So when the registry does not answer, Close must go on without a
	// Remove.
	t.Run("a registry that does not answer does not block Close and gets no Remove", func(t *testing.T) {
		t.Parallel()
		reg := mocks.NewCapabilitiesRegistry(t)
		std := newStarted(t, reg)
		std.registryRemoveTimeout = 10 * time.Millisecond
		reg.EXPECT().Add(mock.Anything, mock.Anything).Return(nil).Once()
		require.NoError(t, pluginRegistry(std).Add(t.Context(), newInstance()))

		unblock := make(chan struct{})
		t.Cleanup(func() { close(unblock) })
		reg.EXPECT().Get(mock.Anything, registryProbeID).RunAndReturn(func(context.Context, string) (capabilities.BaseCapability, error) {
			<-unblock
			return nil, nil
		}).Once()

		closeErr := make(chan error, 1)
		go func() { closeErr <- std.Close() }()
		select {
		case err := <-closeErr:
			require.NoError(t, err)
		case <-time.After(tests.WaitTimeout(t)):
			require.FailNow(t, "Close waited for the registry")
		}
		require.Equal(t, "Stopped", pluginState(std))
	})

	t.Run("no registry", func(t *testing.T) {
		t.Parallel()
		std := newStarted(t, nil)
		require.Nil(t, pluginRegistry(std))
		require.NoError(t, std.Close())
	})
}

// readyCapability is a capability whose connection is up, as it is for a
// running plugin.
type readyCapability struct {
	capabilities.CapabilityInfo
	capabilities.Executable
}

func (readyCapability) GetState() connectivity.State { return connectivity.Ready }

func TestStandardCapabilityStart(t *testing.T) {
	if testing.Short() {
		t.Skip("too slow for testing.Short")
	}

	t.Run("NOK-not_found_binary_does_not_block", func(t *testing.T) {
		ctx := t.Context()
		lggr := logger.TestLogger(t)

		pluginRegistrar := plugins.NewRegistrarConfig(loop.GRPCOpts{}, func(name string) (*plugins.RegisteredLoop, error) { return &plugins.RegisteredLoop{}, nil }, func(loopId string) {})
		registry := mocks.NewCapabilitiesRegistry(t)

		spec := &job.StandardCapabilitiesSpec{
			Command: "not/found/path/to/binary",
			OracleFactory: job.OracleFactoryConfig{
				Enabled: true,
				BootstrapPeers: []string{
					"12D3KooWEBVwbfdhKnicois7FTYVsBFGFcoMhMCKXQC57BQyZMhz@localhost:6690",
				},
				OCRContractAddress: "0x2279B7A0a67DB372996a5FaB50D91eAA73d2eBe6",
				ChainID:            "31337",
			}}

		dependencies := core.StandardCapabilitiesDependencies{
			Config:             spec.Config,
			TelemetryService:   &telemetryServiceMock{},
			Store:              &kvstoreMock{},
			CapabilityRegistry: registry,
			ErrorLog:           &errorLogMock{},
			PipelineRunner:     &pipelineRunnerServiceMock{},
			RelayerSet:         &relayerSetMock{},
			OracleFactory:      &oracleFactoryMock{},
			GatewayConnector:   &gatewayConnectorMock{},
			P2PKeystore:        &keystoreMock{},
		}
		standardCapability := NewStandardCapabilities(lggr, spec.Command, spec.Config, pluginRegistrar, &staticCapDonIDResolver{}, dependencies)
		standardCapability.startTimeout = 1 * time.Second
		err := standardCapability.Start(ctx)
		require.NoError(t, err)

		require.ErrorContains(t, standardCapability.Await(ctx), "plugin process is not up", "the first start attempt must fail without the binary")
		// Stop the plugin supervisor. It logs each time it tries to launch the plugin again,
		// and a log after the test has ended fails the whole package.
		require.NoError(t, standardCapability.Close())
	})
}

// A failed Initialise can leave services running in the plugin process, so every
// retry after it must run on a new process, with the capability DON ID resolved again.
func TestStandardCapabilities_RetriesFailedStartOnNewPluginProcess(t *testing.T) {
	t.Parallel()
	errNotReady := errors.New("registry not ready")

	failing := fakePluginLoop{initialiseErr: errNotReady}
	wantEvents := []string{
		"loop1 start", "loop1 initialise donID=1", "loop1 close",
		"loop2 start", "loop2 initialise donID=2", "loop2 close",
		"loop3 start", "loop3 initialise donID=3", "loop3 infos",
	}
	loops := &fakePluginLoops{behaviours: []fakePluginLoop{failing, failing, {}}}
	resolver := &gatedCapDonIDResolver{donIDs: make(chan uint32)}
	std := newStandardCapabilitiesWithFakeLoops(t, loops, resolver)

	require.NoError(t, std.Start(t.Context()))
	require.ErrorIs(t, std.Ready(), ErrServiceNotReady)

	resolver.release(t, 1)
	require.ErrorIs(t, std.Await(t.Context()), errNotReady)
	require.ErrorIs(t, std.Ready(), errNotReady, "the service must be unhealthy while the start is retried")

	resolver.release(t, 2)
	resolver.release(t, 3)
	waitForStartToFinish(t, std)

	require.NoError(t, std.Ready(), "the service must turn healthy when a retried start succeeds")
	require.Equal(t, wantEvents, loops.recorded())

	require.NoError(t, std.Close())
	require.Equal(t, slices.Concat(wantEvents, []string{"loop3 close"}), loops.recorded())
}

// After a good Initialise the capability is started and can be in use. The infos are
// only logged, so a failure to get them must not stop the plugin process.
func TestStandardCapabilities_KeepsThePluginProcessWhenInfosFails(t *testing.T) {
	t.Parallel()
	loops := &fakePluginLoops{behaviours: []fakePluginLoop{{infosErr: errors.New("infos failed")}}}
	std := newStandardCapabilitiesWithFakeLoops(t, loops, &staticCapDonIDResolver{})

	require.NoError(t, std.Start(t.Context()))
	waitForStartToFinish(t, std)
	require.NoError(t, std.Ready())

	wantEvents := []string{"loop1 start", "loop1 initialise donID=0", "loop1 infos"}
	require.Equal(t, wantEvents, loops.recorded())

	require.NoError(t, std.Close())
	require.Equal(t, slices.Concat(wantEvents, []string{"loop1 close"}), loops.recorded())
}

// A plugin whose start fails after it has added its capability leaves a registry entry.
// The entry must be removed before the process is replaced: the registry does not
// replace an entry that is live, so the next process could not add its capability.
func TestStandardCapabilities_RemovesCapabilitiesBeforeItReplacesThePluginProcess(t *testing.T) {
	t.Parallel()
	const capabilityID = "evm:ChainSelector:16015286601757825753@1.0.0"
	added := readyCapability{CapabilityInfo: capabilities.MustNewCapabilityInfo(capabilityID, capabilities.CapabilityTypeAction, "test")}
	loops := &fakePluginLoops{behaviours: []fakePluginLoop{
		{adds: added, initialiseErr: errors.New("failed after the capability was added")},
		{adds: added},
	}}
	reg := &recordingRegistry{CapabilitiesRegistry: registry.NewRegistry(logger.TestLogger(t)), loops: loops}
	std := newStandardCapabilitiesWithFakeLoopsAndRegistry(t, loops, &staticCapDonIDResolver{}, reg)

	require.NoError(t, std.Start(t.Context()))
	waitForStartToFinish(t, std)
	require.NoError(t, std.Ready())

	wantEvents := []string{
		"loop1 start", "loop1 initialise donID=0", "registry add err=false",
		"registry remove err=false", "loop1 close",
		"loop2 start", "loop2 initialise donID=0", "registry add err=false", "loop2 infos",
	}
	require.Equal(t, wantEvents, loops.recorded())

	require.NoError(t, std.Close())
	require.Equal(t, slices.Concat(wantEvents, []string{"registry remove err=false", "loop2 close"}), loops.recorded())
}

// The plugin process of a failed start can add its capability again while it is being
// stopped. That Add must be refused: the entry would outlive the process, and the
// registry would refuse the capability of the next process.
func TestStandardCapabilities_RefusesAnAddWhileThePluginProcessOfAFailedStartIsStopped(t *testing.T) {
	t.Parallel()
	added := readyCapability{CapabilityInfo: capabilities.MustNewCapabilityInfo("evm:ChainSelector:16015286601757825753@1.0.0", capabilities.CapabilityTypeAction, "test")}
	addInClose := make(chan error, 1)
	loops := &fakePluginLoops{behaviours: []fakePluginLoop{
		{adds: added, initialiseErr: errors.New("failed after the capability was added"), addsAgainInClose: true, addInClose: addInClose},
		{adds: added},
	}}
	reg := &recordingRegistry{CapabilitiesRegistry: registry.NewRegistry(logger.TestLogger(t)), loops: loops}
	std := newStandardCapabilitiesWithFakeLoopsAndRegistry(t, loops, &staticCapDonIDResolver{}, reg)

	require.NoError(t, std.Start(t.Context()))
	waitForStartToFinish(t, std)
	require.NoError(t, std.Ready())

	require.ErrorIs(t, <-addInClose, errPluginIsStopped)
	// The refused Add did not reach the registry, and the next process added its own.
	require.Equal(t, []string{
		"loop1 start", "loop1 initialise donID=0", "registry add err=false",
		"registry remove err=false", "loop1 close",
		"loop2 start", "loop2 initialise donID=0", "registry add err=false", "loop2 infos",
	}, loops.recorded())

	require.NoError(t, std.Close())
}

// The registry entry of a failed start is removed before the wait for the next attempt,
// so that nothing on the node uses the capability of a plugin whose start failed.
func TestStandardCapabilities_RemovesCapabilitiesOfAFailedStartBeforeTheRetryDelay(t *testing.T) {
	t.Parallel()
	added := readyCapability{CapabilityInfo: capabilities.MustNewCapabilityInfo("evm:ChainSelector:16015286601757825753@1.0.0", capabilities.CapabilityTypeAction, "test")}
	loops := &fakePluginLoops{behaviours: []fakePluginLoop{{adds: added, initialiseErr: errors.New("failed after the capability was added")}}}
	reg := &recordingRegistry{CapabilitiesRegistry: registry.NewRegistry(logger.TestLogger(t)), loops: loops}
	std := newStandardCapabilitiesWithFakeLoopsAndRegistry(t, loops, &staticCapDonIDResolver{}, reg)
	std.startRetryMinDelay = time.Hour
	std.startRetryMaxDelay = time.Hour

	require.NoError(t, std.Start(t.Context()))
	waitForEvent(t, loops, "registry remove err=false")
	require.Equal(t, []string{"loop1 start", "loop1 initialise donID=0", "registry add err=false", "registry remove err=false"}, loops.recorded())

	require.NoError(t, std.Close())
}

func TestStandardCapabilities_CloseStopsRetryingTheStart(t *testing.T) {
	t.Parallel()
	loops := &fakePluginLoops{behaviours: []fakePluginLoop{{initialiseErr: errors.New("database timeout")}}}
	std := newStandardCapabilitiesWithFakeLoops(t, loops, &staticCapDonIDResolver{})
	std.startRetryMinDelay = time.Hour
	std.startRetryMaxDelay = time.Hour

	require.NoError(t, std.Start(t.Context()))
	require.Error(t, std.Await(t.Context()))

	closeErr := make(chan error, 1)
	go func() { closeErr <- std.Close() }()
	select {
	case err := <-closeErr:
		require.NoError(t, err)
	case <-time.After(tests.WaitTimeout(t)):
		require.FailNow(t, "Close did not interrupt the wait before the next start attempt")
	}

	require.Equal(t, []string{"loop1 start", "loop1 initialise donID=0", "loop1 close"}, loops.recorded())
}

// After a retried start, the health of the job is the answer of the plugin process
// that the good start ran on.
func TestStandardCapabilities_HealthFollowsThePluginProcessOfTheGoodStart(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var pluginErr error
	ready := func() error {
		mu.Lock()
		defer mu.Unlock()
		return pluginErr
	}
	loops := &fakePluginLoops{behaviours: []fakePluginLoop{
		{initialiseErr: errors.New("database timeout")},
		{ready: ready},
	}}
	std := newStandardCapabilitiesWithFakeLoops(t, loops, &staticCapDonIDResolver{})

	require.NoError(t, std.Start(t.Context()))
	waitForStartToFinish(t, std)
	require.NoError(t, std.HealthReport()[std.Name()])

	mu.Lock()
	pluginErr = errors.New("connection refused")
	mu.Unlock()
	require.ErrorContains(t, std.HealthReport()[std.Name()], "plugin does not answer: connection refused")

	require.NoError(t, std.Close())
}

// Every failed start attempt is counted, with the capability and the plugin binary.
func TestStandardCapabilities_CountsFailedStartAttempts(t *testing.T) {
	t.Parallel()
	failing := fakePluginLoop{initialiseErr: errors.New("database timeout")}
	loops := &fakePluginLoops{behaviours: []fakePluginLoop{failing, failing, {}}}
	std := newStandardCapabilitiesWithFakeLoops(t, loops, &staticCapDonIDResolver{})
	startFailures := countStartFailures(t, std)

	require.NoError(t, std.Start(t.Context()))
	waitForStartToFinish(t, std)

	require.Equal(t, map[attribute.Set]int64{
		attribute.NewSet(attribute.String("capability_id", std.capabilityID), attribute.String("command", "binary")): 2,
	}, startFailures())
	require.NoError(t, std.Close())
}

// Close ends an attempt that waits in the plugin. That attempt is not a failed start, and
// Close returns only after the start goroutine has ended.
func TestStandardCapabilities_CloseCancelsAStartAttemptInFlight(t *testing.T) {
	t.Parallel()
	loops := &fakePluginLoops{behaviours: []fakePluginLoop{{blocksInitialise: true}}}
	std := newStandardCapabilitiesWithFakeLoops(t, loops, &staticCapDonIDResolver{})
	startFailures := countStartFailures(t, std)

	require.NoError(t, std.Start(t.Context()))
	waitForEvent(t, loops, "loop1 initialise donID=0")

	closeErr := make(chan error, 1)
	go func() { closeErr <- std.Close() }()
	select {
	case err := <-closeErr:
		require.NoError(t, err)
	case <-time.After(tests.WaitTimeout(t)):
		require.FailNow(t, "Close did not end the start attempt in flight")
	}

	select {
	case <-std.readyChan:
	default:
		require.FailNow(t, "Close returned before the start goroutine ended")
	}
	require.Empty(t, startFailures())
	require.Equal(t, []string{"loop1 start", "loop1 initialise donID=0", "loop1 close"}, loops.recorded())
}

// Close can arrive while the failed plugin process is stopped. No new process may be
// launched after it: Close would have to wait for that process.
func TestStandardCapabilities_CloseWhileThePluginProcessIsReplacedLaunchesNoProcess(t *testing.T) {
	t.Parallel()
	// A check that reads the context of the start goroutine is wrong only when that
	// context is cancelled late, so the case runs many times.
	for range 1500 {
		closeWhileThePluginProcessIsReplaced(t)
	}
}

func closeWhileThePluginProcessIsReplaced(t *testing.T) {
	t.Helper()
	stopped := make(chan struct{})
	loops := &fakePluginLoops{behaviours: []fakePluginLoop{
		{initialiseErr: errors.New("database timeout"), closeGate: stopped},
		{},
	}}
	std := newStandardCapabilitiesWithFakeLoops(t, loops, &staticCapDonIDResolver{})
	std.log = logger.NullLogger // the case runs many times

	require.NoError(t, std.Start(t.Context()))
	waitForEvent(t, loops, "loop1 close")

	closeErr := make(chan error, 1)
	go func() { closeErr <- std.Close() }()
	tests.RequireSignal(t, std.stopChan, "Close did not signal the stop")
	close(stopped)
	select {
	case err := <-closeErr:
		require.NoError(t, err)
	case <-time.After(tests.WaitTimeout(t)):
		require.FailNow(t, "Close did not return")
	}

	require.Equal(t, []string{"loop1 start", "loop1 initialise donID=0", "loop1 close"}, loops.recorded())
}

// A plugin process that cannot be launched is not kept: the next attempt launches a new one.
func TestStandardCapabilities_DoesNotKeepAPluginProcessThatFailedToLaunch(t *testing.T) {
	t.Parallel()
	loops := &fakePluginLoops{behaviours: []fakePluginLoop{
		{initialiseErr: errors.New("database timeout")},
		{startErr: errors.New("exec failed")},
		{},
	}}
	std := newStandardCapabilitiesWithFakeLoops(t, loops, &staticCapDonIDResolver{})

	require.NoError(t, std.Start(t.Context()))
	waitForStartToFinish(t, std)
	require.NoError(t, std.Ready())

	wantEvents := []string{
		"loop1 start", "loop1 initialise donID=0", "loop1 close",
		"loop2 start",
		"loop3 start", "loop3 initialise donID=0", "loop3 infos",
	}
	require.Equal(t, wantEvents, loops.recorded())

	require.NoError(t, std.Close())
	require.Equal(t, slices.Concat(wantEvents, []string{"loop3 close"}), loops.recorded())
}

// The delays that the retry loop uses: 5 s first, twice as long each time up to 1 min,
// and each one spread by the jitter, also the first one and the ones at the maximum.
func TestStandardCapabilities_RetryDelays(t *testing.T) {
	t.Parallel()
	std := NewStandardCapabilities(logger.TestLogger(t), "binary", "{}", nil, &staticCapDonIDResolver{}, core.StandardCapabilitiesDependencies{})

	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, time.Minute, time.Minute}
	seen := make([]map[time.Duration]struct{}, len(want))
	for i := range seen {
		seen[i] = map[time.Duration]struct{}{}
	}
	for range 50 {
		next := std.retryDelays()
		for i, base := range want {
			got := next()
			require.InDelta(t, float64(base), float64(got), 0.2*float64(base), "delay %d", i+1)
			seen[i][got] = struct{}{}
		}
	}
	for i, values := range seen {
		require.Greater(t, len(values), 10, "delay %d must be spread", i+1)
	}
}

// The retry removes what the failed plugin added, and waits for the registry to do so.
// Close ends that wait: only the removal in Close itself waits for the registry.
func TestStandardCapabilities_CloseEndsTheWaitOfTheRetryForTheRegistry(t *testing.T) {
	t.Parallel()
	added := readyCapability{CapabilityInfo: capabilities.MustNewCapabilityInfo(testCapabilityID, capabilities.CapabilityTypeAction, "test")}
	loops := &fakePluginLoops{behaviours: []fakePluginLoop{{adds: added, initialiseErr: errors.New("failed after the capability was added")}}}
	reg := newGatedRegistry()
	std := newStandardCapabilitiesWithFakeLoopsAndRegistry(t, loops, &staticCapDonIDResolver{}, reg)
	std.registryRemoveTimeout = time.Hour

	require.NoError(t, std.Start(t.Context()))
	require.Error(t, std.Await(t.Context()))

	closeErr := make(chan error, 1)
	go func() { closeErr <- std.Close() }()
	waitForStartToFinish(t, std)

	reg.open()
	select {
	case err := <-closeErr:
		require.NoError(t, err)
	case <-time.After(tests.WaitTimeout(t)):
		require.FailNow(t, "Close did not return after the registry answered")
	}
	require.Equal(t, []string{"loop1 start", "loop1 initialise donID=0", "loop1 close"}, loops.recorded())
	require.Equal(t, []string{testCapabilityID}, reg.removed())
}

// When the job is closed during the removal that comes before the process is stopped, the
// process is left for Close. Close removes the entry first, and then stops the process.
func TestStandardCapabilities_CloseDuringTheRemovalBeforeTheProcessIsStopped(t *testing.T) {
	t.Parallel()
	added := readyCapability{CapabilityInfo: capabilities.MustNewCapabilityInfo(testCapabilityID, capabilities.CapabilityTypeAction, "test")}
	loops := &fakePluginLoops{behaviours: []fakePluginLoop{{adds: added, initialiseErr: errors.New("failed after the capability was added")}}}
	gated := newGatedRegistry()
	gated.open()
	// The removal before the retry delay fails, and from then on the registry does not
	// answer. So the next removal, in closePluginLoop, waits.
	var failed atomic.Bool
	gated.onRemove = func(string) error {
		if failed.CompareAndSwap(false, true) {
			gated.shut()
			return errors.New("remove failed")
		}
		return nil
	}
	std := newStandardCapabilitiesWithFakeLoopsAndRegistry(t, loops, &staticCapDonIDResolver{}, &recordingRegistry{CapabilitiesRegistry: gated, loops: loops})
	std.registryRemoveTimeout = time.Hour

	require.NoError(t, std.Start(t.Context()))
	require.Eventually(t, func() bool { return gated.reads.Load() == 2 }, tests.WaitTimeout(t), time.Millisecond)

	closeErr := make(chan error, 1)
	go func() { closeErr <- std.Close() }()
	waitForStartToFinish(t, std)
	wantEvents := []string{"loop1 start", "loop1 initialise donID=0", "registry add err=false", "registry remove err=true"}
	require.Equal(t, wantEvents, loops.recorded(), "the process must not be stopped before the removal")

	gated.open()
	select {
	case err := <-closeErr:
		require.NoError(t, err)
	case <-time.After(tests.WaitTimeout(t)):
		require.FailNow(t, "Close did not return after the registry answered")
	}
	require.Equal(t, slices.Concat(wantEvents, []string{"registry remove err=false", "loop1 close"}), loops.recorded())
}

// Each call reads the registry again: an answer from before says nothing about now.
func TestRegisteredCapabilities_AnswersReadsTheRegistryEachTime(t *testing.T) {
	t.Parallel()
	reg := newGatedRegistry()
	reg.open()
	registered := trackRegisteredCapabilities(reg)

	require.True(t, registered.answers(tests.WaitTimeout(t), nil))
	require.True(t, registered.answers(tests.WaitTimeout(t), nil))
	require.EqualValues(t, 2, reg.reads.Load())
}

// A read that waits is used by the next calls, so one goroutine at most waits.
func TestRegisteredCapabilities_AnswersSharesAReadThatWaits(t *testing.T) {
	t.Parallel()
	reg := newGatedRegistry()
	registered := trackRegisteredCapabilities(reg)

	require.False(t, registered.answers(time.Millisecond, nil))
	require.False(t, registered.answers(time.Millisecond, nil))
	reg.open()
	require.True(t, registered.answers(tests.WaitTimeout(t), nil))
	require.EqualValues(t, 1, reg.reads.Load())
}

// A closed stop channel ends the wait for the registry, and nothing is removed then.
func TestRegisteredCapabilities_RemoveAllEndsOnStop(t *testing.T) {
	t.Parallel()
	reg := newGatedRegistry()
	t.Cleanup(reg.open)
	registered := trackRegisteredCapabilities(reg)
	registered.ids[testCapabilityID] = struct{}{}
	stop := make(chan struct{})

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		registered.removeAll(logger.TestLogger(t), time.Hour, stop)
	}()
	close(stop)
	tests.RequireSignal(t, returned, "removeAll waited for the registry after the stop")
	require.Empty(t, reg.removed())
}

// Without a timeout the default applies: the removal waits for the registry.
func TestRegisteredCapabilities_RemoveAllDefaultTimeout(t *testing.T) {
	t.Parallel()
	reg := newGatedRegistry()
	registered := trackRegisteredCapabilities(reg)
	registered.ids[testCapabilityID] = struct{}{}

	returned := make(chan struct{})
	go func() {
		defer close(returned)
		registered.removeAll(logger.TestLogger(t), 0, nil)
	}()
	select {
	case <-returned:
		require.FailNow(t, "removeAll did not wait for the registry")
	case <-time.After(50 * time.Millisecond):
	}
	reg.open()
	tests.RequireSignal(t, returned, "removeAll did not return after the registry answered")
	require.Equal(t, []string{testCapabilityID}, reg.removed())
}

// A Remove that fails does not stop the removal of the others, and its capability stays
// recorded for the next removal.
func TestRegisteredCapabilities_RemoveAllGoesOnAfterAFailedRemove(t *testing.T) {
	t.Parallel()
	reg := newGatedRegistry()
	reg.open()
	reg.onRemove = func(id string) error {
		if id == "action-a@1.0.0" {
			return errors.New("remove failed")
		}
		return nil
	}
	registered := trackRegisteredCapabilities(reg)
	for _, id := range []string{"action-a@1.0.0", "action-b@1.0.0"} {
		require.NoError(t, registered.Add(t.Context(), readyCapability{CapabilityInfo: capabilities.MustNewCapabilityInfo(id, capabilities.CapabilityTypeAction, "test")}))
	}

	registered.removeAll(logger.TestLogger(t), tests.WaitTimeout(t), nil)

	require.Equal(t, []string{"action-a@1.0.0", "action-b@1.0.0"}, reg.removed())
	require.Equal(t, map[string]struct{}{"action-a@1.0.0": {}}, registered.ids)
}

// Close ends an attempt that waits for the capability DON ID. No plugin call is made and
// no failed start is counted.
func TestStandardCapabilities_CloseWhileTheCapabilityDonIDIsResolved(t *testing.T) {
	t.Parallel()
	loops := &fakePluginLoops{behaviours: []fakePluginLoop{{}}}
	std := newStandardCapabilitiesWithFakeLoops(t, loops, &gatedCapDonIDResolver{donIDs: make(chan uint32)})
	startFailures := countStartFailures(t, std)

	require.NoError(t, std.Start(t.Context()))
	closeErr := make(chan error, 1)
	go func() { closeErr <- std.Close() }()
	select {
	case err := <-closeErr:
		require.NoError(t, err)
	case <-time.After(tests.WaitTimeout(t)):
		require.FailNow(t, "Close did not end the wait for the capability DON ID")
	}
	require.Empty(t, startFailures())
	require.Equal(t, []string{"loop1 start", "loop1 close"}, loops.recorded())
}

// gatedRegistry does not answer a read while it is shut, as a registry that is locked by a
// call into a plugin. It starts shut.
type gatedRegistry struct {
	core.CapabilitiesRegistry
	// onRemove, when set, is called before each Remove. The Remove fails with its error.
	onRemove func(id string) error
	reads    atomic.Int32

	mu        sync.Mutex
	gate      chan struct{}
	removeIDs []string
}

// newGatedRegistry has no logger of the test: a read that the test does not wait for can
// return, and log, after the test has ended.
func newGatedRegistry() *gatedRegistry {
	return &gatedRegistry{CapabilitiesRegistry: registry.NewRegistry(logger.NullLogger), gate: make(chan struct{})}
}

func (r *gatedRegistry) open() {
	r.mu.Lock()
	defer r.mu.Unlock()
	select {
	case <-r.gate:
	default:
		close(r.gate)
	}
}

func (r *gatedRegistry) shut() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gate = make(chan struct{})
}

// removed returns the IDs of the Remove calls, in order.
func (r *gatedRegistry) removed() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.removeIDs)
}

func (r *gatedRegistry) Get(ctx context.Context, id string) (capabilities.BaseCapability, error) {
	r.reads.Add(1)
	r.mu.Lock()
	gate := r.gate
	r.mu.Unlock()
	<-gate
	return r.CapabilitiesRegistry.Get(ctx, id)
}

func (r *gatedRegistry) Remove(ctx context.Context, id string) error {
	r.mu.Lock()
	r.removeIDs = append(r.removeIDs, id)
	r.mu.Unlock()
	if r.onRemove != nil {
		if err := r.onRemove(id); err != nil {
			return err
		}
	}
	return r.CapabilitiesRegistry.Remove(ctx, id)
}

// countStartFailures gives std a counter that the test can read, and returns the read.
func countStartFailures(t *testing.T, std *StandardCapabilities) func() map[attribute.Set]int64 {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	counter, err := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test").
		Int64Counter("platform_standard_capability_start_failures_total")
	require.NoError(t, err)
	std.startFailures = counter
	return func() map[attribute.Set]int64 {
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(t.Context(), &rm))
		counts := map[attribute.Set]int64{}
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				sum, ok := m.Data.(metricdata.Sum[int64])
				require.True(t, ok)
				for _, dp := range sum.DataPoints {
					counts[dp.Attributes] = dp.Value
				}
			}
		}
		return counts
	}
}

func waitForEvent(t *testing.T, loops *fakePluginLoops, event string) {
	t.Helper()
	require.Eventually(t, func() bool { return slices.Contains(loops.recorded(), event) },
		tests.WaitTimeout(t), time.Millisecond, "no event %q", event)
}

func newStandardCapabilitiesWithFakeLoops(t *testing.T, loops *fakePluginLoops, resolver CapDonIDResolver) *StandardCapabilities {
	t.Helper()
	return newStandardCapabilitiesWithFakeLoopsAndRegistry(t, loops, resolver, nil)
}

func newStandardCapabilitiesWithFakeLoopsAndRegistry(t *testing.T, loops *fakePluginLoops, resolver CapDonIDResolver, reg core.CapabilitiesRegistry) *StandardCapabilities {
	t.Helper()
	registrar := plugins.NewRegistrarConfig(loop.GRPCOpts{},
		func(string) (*plugins.RegisteredLoop, error) { return &plugins.RegisteredLoop{}, nil },
		func(string) {},
	)
	std := NewStandardCapabilities(logger.TestLogger(t), "not/found/path/to/binary", "{}", registrar, resolver,
		core.StandardCapabilitiesDependencies{CapabilityRegistry: reg})
	std.newPluginLoop = loops.launch
	std.startRetryMinDelay = time.Millisecond
	std.startRetryMaxDelay = time.Millisecond
	return std
}

func waitForStartToFinish(t *testing.T, std *StandardCapabilities) {
	t.Helper()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		std.wg.Wait()
	}()
	tests.RequireSignal(t, finished, "the start did not finish")
}

// gatedCapDonIDResolver lets a test release one start attempt at a time, with the
// capability DON ID that the attempt resolves.
type gatedCapDonIDResolver struct {
	donIDs chan uint32
}

func (r *gatedCapDonIDResolver) awaitCapDonID(ctx context.Context) (uint32, error) {
	select {
	case donID := <-r.donIDs:
		return donID, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (r *gatedCapDonIDResolver) release(t *testing.T, donID uint32) {
	t.Helper()
	select {
	case r.donIDs <- donID:
	case <-time.After(tests.WaitTimeout(t)):
		require.FailNow(t, "no start attempt asked for the capability DON ID")
	}
}

// fakePluginLoops launches one fakePluginLoop for each plugin process the service
// starts, and records in order what the service does with each of them.
type fakePluginLoops struct {
	// behaviours has one entry for each launch. The last entry repeats.
	behaviours []fakePluginLoop

	mu       sync.Mutex
	launched int
	events   []string
}

func (f *fakePluginLoops) launch() loop.StandardCapabilities {
	f.mu.Lock()
	defer f.mu.Unlock()
	launched := f.behaviours[min(f.launched, len(f.behaviours)-1)]
	f.launched++
	launched.id = f.launched
	launched.loops = f
	return &launched
}

func (f *fakePluginLoops) record(id int, event string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, fmt.Sprintf("loop%d %s", id, event))
}

func (f *fakePluginLoops) recordEvent(event string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, event)
}

func (f *fakePluginLoops) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.events)
}

type fakePluginLoop struct {
	loops *fakePluginLoops
	id    int

	startErr      error
	initialiseErr error
	infosErr      error
	// adds is added to the registry in Initialise, as a plugin does.
	adds capabilities.BaseCapability
	// blocksInitialise makes Initialise wait until its context is done.
	blocksInitialise bool
	// closeGate, when set, makes Close wait until the channel is closed.
	closeGate chan struct{}
	// ready, when set, is the answer of Ready.
	ready func() error
	// addsAgainInClose makes Close add the capability again, as a process does that the
	// plugin supervisor launches again while it is being stopped. The result goes to
	// addInClose.
	addsAgainInClose bool
	addInClose       chan error
	registry         core.CapabilitiesRegistry
}

func (l *fakePluginLoop) Start(context.Context) error {
	l.loops.record(l.id, "start")
	return l.startErr
}

func (l *fakePluginLoop) Close() error {
	l.loops.record(l.id, "close")
	if l.closeGate != nil {
		<-l.closeGate
	}
	if l.addsAgainInClose {
		l.addInClose <- l.registry.Add(context.Background(), l.adds)
	}
	return nil
}

func (l *fakePluginLoop) Ready() error {
	if l.ready != nil {
		return l.ready()
	}
	return nil
}

func (l *fakePluginLoop) Name() string { return fmt.Sprintf("loop%d", l.id) }

func (l *fakePluginLoop) HealthReport() map[string]error {
	return map[string]error{l.Name(): nil}
}

func (l *fakePluginLoop) Initialise(ctx context.Context, dependencies core.StandardCapabilitiesDependencies) error {
	l.loops.record(l.id, fmt.Sprintf("initialise donID=%d", dependencies.CapabilityDonID))
	if l.blocksInitialise {
		<-ctx.Done()
		return ctx.Err()
	}
	l.registry = dependencies.CapabilityRegistry
	if l.adds != nil {
		if err := dependencies.CapabilityRegistry.Add(context.Background(), l.adds); err != nil {
			return err
		}
	}
	return l.initialiseErr
}

func (l *fakePluginLoop) Infos(context.Context) ([]capabilities.CapabilityInfo, error) {
	l.loops.record(l.id, "infos")
	return nil, l.infosErr
}

// recordingRegistry records the Add and Remove calls that reach the registry, in the
// same list as the events of the fake plugin processes.
type recordingRegistry struct {
	core.CapabilitiesRegistry
	loops *fakePluginLoops
}

func (r *recordingRegistry) Add(ctx context.Context, c capabilities.BaseCapability) error {
	err := r.CapabilitiesRegistry.Add(ctx, c)
	r.loops.recordEvent(fmt.Sprintf("registry add err=%v", err != nil))
	return err
}

func (r *recordingRegistry) Remove(ctx context.Context, id string) error {
	err := r.CapabilitiesRegistry.Remove(ctx, id)
	r.loops.recordEvent(fmt.Sprintf("registry remove err=%v", err != nil))
	return err
}

type telemetryServiceMock struct{}

func (t *telemetryServiceMock) Send(ctx context.Context, network string, chainID string, contractID string, telemetryType string, payload []byte) error {
	return nil
}

type kvstoreMock struct{}

func (k *kvstoreMock) Store(ctx context.Context, key string, val []byte) error {
	return nil
}
func (k *kvstoreMock) Get(ctx context.Context, key string) ([]byte, error) {
	return nil, nil
}
func (k *kvstoreMock) PruneExpiredEntries(ctx context.Context, maxAge time.Duration) (int64, error) {
	return 0, nil
}

type keystoreMock struct{ core.UnimplementedKeystore }

func (k *keystoreMock) Accounts(ctx context.Context) (accounts []string, err error) {
	return nil, nil
}
func (k *keystoreMock) Sign(ctx context.Context, account string, data []byte) (signed []byte, err error) {
	return nil, nil
}

type errorLogMock struct{}

func (e *errorLogMock) SaveError(ctx context.Context, msg string) error {
	return nil
}

type relayerSetMock struct{}

func (r *relayerSetMock) Get(ctx context.Context, relayID types.RelayID) (core.Relayer, error) {
	return nil, nil
}
func (r *relayerSetMock) List(ctx context.Context, relayIDs ...types.RelayID) (map[types.RelayID]core.Relayer, error) {
	return nil, nil
}

type pipelineRunnerServiceMock struct{}

func (p *pipelineRunnerServiceMock) ExecuteRun(ctx context.Context, spec string, vars core.Vars, options core.Options) (core.TaskResults, error) {
	return nil, nil
}

type oracleFactoryMock struct{}

func (o *oracleFactoryMock) NewOracle(ctx context.Context, args core.OracleArgs) (core.Oracle, error) {
	return &oracleMock{}, nil
}

type oracleMock struct{}

func (o *oracleMock) Start(ctx context.Context) error {
	return nil
}
func (o *oracleMock) Close(ctx context.Context) error {
	return nil
}

type gatewayConnectorMock struct {
	core.UnimplementedGatewayConnector
}

func (g *gatewayConnectorMock) Start(context.Context) error {
	return nil
}

func (g *gatewayConnectorMock) Close() error {
	return nil
}

func (g *gatewayConnectorMock) AddHandler(ctx context.Context, methods []string, handler core.GatewayConnectorHandler) error {
	return nil
}

func (g *gatewayConnectorMock) RemoveHandler(ctx context.Context, methods []string) error {
	return nil
}

func (g *gatewayConnectorMock) SendToGateway(ctx context.Context, gatewayID string, resp *jsonrpc.Response[json.RawMessage]) error {
	return nil
}

func (g *gatewayConnectorMock) SignMessage(ctx context.Context, msg []byte) ([]byte, error) {
	return nil, nil
}

func (g *gatewayConnectorMock) GatewayIDs(ctx context.Context) ([]string, error) {
	return nil, nil
}

func (g *gatewayConnectorMock) DonID(ctx context.Context) (string, error) {
	return "", nil
}

func (g *gatewayConnectorMock) AwaitConnection(ctx context.Context, gatewayID string) error {
	return nil
}

// TestStandardCapabilities_HealthFollowsPlugin checks that the health of a started
// capability is the answer of its plugin process, and that a failed start is
// reported as before, without a call to the plugin.
func TestStandardCapabilities_HealthFollowsPlugin(t *testing.T) {
	t.Parallel()
	newStd := func(pluginReady func() error) *StandardCapabilities {
		std := NewStandardCapabilities(logger.TestLogger(t), "not/found/path/to/binary", "{}",
			&capturingRegistrar{}, &staticCapDonIDResolver{}, core.StandardCapabilitiesDependencies{})
		std.pluginReady = pluginReady
		return std
	}

	t.Run("healthy while the plugin answers", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, newStd(func() error { return nil }).healthErr(nil))
	})

	t.Run("unhealthy while the plugin does not answer, healthy again after", func(t *testing.T) {
		t.Parallel()
		pluginErr := errors.New("connection refused")
		answer := pluginErr
		std := newStd(func() error { return answer })

		err := std.healthErr(nil)
		require.ErrorIs(t, err, pluginErr)
		require.ErrorContains(t, err, "plugin does not answer")

		answer = nil // the plugin was started again
		require.NoError(t, std.healthErr(nil))
	})

	t.Run("a failed start is reported without a call to the plugin", func(t *testing.T) {
		t.Parallel()
		startErr := errors.New("initialising standard capabilities service: timeout")
		std := newStd(func() error {
			t.Error("the plugin must not be asked when the start failed")
			return nil
		})
		require.Equal(t, startErr, std.healthErr(startErr))
	})

	t.Run("a capability that was never started reports its start state", func(t *testing.T) {
		t.Parallel()
		std := newStd(nil)
		report := std.HealthReport()
		require.Len(t, report, 1, "the health checker keeps one status for each service")
		require.Error(t, report[std.Name()])
	})
}

// A plugin that was relaunched after a crash adds its capability again. When that happens
// while the job is closed, the entry must not stay in the registry after the plugin.
func TestRegisteredCapabilities_NothingIsAddedOnceTheRemovalHasStarted(t *testing.T) {
	t.Parallel()
	const capabilityID = "evm:ChainSelector:16015286601757825753@1.0.0"
	newInstance := func() capabilities.ExecutableCapability {
		return readyCapability{CapabilityInfo: capabilities.MustNewCapabilityInfo(capabilityID, capabilities.CapabilityTypeAction, "test")}
	}

	// In this case the mock fails the test if the registry gets the Add.
	t.Run("an Add after the removal", func(t *testing.T) {
		t.Parallel()
		registered := trackRegisteredCapabilities(mocks.NewCapabilitiesRegistry(t))
		registered.removeAll(logger.TestLogger(t), time.Second, nil)
		require.ErrorIs(t, registered.Add(t.Context(), newInstance()), errPluginIsStopped)
	})

	t.Run("an Add that is in the registry while the removal runs", func(t *testing.T) {
		t.Parallel()
		reg := mocks.NewCapabilitiesRegistry(t)
		registered := trackRegisteredCapabilities(reg)
		inAdd, finishAdd := make(chan struct{}), make(chan struct{})
		reg.EXPECT().Add(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, capabilities.BaseCapability) error {
			close(inAdd)
			<-finishAdd
			return nil
		}).Once()
		reg.EXPECT().Remove(mock.Anything, capabilityID).Return(nil).Once()

		added := make(chan error, 1)
		go func() { added <- registered.Add(t.Context(), newInstance()) }()
		<-inAdd
		registered.removeAll(logger.TestLogger(t), time.Second, nil) // it does not see the capability yet
		close(finishAdd)
		require.ErrorIs(t, <-added, errPluginIsStopped)
	})

	// In this case the mock fails the test if the registry gets an Add.
	t.Run("an Add while the removal is inside a Remove", func(t *testing.T) {
		t.Parallel()
		reg := mocks.NewCapabilitiesRegistry(t)
		registered := trackRegisteredCapabilities(reg)
		reg.EXPECT().Add(mock.Anything, mock.Anything).Return(nil).Once()
		require.NoError(t, registered.Add(t.Context(), newInstance()))

		inRemove, finishRemove := make(chan struct{}), make(chan struct{})
		reg.EXPECT().Get(mock.Anything, registryProbeID).Return(nil, nil).Once()
		reg.EXPECT().Remove(mock.Anything, capabilityID).RunAndReturn(func(context.Context, string) error {
			close(inRemove)
			<-finishRemove
			return nil
		}).Once()

		removed := make(chan struct{})
		go func() {
			defer close(removed)
			registered.removeAll(logger.TestLogger(t), time.Second, nil)
		}()
		<-inRemove
		err := registered.Add(t.Context(), newInstance())
		close(finishRemove)
		<-removed
		require.ErrorIs(t, err, errPluginIsStopped)
	})
}

// Two jobs can have the same capability ID. When the plugin of one is gone, the other can
// take the registry entry. The first job must then leave that entry alone when it is closed.
func TestRegisteredCapabilities_EntryThatAnotherPluginTookIsNotRemoved(t *testing.T) {
	t.Parallel()
	const capabilityID = "evm:ChainSelector:16015286601757825753@1.0.0"
	instance := readyCapability{CapabilityInfo: capabilities.MustNewCapabilityInfo(capabilityID, capabilities.CapabilityTypeAction, "test")}

	reg := mocks.NewCapabilitiesRegistry(t)
	registered := trackRegisteredCapabilities(reg)
	reg.EXPECT().Add(mock.Anything, mock.Anything).Return(nil).Once()
	require.NoError(t, registered.Add(t.Context(), instance))

	// The plugin was relaunched, and the entry now belongs to another plugin that is up.
	taken := fmt.Errorf("%w: id %s found in registry: state READY", registry.ErrCapabilityAlreadyExists, capabilityID)
	reg.EXPECT().Add(mock.Anything, mock.Anything).Return(taken).Once()
	require.ErrorIs(t, registered.Add(t.Context(), instance), registry.ErrCapabilityAlreadyExists)

	// The mock fails the test if the registry gets a Get or a Remove.
	registered.removeAll(logger.TestLogger(t), time.Second, nil)
}
