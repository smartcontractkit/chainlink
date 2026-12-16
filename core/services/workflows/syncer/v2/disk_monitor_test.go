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

func TestWasmtimeCacheDiskMonitor_CountsOnlyWasmtimeDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "xdg"))

	cacheDir, err := os.UserCacheDir()
	require.NoError(t, err)
	entryDir := filepath.Join(cacheDir, "wasmtime", "modules", "wasmtime-rev-1")
	require.NoError(t, os.MkdirAll(entryDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(entryDir, "entry"), make([]byte, 1234), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, "other"), make([]byte, 10), 0o600))

	dm, err := NewWasmtimeCacheDiskMonitor(logger.Test(t), 10*time.Millisecond)
	require.NoError(t, err)
	servicetest.Run(t, dm)

	require.Eventually(t, func() bool {
		return testutil.ToFloat64(promWasmtimeCacheDiskUsageBytes) == 1234
	}, 5*time.Second, 10*time.Millisecond)
}
