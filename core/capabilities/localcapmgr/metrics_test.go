package localcapmgr

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// newTestMetrics returns metrics backed by a private meter and the reader that collects them.
func newTestMetrics(t *testing.T) (*metrics, *sdkmetric.ManualReader) {
	t.Helper()

	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	m, err := newMetrics(mp.Meter("localcapmgr-test"))
	require.NoError(t, err)
	return m, reader
}

// collectGauge returns the last value of each series of the named int64 gauge, keyed by its encoded attributes
// (e.g. "capability_id=a@1.0.0,don_id=1").
func collectGauge(t *testing.T, reader *sdkmetric.ManualReader, name string) map[string]int64 {
	t.Helper()

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))

	got := make(map[string]int64)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			gauge, ok := m.Data.(metricdata.Gauge[int64])
			require.True(t, ok, "%s is %T, want metricdata.Gauge[int64]", name, m.Data)
			for _, dp := range gauge.DataPoints {
				got[dp.Attributes.Encoded(attribute.DefaultEncoder())] = dp.Value
			}
		}
	}
	return got
}

// TestRecordRunningBySource asserts both sources are reported, including a source with nothing running.
func TestRecordRunningBySource(t *testing.T) {
	t.Parallel()

	m, reader := newTestMetrics(t)
	m.recordRunningBySource(t.Context(), 2, 0)

	got := collectGauge(t, reader, "platform_capability_running_by_source")
	want := map[string]int64{"config_source=onchain": 2, "config_source=offchain": 0}
	assert.Equal(t, want, got, "platform_capability_running_by_source")
}
