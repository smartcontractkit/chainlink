package v2

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/smartcontractkit/chainlink-common/pkg/diskmonitor"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
)

// NewWorkflowModuleCacheDiskMonitor measures cacheDir on tickInterval and exports disk usage
// to both Beholder telemetry and the node /metrics endpoint.
func NewWorkflowModuleCacheDiskMonitor(
	lggr logger.Logger,
	cacheDir string,
	tickInterval time.Duration,
) (*diskmonitor.DiskMonitor, error) {
	return diskmonitor.NewDiskMonitor(
		lggr,
		cacheDir,
		GaugeWorkflowModuleCacheDiskUsageBytes,
		tickInterval,
		diskmonitor.WithPrometheusGauge(promModuleCacheDiskUsageBytes),
	)
}

// NewWasmtimeCacheDiskMonitor measures the wasmtime compile cache. Without a cache config file
// wasmtime keeps it in $XDG_CACHE_HOME/wasmtime (or ~/.cache/wasmtime) on Linux, which is where
// os.UserCacheDir points too.
func NewWasmtimeCacheDiskMonitor(
	lggr logger.Logger,
	tickInterval time.Duration,
) (*diskmonitor.DiskMonitor, error) {
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return nil, fmt.Errorf("failed to resolve user cache dir: %w", err)
	}
	return diskmonitor.NewDiskMonitor(
		lggr,
		filepath.Join(cacheDir, "wasmtime"),
		GaugeWasmtimeCacheDiskUsageBytes,
		tickInterval,
		diskmonitor.WithPrometheusGauge(promWasmtimeCacheDiskUsageBytes),
	)
}
