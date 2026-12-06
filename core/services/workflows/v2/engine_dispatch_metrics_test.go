package v2_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"

	"github.com/smartcontractkit/chainlink/v2/core/internal/testutils"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/monitoring"
)

const dispatchedTotalMetric = "platform_engine_trigger_event_dispatched_total"

// TestEngine_DispatchPath asserts that each engine counts the events it dispatches under its own path, once per
// event, so the two can be told apart while workflows move from one to the other. The consensus path is asserted end
// to end in the system tests, by Test_CRE_V2_ShadowTriggerMode.
func TestEngine_DispatchPath(t *testing.T) {
	t.Parallel()

	wantPath := map[lifecycleEngineMode]string{
		lifecycleLegacy:      monitoring.TriggerDispatchPathLegacyEngine,
		lifecycleCoordinated: monitoring.TriggerDispatchPathCoordinator,
	}
	for mode, path := range wantPath {
		t.Run(string(mode), func(t *testing.T) {
			t.Parallel()
			meter := newDropMeter(t)
			h := newEngineLifecycleHarness(t, mode, withMeter(meter.meter))
			h.start()

			const events = 2
			for range events {
				h.deliver(testutils.WaitTimeout(t))
			}
			require.Eventually(t, func() bool { return h.moduleExecutions.Load() == events }, testutils.WaitTimeout(t), 5*time.Millisecond)

			byPath := map[string]int64{}
			for _, dp := range meter.dataPoints(t, dispatchedTotalMetric) {
				p, _ := dp.Attributes.Value(attribute.Key("path"))
				byPath[p.AsString()] += dp.Value
			}
			assert.Equal(t, map[string]int64{path: events}, byPath)
		})
	}
}
