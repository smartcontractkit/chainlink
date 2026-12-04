package telemetry

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	"github.com/smartcontractkit/chainlink/v2/core/services/synchronization"
)

// TestDomainManager_CloseLeavesNoGoroutines guards the manager's lifecycle: after Close,
// nothing it started may still be running. goleak.VerifyNone is not a test itself — it is
// a check, deferred to the end of this test, that fails if any goroutine started during
// the test is still alive. If someone later adds a background flush/retry loop to the
// manager and forgets to stop it in Close, this test fails with the leaked stack.
//
//nolint:paralleltest // goleak inspects process-wide goroutines and must not race parallel tests.
func TestDomainManager_CloseLeavesNoGoroutines(t *testing.T) {
	defer goleak.VerifyNone(t)

	src := newFakeEmitterSource()
	m, _ := newTestDomainManager(t, src)
	require.NoError(t, m.Start(t.Context()))
	m.GenMonitoringEndpoint("EVM", ethMainnetChainID, "0xabc", synchronization.OCR2Median).SendLog([]byte("p"))
	require.NoError(t, m.Close())
}
