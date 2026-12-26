package v2

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRemoveWasmtimeCleanupLock(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "xdg"))

	require.NoError(t, RemoveWasmtimeCleanupLock(), "no cache dir yet")

	cacheDir, err := os.UserCacheDir()
	require.NoError(t, err)
	wasmtimeDir := filepath.Join(cacheDir, "wasmtime")
	require.NoError(t, os.MkdirAll(wasmtimeDir, 0o755))
	ownLock := filepath.Join(wasmtimeDir, fmt.Sprintf(".cleanup.wip-%d", os.Getpid()))
	otherLock := filepath.Join(wasmtimeDir, fmt.Sprintf(".cleanup.wip-%d", os.Getpid()+1))
	require.NoError(t, os.WriteFile(ownLock, nil, 0o600))
	require.NoError(t, os.WriteFile(otherLock, nil, 0o600))

	require.NoError(t, RemoveWasmtimeCleanupLock())
	require.NoFileExists(t, ownLock)
	require.FileExists(t, otherLock)
}
