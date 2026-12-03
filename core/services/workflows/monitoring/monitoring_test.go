package monitoring_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/smartcontractkit/chainlink-common/pkg/metrics"
	"github.com/smartcontractkit/chainlink/v2/core/platform"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/monitoring"
)

func Test_InitMonitoringResources(t *testing.T) {
	t.Parallel()
	em, err := monitoring.InitMonitoringResources()
	require.NoError(t, err)
	require.NotNil(t, em)
}

func Test_InitMonitoringResourcesWithMeter(t *testing.T) {
	t.Parallel()

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, mp.Shutdown(context.Background())) })

	meter := mp.Meter("test-workflow-monitoring")
	em, err := monitoring.InitMonitoringResourcesWithMeter(meter)
	require.NoError(t, err)
	require.NotNil(t, em)

	labeler := monitoring.NewWorkflowsMetricLabeler(metrics.NewLabeler(), em).With("workflow_id", "wf-123")

	// Verify coordinator and execution instruments record to the private meter
	reg, err := labeler.RegisterTriggerCoordinatorGauges(func() int64 { return 5 }, func() int64 { return 3 })
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reg.Unregister()) })
	labeler.IncrementTriggerCoordinatorUnregisterFailuresCounter(t.Context(), 2)
	labeler.UpdateActiveExecutionsGauge(t.Context(), 7)
	labeler.IncrementTriggerEventConsensusRoutedCounter(t.Context())
	labeler.IncrementTriggerEventConsensusRoutedCounter(t.Context())
	labeler.IncrementTriggerEventStartedLegacyCounter(t.Context())
	labeler.UpdateTriggerConsensusModeUnavailableGauge(t.Context(), true)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))

	gauges := make(map[string]int64)
	counters := make(map[string]int64)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Gauge[int64]:
				for _, dp := range data.DataPoints {
					gauges[m.Name] = dp.Value
				}
			case metricdata.Sum[int64]:
				for _, dp := range data.DataPoints {
					counters[m.Name] += dp.Value
				}
			}
		}
	}

	require.Equal(t, int64(5), gauges["platform_trigger_coordinator_workflows"])
	require.Equal(t, int64(3), gauges["platform_trigger_coordinator_readers"])
	require.Equal(t, int64(2), counters["platform_trigger_coordinator_unregister_failures_total"])
	require.Equal(t, int64(7), gauges["platform_engine_active_executions"])
	require.Equal(t, int64(2), counters["platform_engine_trigger_event_consensus_routed_total"])
	require.Equal(t, int64(1), counters["platform_engine_trigger_event_started_legacy_total"])
	require.Equal(t, int64(1), gauges["platform_engine_trigger_consensus_mode_unavailable"])

	// The unavailable gauge is cleared by recording false.
	labeler.UpdateTriggerConsensusModeUnavailableGauge(t.Context(), false)
	require.Equal(t, int64(0), collectGauges(t, reader)["platform_engine_trigger_consensus_mode_unavailable"])
}

// Test_TriggerDrainerMetrics asserts the drainer's dropped events counter and unconsumed consensus events gauge
// record to the meter they were registered on.
func Test_TriggerDrainerMetrics(t *testing.T) {
	t.Parallel()
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, mp.Shutdown(context.Background())) })

	tm, err := monitoring.NewTriggerDrainerMetrics(mp.Meter("test-trigger-drainer"))
	require.NoError(t, err)
	labeler := monitoring.NewTriggerDrainerMetricLabeler(metrics.NewLabeler(), tm)

	labeler.IncrementDroppedEventsCounter(t.Context(), monitoring.TriggerDrainerDropReasonExpiredUnconsumed, 3)
	labeler.RecordUnconsumedConsensusEvents(t.Context(), 4)

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	dropped := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if data, ok := m.Data.(metricdata.Sum[int64]); ok && m.Name == "platform_engine_trigger_drainer_dropped_events_total" {
				for _, dp := range data.DataPoints {
					reason, _ := dp.Attributes.Value(platform.KeyTriggerDropReason)
					dropped[reason.AsString()] += dp.Value
				}
			}
		}
	}
	require.Equal(t, map[string]int64{monitoring.TriggerDrainerDropReasonExpiredUnconsumed: 3}, dropped)
	require.Equal(t, int64(4), collectGauges(t, reader)["platform_engine_central_trigger_queue_unconsumed_consensus_events"])

	labeler.RecordUnconsumedConsensusEvents(t.Context(), 0)
	require.Equal(t, int64(0), collectGauges(t, reader)["platform_engine_central_trigger_queue_unconsumed_consensus_events"])
}

// collectGauges returns the last int64 gauge value per metric name.
func collectGauges(t *testing.T, reader sdkmetric.Reader) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	gauges := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if data, ok := m.Data.(metricdata.Gauge[int64]); ok {
				for _, dp := range data.DataPoints {
					gauges[m.Name] = dp.Value
				}
			}
		}
	}
	return gauges
}

func Test_WorkflowMetricsLabeler(t *testing.T) {
	t.Parallel()
	em, err := monitoring.InitMonitoringResources()
	require.NoError(t, err)
	testWorkflowsMetricLabeler := monitoring.NewWorkflowsMetricLabeler(metrics.NewLabeler(), em)
	testWorkflowsMetricLabeler2 := testWorkflowsMetricLabeler.With("foo", "baz")
	require.Equal(t, "baz", testWorkflowsMetricLabeler2.Labels["foo"])
}
