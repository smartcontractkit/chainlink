package v2

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/smartcontractkit/chainlink-common/pkg/workflows/wasm/host"

	"github.com/smartcontractkit/chainlink/v2/core/config"
	"github.com/smartcontractkit/chainlink/v2/core/utils"
)

const wasmtimeConfigFile = "wasmtime.toml"

// ConfigureWasmtimeCache writes the wasmtime cache config to rootDir, points the wasm engine to it and
// returns the cache dir. Must run before the first module is compiled.
func ConfigureWasmtimeCache(rootDir string, cfg config.WasmtimeCache) (string, error) {
	cacheDir := cfg.Dir()
	if cacheDir == "" {
		userCacheDir, err := os.UserCacheDir()
		if err != nil {
			return "", fmt.Errorf("failed to resolve user cache dir: %w", err)
		}
		cacheDir = filepath.Join(userCacheDir, "wasmtime")
	}

	if err := removeWasmtimeCleanupLock(cacheDir); err != nil {
		return "", fmt.Errorf("failed to remove wasmtime cleanup lock: %w", err)
	}

	configPath := filepath.Join(rootDir, wasmtimeConfigFile)
	content := fmt.Sprintf("[cache]\ndirectory = %q\nfiles-total-size-soft-limit = \"%d\"\n", cacheDir, cfg.SizeLimit())
	if err := utils.WriteFileWithMaxPerms(configPath, []byte(content), 0o600); err != nil {
		return "", fmt.Errorf("failed to write wasmtime config: %w", err)
	}
	host.SetCacheConfigPath(configPath)
	return cacheDir, nil
}

// removeWasmtimeCleanupLock removes the compile cache cleanup lock left by the previous run.
// wasmtime puts the pid in the lock name and can't take the lock again while that file exists.
// In a container the node has the same pid after every restart, so the cache would never be trimmed.
func removeWasmtimeCleanupLock(cacheDir string) error {
	err := os.Remove(filepath.Join(cacheDir, fmt.Sprintf(".cleanup.wip-%d", os.Getpid())))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
