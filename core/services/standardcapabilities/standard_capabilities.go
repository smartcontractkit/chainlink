package standardcapabilities

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/jpillora/backoff"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/loop"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	"github.com/smartcontractkit/chainlink-common/pkg/services/orgresolver"
	"github.com/smartcontractkit/chainlink-common/pkg/settings"
	"github.com/smartcontractkit/chainlink-common/pkg/timeutil"
	"github.com/smartcontractkit/chainlink-common/pkg/types/core"
	"github.com/smartcontractkit/chainlink/v2/core/config/env"
	"github.com/smartcontractkit/chainlink/v2/core/services/standardcapabilities/conversions"
	"github.com/smartcontractkit/chainlink/v2/plugins"
)

const (
	defaultStartTimeout = 3 * time.Minute

	defaultDonIDResolveTimeout = 3 * time.Minute
	defaultDonIDRetryInterval  = time.Second

	defaultStartRetryMinDelay = 5 * time.Second
	defaultStartRetryMaxDelay = time.Minute
	// startRetryJitter spreads the retries of capabilities that failed together, for
	// example all capabilities of a node whose database was slow at start.
	startRetryJitter = timeutil.JitterPct(0.2)
)

var (
	ErrServiceStopped  = errors.New("service stopped")
	ErrServiceNotReady = errors.New("service not ready")
)

// standardCapabilitiesLoop makes the plugin supervisor of chainlink-common a
// loop.StandardCapabilities. A call waits for the plugin process to be up and is then
// sent to it, as the other LOOP services of chainlink-common do (for example
// loop.RelayerService).
type standardCapabilitiesLoop struct {
	*loop.StandardCapabilitiesService
}

var _ loop.StandardCapabilities = standardCapabilitiesLoop{}

func (l standardCapabilitiesLoop) Initialise(ctx context.Context, dependencies core.StandardCapabilitiesDependencies) error {
	if err := l.WaitCtx(ctx); err != nil {
		return fmt.Errorf("plugin process is not up: %w", err)
	}
	return l.Service.Initialise(ctx, dependencies)
}

func (l standardCapabilitiesLoop) Infos(ctx context.Context) ([]capabilities.CapabilityInfo, error) {
	if err := l.WaitCtx(ctx); err != nil {
		return nil, fmt.Errorf("plugin process is not up: %w", err)
	}
	return l.Service.Infos(ctx)
}

type StandardCapabilities struct {
	services.StateMachine
	log                  logger.Logger
	command              string
	capabilityID         string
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

	// capabilitiesLoop is nil between a failed start attempt and the next one.
	// It is written by the startup goroutine, and by Close only after that goroutine has exited.
	capabilitiesLoop loop.StandardCapabilities
	newPluginLoop    func() loop.StandardCapabilities
	// loopID is the ID this service holds in the plugin registrar. It is set
	// once RegisterLOOP succeeds and cleared by unregisterLOOP, so the same ID can be
	// registered again when the capability is restarted (e.g. on a config change).
	loopID string

	// registered is CapabilitiesRegistry, with a record of what the plugin added to
	// it. Nil when there is no registry.
	registered            *registeredCapabilities
	registryRemoveTimeout time.Duration

	wg sync.WaitGroup
	// readyChan is closed when the first start attempt has finished.
	readyChan          chan struct{}
	stopChan           services.StopChan
	startTimeout       time.Duration
	startRetryMinDelay time.Duration
	startRetryMaxDelay time.Duration
	startFailures      metric.Int64Counter

	// readyErr records the outcome of the latest start attempt of the
	// asynchronous startup goroutine (WaitCtx/Initialise/Infos). It is nil once
	// startup has succeeded, and holds the last error otherwise. Guarded by
	// readyMu because it is written by the startup goroutine and read by the
	// health checker via Ready/HealthReport on a different goroutine.
	readyMu  sync.RWMutex
	readyErr error
	// pluginReady asks the plugin process of the good start whether it is ready.
	// Nil until a start attempt succeeds. Guarded by readyMu.
	pluginReady func() error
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

// setStarted records a good start attempt and the plugin process that it ran on.
func (s *StandardCapabilities) setStarted(pluginReady func() error) {
	s.readyMu.Lock()
	defer s.readyMu.Unlock()
	s.readyErr = nil
	s.pluginReady = pluginReady
}

func (s *StandardCapabilities) getPluginReady() func() error {
	s.readyMu.RLock()
	defer s.readyMu.RUnlock()
	return s.pluginReady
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
		capabilityID:         conversions.GetCapabilityIDFromCommand(command, configJSON),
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
		if s.startFailures == nil {
			startFailures, err := newStartFailuresCounter()
			if err != nil {
				return fmt.Errorf("failed to create start failures counter: %w", err)
			}
			s.startFailures = startFailures
		}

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

		if s.newPluginLoop == nil {
			s.newPluginLoop = func() loop.StandardCapabilities {
				return standardCapabilitiesLoop{loop.NewStandardCapabilitiesService(s.log, opts, cmdFn)}
			}
		}
		if err = s.launchPluginLoop(ctx); err != nil {
			s.unregisterLOOP()
			return fmt.Errorf("error starting standard capabilities service: %w", err)
		}

		s.wg.Go(s.startUntilReady)

		return nil
	})
}

// startUntilReady retries the asynchronous part of the start until it succeeds
// or the service is closed. A registry entry, the database or an RPC can be
// unavailable for longer than any fixed wait, so there is no deadline.
func (s *StandardCapabilities) startUntilReady() {
	var firstAttempt sync.Once
	finishFirstAttempt := func() { firstAttempt.Do(func() { close(s.readyChan) }) }
	defer finishFirstAttempt()

	if s.startTimeout == 0 {
		s.startTimeout = defaultStartTimeout
	}
	nextRetryDelay := s.retryDelays()

	ctx, cancel := s.stopChan.NewCtx()
	defer cancel()

	for attempt := 1; ; attempt++ {
		initialiseCalled, err := s.attemptStart(ctx)
		if err == nil {
			s.setStarted(s.capabilitiesLoop.Ready)
		} else {
			s.setReadyErr(err)
		}
		finishFirstAttempt()
		if err == nil || ctx.Err() != nil {
			return
		}

		s.startFailures.Add(ctx, 1, metric.WithAttributes(
			attribute.String("capability_id", s.capabilityID),
			attribute.String("command", filepath.Base(s.command)),
		))
		delay := nextRetryDelay()
		s.log.Warnw("Standard capabilities start failed, will retry", "command", s.command, "attempt", attempt, "retryIn", delay, "newPluginProcess", initialiseCalled)

		// A plugin whose start failed may have added its capabilities already. They
		// are removed now, not after the wait, so that nothing uses them meanwhile.
		if initialiseCalled {
			s.registered.removeAll(s.log, s.registryRemoveTimeout, s.stopChan)
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}

		// A failed Initialise can leave services running in the plugin process,
		// so Initialise must not run twice on one process. The process is kept
		// until now so that its logs and metrics for the failure are exported.
		if initialiseCalled && !s.closePluginLoop() {
			return
		}
		// Close can arrive during the wait or while the process is stopped. The next
		// attempt would launch a process that Close then has to wait for. The stop
		// channel is read, not ctx: ctx is cancelled a moment after the channel closes.
		select {
		case <-s.stopChan:
			return
		default:
		}
	}
}

// retryDelays returns the wait before each next start attempt: the minimum delay first,
// twice as long each time up to the maximum, and each with startRetryJitter. The jitter of
// the backoff package is not used: it leaves the first delay and a delay at the maximum
// without jitter. With the jitter a delay can be above the maximum.
func (s *StandardCapabilities) retryDelays() func() time.Duration {
	minDelay, maxDelay := s.startRetryMinDelay, s.startRetryMaxDelay
	if minDelay == 0 {
		minDelay = defaultStartRetryMinDelay
	}
	if maxDelay == 0 {
		maxDelay = defaultStartRetryMaxDelay
	}
	delays := backoff.Backoff{Min: minDelay, Max: maxDelay, Factor: 2}
	return func() time.Duration { return startRetryJitter.Apply(delays.Duration()) }
}

// attemptStart runs the asynchronous part of the start once. The returned bool
// reports whether Initialise was called on the current plugin process. Initialise
// waits for the process first, so a process that is not up in time counts too.
func (s *StandardCapabilities) attemptStart(ctx context.Context) (bool, error) {
	if s.capabilitiesLoop == nil {
		if err := s.launchPluginLoop(ctx); err != nil {
			s.log.Errorf("error starting standard capabilities service: %v", err)
			return false, fmt.Errorf("error starting standard capabilities service: %w", err)
		}
	}

	capDonID, err := s.capDonIDResolver.awaitCapDonID(ctx)
	if err != nil {
		s.log.Errorf("error waiting to resolve the capability Don ID: %v", err)
		return false, fmt.Errorf("error waiting to resolve the capability Don ID: %w", err)
	}

	cctx, cancel := context.WithTimeout(ctx, s.startTimeout)
	defer cancel()

	dependencies := s.initialiseDependencies(capDonID)
	if err = s.capabilitiesLoop.Initialise(cctx, dependencies); err != nil {
		s.log.Errorf("error initialising standard capabilities service: %v", err)
		return true, fmt.Errorf("initialising standard capabilities service: %w", err)
	}

	// Initialise succeeded, so the capability is started and can be in use already. The
	// infos are only logged. A failure to get them is not a failed start: a retry would
	// stop a plugin that works.
	capabilityInfos, err := s.capabilitiesLoop.Infos(cctx)
	if err != nil {
		s.log.Warnw("Started standard capabilities, but could not get their info", "command", s.command, "err", err)
		return true, nil
	}

	s.log.Info("Started standard capabilities", "command", s.command, "capabilities", capabilityInfos)
	return true, nil
}

func (s *StandardCapabilities) launchPluginLoop(ctx context.Context) error {
	launched := s.newPluginLoop()
	if err := launched.Start(ctx); err != nil {
		return err
	}
	s.capabilitiesLoop = launched
	return nil
}

// closePluginLoop stops the plugin process of a failed start. It returns false when the
// service was closed first: the process is then left for Close to stop.
//
// The process is not stopped while the registry does not answer. The registry can be in a
// call into this process then, for example an Add that came after the start had timed
// out. A call into a stopped process never returns, and the registry stays locked for
// every capability of the node.
func (s *StandardCapabilities) closePluginLoop() bool {
	if s.capabilitiesLoop == nil {
		return true
	}
	for waited := false; !s.registered.answers(s.registryRemoveTimeout, s.stopChan); waited = true {
		select {
		case <-s.stopChan:
			return false
		default:
		}
		if !waited {
			s.log.Errorw("Plugin process of the failed start is kept: the capabilities registry does not answer. The start is retried when it answers", "command", s.command)
		}
	}
	// A plugin whose start failed may have added its capabilities already. Remove
	// them before the process is stopped: see registeredCapabilities.
	s.registered.removeAll(s.log, s.registryRemoveTimeout, s.stopChan)
	if err := s.capabilitiesLoop.Close(); err != nil {
		s.log.Warnw("error closing standard capabilities service before retrying the start", "err", err)
	}
	s.capabilitiesLoop = nil
	return true
}

// Ready is a non-blocking check for the service's ready state.  Errors if not
// ready when called.
func (s *StandardCapabilities) Ready() error {
	if err := s.StateMachine.Ready(); err != nil {
		return err
	}
	select {
	case <-s.readyChan:
		// The first start attempt has finished; surface the outcome of the
		// latest attempt (nil on success, the Initialise error otherwise).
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
// initialise is reported unhealthy instead of falsely ready. It turns healthy
// when a retried start succeeds.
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
	pluginReady := s.getPluginReady()
	if startErr != nil || pluginReady == nil {
		return startErr
	}
	if err := pluginReady(); err != nil {
		return fmt.Errorf("plugin does not answer: %w", err)
	}
	return nil
}

// Await waits for the first start attempt to finish or for the context to be
// cancelled. A failed start is retried in the background, see Ready.
func (s *StandardCapabilities) Await(ctx context.Context) error {
	select {
	case <-s.readyChan:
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
		s.registered.removeAll(s.log, s.registryRemoveTimeout, nil)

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
