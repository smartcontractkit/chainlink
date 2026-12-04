package telemetry

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	cepb "github.com/cloudevents/sdk-go/binding/format/protobuf/v2/pb"
	"github.com/smartcontractkit/chainlink-common/pkg/beholder"
	"github.com/smartcontractkit/chainlink-common/pkg/chipingress"
	"github.com/smartcontractkit/chainlink-common/pkg/chipingress/batch"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink/v2/core/services/synchronization"
)

// Runtime trace validation is the reverse of MBT: the real code produces the
// execution and the model rules judge it. The tracer is test-only; production
// code still uses the real Beholder emitter and gRPC client.
func TestDomainManager_RuntimeTraceValidation_RealBeholderClient(t *testing.T) {
	t.Parallel()
	tracer := newRuntimeTracer()
	chip := &capturingChipServer{onEvent: tracer.publishEvent}
	addr := startChipServer(t, chip)
	client, closeClient := startBeholderClient(t, addr, func(c *beholder.Config) {
		c.ChipIngressBufferSize = 2
		c.ChipIngressMaxBatchSize = 1
		c.ChipIngressMaxConcurrentSends = 1
		c.ChipIngressSendInterval = time.Hour // leave events queued until client Close drains them
		c.ChipIngressLogger = logger.Nop()
	})
	m, reader := newTestDomainManager(t, runtimeTraceSource{client: client, tracer: tracer})
	require.NoError(t, m.Start(t.Context()))
	endpoint := m.GenMonitoringEndpoint("EVM", ethMainnetChainID, "0xtrace", synchronization.OCR2Median)

	// Client Close drains both events even though the normal publishing interval
	// has not elapsed. The post-close send is refused and counted as dropped.
	endpoint.SendLog([]byte("first"))
	endpoint.SendLog([]byte("second"))
	require.NoError(t, tracer.closeManager(m))
	endpoint.SendLog([]byte("refused"))
	requireCleanClose(t, tracer.closeClient(closeClient))

	assert.Equal(t, int64(2), counterValue(t, reader, metricMessagesSent))
	assert.Equal(t, int64(1), counterValue(t, reader, metricMessagesDropped))
	assert.Len(t, chip.received(), 2)
	require.NoError(t, validateRuntimeTrace(tracer.actions(), 2))
	t.Logf("runtime trace is legal under telemetry_manager.qnt:\n%s", tracer)
}

// Inject the forbidden production ordering for real. The checker, not the test
// driver, must reject it: client Close requires a previously closed manager.
func TestDomainManager_RuntimeTraceValidation_RejectsClientCloseFirst(t *testing.T) {
	t.Parallel()
	tracer := newRuntimeTracer()
	chip := &capturingChipServer{onEvent: tracer.publishEvent}
	addr := startChipServer(t, chip)
	client, closeClient := startBeholderClient(t, addr, func(c *beholder.Config) {
		c.ChipIngressLogger = logger.Nop()
	})
	m, _ := newTestDomainManager(t, runtimeTraceSource{client: client, tracer: tracer})
	require.NoError(t, m.Start(t.Context()))
	m.GenMonitoringEndpoint("EVM", ethMainnetChainID, "0xtrace", synchronization.OCR2Median).SendLog([]byte("queued"))

	requireCleanClose(t, tracer.closeClient(closeClient)) // injected illegal ordering
	require.NoError(t, tracer.closeManager(m))

	err := validateRuntimeTrace(tracer.actions(), 2)
	require.ErrorContains(t, err, "clientClose before managerClose")
	t.Logf("illegal runtime trace rejected: %v\n%s", err, tracer)
}

type runtimeActionKind string

const (
	runtimeSend         runtimeActionKind = "send"
	runtimePublish      runtimeActionKind = "publish"
	runtimeManagerClose runtimeActionKind = "managerClose"
	runtimeClientClose  runtimeActionKind = "clientClose"
	runtimeFailure      runtimeActionKind = "failure"
)

type runtimeSendResult string

const (
	runtimeSendPending  runtimeSendResult = "pending"
	runtimeSendAccepted runtimeSendResult = "accepted"
	runtimeSendDropped  runtimeSendResult = "dropped"
	runtimeSendRefused  runtimeSendResult = "refused"
)

type runtimeAction struct {
	kind    runtimeActionKind
	message int
	result  runtimeSendResult
	err     string
}

func (a runtimeAction) String() string {
	if a.kind == runtimeSend {
		return fmt.Sprintf("%s(%d)[%s]", a.kind, a.message, a.result)
	}
	if a.kind == runtimePublish || a.kind == runtimeFailure {
		return fmt.Sprintf("%s(%d)", a.kind, a.message)
	}
	if a.err != "" {
		return fmt.Sprintf("%s: %s", a.kind, a.err)
	}
	return string(a.kind)
}

type runtimeTracer struct {
	mu            sync.Mutex
	nextMessage   int
	trace         []runtimeAction
	eventMessages map[string]int
}

func newRuntimeTracer() *runtimeTracer {
	return &runtimeTracer{eventMessages: make(map[string]int)}
}

func (t *runtimeTracer) startSend(eventID string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.nextMessage++
	message := t.nextMessage
	t.eventMessages[eventID] = message
	t.trace = append(t.trace, runtimeAction{kind: runtimeSend, message: message, result: runtimeSendPending})
	return message
}

func (t *runtimeTracer) completeSend(message int, result runtimeSendResult) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.trace {
		a := &t.trace[i]
		if a.kind != runtimeSend || a.message != message {
			continue
		}
		// A synchronous buffer-full callback may complete before EmitEvent returns.
		if result == runtimeSendAccepted && a.result != runtimeSendPending {
			return
		}
		a.result = result
		return
	}
}

func (t *runtimeTracer) publishEvent(event *cepb.CloudEvent) {
	t.mu.Lock()
	message, ok := t.eventMessages[event.GetId()]
	t.mu.Unlock()
	if !ok {
		t.record(runtimeAction{kind: runtimeFailure, err: "published event has no send: " + event.GetId()})
		return
	}
	t.record(runtimeAction{kind: runtimePublish, message: message})
}

func (t *runtimeTracer) closeManager(m *DomainManager) error {
	err := m.Close()
	t.record(runtimeAction{kind: runtimeManagerClose})
	return err
}

func (t *runtimeTracer) closeClient(closeClient func() error) error {
	err := closeClient()
	t.record(runtimeAction{kind: runtimeClientClose})
	return err
}

func (t *runtimeTracer) record(action runtimeAction) {
	t.mu.Lock()
	t.trace = append(t.trace, action)
	t.mu.Unlock()
}

func (t *runtimeTracer) actions() []runtimeAction {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]runtimeAction(nil), t.trace...)
}

func (t *runtimeTracer) String() string {
	actions := t.actions()
	parts := make([]string, len(actions))
	for i, action := range actions {
		parts[i] = action.String()
	}
	return strings.Join(parts, " -> ")
}

type runtimeTraceSource struct {
	client *beholder.Client
	tracer *runtimeTracer
}

func (s runtimeTraceSource) ForDomain(domain beholder.Domain) (beholder.DomainEmitter, error) {
	emitter, err := s.client.ForDomain(domain)
	if err != nil {
		return nil, err
	}
	return &runtimeTraceEmitter{DomainEmitter: emitter, tracer: s.tracer}, nil
}

type runtimeTraceEmitter struct {
	beholder.DomainEmitter
	tracer *runtimeTracer
}

func (e *runtimeTraceEmitter) EmitEvent(ctx context.Context, event chipingress.CloudEvent, callback func(error)) error {
	message := e.tracer.startSend(event.ID())
	err := e.DomainEmitter.EmitEvent(ctx, event, func(fate error) {
		switch {
		case fate == nil:
			// The chip server records publication when the RPC starts. This models
			// the emitter's in-flight slot separately from its bounded queue.
		case errors.Is(fate, batch.ErrMessageBufferFull):
			e.tracer.completeSend(message, runtimeSendDropped)
		default:
			e.tracer.record(runtimeAction{kind: runtimeFailure, message: message, err: fate.Error()})
		}
		if callback != nil {
			callback(fate)
		}
	})
	if err != nil {
		e.tracer.completeSend(message, runtimeSendRefused)
	} else {
		e.tracer.completeSend(message, runtimeSendAccepted)
	}
	return err
}

// runtimeModel mirrors telemetry_manager.qnt. Keep the six transitions and five
// safety invariants in sync with that file. It covers successful no-ack delivery;
// runtimeFailure rejects transport errors instead of silently misclassifying them.
// shortcut: sends that start before managerClose but are refused afterward are
// rejected as outside the model; add an in-flight transition before tracing them.
type runtimeModel struct {
	capacity    int
	managerOpen bool
	clientOpen  bool
	queue       []int
	offered     map[int]struct{}
	sent        map[int]struct{}
	dropped     map[int]struct{}
}

func validateRuntimeTrace(actions []runtimeAction, capacity int) error {
	m := &runtimeModel{
		capacity:    capacity,
		managerOpen: true,
		clientOpen:  true,
		offered:     make(map[int]struct{}),
		sent:        make(map[int]struct{}),
		dropped:     make(map[int]struct{}),
	}
	for i, action := range actions {
		if err := m.apply(action); err != nil {
			return fmt.Errorf("step %d (%s): %w", i+1, action, err)
		}
	}
	if m.managerOpen || m.clientOpen {
		return errors.New("trace ends before manager and client are both closed")
	}
	return m.checkSafety()
}

func (m *runtimeModel) apply(action runtimeAction) error {
	switch action.kind {
	case runtimeSend:
		if err := m.send(action); err != nil {
			return err
		}
	case runtimePublish:
		if !m.clientOpen {
			return errors.New("publish after clientClose")
		}
		if len(m.queue) == 0 || m.queue[0] != action.message {
			return fmt.Errorf("publish(%d) is not the oldest queued message (queue=%v)", action.message, m.queue)
		}
		m.queue = m.queue[1:]
		m.sent[action.message] = struct{}{}
	case runtimeManagerClose:
		if !m.managerOpen {
			return errors.New("manager closed twice")
		}
		m.managerOpen = false
	case runtimeClientClose:
		if !m.clientOpen {
			return errors.New("client closed twice")
		}
		if m.managerOpen {
			return errors.New("clientClose before managerClose")
		}
		for _, message := range m.queue {
			m.sent[message] = struct{}{}
		}
		m.queue = nil
		m.clientOpen = false
	case runtimeFailure:
		if action.err != "" {
			return errors.New(action.err)
		}
		return fmt.Errorf("unsupported failure for message %d", action.message)
	default:
		return fmt.Errorf("unknown action %q", action.kind)
	}
	return m.checkSafety()
}

func (m *runtimeModel) send(action runtimeAction) error {
	message := action.message
	if _, exists := m.offered[message]; exists {
		return fmt.Errorf("message %d offered twice", message)
	}
	m.offered[message] = struct{}{}
	switch action.result {
	case runtimeSendPending:
		return fmt.Errorf("message %d has no EmitEvent result", message)
	case runtimeSendAccepted:
		if !m.managerOpen {
			return fmt.Errorf("message %d accepted after managerClose", message)
		}
		if len(m.queue) >= m.capacity {
			return fmt.Errorf("message %d accepted beyond queue capacity %d", message, m.capacity)
		}
		m.queue = append(m.queue, message)
	case runtimeSendDropped:
		if m.managerOpen && len(m.queue) < m.capacity {
			return fmt.Errorf("message %d dropped while the buffer has room", message)
		}
		m.dropped[message] = struct{}{}
	case runtimeSendRefused:
		if m.managerOpen {
			return fmt.Errorf("message %d refused while manager is open (outside the model)", message)
		}
		m.dropped[message] = struct{}{}
	default:
		return fmt.Errorf("message %d has unknown send result %q", message, action.result)
	}
	return nil
}

func (m *runtimeModel) checkSafety() error {
	for message := range m.sent {
		if _, duplicate := m.dropped[message]; duplicate {
			return fmt.Errorf("fateDisjoint: message %d is both sent and dropped", message)
		}
	}
	if len(m.queue) > m.capacity {
		return errors.New("queueBounded: queue exceeds capacity")
	}
	if !m.clientOpen && len(m.queue) != 0 {
		return errors.New("emptyAfterClientClose: queue is not empty")
	}
	queued := make(map[int]struct{}, len(m.queue))
	for _, message := range m.queue {
		queued[message] = struct{}{}
	}
	for message := range m.offered {
		_, sent := m.sent[message]
		_, dropped := m.dropped[message]
		_, pending := queued[message]
		if !sent && !dropped && !pending {
			return fmt.Errorf("noVanish: message %d has no fate and is not queued", message)
		}
		if !m.managerOpen && !m.clientOpen && !sent && !dropped {
			return fmt.Errorf("fateCompleteAtClose: message %d has no fate", message)
		}
	}
	return nil
}
