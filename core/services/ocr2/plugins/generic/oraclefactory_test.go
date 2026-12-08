package generic

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-common/keystore/corekeys"
	"github.com/smartcontractkit/chainlink-common/keystore/corekeys/ocr2key"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	corelogger "github.com/smartcontractkit/chainlink/v2/core/logger"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocrcommon"
	v2 "github.com/smartcontractkit/chainlink/v2/core/services/registrysyncer/v2"
)

func TestNewOracleFactory(t *testing.T) {
	t.Parallel()
	params := OracleFactoryParams{
		JobID:   1,
		JobName: "test-job",
		Logger:  logger.TestSugared(t),
	}

	factory, err := NewOracleFactory(params)
	require.NoError(t, err)
	require.NotNil(t, factory)
}

func TestNewOracleFactory_WithOCRConfigService(t *testing.T) {
	t.Parallel()
	mockService := &mockOCRConfigService{}

	params := OracleFactoryParams{
		JobID:            1,
		JobName:          "test-job",
		Logger:           logger.TestSugared(t),
		OCRConfigService: mockService,
		CapabilityID:     "offchain_reporting@1.0.0",
	}

	factory, err := NewOracleFactory(params)
	require.NoError(t, err)
	require.NotNil(t, factory)

	of := factory.(*oracleFactory)
	assert.Equal(t, mockService, of.ocrConfigService)
	assert.Equal(t, "offchain_reporting@1.0.0", of.capabilityID)
}

// mockOCRConfigService is a minimal mock for testing OracleFactory setup.
type mockOCRConfigService struct {
	services.Service
	v2.Listener
}

func (m *mockOCRConfigService) GetConfigTracker(
	capabilityID string,
	ocrConfigKey string,
	legacyTracker ocrtypes.ContractConfigTracker,
) (ocrtypes.ContractConfigTracker, error) {
	return &mockConfigTracker{}, nil
}

func (m *mockOCRConfigService) GetConfigDigester(
	capabilityID string,
	ocrConfigKey string,
	legacyDigester ocrtypes.OffchainConfigDigester,
) (ocrtypes.OffchainConfigDigester, error) {
	return &mockConfigDigester{}, nil
}

func (m *mockOCRConfigService) GetContractConfig(capabilityID, ocrConfigKey string) (ocrtypes.ContractConfig, bool) {
	return ocrtypes.ContractConfig{}, false
}

type mockConfigTracker struct{}

func (m *mockConfigTracker) Notify() <-chan struct{} { return nil }
func (m *mockConfigTracker) LatestConfigDetails(ctx context.Context) (uint64, ocrtypes.ConfigDigest, error) {
	return 0, ocrtypes.ConfigDigest{}, nil
}

func (m *mockConfigTracker) LatestConfig(ctx context.Context, changedInBlock uint64) (ocrtypes.ContractConfig, error) {
	return ocrtypes.ContractConfig{}, nil
}

func (m *mockConfigTracker) LatestBlockHeight(ctx context.Context) (uint64, error) {
	return 0, nil
}

type mockConfigDigester struct{}

func (m *mockConfigDigester) ConfigDigest(ctx context.Context, cc ocrtypes.ContractConfig) (ocrtypes.ConfigDigest, error) {
	return ocrtypes.ConfigDigest{}, nil
}

func (m *mockConfigDigester) ConfigDigestPrefix(ctx context.Context) (ocrtypes.ConfigDigestPrefix, error) {
	return ocrtypes.ConfigDigestPrefixKeystoneOCR3Capability, nil
}

type stubPluginFactory struct {
	reports []ocr3types.ReportPlus[[]byte]
}

func (f *stubPluginFactory) NewReportingPlugin(context.Context, ocr3types.ReportingPluginConfig) (ocr3types.ReportingPlugin[[]byte], ocr3types.ReportingPluginInfo, error) {
	return &stubPlugin{reports: f.reports}, ocr3types.ReportingPluginInfo{Name: "stub"}, nil
}

type stubPlugin struct {
	ocr3types.ReportingPlugin[[]byte]
	reports []ocr3types.ReportPlus[[]byte]
}

func (p *stubPlugin) Reports(context.Context, uint64, ocr3types.Outcome) ([]ocr3types.ReportPlus[[]byte], error) {
	return p.reports, nil
}

func reportForKeyBundle(t *testing.T, keyBundleName string) ocr3types.ReportPlus[[]byte] {
	s, err := structpb.NewStruct(map[string]any{"keyBundleName": keyBundleName})
	require.NoError(t, err)
	info, err := proto.Marshal(s)
	require.NoError(t, err)
	return ocr3types.ReportPlus[[]byte]{ReportWithInfo: ocr3types.ReportWithInfo[[]byte]{Report: []byte("report-" + keyBundleName), Info: info}}
}

func TestSignableReportsPlugin_DropsReportsWithoutKeyBundle(t *testing.T) {
	t.Parallel()
	evm, err := ocr2key.New(corekeys.EVM)
	require.NoError(t, err)
	sol, err := ocr2key.New(corekeys.Solana)
	require.NoError(t, err)
	keyring, err := ocrcommon.NewOCR3OnchainKeyringMultiChainAdapter(map[string]ocr2key.KeyBundle{"evm": evm, "solana": sol}, corelogger.TestLogger(t))
	require.NoError(t, err)

	inner := &stubPluginFactory{reports: []ocr3types.ReportPlus[[]byte]{
		reportForKeyBundle(t, "evm"),
		reportForKeyBundle(t, "aptos"),
		reportForKeyBundle(t, "solana"),
		{ReportWithInfo: ocr3types.ReportWithInfo[[]byte]{Report: []byte("no-info")}},
		reportForKeyBundle(t, "stellar"),
	}}
	factory := newSignableReportsPluginFactory(inner, keyring, logger.Test(t))

	plugin, info, err := factory.NewReportingPlugin(t.Context(), ocr3types.ReportingPluginConfig{})
	require.NoError(t, err)
	require.Equal(t, "stub", info.Name)

	reports, err := plugin.Reports(t.Context(), 1, nil)
	require.NoError(t, err)
	require.Len(t, reports, 2)
	require.Equal(t, ocrtypes.Report("report-evm"), reports[0].ReportWithInfo.Report)
	require.Equal(t, ocrtypes.Report("report-solana"), reports[1].ReportWithInfo.Report)

	for _, r := range reports {
		_, err := keyring.Sign(ocrtypes.ConfigDigest{}, 1, r.ReportWithInfo)
		require.NoError(t, err)
	}
}
