package standardcapabilities

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode"

	"google.golang.org/grpc"

	capkeystore "github.com/smartcontractkit/capabilities/libs/capability/keystore"
	ocrremote "github.com/smartcontractkit/capabilities/libs/capability/ocr/remote"
	"github.com/smartcontractkit/libocr/commontypes"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry/remote"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/loop"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	"github.com/smartcontractkit/chainlink-common/pkg/settings"
	settingsremote "github.com/smartcontractkit/chainlink-common/pkg/settings/remote"
	"github.com/smartcontractkit/chainlink/v2/core/config/env"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocr/capregconfig"
	"github.com/smartcontractkit/chainlink/v2/plugins"
)

// maxRecvMsgSize fits a keystore request carrying the largest report libocr allows, which is over gRPC's 4 MiB default.
const maxRecvMsgSize = ocr3types.MaxMaxReportLength + 1024*1024

func listenLocal(ctx context.Context) (net.Listener, error) {
	return (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
}

// V2 runs a capability built with capability.Run. The host supervises the
// process as an empty LOOP, and gives it its dependencies in env vars. The process reaches the
// capabilities registry, CRE settings and keystores through a gRPC server that the host serves for this LOOP only.
type V2 struct {
	services.StateMachine
	log              logger.Logger
	command          string
	app              string
	configJSON       string
	capDonIDResolver CapDonIDResolver
	pluginRegistrar  plugins.RegistrarConfig
	registry         registry.CapabilitiesRegistry
	creSettings      settings.Broadcaster
	keystores        capkeystore.Keystores
	ocr              *OCR

	emptyLoop atomic.Pointer[loop.EmptyService]
	loopID    string
	wg        sync.WaitGroup
	stopChan  services.StopChan

	// The process is launched in the background once the capability DON ID is
	// resolved. It has its own cancellation, separate from stopChan, because Close
	// must stop the launch before closing the process, and the process before
	// stopping the server it holds streams on.
	launchWG     sync.WaitGroup
	cancelLaunch context.CancelFunc
	launchErr    atomic.Pointer[error]
}

type V2Params struct {
	Log              logger.Logger
	Command          string
	App              string
	ConfigJSON       string
	CapDonIDResolver CapDonIDResolver
	PluginRegistrar  plugins.RegistrarConfig
	// Registry is served to the process. Nil serves no registry.
	Registry registry.CapabilitiesRegistry
	// CRESettings is served to the process. Nil serves no settings.
	CRESettings settings.Broadcaster
	// Keystores are served to the process. The zero value serves none.
	Keystores capkeystore.Keystores

	// OCR is lent to the process. Nil lends no OCR.
	OCR *OCR
}

// OCR is the node's networking, which the node lends a process to run its own OCR oracles over.
type OCR struct {
	Network       func(context.Context) (ocrtypes.BinaryNetworkEndpointFactory, error)
	PeerID        string
	Bootstrappers []commontypes.BootstrapperLocator
}

// envVars are the env vars the process reads its OCR config from, with the node serving its peer's networking at
// networkURL.
func (o *OCR) envVars(networkURL string) ([]string, error) {
	bootstrappers := make([]string, len(o.Bootstrappers))
	for i, b := range o.Bootstrappers {
		text, err := b.MarshalText()
		if err != nil {
			return nil, err
		}

		bootstrappers[i] = string(text)
	}

	return []string{
		"CL_OCR_URL=" + networkURL,
		"CL_OCR_PEER_ID=" + o.PeerID,
		"CL_OCR_BOOTSTRAPPERS=" + strings.Join(bootstrappers, ","),
	}, nil
}

// ocrConfigRegistry is registry with each capability's OCR3 configs as the node's oracles run them, with their
// transmitters as the registry's proxy carries them.
type ocrConfigRegistry struct {
	registry.CapabilitiesRegistry
	ocrConfigs capregconfig.OCRConfigService
}

func (r ocrConfigRegistry) ConfigForCapability(ctx context.Context, capabilityID string, donID uint32) (capabilities.CapabilityConfiguration, error) {
	cfg, err := r.CapabilitiesRegistry.ConfigForCapability(ctx, capabilityID, donID)
	if err != nil || len(cfg.Ocr3Configs) == 0 {
		return cfg, err
	}

	ocr3Configs := make(map[string]ocrtypes.ContractConfig, len(cfg.Ocr3Configs))
	for key, cc := range cfg.Ocr3Configs {
		if nodeConfig, ok := r.ocrConfigs.GetContractConfig(capabilityID, key); ok {
			cc = nodeConfig
		}

		cc.Transmitters = bareHexTransmitters(cc.Transmitters)
		ocr3Configs[key] = cc
	}

	cfg.Ocr3Configs = ocr3Configs
	return cfg, nil
}

// bareHexTransmitters is transmitters without a 0x prefix. The registry's proxy carries each transmitter as the bytes
// its hex decodes to, and the node's own accounts are 0x-prefixed.
func bareHexTransmitters(transmitters []ocrtypes.Account) []ocrtypes.Account {
	bare := make([]ocrtypes.Account, len(transmitters))
	for i, t := range transmitters {
		bare[i] = ocrtypes.Account(strings.TrimPrefix(string(t), "0x"))
	}

	return bare
}

func NewV2(p V2Params) (*V2, error) {
	return &V2{
		log:              p.Log,
		command:          p.Command,
		app:              p.App,
		configJSON:       p.ConfigJSON,
		capDonIDResolver: p.CapDonIDResolver,
		pluginRegistrar:  p.PluginRegistrar,
		registry:         p.Registry,
		creSettings:      p.CRESettings,
		keystores:        p.Keystores,
		ocr:              p.OCR,
		stopChan:         make(services.StopChan),
	}, nil
}

func (s *V2) Start(ctx context.Context) error {
	return s.StartOnce("StandardCapabilitiesV2", func() error {
		envVars, err := s.prepareEnvVars()
		if err != nil {
			return fmt.Errorf("failed to prepare env vars: %w", err)
		}

		srv, err := s.newGRPCServer(ctx)
		if err != nil {
			return fmt.Errorf("failed to start server: %w", err)
		}

		if s.registry != nil {
			transport, err := remote.NewListenerTransport(remote.ListenerTransportParams{
				Lggr: s.log,
				Listen: func() (net.Listener, error) {
					return listenLocal(context.Background())
				},
			})
			if err != nil {
				srv.close()
				return fmt.Errorf("failed to create registry transport: %w", err)
			}

			remote.RegisterCapabilitiesRegistryServer(srv.Server, s.log, s.registry, transport)
			envVars = append(envVars, "CL_CAPABILITIES_PROXY_URL="+srv.addr())
		}

		if s.creSettings != nil {
			settingsremote.RegisterSettingsServer(srv.Server, s.log, s.creSettings)
			envVars = append(envVars, "CL_SETTINGS_URL="+srv.addr())
		}

		if s.keystores != (capkeystore.Keystores{}) {
			capkeystore.RegisterServers(srv.Server, s.keystores)
			envVars = append(envVars, "CL_KEYSTORE_URL="+srv.addr())
		}

		if s.ocr != nil {
			ocrEnv, err := s.ocr.envVars(srv.addr())
			if err != nil {
				srv.close()
				return fmt.Errorf("failed to prepare OCR env vars: %w", err)
			}

			if err = ocrremote.RegisterServer(srv.Server, s.log, s.ocr.Network); err != nil {
				srv.close()
				return fmt.Errorf("failed to serve the node's OCR networking: %w", err)
			}

			envVars = append(envVars, ocrEnv...)
		}

		s.startGRPCServer(srv)

		// Launch the actual LOOPP in the background. This needs to resolve the capabilityDonID first
		// if it's not present, which requires the capabilities registyr to sync first.
		launchCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		s.cancelLaunch = cancel
		s.launchWG.Go(func() {
			if err := s.launch(launchCtx, envVars); err != nil {
				s.log.Errorw("Failed to launch standard capability", "err", err)
				s.launchErr.Store(&err)
				srv.close()
			}
		})
		return nil
	})
}

func (s *V2) launch(ctx context.Context, envVars []string) error {
	donID, err := s.capDonIDResolver.awaitCapDonID(ctx)
	if err != nil {
		return fmt.Errorf("failed to resolve capability DON ID: %w", err)
	}
	if donID != 0 {
		envVars = append(envVars, fmt.Sprintf("CL_CAPABILITIES_CAPABILITY_DON_ID=%d", donID))
	}

	loopID := s.log.Name()
	cmdFn, opts, err := s.pluginRegistrar.RegisterLOOP(plugins.CmdConfig{
		ID:  loopID,
		Cmd: s.command,
		Env: envVars,
	})
	if err != nil {
		return fmt.Errorf("error registering loop: %w", err)
	}
	s.loopID = loopID

	emptyLoop := loop.NewEmptyService(s.log, opts, cmdFn)
	s.emptyLoop.Store(emptyLoop)
	if err = emptyLoop.Start(ctx); err != nil {
		s.unregisterLOOP()
		return fmt.Errorf("error starting empty loop: %w", err)
	}
	return nil
}

func (s *V2) Close() error {
	defer s.unregisterLOOP()
	return s.StopOnce("StandardCapabilitiesV2", func() error {
		s.cancelLaunch()
		s.launchWG.Wait()

		var err error
		if emptyLoop := s.emptyLoop.Load(); emptyLoop != nil {
			err = emptyLoop.Close()
		}
		close(s.stopChan)
		s.wg.Wait()
		return err
	})
}

type server struct {
	listener net.Listener
	*grpc.Server
}

func (s *server) addr() string {
	return s.listener.Addr().String()
}

func (s *server) close() {
	s.GracefulStop()
	_ = s.listener.Close()
}

func (s *V2) newGRPCServer(ctx context.Context) (*server, error) {
	listener, err := listenLocal(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to listen for the server: %w", err)
	}
	srv := grpc.NewServer(grpc.MaxRecvMsgSize(max(maxRecvMsgSize, ocrremote.MaxMessageSize)))
	return &server{listener: listener, Server: srv}, nil
}

func (s *V2) startGRPCServer(srv *server) {
	ctx, cancel := s.stopChan.NewCtx()
	s.wg.Go(func() {
		defer cancel()
		if err := srv.Serve(srv.listener); err != nil {
			s.log.Errorw("failed to serve", "err", err)
		}
	})
	s.wg.Go(func() {
		<-ctx.Done()
		srv.GracefulStop()
	})
}

func (s *V2) Name() string {
	return s.log.Name()
}

func (s *V2) HealthReport() map[string]error {
	healthErr := s.Healthy()
	if launchErr := s.launchErr.Load(); launchErr != nil {
		healthErr = errors.Join(healthErr, *launchErr)
	}
	report := map[string]error{s.Name(): healthErr}
	if emptyLoop := s.emptyLoop.Load(); emptyLoop != nil {
		maps.Copy(report, emptyLoop.HealthReport())
	}
	return report
}

func (s *V2) unregisterLOOP() {
	if s.loopID == "" {
		return
	}
	s.pluginRegistrar.UnregisterLOOP(s.loopID)
	s.loopID = ""
}

func (s *V2) prepareEnvVars() ([]string, error) {
	cfgEnv, err := envVarsFromConfigJSON(s.app, s.configJSON)
	if err != nil {
		return nil, err
	}
	envVars, err := plugins.ParseEnvFile(env.CapabilitiesPlugin.Env.Get())
	if err != nil {
		return nil, fmt.Errorf("failed to parse capabilities env file: %w", err)
	}
	return slices.Concat(envVars, cfgEnv), nil
}

// envVarsFromConfigJSON turns each key of the job config into the env var CL_<APP>_<KEY>, the name under which
// capability.Run reads it. For example, fastestScheduleIntervalSeconds of the cron app becomes
// CL_CRON_FASTEST_SCHEDULE_INTERVAL_SECONDS.
func envVarsFromConfigJSON(app, configJSON string) ([]string, error) {
	if strings.TrimSpace(configJSON) == "" {
		return nil, nil
	}
	dec := json.NewDecoder(strings.NewReader(configJSON))
	dec.UseNumber()
	var cfg map[string]any
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("failed to decode config: %w", err)
	}

	cfgEnv := make([]string, 0, len(cfg))
	for k, v := range cfg {
		switch v.(type) {
		case string, json.Number, bool:
		default:
			return nil, fmt.Errorf("config key %q: only strings, numbers and booleans are supported, got %T", k, v)
		}
		cfgEnv = append(cfgEnv, fmt.Sprintf("CL_%s_%s=%v", envName(app), envName(k), v))
	}
	slices.Sort(cfgEnv)
	return cfgEnv, nil
}

// envName is the env var name capability.Run reads key under, as chainlink-common's x/config names it: digits stay
// with the word before them, an acronym ends before a capitalized word, as HTTP in HTTPServer, and a lone s after an
// acronym is its plural, as in KeyBundleIDs.
func envName(key string) string {
	r := []rune(key)
	var b strings.Builder
	for i, c := range r {
		if c == '_' || c == '-' || c == '.' {
			b.WriteByte('_')
			continue
		}

		if i > 0 && unicode.IsUpper(c) && startsWord(r, i) {
			b.WriteByte('_')
		}

		b.WriteRune(unicode.ToUpper(c))
	}

	return b.String()
}

// startsWord reports whether the capital at r[i] begins a word: after a lowercase letter or a digit, or as the last
// capital of an acronym before a lowercase word. A lone s after an acronym is its plural.
func startsWord(r []rune, i int) bool {
	prev := r[i-1]
	if unicode.IsLower(prev) || unicode.IsDigit(prev) {
		return true
	}

	if !unicode.IsUpper(prev) || i+1 >= len(r) || !unicode.IsLower(r[i+1]) {
		return false
	}

	plural := r[i+1] == 's' && (i+2 == len(r) || !unicode.IsLower(r[i+2]))
	return !plural
}
