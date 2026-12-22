package llo

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
)

func writeFile(t *testing.T, path string, size int) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, make([]byte, size), 0o600))
}

func TestKeyValueStoreDiskMonitor(t *testing.T) {
	const (
		externalJobID = "7f6a6c2e-0c1b-4b52-9d0e-3c4f5a6b7c8d"
		digestA       = "000a" // shortened digests, the monitor only needs the directory name
		digestB       = "000b"
	)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, digestA+".db", "000001.sst"), 100)
	writeFile(t, filepath.Join(dir, digestA+".db", "MANIFEST-000001"), 10)
	writeFile(t, filepath.Join(dir, digestB+".db", "000002.sst"), 50)
	writeFile(t, filepath.Join(dir, "stray"), 7)

	m, err := NewKeyValueStoreDiskMonitor(logger.Test(t), dir, externalJobID)
	require.NoError(t, err)

	value := func(configDigest string) float64 {
		return testutil.ToFloat64(promKeyValueStoreDiskUsageBytes.WithLabelValues(externalJobID, configDigest))
	}

	// measure runs directly, before Start, so no tick goroutine shares the
	// monitor's state with the test.
	m.measure(t.Context())
	require.Equal(t, 3, testutil.CollectAndCount(promKeyValueStoreDiskUsageBytes))
	require.InDelta(t, 167, value(configDigestLabelTotal), 0)
	require.InDelta(t, 110, value(digestA), 0)
	require.InDelta(t, 50, value(digestB), 0)

	t.Run("removed database drops its series", func(t *testing.T) {
		require.NoError(t, os.RemoveAll(filepath.Join(dir, digestB+".db")))
		m.measure(t.Context())
		require.Equal(t, 2, testutil.CollectAndCount(promKeyValueStoreDiskUsageBytes))
		require.InDelta(t, 117, value(configDigestLabelTotal), 0)
	})

	t.Run("close removes every series of the job", func(t *testing.T) {
		require.NoError(t, m.Start(t.Context()))
		require.NoError(t, m.Close())
		require.Equal(t, 0, testutil.CollectAndCount(promKeyValueStoreDiskUsageBytes))
	})
}
