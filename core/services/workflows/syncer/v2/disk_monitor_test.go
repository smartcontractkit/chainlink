package v2

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services/servicetest"
)

func TestWasmtimeCacheDiskMonitor(t *testing.T) {
	t.Parallel()

	cacheDir := t.TempDir()
	entryDir := filepath.Join(cacheDir, "modules", "wasmtime-rev-1")
	require.NoError(t, os.MkdirAll(entryDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(entryDir, "entry"), make([]byte, 1234), 0o600))

	dm, err := NewWasmtimeCacheDiskMonitor(logger.Test(t), cacheDir, 10*time.Millisecond)
	require.NoError(t, err)
	servicetest.Run(t, dm)

	require.Eventually(t, func() bool {
		return testutil.ToFloat64(promWasmtimeCacheDiskUsageBytes) == 1234
	}, 5*time.Second, 10*time.Millisecond)
}
