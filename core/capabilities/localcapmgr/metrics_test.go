package localcapmgr

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"
	"github.com/smartcontractkit/chainlink/v2/core/services/job"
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
// (e.g. "capability_id=a@1.0.0,don_id=1,family=other").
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

// TestRunningGauge asserts the gauge follows each capability through start, restart and stop across reconciles.
func TestRunningGauge(t *testing.T) {
	t.Parallel()

	const (
		capA   = "a@1.0.0"
		capEVM = "evm:ChainSelector:1@1.0.0"
	)
	cfgV1 := mustMarshalCapConfig(t, map[string]string{"version": "1"})
	cfgV2 := mustMarshalCapConfig(t, map[string]string{"version": "2"})

	type step struct {
		caps      map[string][]byte // capability ID to on-chain config on DON 1
		failStart bool
	}

	tests := []struct {
		name  string
		steps []step
		want  map[string]int64
	}{
		{
			name:  "start",
			steps: []step{{caps: map[string][]byte{capA: cfgV1}}},
			want:  map[string]int64{"capability_id=a@1.0.0,don_id=1,family=other": 1},
		},
		{
			name:  "restart after config change stays running",
			steps: []step{{caps: map[string][]byte{capA: cfgV1}}, {caps: map[string][]byte{capA: cfgV2}}},
			want:  map[string]int64{"capability_id=a@1.0.0,don_id=1,family=other": 1},
		},
		{
			name:  "failed restart after config change",
			steps: []step{{caps: map[string][]byte{capA: cfgV1}}, {caps: map[string][]byte{capA: cfgV2}, failStart: true}},
			want:  map[string]int64{"capability_id=a@1.0.0,don_id=1,family=other": 0},
		},
		{
			name:  "removed from DON",
			steps: []step{{caps: map[string][]byte{capA: cfgV1}}, {caps: nil}},
			want:  map[string]int64{"capability_id=a@1.0.0,don_id=1,family=other": 0},
		},
		{
			name:  "never starts",
			steps: []step{{caps: map[string][]byte{capA: cfgV1}, failStart: true}},
			want:  map[string]int64{"capability_id=a@1.0.0,don_id=1,family=other": 0},
		},
		{
			name:  "chain capability carries its family",
			steps: []step{{caps: map[string][]byte{capEVM: cfgV1}}},
			want:  map[string]int64{"capability_id=evm:ChainSelector:1@1.0.0,don_id=1,family=evm": 1},
		},
		{
			name:  "not allowlisted",
			steps: []step{{caps: map[string][]byte{"b@1.0.0": cfgV1}}},
			want:  map[string]int64{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			m, reader := newTestMetrics(t)
			var failStart bool
			mgr := &localCapabilityManager{
				lggr:     testLogger(t),
				localCfg: &testLocalCapabilities{allowlisted: map[string]bool{capA: true, capEVM: true}},
				newServicesFn: func(ctx context.Context, capID string, donID uint32, command, configJSON string, ocr3Config *ocrtypes.ContractConfig) ([]job.ServiceCtx, error) {
					if failStart {
						return failingServiceBuilder(ctx, capID, donID, command, configJSON, ocr3Config)
					}
					return noopServiceBuilder(ctx, capID, donID, command, configJSON, ocr3Config)
				},
				runningCapabilities: make(map[string]*runningCapability),
				metrics:             m,
			}

			for _, s := range tt.steps {
				failStart = s.failStart
				configs := make(map[string]registry.CapabilityConfiguration, len(s.caps))
				for id, cfg := range s.caps {
					configs[id] = registry.CapabilityConfiguration{Config: cfg}
				}
				dons := []registry.DON{{DON: capabilities.DON{ID: 1}, CapabilityConfigurations: configs}}
				require.NoError(t, mgr.Reconcile(t.Context(), dons, nil))
			}

			got := collectGauge(t, reader, "platform_capability_running")
			assert.Equal(t, tt.want, got, "platform_capability_running")
		})
	}
}

// TestRunningGauge_Close asserts shutdown drops every running capability to 0.
func TestRunningGauge_Close(t *testing.T) {
	t.Parallel()

	m, reader := newTestMetrics(t)
	m.recordRunning(t.Context(), "cap1@1.0.0", 1, true)
	m.recordRunning(t.Context(), "cap2@1.0.0", 2, true)
	mgr := &localCapabilityManager{
		lggr: testLogger(t),
		runningCapabilities: map[string]*runningCapability{
			"cap1@1.0.0:1": {capID: "cap1@1.0.0", donID: 1, services: []job.ServiceCtx{&mockService{}}},
			"cap2@1.0.0:2": {capID: "cap2@1.0.0", donID: 2, services: []job.ServiceCtx{&mockService{}}},
		},
		metrics: m,
	}
	require.NoError(t, mgr.Start(t.Context()))
	require.NoError(t, mgr.Close())

	got := collectGauge(t, reader, "platform_capability_running")
	want := map[string]int64{"capability_id=cap1@1.0.0,don_id=1,family=other": 0, "capability_id=cap2@1.0.0,don_id=2,family=other": 0}
	assert.Equal(t, want, got, "platform_capability_running")
}
