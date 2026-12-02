package beholderwrapper

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"

	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink/v2/core/logger"
)

func Test_WrapperFactory(t *testing.T) {
	t.Parallel()
	validFactory := NewReportingPluginFactory(
		&fakeFactory[uint]{},
		logger.TestLogger(t),
		"plugin",
		noop.NewMeterProvider().Meter("test"),
	)
	failingFactory := NewReportingPluginFactory(
		&fakeFactory[uint]{err: errors.New("error")},
		logger.TestLogger(t),
		"plugin",
		noop.NewMeterProvider().Meter("test"),
	)

	plugin, _, err := validFactory.NewReportingPlugin(t.Context(), ocr3types.ReportingPluginConfig{}, nil)
	require.NoError(t, err)

	_, err = plugin.StateTransition(t.Context(), 1, ocrtypes.AttributedQuery{}, nil, nil, nil)
	require.NoError(t, err)

	_, _, err = failingFactory.NewReportingPlugin(t.Context(), ocr3types.ReportingPluginConfig{}, nil)
	require.Error(t, err)
}

type fakeFactory[RI any] struct {
	err error
}

func (f *fakeFactory[RI]) NewReportingPlugin(context.Context, ocr3types.ReportingPluginConfig, ocr3_1types.BlobBroadcastFetcher) (ocr3_1types.ReportingPlugin[RI], ocr3_1types.ReportingPluginInfo, error) {
	if f.err != nil {
		return nil, nil, f.err
	}
	return &fakePlugin[RI]{}, ocr3_1types.ReportingPluginInfo1{}, nil
}

func Test_WrapperFactory2(t *testing.T) {
	t.Parallel()

	kv := fakeReadOnlyKV{}
	inner := &fakeFactory2[uint]{}
	validFactory := NewReportingPluginFactory2(inner, logger.TestLogger(t), "plugin", noop.NewMeterProvider().Meter("test"))
	failingFactory := NewReportingPluginFactory2(&fakeFactory2[uint]{err: errors.New("error")}, logger.TestLogger(t), "plugin", noop.NewMeterProvider().Meter("test"))

	plugin, _, err := validFactory.NewReportingPlugin(t.Context(), ocr3types.ReportingPluginConfig{}, nil, kv)
	require.NoError(t, err)
	require.Equal(t, kv, inner.gotKV, "the read-only state is passed through")

	_, err = plugin.StateTransition(t.Context(), 1, ocrtypes.AttributedQuery{}, nil, nil, nil)
	require.NoError(t, err)

	_, _, err = failingFactory.NewReportingPlugin(t.Context(), ocr3types.ReportingPluginConfig{}, nil, kv)
	require.Error(t, err)
}

type fakeReadOnlyKV struct{}

func (fakeReadOnlyKV) NewReadTransaction(context.Context) (ocr3_1types.KeyValueStateReadTransaction, error) {
	return nil, errors.New("not used")
}

type fakeFactory2[RI any] struct {
	err   error
	gotKV ocr3_1types.ReadOnlyKeyValueState
}

func (f *fakeFactory2[RI]) NewReportingPlugin(_ context.Context, _ ocr3types.ReportingPluginConfig, _ ocr3_1types.BlobBroadcastFetcher, kv ocr3_1types.ReadOnlyKeyValueState) (ocr3_1types.ReportingPlugin[RI], ocr3_1types.ReportingPluginInfo, error) {
	f.gotKV = kv
	if f.err != nil {
		return nil, nil, f.err
	}
	return &fakePlugin[RI]{}, ocr3_1types.ReportingPluginInfo1{}, nil
}
