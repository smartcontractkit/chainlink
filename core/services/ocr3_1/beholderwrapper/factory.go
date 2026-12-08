package beholderwrapper

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel/metric"

	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
)

var _ ocr3_1types.ReportingPluginFactory[any] = &ReportingPluginFactory[any]{}

type ReportingPluginFactory[RI any] struct {
	wrapped ocr3_1types.ReportingPluginFactory[RI]
	lggr    logger.Logger
	plugin  string
	meter   metric.Meter
}

func NewReportingPluginFactory[RI any](
	wrapped ocr3_1types.ReportingPluginFactory[RI],
	lggr logger.Logger,
	plugin string,
	meter metric.Meter,
) *ReportingPluginFactory[RI] {
	return &ReportingPluginFactory[RI]{
		wrapped: wrapped,
		lggr:    lggr,
		plugin:  plugin,
		meter:   meter,
	}
}

func (r ReportingPluginFactory[RI]) NewReportingPlugin(ctx context.Context, config ocr3types.ReportingPluginConfig, fetcher ocr3_1types.BlobBroadcastFetcher) (ocr3_1types.ReportingPlugin[RI], ocr3_1types.ReportingPluginInfo, error) {
	m, err := newPluginMetrics(r.meter, r.plugin, config.ConfigDigest.String())
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create plugin metrics: %w", err)
	}
	var wrappedFetcher ocr3_1types.BlobBroadcastFetcher
	if fetcher != nil {
		wrappedFetcher = &instrumentedBlobBroadcastFetcher{
			inner:                   fetcher,
			metrics:                 m,
			instrumentedBlobFetcher: instrumentedBlobFetcher{inner: fetcher, metrics: m},
		}
	}
	plugin, info, err := r.wrapped.NewReportingPlugin(ctx, config, wrappedFetcher)
	if err != nil {
		return nil, nil, err
	}
	r.lggr.Infow("Wrapping OCR3_1 ReportingPlugin with beholder metrics reporter",
		"configDigest", config.ConfigDigest,
	)
	return newReportingPlugin(plugin, m), info, nil
}

var _ ocr3_1types.ReportingPluginFactory2[any] = &ReportingPluginFactory2[any]{}

// ReportingPluginFactory2 is ReportingPluginFactory for ocr3_1types.ReportingPluginFactory2.
type ReportingPluginFactory2[RI any] struct {
	wrapped ocr3_1types.ReportingPluginFactory2[RI]
	lggr    logger.Logger
	plugin  string
	meter   metric.Meter
}

func NewReportingPluginFactory2[RI any](
	wrapped ocr3_1types.ReportingPluginFactory2[RI],
	lggr logger.Logger,
	plugin string,
	meter metric.Meter,
) *ReportingPluginFactory2[RI] {
	return &ReportingPluginFactory2[RI]{
		wrapped: wrapped,
		lggr:    lggr,
		plugin:  plugin,
		meter:   meter,
	}
}

func (r ReportingPluginFactory2[RI]) NewReportingPlugin(ctx context.Context, config ocr3types.ReportingPluginConfig, fetcher ocr3_1types.BlobBroadcastFetcher, kv ocr3_1types.ReadOnlyKeyValueState) (ocr3_1types.ReportingPlugin[RI], ocr3_1types.ReportingPluginInfo, error) {
	m, err := newPluginMetrics(r.meter, r.plugin, config.ConfigDigest.String())
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create plugin metrics: %w", err)
	}
	var wrappedFetcher ocr3_1types.BlobBroadcastFetcher
	if fetcher != nil {
		wrappedFetcher = &instrumentedBlobBroadcastFetcher{
			inner:                   fetcher,
			metrics:                 m,
			instrumentedBlobFetcher: instrumentedBlobFetcher{inner: fetcher, metrics: m},
		}
	}
	plugin, info, err := r.wrapped.NewReportingPlugin(ctx, config, wrappedFetcher, kv)
	if err != nil {
		return nil, nil, err
	}
	r.lggr.Infow("Wrapping OCR3_1 ReportingPlugin with beholder metrics reporter",
		"configDigest", config.ConfigDigest,
	)
	return newReportingPlugin(plugin, m), info, nil
}
