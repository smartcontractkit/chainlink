package v2

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// RemoveWasmtimeCleanupLock removes the compile cache cleanup lock left by the previous run.
// wasmtime puts the pid in the lock name and can't take the lock again while that file exists.
// In a container the node has the same pid after every restart, so the cache would never be trimmed.
// Must run before the first module is compiled.
func RemoveWasmtimeCleanupLock() error {
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return fmt.Errorf("failed to resolve user cache dir: %w", err)
	}
	lock := filepath.Join(cacheDir, "wasmtime", fmt.Sprintf(".cleanup.wip-%d", os.Getpid()))
	if err := os.Remove(lock); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
