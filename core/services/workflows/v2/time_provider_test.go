package v2

import (
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/protobuf/proto"

	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-common/pkg/metrics"
	"github.com/smartcontractkit/chainlink-common/pkg/workflows/dontime"
	dontimepb "github.com/smartcontractkit/chainlink-common/pkg/workflows/dontime/pb"
	"github.com/smartcontractkit/chainlink/v2/core/logger"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/monitoring"
)

func TestDonTimeProvider_GetDONTime_requestTimeout(t *testing.T) {
	t.Parallel()

	fakeClock := clockwork.NewFakeClock()
	store := dontime.NewStore(dontime.DefaultRequestTimeout)
	provider := NewDonTimeProvider(store, "exec-id", 50*time.Millisecond, logger.TestLogger(t), nil, fakeClock)

	callGetDONTime := func() {
		errCh := make(chan error, 1)
		go func() {
			_, err := provider.GetDONTime()
			errCh <- err
		}()

		err := fakeClock.BlockUntilContext(t.Context(), 1)
		require.NoError(t, err)
		fakeClock.Advance(50 * time.Millisecond)

		require.NoError(t, <-errCh)
	}

	callGetDONTime()

	// A timed-out request must not block subsequent sequence numbers.
	callGetDONTime()
}

func TestDonTimeProvider_GetDONTime_latencyMetric(t *testing.T) {
	t.Parallel()

	const (
		metricName = "platform_engine_dontime_request_duration_seconds"
		resultAttr = "result"
	)

	t.Run("cached response", func(t *testing.T) {
		t.Parallel()

		fakeClock := clockwork.NewFakeClock()
		provider, store, reader := newTestDonTimeProvider(t, 30*time.Second, fakeClock)

		// A previous round already stored a timestamp for this execution.
		deliverDonTime(t, store, "exec-id", 0, 1_700_000_000_000)

		got, err := provider.GetDONTime()
		require.NoError(t, err)
		require.Equal(t, int64(1_700_000_000_000), got.UnixMilli())

		point := singleHistogramPoint(t, reader, metricName)
		require.Equal(t, uint64(1), point.Count)
		require.Zero(t, point.Sum)
		require.Equal(t, "cached", attributeString(t, point, resultAttr))
	})

	t.Run("response after a round", func(t *testing.T) {
		t.Parallel()

		fakeClock := clockwork.NewFakeClock()
		provider, store, reader := newTestDonTimeProvider(t, 30*time.Second, fakeClock)

		type result struct {
			at  time.Time
			err error
		}
		done := make(chan result, 1)
		go func() {
			at, err := provider.GetDONTime()
			done <- result{at: at, err: err}
		}()

		require.Eventually(t, func() bool {
			return store.GetRequest("exec-id") != nil
		}, time.Second, 5*time.Millisecond)

		// The request waits two seconds for the OCR round that produces the time.
		fakeClock.Advance(2 * time.Second)
		deliverDonTime(t, store, "exec-id", 0, 1_700_000_000_000)

		res := <-done
		require.NoError(t, res.err)
		require.Equal(t, int64(1_700_000_000_000), res.at.UnixMilli())

		point := singleHistogramPoint(t, reader, metricName)
		require.Equal(t, uint64(1), point.Count)
		require.InDelta(t, 2.0, point.Sum, 1e-9)
		require.Equal(t, "response", attributeString(t, point, resultAttr))
	})

	t.Run("timeout fallback", func(t *testing.T) {
		t.Parallel()

		fakeClock := clockwork.NewFakeClock()
		provider, _, reader := newTestDonTimeProvider(t, 30*time.Second, fakeClock)

		done := make(chan error, 1)
		go func() {
			_, err := provider.GetDONTime()
			done <- err
		}()

		require.NoError(t, fakeClock.BlockUntilContext(t.Context(), 1))
		fakeClock.Advance(30 * time.Second)
		require.NoError(t, <-done)

		point := singleHistogramPoint(t, reader, metricName)
		require.Equal(t, uint64(1), point.Count)
		require.InDelta(t, 30.0, point.Sum, 1e-9)
		require.Equal(t, "fallback", attributeString(t, point, resultAttr))
	})
}

func newTestDonTimeProvider(t *testing.T, requestTimeout time.Duration, clock clockwork.Clock) (*DonTimeProvider, *dontime.Store, *sdkmetric.ManualReader) {
	t.Helper()

	meter, reader := newTestMeter(t)
	em, err := monitoring.InitMonitoringResourcesWithMeter(meter)
	require.NoError(t, err)

	store := dontime.NewStore(dontime.DefaultRequestTimeout)
	provider := NewDonTimeProvider(
		store,
		"exec-id",
		requestTimeout,
		logger.TestLogger(t),
		monitoring.NewWorkflowsMetricLabeler(metrics.NewLabeler(), em),
		clock,
	).(*DonTimeProvider)

	return provider, store, reader
}

// deliverDonTime sends a consensus outcome through the plugin transmitter, the same path
// that answers a pending DON Time request in production.
func deliverDonTime(t *testing.T, store *dontime.Store, executionID string, seqNum, donTime int64) {
	t.Helper()

	outcome := &dontimepb.Outcome{
		Timestamp: donTime,
		ObservedDonTimes: map[string]*dontimepb.ObservedDonTimes{
			executionID: {TimestampsBySequence: map[int64]int64{seqNum: donTime}},
		},
	}
	report, err := proto.Marshal(outcome)
	require.NoError(t, err)

	transmitter := dontime.NewTransmitter(logger.TestLogger(t), store, "")
	require.NoError(t, transmitter.Transmit(
		t.Context(),
		types.ConfigDigest{},
		1,
		ocr3types.ReportWithInfo[[]byte]{Report: report},
		nil,
	))
}

func singleHistogramPoint(t *testing.T, reader *sdkmetric.ManualReader, name string) metricdata.HistogramDataPoint[float64] {
	t.Helper()

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))

	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			hist, ok := m.Data.(metricdata.Histogram[float64])
			require.True(t, ok, "expected Histogram[float64] for %s, got %T", name, m.Data)
			require.Len(t, hist.DataPoints, 1)
			return hist.DataPoints[0]
		}
	}

	require.FailNow(t, "metric not found", name)
	return metricdata.HistogramDataPoint[float64]{}
}

func attributeString(t *testing.T, point metricdata.HistogramDataPoint[float64], key string) string {
	t.Helper()

	value, ok := point.Attributes.Value(attribute.Key(key))
	require.True(t, ok, "attribute %s not found", key)
	return value.AsString()
}
