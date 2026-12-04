package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/smartcontractkit/chainlink-common/pkg/beholder"
	"github.com/smartcontractkit/chainlink-common/pkg/chipingress"
	"github.com/smartcontractkit/chainlink-common/pkg/chipingress/batch"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink/v2/core/services/synchronization"
)

// TestDomainManager_ModelBasedTraces replays Quint's ITF traces against the real DomainManager.
// The emitter is controllable, but event construction, SendLog, close cancellation and fate
// accounting are production code. State and OTel counters are checked after every transition.
//
// Run run_quint_mbt.sh to generate fresh traces and replay them. The committed traces keep this
// test self-contained: Node and Quint are not required by the ordinary Go test suite.
func TestDomainManager_ModelBasedTraces(t *testing.T) {
	t.Parallel()
	traces := loadModelBasedTraces(t)
	coverage := make(map[string]int)
	transitions := 0
	for i, trace := range traces {
		if err := replayModelBasedTrace(t, trace, false); err != nil {
			t.Fatalf("Quint trace %d rejected by Go implementation: %v\nactions: %s", i, err, modelBasedTraceActions(trace))
		}
		for i, state := range trace.States[1:] {
			previous := trace.States[i]
			coverage[state.Action]++
			transitions++
			switch {
			case state.Action == "sendAny" && len(state.Dropped.Values) > len(previous.Dropped.Values):
				coverage["bufferFull"]++
			case state.Action == "managerClose" && len(previous.Queue) > 0:
				coverage["closeWithQueued"]++
			case state.Action == "clientClose" && len(previous.Queue) > 0:
				coverage["clientDrain"]++
			}
		}
	}
	for _, action := range []string{"sendAny", "refuseAny", "publish", "managerClose", "clientClose", "bufferFull", "closeWithQueued", "clientDrain"} {
		assert.Positive(t, coverage[action], "the trace corpus must exercise %s", action)
	}
	t.Logf("MBT: %d Quint traces, %d transitions, state and fate counters matched after every step; coverage: %v",
		len(traces), transitions, coverage)
}

// Negative control: a duplicate callback must produce a readable counterexample. Without this,
// a replay driver that accidentally checks nothing would look just as green as a useful one.
func TestDomainManager_ModelBasedTraces_NegativeControl(t *testing.T) {
	t.Parallel()
	traces := loadModelBasedTraces(t)
	for _, trace := range traces {
		if !slices.ContainsFunc(trace.States, func(s quintState) bool { return s.Action == "publish" }) {
			continue
		}
		err := replayModelBasedTrace(t, trace, true)
		require.Error(t, err, "the double-fate bug must be caught")
		assert.Contains(t, err.Error(), "sent counter")
		assert.Contains(t, err.Error(), "publish")
		t.Logf("negative control caught the injected double fate: %v\nactions: %s", err, modelBasedTraceActions(trace))
		return
	}
	t.Fatal("no committed trace contains publish")
}

func modelBasedTraceActions(trace quintTrace) string {
	actions := make([]string, 0, len(trace.States)-1)
	for _, state := range trace.States[1:] {
		if state.Action == "terminated" {
			continue
		}
		action := state.Action
		if state.Action == "sendAny" || state.Action == "refuseAny" {
			if message, err := state.message(); err == nil {
				action = fmt.Sprintf("%s(%d)", action, message)
			}
		}
		actions = append(actions, action)
	}
	return strings.Join(actions, " -> ")
}

func loadModelBasedTraces(t *testing.T) []quintTrace {
	t.Helper()
	pattern := os.Getenv("TELEMETRY_MBT_TRACE_GLOB")
	if pattern == "" {
		pattern = filepath.Join("testdata", "telemetry_manager", "*.itf.json")
	}
	files, err := filepath.Glob(pattern)
	require.NoError(t, err)
	require.NotEmpty(t, files, "no ITF traces matched %s", pattern)
	slices.Sort(files)

	traces := make([]quintTrace, 0, len(files))
	for _, file := range files {
		data, err := os.ReadFile(file) //nolint:gosec // G703: test-only glob is explicitly supplied by the test caller.
		require.NoError(t, err)
		var trace quintTrace
		require.NoError(t, json.Unmarshal(data, &trace), file)
		require.NotEmpty(t, trace.States, file)
		require.Equal(t, "init", trace.States[0].Action, file)
		traces = append(traces, trace)
	}
	return traces
}

type quintTrace struct {
	States []quintState `json:"states"`
}

type quintState struct {
	Action      string                 `json:"mbt::actionTaken"`
	NondetPicks map[string]quintOption `json:"mbt::nondetPicks"`
	ManagerOpen bool                   `json:"managerOpen"`
	ClientOpen  bool                   `json:"clientOpen"`
	Queue       []quintInt             `json:"queue"`
	Offered     quintSet               `json:"offered"`
	Sent        quintSet               `json:"sent"`
	Dropped     quintSet               `json:"dropped"`
}

type quintOption struct {
	Tag   string          `json:"tag"`
	Value json.RawMessage `json:"value"`
}

type quintSet struct {
	Values []quintInt `json:"#set"`
}

type quintInt int

func (i *quintInt) UnmarshalJSON(data []byte) error {
	var number int
	if err := json.Unmarshal(data, &number); err == nil {
		*i = quintInt(number)
		return nil
	}
	var wrapped struct {
		Bigint string `json:"#bigint"`
	}
	if err := json.Unmarshal(data, &wrapped); err != nil || wrapped.Bigint == "" {
		return fmt.Errorf("invalid ITF integer %s", data)
	}
	number, err := strconv.Atoi(wrapped.Bigint)
	if err != nil {
		return fmt.Errorf("invalid ITF integer %q: %w", wrapped.Bigint, err)
	}
	*i = quintInt(number)
	return nil
}

func (s quintState) message() (int, error) {
	pick, ok := s.NondetPicks["m"]
	if !ok || pick.Tag != "Some" {
		return 0, fmt.Errorf("%s has no message nondet pick", s.Action)
	}
	var message quintInt
	if err := json.Unmarshal(pick.Value, &message); err != nil {
		return 0, err
	}
	return int(message), nil
}

type modelBasedState struct {
	managerOpen bool
	clientOpen  bool
	queue       []int
	offered     []int
	sent        []int
	dropped     []int
}

func expectedModelBasedState(s quintState) modelBasedState {
	return modelBasedState{
		managerOpen: s.ManagerOpen,
		clientOpen:  s.ClientOpen,
		queue:       quintInts(s.Queue),
		offered:     quintInts(s.Offered.Values),
		sent:        quintInts(s.Sent.Values),
		dropped:     quintInts(s.Dropped.Values),
	}
}

func quintInts(values []quintInt) []int {
	result := make([]int, len(values))
	for i, value := range values {
		result[i] = int(value)
	}
	return result
}

func replayModelBasedTrace(t *testing.T, trace quintTrace, doubleFate bool) error {
	t.Helper()
	emitter := newModelBasedEmitter(2, doubleFate)
	reader := sdkmetric.NewManualReader()
	m, err := NewDomainManager(modelBasedEmitterSource{emitter}, testCSAPubKeyHex, logger.Nop(),
		WithMeterProvider(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))))
	if err != nil {
		return err
	}
	if err := m.Start(t.Context()); err != nil {
		return err
	}
	defer func() {
		_ = m.Close()
		_ = emitter.close()
	}()
	endpoint := m.GenMonitoringEndpoint("EVM", ethMainnetChainID, "0xmbt", synchronization.OCR2Median)
	offered := make(map[int]struct{})
	managerOpen := true

	actual := func() modelBasedState {
		state := emitter.snapshot()
		state.managerOpen = managerOpen
		state.offered = sortedKeys(offered)
		return state
	}
	if err := compareModelBasedState("init", expectedModelBasedState(trace.States[0]), actual()); err != nil {
		return err
	}

	for _, expected := range trace.States[1:] {
		action := expected.Action
		switch action {
		case "sendAny", "refuseAny":
			message, err := expected.message()
			if err != nil {
				return err
			}
			offered[message] = struct{}{}
			endpoint.SendLog([]byte(strconv.Itoa(message)))
		case "publish":
			if err := emitter.publishOne(); err != nil {
				return fmt.Errorf("%s: %w", action, err)
			}
		case "managerClose":
			if err := m.Close(); err != nil {
				return fmt.Errorf("%s: %w", action, err)
			}
			managerOpen = false
		case "clientClose":
			if err := emitter.close(); err != nil {
				return fmt.Errorf("%s: %w", action, err)
			}
		case "terminated":
			// The explicit stutter keeps terminal traces bounded in Quint; there is no Go call.
		default:
			return fmt.Errorf("unsupported Quint action %q", action)
		}

		want := expectedModelBasedState(expected)
		if err := compareModelBasedState(action, want, actual()); err != nil {
			return err
		}
		if got := counterValue(t, reader, metricMessagesSent); got != int64(len(want.sent)) {
			return fmt.Errorf("after %s: sent counter = %d, model sent = %v", action, got, want.sent)
		}
		if got := counterValue(t, reader, metricMessagesDropped); got != int64(len(want.dropped)) {
			return fmt.Errorf("after %s: dropped counter = %d, model dropped = %v", action, got, want.dropped)
		}
		if got := counterValue(t, reader, metricMessagesSendErrors); got != 0 {
			return fmt.Errorf("after %s: unexpected send errors = %d", action, got)
		}
	}
	return nil
}

func compareModelBasedState(action string, want, got modelBasedState) error {
	want.offered, got.offered = sortedUnique(want.offered), sortedUnique(got.offered)
	want.sent, got.sent = sortedUnique(want.sent), sortedUnique(got.sent)
	want.dropped, got.dropped = sortedUnique(want.dropped), sortedUnique(got.dropped)
	if !reflect.DeepEqual(want, got) {
		return fmt.Errorf("state mismatch after %s:\nmodel: %+v\n   Go: %+v", action, want, got)
	}
	return nil
}

func sortedKeys(values map[int]struct{}) []int {
	result := make([]int, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	slices.Sort(result)
	return result
}

func sortedUnique(values []int) []int {
	result := slices.Clone(values)
	slices.Sort(result)
	return slices.Compact(result)
}

// modelBasedEmitter is a deterministic DomainEmitter with the real emitter's callback contract.
// It deliberately models successful no-ack publication only; transport failures and retransmit
// belong to an extended model, not this lifecycle instance.
type modelBasedEmitter struct {
	capacity   int
	doubleFate bool

	mu      sync.Mutex
	open    bool
	queue   []modelBasedQueuedEvent
	sent    map[int]struct{}
	dropped map[int]struct{}
}

type modelBasedQueuedEvent struct {
	message int
	report  func(error)
}

func newModelBasedEmitter(capacity int, doubleFate bool) *modelBasedEmitter {
	return &modelBasedEmitter{
		capacity:   capacity,
		doubleFate: doubleFate,
		open:       true,
		sent:       make(map[int]struct{}),
		dropped:    make(map[int]struct{}),
	}
}

func (e *modelBasedEmitter) Emit(context.Context, []byte, ...any) error { return nil }
func (e *modelBasedEmitter) Close() error                               { return nil }

func (e *modelBasedEmitter) EmitEvent(ctx context.Context, event chipingress.CloudEvent, callback func(error)) error {
	message, err := strconv.Atoi(string(event.Data()))
	if err != nil {
		return fmt.Errorf("MBT payload is not a message ID: %w", err)
	}
	if err := ctx.Err(); err != nil {
		e.mu.Lock()
		e.dropped[message] = struct{}{}
		e.mu.Unlock()
		return err
	}

	report := func(fate error) {
		e.mu.Lock()
		if fate == nil {
			e.sent[message] = struct{}{}
		} else {
			e.dropped[message] = struct{}{}
		}
		e.mu.Unlock()
		if callback != nil {
			callback(fate)
			if e.doubleFate && fate == nil {
				callback(fate) // injected publish bug: the negative control must catch this
			}
		}
	}

	e.mu.Lock()
	if !e.open {
		e.mu.Unlock()
		report(batch.ErrClientShutdown)
		return nil
	}
	if len(e.queue) >= e.capacity {
		e.mu.Unlock()
		report(batch.ErrMessageBufferFull)
		return nil
	}
	e.queue = append(e.queue, modelBasedQueuedEvent{message: message, report: report})
	e.mu.Unlock()
	return nil
}

func (e *modelBasedEmitter) publishOne() error {
	e.mu.Lock()
	if !e.open {
		e.mu.Unlock()
		return errors.New("publish after client close")
	}
	if len(e.queue) == 0 {
		e.mu.Unlock()
		return errors.New("publish with an empty queue")
	}
	event := e.queue[0]
	e.queue = e.queue[1:]
	e.mu.Unlock()
	event.report(nil)
	return nil
}

func (e *modelBasedEmitter) close() error {
	e.mu.Lock()
	if !e.open {
		e.mu.Unlock()
		return nil
	}
	e.open = false
	queued := e.queue
	e.queue = nil
	e.mu.Unlock()
	for _, event := range queued {
		event.report(nil)
	}
	return nil
}

func (e *modelBasedEmitter) snapshot() modelBasedState {
	e.mu.Lock()
	defer e.mu.Unlock()
	state := modelBasedState{
		clientOpen: e.open,
		queue:      make([]int, len(e.queue)),
		sent:       sortedKeys(e.sent),
		dropped:    sortedKeys(e.dropped),
	}
	for i, event := range e.queue {
		state.queue[i] = event.message
	}
	return state
}

type modelBasedEmitterSource struct{ emitter *modelBasedEmitter }

func (s modelBasedEmitterSource) ForDomain(beholder.Domain) (beholder.DomainEmitter, error) {
	return s.emitter, nil
}
