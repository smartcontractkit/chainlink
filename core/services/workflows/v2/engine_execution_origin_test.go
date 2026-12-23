package v2_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/smartcontractkit/chainlink-common/pkg/beholder/beholdertest"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/contexts"
	"github.com/smartcontractkit/chainlink-common/pkg/custmsg"
	"github.com/smartcontractkit/chainlink-common/pkg/settings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	regmocks "github.com/smartcontractkit/chainlink-common/pkg/types/core/mocks"
	modulemocks "github.com/smartcontractkit/chainlink-common/pkg/workflows/wasm/host/mocks"
	sdkpb "github.com/smartcontractkit/chainlink-protos/cre/go/sdk"
	workflowEvents "github.com/smartcontractkit/chainlink/v2/core/services/workflows/events"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/monitoring"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/store"
	v2 "github.com/smartcontractkit/chainlink/v2/core/services/workflows/v2"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/v2/triggers"
	"github.com/smartcontractkit/chainlink/v2/core/utils/matches"
)

const (
	executionOriginStartedMetric  = "platform_engine_workflow_execution_started_count"
	executionOriginFinishedMetric = "platform_engine_workflow_execution_finished_count"
)

// TestEngine_ExecutionOriginCounters covers the origin attribute on the
// per-workflow started/finished counters: a normal trigger execution is labeled
// origin=trigger, an execution whose context carries the failover-replay marker
// (set by the shard failover manager's replay path) is labeled
// origin=failover_replay, and every terminal outcome site emits it.
//
// The final assertion block is the cardinality guard from the sharding
// observability review (finding 24): origin must appear on no other instrument
// the engine records - in particular the per-execution duration histograms that
// share the labeler (completed/error time here; step and capability time are
// covered by the labeler-level test in the monitoring package, which has no
// engine call site to drive them).
func TestEngine_ExecutionOriginCounters(t *testing.T) {
	t.Parallel()

	for _, originCase := range []struct {
		name  string
		stamp bool // stamp the failover-replay marker on the execution context
		want  string
	}{
		{name: "trigger", want: monitoring.ExecutionOriginTrigger},
		{name: "failover_replay", stamp: true, want: monitoring.ExecutionOriginFailoverReplay},
	} {
		for _, outcome := range []struct {
			name             string
			wantStatus       string
			wantDropped      bool // the execution is abandoned before the started counter
			wantDurationHist string
			configure        func(cfg *v2.EngineConfig)
			setupModule      func(module *modulemocks.ModuleV2)
		}{
			{
				name:             "completed",
				wantStatus:       store.StatusCompleted,
				wantDurationHist: "platform_engine_workflow_completed_time_seconds",
				setupModule: func(module *modulemocks.ModuleV2) {
					module.EXPECT().Execute(matches.AnyContext, mock.Anything, mock.Anything).
						Return(&sdkpb.ExecutionResult{Result: &sdkpb.ExecutionResult_Value{}}, nil).Once()
				},
			},
			{
				name:             "module_error",
				wantStatus:       store.StatusErrored,
				wantDurationHist: "platform_engine_workflow_error_time_seconds",
				setupModule: func(module *modulemocks.ModuleV2) {
					module.EXPECT().Execute(matches.AnyContext, mock.Anything, mock.Anything).
						Return(nil, errors.New("module boom")).Once()
				},
			},
			{
				name:             "result_error",
				wantStatus:       store.StatusErrored,
				wantDurationHist: "platform_engine_workflow_error_time_seconds",
				setupModule: func(module *modulemocks.ModuleV2) {
					module.EXPECT().Execute(matches.AnyContext, mock.Anything, mock.Anything).
						Return(&sdkpb.ExecutionResult{Result: &sdkpb.ExecutionResult_Error{Error: "user workflow error"}}, nil).Once()
				},
			},
			{
				name:        "dropped",
				wantStatus:  store.StatusErrored,
				wantDropped: true,
				// A limit read with no usable value abandons the execution before
				// the started counter; the finished counter is still emitted via
				// emitDroppedExecution so the drop is visible.
				configure: func(cfg *v2.EngineConfig) {
					cfg.LocalLimiters.ExecutionTime = &alwaysFailTimeLimiter{
						err: limits.ErrMissingTenant{Scope: settings.ScopeWorkflow},
					}
				},
			},
		} {
			t.Run(originCase.name+"/"+outcome.name, func(t *testing.T) {
				t.Parallel()

				h := newExecutionOriginHarness(t, outcome.configure, outcome.setupModule)

				ctx := contexts.WithCRE(t.Context(), contexts.CRE{
					Owner:    h.workflowOwner,
					Workflow: h.workflowID,
				})
				if originCase.stamp {
					ctx = monitoring.ContextWithExecutionOrigin(ctx, monitoring.ExecutionOriginFailoverReplay)
				}

				err := h.deliver(ctx, "event_"+originCase.name+"_"+outcome.name)
				if outcome.wantDropped {
					require.Error(t, err, "the drop path must return the limiter error")
				} else {
					require.NoError(t, err)
				}

				require.EventuallyWithT(t, func(c *assert.CollectT) {
					attrs := collectMetricAttributes(t, h.reader)

					started := attrs[executionOriginStartedMetric]
					if outcome.wantDropped {
						assert.Empty(c, started, "an abandoned execution must not reach the started counter")
					} else {
						if !assert.Len(c, started, 1) {
							return
						}
						origin, _ := started[0].Value("origin")
						assert.Equal(c, originCase.want, origin.AsString(), "started counter origin")
					}

					finished := attrs[executionOriginFinishedMetric]
					if !assert.Len(c, finished, 1) {
						return
					}
					status, _ := finished[0].Value("status")
					assert.Equal(c, outcome.wantStatus, status.AsString(), "finished counter status")
					origin, _ := finished[0].Value("origin")
					assert.Equal(c, originCase.want, origin.AsString(), "finished counter origin")

					// Cardinality guard (finding 24): no instrument other than the
					// two counters may carry origin. Covers the duration histograms
					// that share the labeler, the succeeded/failed counters, the
					// trigger-event family, the gauges - everything the engine
					// recorded during the execution.
					for name, sets := range attrs {
						if name == executionOriginStartedMetric || name == executionOriginFinishedMetric {
							continue
						}
						for _, s := range sets {
							if o, ok := s.Value("origin"); ok {
								c.Errorf("metric %s must not carry origin (got origin=%q): the labeler is shared and origin would multiply every series", name, o.AsString())
							}
						}
					}

					// The guard is only meaningful for a histogram family that
					// actually recorded, so require the outcome's duration
					// histogram is present (the drop path stops before any
					// duration is measured).
					if outcome.wantDurationHist != "" {
						assert.NotEmpty(c, attrs[outcome.wantDurationHist],
							"%s should have recorded for this outcome", outcome.wantDurationHist)
					}
				}, 10*time.Second, 50*time.Millisecond, "started/finished counters with origin attributes")
			})
		}
	}
}

// executionOriginHarness is a coordinated engine whose only entry point is
// ExecuteTrigger with a caller-supplied context - the same entry point the
// shard failover manager's replay path uses - recording to a private meter.
type executionOriginHarness struct {
	engine        v2.WorkflowEngine
	reader        *sdkmetric.ManualReader
	workflowID    string
	workflowOwner string
}

func newExecutionOriginHarness(
	t *testing.T,
	configure func(cfg *v2.EngineConfig),
	setupModule func(module *modulemocks.ModuleV2),
) *executionOriginHarness {
	t.Helper()

	module := modulemocks.NewModuleV2(t)
	module.EXPECT().Start()
	module.EXPECT().Close()
	capreg := regmocks.NewCapabilitiesRegistry(t)
	capreg.EXPECT().LocalNode(matches.AnyContext).Return(newNode(t), nil)

	initDoneCh := make(chan error, 1)

	cfg := defaultTestConfig(t, nil)
	cfg.Module = module
	cfg.CapRegistry = capreg
	cfg.OrgResolver = &mockOrgResolver{orgID: "test-org-123"}
	cfg.Hooks = v2.LifecycleHooks{
		OnInitialized: func(err error) { initDoneCh <- err },
	}
	rec := beholdertest.NewRecorder()
	cfg.EventEmitter = workflowEvents.NewEmitter(rec, workflowEvents.WithNoDurableEmit())
	cfg.BeholderEmitter = custmsg.NewLabelerWithEmitter(rec)

	if configure != nil {
		configure(cfg)
	}
	if setupModule != nil {
		setupModule(module)
	}

	meter, reader := newTestMeter(t)
	cfg.Meter = meter
	cfg.TriggerAcknowledger = noopAcknowledger{}

	engine, err := v2.NewCoordinatedEngine(cfg)
	require.NoError(t, err)
	require.NoError(t, engine.Start(t.Context()))
	t.Cleanup(func() { require.NoError(t, engine.Close()) })
	require.NoError(t, <-initDoneCh)

	return &executionOriginHarness{
		engine:        engine,
		reader:        reader,
		workflowID:    cfg.WorkflowID,
		workflowOwner: cfg.WorkflowOwner,
	}
}

// deliver executes one trigger event and returns when the execution finished.
func (h *executionOriginHarness) deliver(ctx context.Context, eventID string) error {
	return h.engine.ExecuteTrigger(ctx, triggers.CoordinatedEvent{
		WorkflowID:   h.workflowID,
		TriggerCapID: "id_0",
		ObservedAt:   time.Now(),
		Event: capabilities.TriggerResponse{
			Event: capabilities.TriggerEvent{TriggerType: "basic-trigger@1.0.0", ID: eventID},
		},
	})
}

// collectMetricAttributes returns the attribute sets of every data point the
// engine recorded, keyed by instrument name.
func collectMetricAttributes(t *testing.T, reader *sdkmetric.ManualReader) map[string][]attribute.Set {
	t.Helper()

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))

	attrs := make(map[string][]attribute.Set)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range data.DataPoints {
					attrs[m.Name] = append(attrs[m.Name], dp.Attributes)
				}
			case metricdata.Gauge[int64]:
				for _, dp := range data.DataPoints {
					attrs[m.Name] = append(attrs[m.Name], dp.Attributes)
				}
			case metricdata.Histogram[float64]:
				for _, dp := range data.DataPoints {
					attrs[m.Name] = append(attrs[m.Name], dp.Attributes)
				}
			}
		}
	}
	return attrs
}
