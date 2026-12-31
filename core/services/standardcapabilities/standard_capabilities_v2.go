package standardcapabilities

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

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
// process as an empty LOOP, gives it its job config in a config file, and its dependencies in env vars. The process reaches the
// capabilities registry, CRE settings and keystores through a gRPC server that the host serves for this LOOP only.
type V2 struct {
	services.StateMachine
	log              logger.Logger
	command          string
	app              string
	configJSON       string
	configDir        string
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

	// configFile is the job config the process reads, written when it is launched. Empty when there is none.
	configFile string
}

type V2Params struct {
	Log        logger.Logger
	Command    string
	App        string
	ConfigJSON string
	// ConfigDir is the directory the process's config file is written in. See NewConfigDir.
	ConfigDir        string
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
	// Network is the node's endpoints for OCR 3 and for OCR 3.1 oracles.
	Network       func(context.Context) (ocrtypes.BinaryNetworkEndpointFactory, ocrtypes.BinaryNetworkEndpoint2Factory, error)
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
		configDir:        p.ConfigDir,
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

	s.configFile, err = writeConfigFile(s.configDir, s.app, s.configJSON)
	if err != nil {
		return err
	}

	args := []string{"compat"}
	if s.configFile != "" {
		args = append(args, "--config", s.configFile)
	}

	loopID := s.log.Name()
	cmdFn, opts, err := s.pluginRegistrar.RegisterLOOP(plugins.CmdConfig{
		ID:   loopID,
		Cmd:  s.command,
		Args: args,
		Env:  envVars,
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
		if s.configFile != "" {
			err = errors.Join(err, os.Remove(s.configFile))
		}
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
	envVars, err := plugins.ParseEnvFile(env.CapabilitiesPlugin.Env.Get())
	if err != nil {
		return nil, fmt.Errorf("failed to parse capabilities env file: %w", err)
	}
	return envVars, nil
}

// configDirName is the directory under the node's root dir that v2 processes' config files are written in.
const configDirName = "psb_configs"

// NewConfigDir empties, or makes, the directory under rootDir that v2 processes' config files are written in, and
// returns its path. A node that didn't shut down cleanly leaves its processes' config files behind, so it runs when the
// node starts, before any capability does.
func NewConfigDir(rootDir string) (string, error) {
	dir := filepath.Join(rootDir, configDirName)
	if err := os.RemoveAll(dir); err != nil {
		return "", fmt.Errorf("failed to remove the old config files in %s: %w", dir, err)
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("failed to make the config dir %s: %w", dir, err)
	}

	return dir, nil
}

func writeConfigFile(dir, app, configJSON string) (string, error) {
	if strings.TrimSpace(configJSON) == "" {
		return "", nil
	}

	// JSON is a subset of YAML, so the config is written as it was given, and it's up to the process how it parses it.
	f, err := os.CreateTemp(dir, app+"-*.yaml")
	if err != nil {
		return "", fmt.Errorf("failed to create the config file: %w", err)
	}

	if _, err = f.WriteString(configJSON); err != nil {
		return "", errors.Join(fmt.Errorf("failed to write the config file: %w", err), f.Close(), os.Remove(f.Name()))
	}

	if err = f.Close(); err != nil {
		return "", errors.Join(fmt.Errorf("failed to write the config file: %w", err), os.Remove(f.Name()))
	}

	return f.Name(), nil
}
