package llo

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
)

const (
	gaugeKeyValueStoreDiskUsageBytes = "llo_key_value_store_disk_usage_bytes"
	diskMonitorTickInterval          = time.Minute

	// configDigestLabelTotal labels the size of the whole job directory, every
	// config digest included.
	configDigestLabelTotal = "total"
	// keyValueDatabaseSuffix is the suffix libocr's pebble factory gives the
	// directory of each config digest.
	keyValueDatabaseSuffix = ".db"
)

var promKeyValueStoreDiskUsageBytes = promauto.NewGaugeVec(prometheus.GaugeOpts{
	Name: gaugeKeyValueStoreDiskUsageBytes,
	Help: "On-disk bytes of the LLO v31 key value store of a job, per config digest and in total",
}, []string{"externalJobID", "configDigest"})

// KeyValueStoreDiskMonitor measures the key value store directory of one LLO
// job. It reports the size of each config digest database and the size of the
// whole directory, which keeps the databases of retired config digests until
// they are removed by hand.
type KeyValueStoreDiskMonitor struct {
	services.Service
	eng *services.Engine

	dir           string
	externalJobID string
	gauge         metric.Int64Gauge

	// digests holds the config digests with a live Prometheus series. Only the
	// tick goroutine touches it.
	digests map[string]struct{}
}

func NewKeyValueStoreDiskMonitor(lggr logger.Logger, meter metric.Meter, dir string, externalJobID string) (*KeyValueStoreDiskMonitor, error) {
	g, err := meter.Int64Gauge(gaugeKeyValueStoreDiskUsageBytes)
	if err != nil {
		return nil, fmt.Errorf("int64 gauge %q: %w", gaugeKeyValueStoreDiskUsageBytes, err)
	}
	m := &KeyValueStoreDiskMonitor{
		dir:           dir,
		externalJobID: externalJobID,
		gauge:         g,
		digests:       map[string]struct{}{},
	}
	m.Service, m.eng = services.Config{
		Name:  "LLOKeyValueStoreDiskMonitor",
		Start: m.start,
	}.NewServiceEngine(logger.With(lggr, "dir", dir))
	return m, nil
}

func (m *KeyValueStoreDiskMonitor) start(context.Context) error {
	m.eng.GoTick(services.TickerConfig{}.NewTicker(diskMonitorTickInterval), m.measure)
	return nil
}

// Close stops the monitor and removes the job's series so a deleted job does
// not leave stale values.
func (m *KeyValueStoreDiskMonitor) Close() error {
	err := m.Service.Close()
	promKeyValueStoreDiskUsageBytes.DeletePartialMatch(prometheus.Labels{"externalJobID": m.externalJobID})
	return err
}

func (m *KeyValueStoreDiskMonitor) measure(ctx context.Context) {
	total, perDigest, err := keyValueStoreDiskUsage(m.dir)
	if err != nil {
		m.eng.Errorw("Failed to measure key value store disk usage", "err", err)
		return
	}

	m.record(ctx, configDigestLabelTotal, total)
	for digest, size := range perDigest {
		m.record(ctx, digest, size)
	}

	// Drop the series of databases removed since the last tick.
	for digest := range m.digests {
		if _, ok := perDigest[digest]; !ok {
			promKeyValueStoreDiskUsageBytes.DeleteLabelValues(m.externalJobID, digest)
			delete(m.digests, digest)
		}
	}
	for digest := range perDigest {
		m.digests[digest] = struct{}{}
	}
}

func (m *KeyValueStoreDiskMonitor) record(ctx context.Context, configDigest string, size int64) {
	promKeyValueStoreDiskUsageBytes.WithLabelValues(m.externalJobID, configDigest).Set(float64(size))
	m.gauge.Record(ctx, size, metric.WithAttributes(
		attribute.String("externalJobID", m.externalJobID),
		attribute.String("configDigest", configDigest),
	))
}

// keyValueStoreDiskUsage sums the regular file sizes under dir, in total and
// per <configDigest>.db directory. Entries that vanish during the walk are
// skipped, since pebble removes files while compacting.
func keyValueStoreDiskUsage(dir string) (total int64, perDigest map[string]int64, err error) {
	perDigest = map[string]int64{}
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if errors.Is(walkErr, fs.ErrNotExist) {
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		info, infoErr := d.Info()
		if errors.Is(infoErr, fs.ErrNotExist) {
			return nil
		}
		if infoErr != nil {
			return infoErr
		}
		size := info.Size()
		total += size

		rel, relErr := filepath.Rel(dir, path)
		if relErr != nil {
			return relErr
		}
		top, _, nested := strings.Cut(filepath.ToSlash(rel), "/")
		if nested && strings.HasSuffix(top, keyValueDatabaseSuffix) {
			perDigest[strings.TrimSuffix(top, keyValueDatabaseSuffix)] += size
		}
		return nil
	})
	return total, perDigest, err
}
