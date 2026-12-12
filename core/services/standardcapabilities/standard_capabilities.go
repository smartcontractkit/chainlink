package standardcapabilities

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/loop"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	"github.com/smartcontractkit/chainlink-common/pkg/services/orgresolver"
	"github.com/smartcontractkit/chainlink-common/pkg/settings"
	"github.com/smartcontractkit/chainlink-common/pkg/types/core"
	"github.com/smartcontractkit/chainlink/v2/core/config/env"
	"github.com/smartcontractkit/chainlink/v2/plugins"
)

const (
	defaultStartTimeout = 3 * time.Minute

	defaultDonIDResolveTimeout = 3 * time.Minute
	defaultDonIDRetryInterval  = time.Second
)

var (
	ErrServiceStopped  = errors.New("service stopped")
	ErrServiceNotReady = errors.New("service not ready")
)

type StandardCapabilities struct {
	services.StateMachine
	log                  logger.Logger
	command              string
	config               string
	pluginRegistrar      plugins.RegistrarConfig
	store                core.KeyValueStore
	CapabilitiesRegistry registry.CapabilitiesRegistry
	relayerSet           core.RelayerSet
	keystore             core.Keystore
	oracleFactory        core.OracleFactory
	gatewayConnector     core.GatewayConnector
	orgResolver          orgresolver.OrgResolver
	creSettings          settings.Broadcaster
	triggerEventStore    capabilities.EventStore
	capDonIDResolver     CapDonIDResolver
	// shardIndex is this node's shard from the [Sharding] config, plumbed to the LOOP at Initialise.
	shardIndex uint32

	capabilitiesLoop *loop.StandardCapabilitiesService
	// pluginReady asks the plugin process whether it is ready. Start sets it before the
	// startup goroutine runs, so it is safe to read once readyChan is closed.
	pluginReady func() error
	// loopID is the ID this service holds in the plugin registrar. It is set
	// once RegisterLOOP succeeds and cleared by unregisterLOOP, so the same ID can be
	// registered again when the capability is restarted (e.g. on a config change).
	loopID string

	// registered is CapabilitiesRegistry, with a record of what the plugin added to
	// it. Nil when there is no registry.
	registered            *registeredCapabilities
	registryRemoveTimeout time.Duration

	wg           sync.WaitGroup
	readyChan    chan struct{}
	stopChan     services.StopChan
	startTimeout time.Duration

	// readyErr records the outcome of the asynchronous startup goroutine
	// (WaitCtx/Initialise/Infos). It is nil once startup has succeeded, and
	// holds the last error otherwise. Guarded by readyMu because it is written
	// by the startup goroutine and read by the health checker via Ready/
	// HealthReport on a different goroutine.
	readyMu  sync.RWMutex
	readyErr error
}

func (s *StandardCapabilities) setReadyErr(err error) {
	s.readyMu.Lock()
	defer s.readyMu.Unlock()
	s.readyErr = err
}

func (s *StandardCapabilities) getReadyErr() error {
	s.readyMu.RLock()
	defer s.readyMu.RUnlock()
	return s.readyErr
}

func NewStandardCapabilities(
	log logger.Logger,
	command string,
	configJSON string,
	pluginRegistrar plugins.RegistrarConfig,
	capDonIDResolver CapDonIDResolver,
	dependencies core.StandardCapabilitiesDependencies,
) *StandardCapabilities {
	// The plugin is given the registry through a wrapper that records what it adds, so
	// that Close can remove it.
	capabilitiesRegistry := dependencies.CapabilityRegistry
	var registered *registeredCapabilities
	if capabilitiesRegistry != nil {
		registered = trackRegisteredCapabilities(capabilitiesRegistry)
		capabilitiesRegistry = registered
	}
	return &StandardCapabilities{
		log:                  log,
		command:              command,
		config:               configJSON,
		pluginRegistrar:      pluginRegistrar,
		store:                dependencies.Store,
		CapabilitiesRegistry: capabilitiesRegistry,
		registered:           registered,
		relayerSet:           dependencies.RelayerSet,
		oracleFactory:        dependencies.OracleFactory,
		gatewayConnector:     dependencies.GatewayConnector,
		keystore:             dependencies.P2PKeystore,
		orgResolver:          dependencies.OrgResolver,
		creSettings:          dependencies.CRESettings,
		triggerEventStore:    dependencies.TriggerEventStore,
		capDonIDResolver:     capDonIDResolver,
		shardIndex:           dependencies.ShardIndex,
		stopChan:             make(chan struct{}),
		readyChan:            make(chan struct{}),
	}
}

// initialiseDependencies builds the StandardCapabilitiesDependencies delivered to
// the capability LOOP via Initialise.
func (s *StandardCapabilities) initialiseDependencies(capDonID uint32) core.StandardCapabilitiesDependencies {
	return core.StandardCapabilitiesDependencies{
		Config:             s.config,
		Store:              s.store,
		CapabilityRegistry: s.CapabilitiesRegistry,
		RelayerSet:         s.relayerSet,
		OracleFactory:      s.oracleFactory,
		GatewayConnector:   s.gatewayConnector,
		P2PKeystore:        s.keystore,
		OrgResolver:        s.orgResolver,
		CRESettings:        s.creSettings,
		TriggerEventStore:  s.triggerEventStore,
		CapabilityDonID:    capDonID,
		ShardIndex:         s.shardIndex,
	}
}

func (s *StandardCapabilities) Start(ctx context.Context) error {
	return s.StartOnce("StandardCapabilities", func() error {
		envVars, err := plugins.ParseEnvFile(env.CapabilitiesPlugin.Env.Get())
		if err != nil {
			return fmt.Errorf("failed to parse capabilities env file: %w", err)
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

		s.capabilitiesLoop = loop.NewStandardCapabilitiesService(s.log, opts, cmdFn)
		s.pluginReady = s.capabilitiesLoop.Ready
		if err = s.capabilitiesLoop.Start(ctx); err != nil {
			s.unregisterLOOP()
			return fmt.Errorf("error starting standard capabilities service: %w", err)
		}

		s.wg.Go(func() {
			defer close(s.readyChan)

			if s.startTimeout == 0 {
				s.startTimeout = defaultStartTimeout
			}

			rctx, cancel := s.stopChan.NewCtx()
			defer cancel()
			capDonID, err := s.capDonIDResolver.awaitCapDonID(rctx)
			if err != nil {
				s.log.Errorf("error waiting to resolve the capability Don ID: %v", err)
				s.setReadyErr(fmt.Errorf("error waiting to resolve the capability Don ID: %w", err))
				return
			}

			cctx, cancel := s.stopChan.CtxWithTimeout(s.startTimeout)
			defer cancel()

			if err = s.capabilitiesLoop.WaitCtx(cctx); err != nil {
				s.log.Errorf("error waiting for standard capabilities service to start: %v", err)
				s.setReadyErr(fmt.Errorf("waiting for standard capabilities service to start: %w", err))
				return
			}

			dependencies := s.initialiseDependencies(capDonID)
			if err = s.capabilitiesLoop.Service.Initialise(cctx, dependencies); err != nil {
				s.log.Errorf("error initialising standard capabilities service: %v", err)
				s.setReadyErr(fmt.Errorf("initialising standard capabilities service: %w", err))
				return
			}

			capabilityInfos, err := s.capabilitiesLoop.Service.Infos(cctx)
			if err != nil {
				s.log.Errorf("error getting standard capabilities service info: %v", err)
				s.setReadyErr(fmt.Errorf("getting standard capabilities service info: %w", err))
				return
			}

			s.setReadyErr(nil)
			s.log.Info("Started standard capabilities", "command", s.command, "capabilities", capabilityInfos)
		})

		return nil
	})
}

// Ready is a non-blocking check for the service's ready state.  Errors if not
// ready when called.
func (s *StandardCapabilities) Ready() error {
	if err := s.StateMachine.Ready(); err != nil {
		return err
	}
	select {
	case <-s.readyChan:
		// Startup goroutine has finished; surface its outcome (nil on success,
		// the WaitCtx/Initialise/Infos error otherwise).
		return s.getReadyErr()
	case <-s.stopChan:
		return ErrServiceStopped
	default:
		return ErrServiceNotReady
	}
}

// Name implements services.HealthReporter. It returns the per-capability
// logger name so health metrics are attributed to this specific capability.
func (s *StandardCapabilities) Name() string {
	return s.log.Name()
}

// HealthReport implements services.HealthReporter. Unlike the embedded
// StateMachine's default (which reports healthy as soon as Start returns), this
// reflects the asynchronous startup outcome so a capability that failed to
// initialise is reported unhealthy instead of falsely ready.
//
// After a good start it also asks the plugin process whether it is ready, so a
// plugin that crashes or hangs later is reported unhealthy while it does not answer.
// The report has one entry: the health checker keeps one status for each service.
func (s *StandardCapabilities) HealthReport() map[string]error {
	return map[string]error{s.Name(): s.healthErr(s.Ready())}
}

// healthErr returns startErr when the start has not succeeded. Otherwise it returns
// the answer of the plugin process.
func (s *StandardCapabilities) healthErr(startErr error) error {
	if startErr != nil || s.pluginReady == nil {
		return startErr
	}
	if err := s.pluginReady(); err != nil {
		return fmt.Errorf("plugin does not answer: %w", err)
	}
	return nil
}

// Await waits for the service to be ready or for the context to be cancelled.
func (s *StandardCapabilities) Await(ctx context.Context) error {
	select {
	case <-s.readyChan:
		// Startup goroutine has finished; surface its outcome (nil on success,
		// the WaitCtx/Initialise/Infos error otherwise).
		return s.getReadyErr()
	case <-s.stopChan:
		return ErrServiceStopped
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *StandardCapabilities) Close() error {
	close(s.stopChan)
	s.wg.Wait()
	// Release the LOOP registration after the LOOP is stopped, even if StopOnce
	// fails, so that a new instance with the same ID can register it again.
	defer s.unregisterLOOP()
	return s.StopOnce("StandardCapabilities", func() error {
		// Before the plugin is stopped: see registeredCapabilities.
		s.registered.removeAll(s.log, s.registryRemoveTimeout)

		if s.capabilitiesLoop != nil {
			return s.capabilitiesLoop.Close()
		}

		return nil
	})
}

func (s *StandardCapabilities) unregisterLOOP() {
	if s.loopID == "" {
		return
	}
	s.pluginRegistrar.UnregisterLOOP(s.loopID)
	s.loopID = ""
}
