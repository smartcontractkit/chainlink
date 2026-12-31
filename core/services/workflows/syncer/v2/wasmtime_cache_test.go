package v2

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/workflows/wasm/host"
	"github.com/smartcontractkit/chainlink/v2/core/utils"
)

type wasmtimeCacheConfig struct{ dir string }

func (c wasmtimeCacheConfig) Dir() string               { return c.dir }
func (c wasmtimeCacheConfig) SizeLimit() utils.FileSize { return 12 * utils.GB }

func TestConfigureWasmtimeCache(t *testing.T) {
	t.Cleanup(func() {
		host.CloseEngine()
		host.SetCacheConfigPath("")
	})

	t.Run("engine uses the configured dir", func(t *testing.T) { //nolint:paralleltest // uses the process-global wasm engine
		host.CloseEngine()
		rootDir := t.TempDir()
		want := filepath.Join(t.TempDir(), "cache")

		dir, err := ConfigureWasmtimeCache(rootDir, wasmtimeCacheConfig{dir: want})
		require.NoError(t, err)
		require.Equal(t, want, dir)

		content, err := os.ReadFile(filepath.Join(rootDir, wasmtimeConfigFile))
		require.NoError(t, err)
		require.Contains(t, string(content), `files-total-size-soft-limit = "12000000000"`)

		host.GetEngine(logger.Test(t))
		require.DirExists(t, want)
	})

	t.Run("empty dir falls back to the user cache dir", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_CACHE_HOME", "")
		userCacheDir, err := os.UserCacheDir()
		require.NoError(t, err)

		dir, err := ConfigureWasmtimeCache(t.TempDir(), wasmtimeCacheConfig{})
		require.NoError(t, err)
		require.Equal(t, filepath.Join(userCacheDir, "wasmtime"), dir)
	})

	t.Run("removes only its own cleanup lock", func(t *testing.T) { //nolint:paralleltest // sets the process-global wasm cache config path
		cacheDir := t.TempDir()
		ownLock := filepath.Join(cacheDir, fmt.Sprintf(".cleanup.wip-%d", os.Getpid()))
		otherLock := filepath.Join(cacheDir, fmt.Sprintf(".cleanup.wip-%d", os.Getpid()+1))
		require.NoError(t, os.WriteFile(ownLock, nil, 0o600))
		require.NoError(t, os.WriteFile(otherLock, nil, 0o600))

		_, err := ConfigureWasmtimeCache(t.TempDir(), wasmtimeCacheConfig{dir: cacheDir})
		require.NoError(t, err)
		require.NoFileExists(t, ownLock)
		require.FileExists(t, otherLock)
	})
}
