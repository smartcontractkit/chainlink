package v2_test

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink-common/pkg/workflows/wasm/host"
	sdkpb "github.com/smartcontractkit/chainlink-protos/cre/go/sdk"
	v2 "github.com/smartcontractkit/chainlink/v2/core/services/workflows/v2"
	"github.com/smartcontractkit/chainlink/v2/core/utils/matches"
)

// TestEngine_UserLogChan_NotSizedFromHugeLimit guards against the user-log channel's buffer
// scaling with LogEventLimit. make(chan) preallocates the whole buffer, so an effectively
// unbounded limit (math.MaxInt32 under `cre workflow simulate --limits none`) used to allocate
// ~16 GiB per execution and per trigger subscription. The limit is still enforced per line by
// LogEvent.Check; the buffer is only a burst absorber.
//
// Not parallel on purpose: it measures process-wide live heap, and non-parallel tests run
// without parallel tests in flight.
func TestEngine_UserLogChan_NotSizedFromHugeLimit(t *testing.T) {
	// 1<<26 pointers is 512 MiB if the buffer follows the limit. Large enough to be unmistakable,
	// small enough not to risk the test host.
	const hugeLimit = 1 << 26
	const maxAllowedGrowth = 64 << 20 // 64 MiB

	for _, mode := range dropPathModes {
		t.Run(string(mode), func(t *testing.T) {
			harness := newDropPathHarness(t, mode, func(cfg *v2.EngineConfig) {
				cfg.LocalLimiters.LogEvent = limits.NewUpperBoundLimiter[int](hugeLimit)
			})

			runtime.GC()
			var before runtime.MemStats
			runtime.ReadMemStats(&before)

			grew := make(chan uint64, 1)
			harness.module.EXPECT().Execute(matches.AnyContext, mock.Anything, mock.Anything).
				Run(func(_ context.Context, _ *sdkpb.ExecuteRequest, _ host.ExecutionHelper) {
					// The execution's user-log channel is live while Execute runs.
					var during runtime.MemStats
					runtime.ReadMemStats(&during)
					grew <- during.HeapAlloc - min(during.HeapAlloc, before.HeapAlloc)
				}).
				Return(nil, nil).Once()
			harness.deliver(capabilities.TriggerResponse{
				Event: capabilities.TriggerEvent{TriggerType: "basic-trigger@1.0.0", ID: "event_log_buffer"},
			})

			select {
			case g := <-grew:
				assert.Less(t, g, uint64(maxAllowedGrowth),
					"live heap grew by %d MiB during execution; the user-log channel buffer must not scale with LogEventLimit", g>>20)
			case <-time.After(10 * time.Second):
				require.Fail(t, "execution never started")
			}
		})
	}
}
