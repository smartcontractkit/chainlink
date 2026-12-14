package helpers

import (
	"context"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	otlpcommon "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/grpc"
)

// OTLPMetricsSink is a minimal OTLP/gRPC metrics receiver. Nodes' Beholder
// clients export OTel metrics to Telemetry.Endpoint (<host>:4317), so starting
// this sink on the host makes the node's own telemetry-manager counters
// (telemetry_messages_*) observable to tests.
//
// OTel counters are cumulative, so the sink keeps the latest (max) value per
// series: increments exported before the sink started are still reflected.
type OTLPMetricsSink struct {
	colmetrics.UnimplementedMetricsServiceServer

	mu     sync.Mutex
	series map[string]*otlpSeries
}

// Nodes share the OTLP endpoint for logs and metrics; acknowledge logs so the
// metrics-only test receiver does not cause unknown-service error loops.
type otlpLogsSink struct {
	collogs.UnimplementedLogsServiceServer
}

func (otlpLogsSink) Export(context.Context, *collogs.ExportLogsServiceRequest) (*collogs.ExportLogsServiceResponse, error) {
	return &collogs.ExportLogsServiceResponse{}, nil
}

type otlpSeries struct {
	name          string
	metricAttrs   map[string]string
	resourceAttrs map[string]string
	value         int64
}

// StartOTLPMetricsSink serves a sink on addr (e.g. "0.0.0.0:4317") in the
// background and stops it on test cleanup.
func StartOTLPMetricsSink(t *testing.T, addr string) *OTLPMetricsSink {
	t.Helper()
	sink := &OTLPMetricsSink{series: map[string]*otlpSeries{}}
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
	require.NoError(t, err, "OTLP metrics sink listen (is something else on this port, e.g. the observability stack?)")
	srv := grpc.NewServer()
	colmetrics.RegisterMetricsServiceServer(srv, sink)
	collogs.RegisterLogsServiceServer(srv, otlpLogsSink{})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return sink
}

// Export implements the OTLP metrics service.
func (s *OTLPMetricsSink) Export(_ context.Context, req *colmetrics.ExportMetricsServiceRequest) (*colmetrics.ExportMetricsServiceResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rm := range req.GetResourceMetrics() {
		resourceAttrs := attrsToMap(rm.GetResource().GetAttributes())
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				sum := m.GetSum()
				if sum == nil {
					continue
				}
				for _, dp := range sum.GetDataPoints() {
					metricAttrs := attrsToMap(dp.GetAttributes())
					key := seriesKey(m.GetName(), metricAttrs, resourceAttrs)
					v := dp.GetAsInt()
					if existing, ok := s.series[key]; ok {
						if v > existing.value {
							existing.value = v
						}
					} else {
						s.series[key] = &otlpSeries{name: m.GetName(), metricAttrs: metricAttrs, resourceAttrs: resourceAttrs, value: v}
					}
				}
			}
		}
	}
	return &colmetrics.ExportMetricsServiceResponse{}, nil
}

// HasResource reports whether any metric series has all the given resource attributes.
func (s *OTLPMetricsSink) HasResource(wantResource map[string]string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, series := range s.series {
		if containsAll(series.resourceAttrs, wantResource) {
			return true
		}
	}
	return false
}

// Counter returns the sum of the latest cumulative values of the named counter
// over series whose metric attributes include wantMetric and whose resource
// attributes include wantResource. Empty maps match everything; a missing
// counter reads as 0.
func (s *OTLPMetricsSink) Counter(name string, wantMetric, wantResource map[string]string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var total int64
	for _, series := range s.series {
		if series.name != name {
			continue
		}
		if containsAll(series.metricAttrs, wantMetric) && containsAll(series.resourceAttrs, wantResource) {
			total += series.value
		}
	}
	return total
}

func attrsToMap(kvs []*otlpcommon.KeyValue) map[string]string {
	out := make(map[string]string, len(kvs))
	for _, kv := range kvs {
		out[kv.GetKey()] = kv.GetValue().GetStringValue()
	}
	return out
}

func containsAll(have, want map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

func seriesKey(name string, metricAttrs, resourceAttrs map[string]string) string {
	var b strings.Builder
	b.WriteString(name)
	for _, attrs := range []map[string]string{metricAttrs, resourceAttrs} {
		keys := make([]string, 0, len(attrs))
		for k := range attrs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "|%s=%s", k, attrs[k])
		}
		b.WriteString(";")
	}
	return b.String()
}
