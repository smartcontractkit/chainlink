package localcapmgr

import (
	"context"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/smartcontractkit/chainlink-common/pkg/beholder"
)

const (
	keyCapabilityID   = "capability_id"
	keyDivergenceKind = "kind"
	keyConfigSource   = "config_source"
	keyFamily         = "family"

	configSourceOnchain  = "onchain"
	configSourceOffchain = "offchain"
)

type metrics struct {
	launchesTotal  metric.Int64Counter
	stopsTotal     metric.Int64Counter
	configUpdates  metric.Int64Counter
	launchDuration metric.Float64Histogram
	runningGauge   metric.Int64Gauge

	// The applied version is emitted by the cresettings delegate.
	offchainDivergences metric.Int64Gauge

	gateEnabled      metric.Int64Gauge
	runningBySource  metric.Int64Gauge
	runningByFamily  metric.Int64Gauge
	reconcileSkipped metric.Int64Counter
}

func newMetrics() (*metrics, error) {
	meter := beholder.GetMeter()

	launchesTotal, err := meter.Int64Counter("platform_capability_launches_total",
		metric.WithDescription("Total capabilities started via registry"))
	if err != nil {
		return nil, err
	}

	stopsTotal, err := meter.Int64Counter("platform_capability_stops_total",
		metric.WithDescription("Total capabilities stopped via registry"))
	if err != nil {
		return nil, err
	}

	configUpdates, err := meter.Int64Counter("platform_capability_config_updates_total",
		metric.WithDescription("Total config updates received"))
	if err != nil {
		return nil, err
	}

	launchDuration, err := meter.Float64Histogram("platform_capability_launch_duration_seconds",
		metric.WithDescription("Time to start a capability"))
	if err != nil {
		return nil, err
	}

	runningGauge, err := meter.Int64Gauge("platform_capability_running",
		metric.WithDescription("Currently running capabilities"))
	if err != nil {
		return nil, err
	}

	offchainDivergences, err := meter.Int64Gauge("platform_offchain_registry_divergences",
		metric.WithDescription("Allowlisted capabilities whose offchain config is missing or differs from on-chain, by kind"))
	if err != nil {
		return nil, err
	}

	gateEnabled, err := meter.Int64Gauge("platform_offchain_registry_gate_enabled",
		metric.WithDescription("1 when [Capabilities.Local] UseOffchainRegistry is enabled on this node, else 0"))
	if err != nil {
		return nil, err
	}

	runningBySource, err := meter.Int64Gauge("platform_capability_running_by_source",
		metric.WithDescription("Currently running capabilities by spec config source (onchain or offchain)"))
	if err != nil {
		return nil, err
	}

	runningByFamily, err := meter.Int64Gauge("platform_capability_running_by_family",
		metric.WithDescription("Currently running capabilities by family: evm, aptos, stellar, solana, or other. Chain families are always reported, 0 when none run"))
	if err != nil {
		return nil, err
	}

	reconcileSkipped, err := meter.Int64Counter("platform_offchain_registry_reconcile_skipped_total",
		metric.WithDescription("Reconciles skipped because the offchain cutover is enabled but no payload is applied"))
	if err != nil {
		return nil, err
	}

	return &metrics{
		launchesTotal:       launchesTotal,
		stopsTotal:          stopsTotal,
		configUpdates:       configUpdates,
		launchDuration:      launchDuration,
		runningGauge:        runningGauge,
		offchainDivergences: offchainDivergences,
		gateEnabled:         gateEnabled,
		runningBySource:     runningBySource,
		runningByFamily:     runningByFamily,
		reconcileSkipped:    reconcileSkipped,
	}, nil
}

func (m *metrics) recordLaunch(ctx context.Context, capID string, duration time.Duration) {
	attrs := metric.WithAttributes(attribute.String(keyCapabilityID, capID))
	m.launchesTotal.Add(ctx, 1, attrs)
	m.launchDuration.Record(ctx, duration.Seconds(), attrs)
}

func (m *metrics) recordStop(ctx context.Context, capID string) {
	attrs := metric.WithAttributes(attribute.String(keyCapabilityID, capID))
	m.stopsTotal.Add(ctx, 1, attrs)
}

func (m *metrics) recordConfigUpdate(ctx context.Context, capID string) {
	attrs := metric.WithAttributes(attribute.String(keyCapabilityID, capID))
	m.configUpdates.Add(ctx, 1, attrs)
}

func (m *metrics) recordRunning(ctx context.Context, count int64) {
	m.runningGauge.Record(ctx, count)
}

func (m *metrics) recordGate(ctx context.Context, enabled bool) {
	var v int64
	if enabled {
		v = 1
	}
	m.gateEnabled.Record(ctx, v)
}

func (m *metrics) recordReconcileSkipped(ctx context.Context) {
	m.reconcileSkipped.Add(ctx, 1)
}

// recordRunningBySource records how many running capabilities were launched from each source.
func (m *metrics) recordRunningBySource(ctx context.Context, onchain, offchain int64) {
	m.runningBySource.Record(ctx, onchain, metric.WithAttributes(attribute.String(keyConfigSource, configSourceOnchain)))
	m.runningBySource.Record(ctx, offchain, metric.WithAttributes(attribute.String(keyConfigSource, configSourceOffchain)))
}

// chainFamilies are the capability ID families reported individually by recordRunningByFamily.
var chainFamilies = []string{"evm", "aptos", "stellar", "solana"}

const familyOther = "other"

// countRunningByFamily counts running capabilities per family. A chain capability ID is
// "<family>:ChainSelector:<n>@<version>"; everything else counts as "other". Every chain family is
// present, with 0 when none runs, so an alert can tell "none running" from "no data".
func countRunningByFamily(running map[string]*runningCapability) map[string]int64 {
	counts := map[string]int64{familyOther: 0}
	for _, family := range chainFamilies {
		counts[family] = 0
	}
	for _, rc := range running {
		family := familyOther
		if prefix, _, ok := strings.Cut(rc.capID, ":"); ok && slices.Contains(chainFamilies, prefix) {
			family = prefix
		}
		counts[family]++
	}
	return counts
}

// recordRunningByFamily records how many running capabilities belong to each family.
func (m *metrics) recordRunningByFamily(ctx context.Context, counts map[string]int64) {
	for family, count := range counts {
		m.runningByFamily.Record(ctx, count, metric.WithAttributes(attribute.String(keyFamily, family)))
	}
}

// recordOffchainDivergences records the current divergence count per kind.
func (m *localCapabilityManager) recordOffchainDivergences(ctx context.Context, divergences map[string]int64) {
	for kind, count := range divergences {
		m.metrics.offchainDivergences.Record(ctx, count, metric.WithAttributes(attribute.String(keyDivergenceKind, kind)))
	}
}
