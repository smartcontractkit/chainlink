package vault

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/smartcontractkit/chainlink/v2/core/capabilities/vault/vaulttypes"
)

type receivedKey struct{ method, path string }

// withReceivedCounterReader swaps tr's requests-received counter for one backed by a
// local reader. A local provider avoids mutating the global beholder meter, which
// parallel tests share. Call it before tr is used.
func withReceivedCounterReader(t *testing.T, tr *RequestLifecycleTracker) *sdkmetric.ManualReader {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	counter, err := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("test").Int64Counter("platform_vault_capability_requests_received_total")
	require.NoError(t, err)
	tr.metrics.requestsReceivedTotal = counter
	return reader
}

// receivedCounts returns the requests-received counter's values keyed by method and path.
func receivedCounts(t *testing.T, reader *sdkmetric.ManualReader) map[receivedKey]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	got := map[receivedKey]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok)
			for _, dp := range sum.DataPoints {
				method, _ := dp.Attributes.Value("method")
				path, _ := dp.Attributes.Value("path")
				got[receivedKey{method.AsString(), path.AsString()}] += dp.Value
			}
		}
	}
	return got
}

func TestRequestLifecycleTracker_RequestsReceived(t *testing.T) {
	t.Parallel()

	tr := newTestRequestLifecycleTracker(t)
	reader := withReceivedCounterReader(t, tr)
	now := time.Now()

	tr.RecordReceived(t.Context(), "create-1", vaulttypes.MethodSecretsCreate, now)
	tr.RecordReceived(t.Context(), "create-2", vaulttypes.MethodSecretsCreate, now)
	tr.RecordReceived(t.Context(), "get-1", vaulttypes.MethodSecretsGet, now)
	tr.RecordReceivedDirect(t.Context(), vaulttypes.MethodSecretsGet)

	assert.Equal(t, map[receivedKey]int64{
		{vaulttypes.MethodSecretsCreate, requestPathOCR}: 2,
		{vaulttypes.MethodSecretsGet, requestPathOCR}:    1,
		{vaulttypes.MethodSecretsGet, requestPathDirect}: 1,
	}, receivedCounts(t, reader))

	tr.mu.Lock()
	defer tr.mu.Unlock()
	assert.Len(t, tr.traces, 3, "only OCR-path requests start a lifecycle trace")
}

func TestRequestLifecycleTracker_RequestsReceived_NilTracker(t *testing.T) {
	t.Parallel()

	var tr *RequestLifecycleTracker
	tr.RecordReceived(t.Context(), "id", vaulttypes.MethodSecretsGet, time.Now())
	tr.RecordReceivedDirect(t.Context(), vaulttypes.MethodSecretsGet)
}
