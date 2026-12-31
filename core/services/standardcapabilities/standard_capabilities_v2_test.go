package standardcapabilities

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	ocrremote "github.com/smartcontractkit/capabilities/libs/capability/ocr/remote"
	ocrcommontypes "github.com/smartcontractkit/libocr/commontypes"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry/remote"
	commonconfig "github.com/smartcontractkit/chainlink-common/pkg/config"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/settings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	settingsremote "github.com/smartcontractkit/chainlink-common/pkg/settings/remote"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocr/capregconfig"
	"github.com/smartcontractkit/chainlink/v2/plugins"
)

func TestStandardCapabilitiesV2_Start(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)
	local := registry.NewRegistry(lggr)
	creSettings := &settings.Atomic{}
	require.NoError(t, creSettings.Store(settings.Snapshot{Settings: `Foo = "initial"`, Hash: "initial"}))

	configDir := t.TempDir()
	var checked bool
	var proxyURL, configFile string
	registrar := &capturingRegistrar{onRegister: func(cfg plugins.CmdConfig) {
		env := envMap(cfg.Env)
		proxyURL = env["CL_CAPABILITIES_PROXY_URL"]
		assert.Equal(t, "7", env["CL_CAPABILITIES_CAPABILITY_DON_ID"])

		require.Len(t, cfg.Args, 3)
		assert.Equal(t, []string{"compat", "--config"}, cfg.Args[:2])
		configFile = cfg.Args[2]
		assert.Equal(t, configDir, filepath.Dir(configFile), "the config file is in the config dir")
		config, err := os.ReadFile(configFile)
		require.NoError(t, err)
		assert.Equal(t, `{"fastestScheduleIntervalSeconds": 1}`, string(config), "the job config is written as it was given")

		t.Run("the process can add a capability to the registry", func(t *testing.T) {
			proxy := remote.NewCapabilitiesRegistryClient(lggr, dial(t, env["CL_CAPABILITIES_PROXY_URL"]), clientTransport(t, lggr))
			id := "cron-trigger@1.0.0"
			require.NoError(t, proxy.Add(t.Context(), &trigger{info: capabilities.CapabilityInfo{ID: id, CapabilityType: capabilities.CapabilityTypeTrigger}}))

			stored, err := local.GetTrigger(t.Context(), id)
			require.NoError(t, err)
			info, err := stored.Info(t.Context())
			require.NoError(t, err)
			assert.Equal(t, id, info.ID)
		})

		// The subtest's context and connection end with it, so the stream does not hold up the
		// server stopping after the launch fails.
		t.Run("the process receives CRE settings", func(t *testing.T) {
			assert.Equal(t, proxyURL, env["CL_SETTINGS_URL"], "settings are served on the registry proxy's server")
			updates, err := settingsremote.NewSettingsClient(lggr, dial(t, env["CL_SETTINGS_URL"])).Subscribe(t.Context())
			require.NoError(t, err)
			requireSnapshot(t, updates, settings.Snapshot{Settings: `Foo = "initial"`, Hash: "initial"})

			next := settings.Snapshot{Settings: `Foo = "next"`, Hash: "next"}
			require.NoError(t, creSettings.Store(next))
			requireSnapshot(t, updates, next)
		})
		checked = true
	}}

	s, err := NewV2(V2Params{
		Log:              lggr,
		Command:          "cronv2",
		App:              "cron",
		ConfigJSON:       `{"fastestScheduleIntervalSeconds": 1}`,
		ConfigDir:        configDir,
		CapDonIDResolver: &staticCapDonIDResolver{donID: 7},
		PluginRegistrar:  registrar,
		Registry:         local,
		CRESettings:      creSettings,
	})
	require.NoError(t, err)
	require.NoError(t, s.Start(t.Context()))
	s.launchWG.Wait()
	require.True(t, checked)
	require.ErrorContains(t, s.HealthReport()[s.Name()], capturingRegistrarErr)

	_, err = (&net.Dialer{}).DialContext(t.Context(), "tcp", proxyURL)
	require.Error(t, err, "a failed launch must stop the server")
	require.NoError(t, s.Close())
	_, err = os.Stat(configFile)
	require.ErrorIs(t, err, os.ErrNotExist, "closing removes the config file")
}

func TestStandardCapabilitiesV2_NoServers(t *testing.T) {
	t.Parallel()
	var env map[string]string
	var args []string
	registrar := &capturingRegistrar{onRegister: func(cfg plugins.CmdConfig) {
		env = envMap(cfg.Env)
		args = cfg.Args
	}}
	s, err := NewV2(V2Params{Log: logger.Test(t), Command: "cronv2", App: "cron", PluginRegistrar: registrar, CapDonIDResolver: &staticCapDonIDResolver{}})
	require.NoError(t, err)
	require.NoError(t, s.Start(t.Context()))
	s.launchWG.Wait()
	require.NoError(t, s.Close())

	assert.NotContains(t, env, "CL_CAPABILITIES_PROXY_URL")
	assert.NotContains(t, env, "CL_SETTINGS_URL")
	assert.NotContains(t, env, "CL_KEYSTORE_URL")
	assert.NotContains(t, env, "CL_OCR_URL")
	assert.NotContains(t, env, "CL_CAPABILITIES_CAPABILITY_DON_ID")
	assert.Equal(t, []string{"compat"}, args, "a process without job config still runs as a LOOP")
}

func TestDelegate_NewServicesV2_ForwardsCRESettings(t *testing.T) {
	t.Parallel()
	creSettings := &settings.Atomic{}
	d := &Delegate{logger: logger.Test(t), creSettings: creSettings}
	svcs, err := d.newServicesV2(t.Context(), logger.Test(t), "cronv2", "cron", "", 7)
	require.NoError(t, err)
	require.Len(t, svcs, 1)
	v2, ok := svcs[0].(*V2)
	require.True(t, ok)
	assert.Same(t, creSettings, v2.creSettings)
}

func requireSnapshot(t *testing.T, updates <-chan settings.Snapshot, want settings.Snapshot) {
	t.Helper()
	select {
	case got := <-updates:
		require.Equal(t, want, got)
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for settings %q", want.Hash)
	}
}

func TestStandardCapabilitiesV2_OCR(t *testing.T) {
	t.Parallel()
	lggr := logger.Test(t)
	var env map[string]string
	var factory ocrtypes.BinaryNetworkEndpointFactory
	registrar := &capturingRegistrar{onRegister: func(cfg plugins.CmdConfig) {
		env = envMap(cfg.Env)
		factory, _ = ocrremote.NewClient(lggr, dial(t, env["CL_OCR_URL"]), env["CL_OCR_PEER_ID"])
	}}

	s, err := NewV2(V2Params{
		Log:              lggr,
		Command:          "consensusv2",
		App:              "consensus",
		CapDonIDResolver: &staticCapDonIDResolver{},
		PluginRegistrar:  registrar,
		OCR: &OCR{
			Network: func(context.Context) (ocrtypes.BinaryNetworkEndpointFactory, ocrtypes.BinaryNetworkEndpoint2Factory, error) {
				return staticOCR{}, nil, nil
			},
			PeerID: "12D3KooWPeer",
			Bootstrappers: []ocrcommontypes.BootstrapperLocator{
				{PeerID: "12D3KooWBoot", Addrs: []string{"127.0.0.1:6690"}},
				{PeerID: "12D3KooWOther", Addrs: []string{"127.0.0.1:6691", "127.0.0.1:6692"}},
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, s.Start(t.Context()))
	s.launchWG.Wait()
	require.NoError(t, s.Close())

	assert.Equal(t, "12D3KooWPeer", env["CL_OCR_PEER_ID"])
	assert.Equal(t, "12D3KooWBoot@127.0.0.1:6690,12D3KooWOther@127.0.0.1:6691/127.0.0.1:6692", env["CL_OCR_BOOTSTRAPPERS"])
	assert.Equal(t, "12D3KooWPeer", factory.PeerID())
}

type staticOCR struct{}

func (staticOCR) PeerID() string { return "12D3KooWPeer" }

func (staticOCR) NewEndpoint(ocrtypes.ConfigDigest, []string, []ocrcommontypes.BootstrapperLocator, int,
	ocrtypes.BinaryNetworkEndpointLimits) (ocrcommontypes.BinaryNetworkEndpoint, error) {
	return nil, nil
}

// chanCapDonIDResolver blocks until a DON ID is sent, so tests control when it resolves.
type chanCapDonIDResolver chan uint32

func (c chanCapDonIDResolver) awaitCapDonID(ctx context.Context) (uint32, error) {
	select {
	case id := <-c:
		return id, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func TestStandardCapabilitiesV2_LaunchWaitsForDonID(t *testing.T) {
	t.Parallel()
	registered := make(chan map[string]string, 1)
	registrar := &capturingRegistrar{onRegister: func(cfg plugins.CmdConfig) { registered <- envMap(cfg.Env) }}
	resolver := make(chanCapDonIDResolver)
	s, err := NewV2(V2Params{
		Log: logger.Test(t), Command: "cronv2", App: "cron", PluginRegistrar: registrar, CapDonIDResolver: resolver,
	})
	require.NoError(t, err)
	require.NoError(t, s.Start(t.Context()))

	select {
	case <-registered:
		t.Fatal("the process must not be launched before the DON ID is resolved")
	case <-time.After(50 * time.Millisecond):
	}

	resolver <- 9
	select {
	case env := <-registered:
		assert.Equal(t, "9", env["CL_CAPABILITIES_CAPABILITY_DON_ID"])
	case <-time.After(5 * time.Second):
		t.Fatal("the process was not launched after the DON ID was resolved")
	}
	require.NoError(t, s.Close())
}

func TestStandardCapabilitiesV2_CloseDuringDonIDResolution(t *testing.T) {
	t.Parallel()
	var launched bool
	registrar := &capturingRegistrar{onRegister: func(plugins.CmdConfig) { launched = true }}
	s, err := NewV2(V2Params{
		Log: logger.Test(t), Command: "cronv2", App: "cron", PluginRegistrar: registrar, CapDonIDResolver: make(chanCapDonIDResolver),
	})
	require.NoError(t, err)
	require.NoError(t, s.Start(t.Context()))

	require.NoError(t, s.Close())
	assert.False(t, launched, "a capability closed while resolving its DON ID must not launch its process")
}

func envMap(env []string) map[string]string {
	m := make(map[string]string, len(env))
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	return m
}

func dial(t *testing.T, target string) *grpc.ClientConn {
	t.Helper()
	require.NotEmpty(t, target)
	conn, err := grpc.NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// clientTransport is the transport of the process side: it publishes the capabilities the
// process adds, for the host to dial.
func clientTransport(t *testing.T, lggr logger.Logger) remote.Transport {
	t.Helper()
	transport, err := remote.NewListenerTransport(remote.ListenerTransportParams{
		Lggr: lggr,
		Listen: func() (net.Listener, error) {
			return listenLocal(t.Context())
		},
		Connect: func(target string) (*grpc.ClientConn, error) {
			return grpc.NewClient(target, grpc.WithTransportCredentials(insecure.NewCredentials()))
		},
	})
	require.NoError(t, err)
	return transport
}

type trigger struct {
	info capabilities.CapabilityInfo
}

func (c *trigger) Info(context.Context) (capabilities.CapabilityInfo, error) { return c.info, nil }

func (c *trigger) RegisterTrigger(context.Context, capabilities.TriggerRegistrationRequest) (<-chan capabilities.TriggerResponse, error) {
	return make(chan capabilities.TriggerResponse), nil
}

func (c *trigger) UnregisterTrigger(context.Context, capabilities.TriggerRegistrationRequest) error {
	return nil
}

func (c *trigger) AckEvent(context.Context, string, string, string) error { return nil }

func TestDelegate_V2Active(t *testing.T) {
	t.Parallel()
	now := time.Now()
	for name, tc := range map[string]struct {
		settings settings.Getter
		want     bool
	}{
		"default": {},
		"inactive": {settings: activePeriodGetter{
			Lower: commonconfig.Timestamp(now.Add(time.Hour).Unix()),
			Upper: commonconfig.Timestamp(now.Add(2 * time.Hour).Unix()),
		}},
		"active": {settings: activePeriodGetter{
			Lower: commonconfig.Timestamp(now.Add(-time.Hour).Unix()),
			Upper: commonconfig.Timestamp(now.Add(time.Hour).Unix()),
		}, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := &Delegate{logger: logger.Test(t), limitsFactory: limits.Factory{Settings: tc.settings}}
			assert.Equal(t, tc.want, d.cronV2Active(t.Context()))
			assert.Equal(t, tc.want, d.consensusV2Active(t.Context()))
		})
	}
}

// TestDelegate_NewServices_CronV2Config checks cron v2 gets its job config under the cron namespace it reads, as legacy cron gets it.
func TestDelegate_NewServices_CronV2Config(t *testing.T) {
	t.Parallel()
	now := time.Now()
	d := &Delegate{logger: logger.Test(t), limitsFactory: limits.Factory{Settings: activePeriodGetter{
		Lower: commonconfig.Timestamp(now.Add(-time.Hour).Unix()),
		Upper: commonconfig.Timestamp(now.Add(time.Hour).Unix()),
	}}}
	svcs, err := d.NewServices(t.Context(), "/usr/local/bin/cron", `{"fastestScheduleIntervalSeconds": 1}`, 1, "cron",
		uuid.New(), nil, 7, nil)
	require.NoError(t, err)
	require.Len(t, svcs, 1)
	v2, ok := svcs[0].(*V2)
	require.True(t, ok)
	assert.Equal(t, "/usr/local/bin/cronv2", v2.command)
	assert.Equal(t, "cron", v2.app)
	assert.JSONEq(t, `{"fastestScheduleIntervalSeconds": 1}`, v2.configJSON)
}

type activePeriodGetter settings.Range[commonconfig.Timestamp]

func (g activePeriodGetter) GetScoped(context.Context, settings.Scope, string) (string, error) {
	return settings.Range[commonconfig.Timestamp](g).String(), nil
}

func TestNewConfigDir(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir, err := NewConfigDir(root)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(root, "psb_configs"), dir)
	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm(), "only the node's user can read the config files")

	stale := filepath.Join(dir, "cron-left-behind.yaml")
	require.NoError(t, os.WriteFile(stale, []byte("{}"), 0o600))
	_, err = NewConfigDir(root)
	require.NoError(t, err)
	_, err = os.Stat(stale)
	require.ErrorIs(t, err, os.ErrNotExist, "a node that didn't shut down cleanly leaves no config file behind")
}

func TestWriteConfigFile(t *testing.T) {
	t.Parallel()
	t.Run("writes the job config as it was given", func(t *testing.T) {
		t.Parallel()
		cfg := `{"fastestScheduleIntervalSeconds": 1, "nested": {"list": [1, "a"]}, "big": 12345678901234567890}`
		path, err := writeConfigFile(t.TempDir(), "cron", cfg)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, os.Remove(path)) })

		config, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, cfg, string(config), "the config is written as it was given, for the process to parse as it will")

		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(), "only the node's user can read the config")
	})

	t.Run("an empty config writes no file", func(t *testing.T) {
		t.Parallel()
		for _, cfg := range []string{"", " "} {
			path, err := writeConfigFile(t.TempDir(), "cron", cfg)
			require.NoError(t, err)
			assert.Empty(t, path)
		}
	})
}
func TestOCRConfigRegistry(t *testing.T) {
	t.Parallel()
	raw := ocrtypes.ContractConfig{ConfigCount: 2, Transmitters: []ocrtypes.Account{"f98665742002d7212b9a74c37bb17dcd0f96ff9d"}}
	node := ocrtypes.ContractConfig{
		ConfigDigest: ocrtypes.ConfigDigest{0, 14, 1},
		ConfigCount:  2,
		Transmitters: []ocrtypes.Account{"0xf98665742002D7212B9a74c37Bb17dcd0f96FF9D"},
	}

	r := ocrConfigRegistry{
		CapabilitiesRegistry: &ocr3ConfigRegistry{configs: map[string]ocrtypes.ContractConfig{"__default__": raw, "other": raw}},
		ocrConfigs:           &staticOCRConfigService{key: "__default__", config: node},
	}

	cfg, err := r.ConfigForCapability(t.Context(), "consensus@1.0.0-alpha", 1)
	require.NoError(t, err)
	want := node
	want.Transmitters = []ocrtypes.Account{"f98665742002D7212B9a74c37Bb17dcd0f96FF9D"}
	assert.Equal(t, want, cfg.Ocr3Configs["__default__"],
		"the node's config, digest included, replaces the raw one, with transmitters the proxy can decode")
	assert.Equal(t, raw, cfg.Ocr3Configs["other"], "a config the node does not run is left as it is")
	assert.Equal(t, ocrtypes.Account("0xf98665742002D7212B9a74c37Bb17dcd0f96FF9D"), node.Transmitters[0],
		"the node's own config is not changed")
}

type ocr3ConfigRegistry struct {
	registry.CapabilitiesRegistry
	configs map[string]ocrtypes.ContractConfig
}

func (r *ocr3ConfigRegistry) ConfigForCapability(context.Context, string, uint32) (capabilities.CapabilityConfiguration, error) {
	return capabilities.CapabilityConfiguration{Ocr3Configs: r.configs}, nil
}

type staticOCRConfigService struct {
	capregconfig.OCRConfigService
	key    string
	config ocrtypes.ContractConfig
}

func (s *staticOCRConfigService) GetContractConfig(_ string, key string) (ocrtypes.ContractConfig, bool) {
	return s.config, key == s.key
}
