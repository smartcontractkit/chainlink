package monitoring_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/smartcontractkit/chainlink-common/pkg/metrics"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/monitoring"
)

func Test_ExecutionOriginContext(t *testing.T) {
	t.Parallel()

	assert.Equal(t, monitoring.ExecutionOriginTrigger, monitoring.ExecutionOriginFromContext(context.Background()),
		"an unstamped context must default to the trigger origin")
	assert.Equal(t, monitoring.ExecutionOriginTrigger, monitoring.ExecutionOriginFromContext(t.Context()),
		"a plain test context must default to the trigger origin")

	ctx := monitoring.ContextWithExecutionOrigin(t.Context(), monitoring.ExecutionOriginFailoverReplay)
	assert.Equal(t, monitoring.ExecutionOriginFailoverReplay, monitoring.ExecutionOriginFromContext(ctx))
}

// Test_ExecutionOriginLabelAttributes is the labeler-level cardinality guard:
// origin appears as an explicit attribute on the started/finished counters only
// and never on the instruments that share the labeler - in particular the
// per-execution duration histograms (completed/step/capability time), where an
// origin label would multiply every series.
func Test_ExecutionOriginLabelAttributes(t *testing.T) {
	t.Parallel()

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { require.NoError(t, mp.Shutdown(context.Background())) })

	em, err := monitoring.InitMonitoringResourcesWithMeter(mp.Meter("test-execution-origin"))
	require.NoError(t, err)
	labeler := monitoring.NewWorkflowsMetricLabeler(metrics.NewLabeler(), em).With("workflow_id", "wf-123")

	ctx := t.Context()
	labeler.IncrementWorkflowExecutionStartedCounter(ctx, monitoring.ExecutionOriginTrigger)
	labeler.IncrementWorkflowExecutionStartedCounter(ctx, monitoring.ExecutionOriginFailoverReplay)
	labeler.IncrementWorkflowExecutionFinishedCounter(ctx, "completed", monitoring.ExecutionOriginTrigger)
	labeler.IncrementWorkflowExecutionFinishedCounter(ctx, "errored", monitoring.ExecutionOriginFailoverReplay)

	// Instruments that share the labeler with the counters above.
	labeler.IncrementWorkflowExecutionSucceededCounter(ctx)
	labeler.IncrementWorkflowExecutionFailedCounter(ctx)
	labeler.UpdateWorkflowCompletedDurationHistogram(ctx, 1)
	labeler.UpdateWorkflowStepDurationHistogram(ctx, 1)
	labeler.UpdateCapabilityExecutionDurationHistogram(ctx, 1)

	started := attributeValues(t, reader, "platform_engine_workflow_execution_started_count")
	require.Len(t, started, 2, "one data point per origin value")
	assert.ElementsMatch(t,
		[]string{monitoring.ExecutionOriginTrigger, monitoring.ExecutionOriginFailoverReplay},
		originValues(started))

	finished := attributeValues(t, reader, "platform_engine_workflow_execution_finished_count")
	require.Len(t, finished, 2, "one data point per status/origin pair")
	for _, attrs := range finished {
		status, _ := attrs.Value("status")
		origin, _ := attrs.Value("origin")
		switch status.AsString() {
		case "completed":
			assert.Equal(t, monitoring.ExecutionOriginTrigger, origin.AsString())
		case "errored":
			assert.Equal(t, monitoring.ExecutionOriginFailoverReplay, origin.AsString())
		default:
			t.Fatalf("unexpected status %q on finished counter", status.AsString())
		}
	}

	// The shared-labeler instruments must not carry origin in any form.
	for _, name := range []string{
		"platform_engine_workflow_execution_succeeded_count",
		"platform_engine_workflow_execution_failed_count",
		"platform_engine_workflow_completed_time_seconds",
		"platform_engine_workflow_step_time_seconds",
		"platform_engine_capability_execution_time_seconds",
	} {
		assert.Empty(t, originValues(attributeValues(t, reader, name)),
			"%s must not carry an origin attribute: the labeler is shared, and origin here would multiply every series", name)
	}
}

// attributeValues returns the attribute sets of every data point of the named
// instrument, whatever its aggregation.
func attributeValues(t *testing.T, reader *sdkmetric.ManualReader, name string) []attribute.Set {
	t.Helper()

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))

	var sets []attribute.Set
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			switch data := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range data.DataPoints {
					sets = append(sets, dp.Attributes)
				}
			case metricdata.Gauge[int64]:
				for _, dp := range data.DataPoints {
					sets = append(sets, dp.Attributes)
				}
			case metricdata.Histogram[float64]:
				for _, dp := range data.DataPoints {
					sets = append(sets, dp.Attributes)
				}
			default:
				t.Fatalf("unexpected aggregation %T for %s", m.Data, name)
			}
		}
	}
	return sets
}

func originValues(sets []attribute.Set) []string {
	var origins []string
	for _, attrs := range sets {
		if origin, ok := attrs.Value("origin"); ok {
			origins = append(origins, origin.AsString())
		}
	}
	return origins
}
