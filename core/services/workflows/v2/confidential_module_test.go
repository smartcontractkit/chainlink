package v2

import (
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	vaultcommon "github.com/smartcontractkit/chainlink-common/pkg/capabilities/actions/vault"
	caperrors "github.com/smartcontractkit/chainlink-common/pkg/capabilities/errors"
	confworkflowtypes "github.com/smartcontractkit/chainlink-common/pkg/capabilities/v2/actions/confidentialworkflow"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/settings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/cresettings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	regmocks "github.com/smartcontractkit/chainlink-common/pkg/types/core/mocks"
	"github.com/smartcontractkit/chainlink-common/pkg/workflows/host"
	sdkpb "github.com/smartcontractkit/chainlink-protos/cre/go/sdk"
	valuespb "github.com/smartcontractkit/chainlink-protos/cre/go/values/pb"
	wfpb "github.com/smartcontractkit/chainlink-protos/workflows/go/v2"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/confidentialrelay"
	capmocks "github.com/smartcontractkit/chainlink/v2/core/capabilities/mocks"
	"github.com/smartcontractkit/chainlink/v2/core/platform"
	"github.com/smartcontractkit/chainlink/v2/core/utils/matches"
)

// stubExecutionHelper implements host.ExecutionHelper for testing.
type stubExecutionHelper struct {
	executionID        string
	executionTimestamp time.Time
}

var _ host.ExecutionHelperWithRawSecrets = (*stubExecutionHelper)(nil)

func (s *stubExecutionHelper) CallCapability(context.Context, *sdkpb.CapabilityRequest) (*sdkpb.CapabilityResponse, error) {
	return nil, nil
}
func (s *stubExecutionHelper) GetSecrets(context.Context, *sdkpb.GetSecretsRequest) ([]*sdkpb.SecretResponse, error) {
	return nil, nil
}

func (s *stubExecutionHelper) GetRawSecrets(ctx context.Context, request *sdkpb.GetSecretsRequest, fetcher host.EncryptionKeyFetcher) ([]*vaultcommon.SecretResponse, error) {
	return nil, nil
}

func (s *stubExecutionHelper) GetRawSecretsResponse(ctx context.Context, request *sdkpb.GetSecretsRequest, fetcher host.EncryptionKeyFetcher) (*vaultcommon.GetSecretsResponse, error) {
	return nil, nil
}

func (s *stubExecutionHelper) GetOwner() string {
	return ""
}

func (s *stubExecutionHelper) GetWorkflowExecutionID() string   { return s.executionID }
func (s *stubExecutionHelper) GetExecutionTimestamp() time.Time { return s.executionTimestamp }
func (s *stubExecutionHelper) GetNodeTime() time.Time           { return time.Time{} }
func (s *stubExecutionHelper) GetDONTime() (time.Time, error)   { return time.Time{}, nil }
func (s *stubExecutionHelper) EmitUserLog(string) error         { return nil }
func (s *stubExecutionHelper) EmitUserMetric(context.Context, *wfpb.WorkflowUserMetric) error {
	return nil
}

func TestParseWorkflowAttributes(t *testing.T) {
	t.Parallel()
	t.Run("valid JSON with all fields", func(t *testing.T) {
		t.Parallel()
		data := []byte(`{"confidential":true,"vault_don_secrets":[{"key":"API_KEY"},{"key":"SIGNING_KEY","namespace":"custom-ns"}]}`)
		attrs, err := ParseWorkflowAttributes(data)
		require.NoError(t, err)
		assert.True(t, attrs.Confidential)
		require.Len(t, attrs.VaultDonSecrets, 2)
		assert.Equal(t, "API_KEY", attrs.VaultDonSecrets[0].Key)
		assert.Empty(t, attrs.VaultDonSecrets[0].Namespace)
		assert.Equal(t, "SIGNING_KEY", attrs.VaultDonSecrets[1].Key)
		assert.Equal(t, "custom-ns", attrs.VaultDonSecrets[1].Namespace)
	})

	t.Run("empty data returns zero value", func(t *testing.T) {
		t.Parallel()
		attrs, err := ParseWorkflowAttributes(nil)
		require.NoError(t, err)
		assert.False(t, attrs.Confidential)
		assert.Nil(t, attrs.VaultDonSecrets)

		attrs, err = ParseWorkflowAttributes([]byte{})
		require.NoError(t, err)
		assert.False(t, attrs.Confidential)
	})

	t.Run("non-confidential workflow", func(t *testing.T) {
		t.Parallel()
		data := []byte(`{"confidential":false}`)
		attrs, err := ParseWorkflowAttributes(data)
		require.NoError(t, err)
		assert.False(t, attrs.Confidential)
	})

	t.Run("malformed JSON returns error", func(t *testing.T) {
		t.Parallel()
		_, err := ParseWorkflowAttributes([]byte(`{not json}`))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to parse workflow attributes")
	})
}

func TestComputeBinaryHash(t *testing.T) {
	t.Parallel()
	binary := []byte("hello world")
	hash := ComputeBinaryHash(binary)
	expected := sha256.Sum256(binary)
	assert.Equal(t, expected[:], hash)

	// Deterministic: same input produces same hash.
	assert.Equal(t, hash, ComputeBinaryHash(binary))
}

func TestConfidentialModule_Execute(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lggr := logger.Nop()

	// Build an ExecuteRequest to send through the module.
	execReq := &sdkpb.ExecuteRequest{
		Config: []byte("test-config"),
	}

	// Build the expected ExecutionResult that the enclave returns.
	expectedResult := &sdkpb.ExecutionResult{
		Result: &sdkpb.ExecutionResult_Value{
			Value: valuespb.NewStringValue("enclave-output"),
		},
	}

	confResp := &confworkflowtypes.ConfidentialWorkflowResponse{SdkExecutionResult: expectedResult}
	respPayload, err := anypb.New(confResp)
	require.NoError(t, err)

	t.Run("success", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		execCap := capmocks.NewExecutableCapability(t)

		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).
			Return(execCap, nil).Once()

		execCap.EXPECT().Execute(matches.AnyContext, mock.MatchedBy(func(req capabilities.CapabilityRequest) bool {
			return req.Method == "Execute" &&
				req.CapabilityId == confidentialWorkflowsCapabilityID &&
				req.Metadata.WorkflowID == "wf-123" &&
				req.Metadata.WorkflowOwner == "owner-abc" &&
				req.Metadata.WorkflowExecutionID == "exec-456" &&
				req.Payload != nil
		})).Return(capabilities.CapabilityResponse{Payload: respPayload}, nil).Once()

		mod := mustNewConfidentialModule(t,
			capReg,
			&confidentialrelay.ExecutionHandlers{},
			"https://example.com/binary.wasm",
			[]byte("fakehash"),
			"wf-123",
			"owner-abc",
			"my-workflow",
			"v1",
			limits.NewGateLimiter(true),
			lggr,
		)

		result, err := mod.Execute(ctx, execReq, &stubExecutionHelper{executionID: "exec-456"})
		require.NoError(t, err)
		require.NotNil(t, result)

		val := result.GetValue()
		require.NotNil(t, val)
		assert.Equal(t, "enclave-output", val.GetStringValue())
	})

	t.Run("GetExecutable error", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).
			Return(nil, errors.New("capability not found")).Once()

		mod := mustNewConfidentialModule(t, capReg, &confidentialrelay.ExecutionHandlers{}, "", nil, "wf", "owner", "name", "tag", limits.NewGateLimiter(true), lggr)

		_, err := mod.Execute(ctx, execReq, &stubExecutionHelper{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to get confidential-workflows capability")
	})

	t.Run("capability Execute error", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		execCap := capmocks.NewExecutableCapability(t)

		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).
			Return(execCap, nil).Once()
		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Return(capabilities.CapabilityResponse{}, errors.New("enclave unavailable")).Once()

		mod := mustNewConfidentialModule(t, capReg, &confidentialrelay.ExecutionHandlers{}, "", nil, "wf", "owner", "name", "tag", limits.NewGateLimiter(true), lggr)

		_, err := mod.Execute(ctx, execReq, &stubExecutionHelper{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "confidential-workflows capability execution failed")
	})

	t.Run("nil payload in response", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		execCap := capmocks.NewExecutableCapability(t)

		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).
			Return(execCap, nil).Once()
		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Return(capabilities.CapabilityResponse{Payload: nil}, nil).Once()

		mod := mustNewConfidentialModule(t, capReg, &confidentialrelay.ExecutionHandlers{}, "", nil, "wf", "owner", "name", "tag", limits.NewGateLimiter(true), lggr)

		_, err := mod.Execute(ctx, execReq, &stubExecutionHelper{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "returned nil payload")
	})

	t.Run("request fields are forwarded correctly", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		execCap := capmocks.NewExecutableCapability(t)

		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).
			Return(execCap, nil).Once()

		var capturedReq capabilities.CapabilityRequest
		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Run(func(_ context.Context, req capabilities.CapabilityRequest) {
				capturedReq = req
			}).
			Return(capabilities.CapabilityResponse{Payload: respPayload}, nil).Once()

		binaryHash := ComputeBinaryHash([]byte("some-binary"))
		mod := mustNewConfidentialModule(t, capReg, &confidentialrelay.ExecutionHandlers{}, "https://example.com/wasm", binaryHash, "wf-abc", "0xowner", "my-workflow", "v2", limits.NewGateLimiter(true), lggr)

		_, err := mod.Execute(ctx, execReq, &stubExecutionHelper{executionID: "exec-xyz"})
		require.NoError(t, err)

		assert.Equal(t, "Execute", capturedReq.Method)
		assert.Equal(t, confidentialWorkflowsCapabilityID, capturedReq.CapabilityId)
		assert.Equal(t, "wf-abc", capturedReq.Metadata.WorkflowID)
		assert.Equal(t, "0xowner", capturedReq.Metadata.WorkflowOwner)
		assert.Equal(t, "my-workflow", capturedReq.Metadata.WorkflowName)
		assert.Equal(t, "v2", capturedReq.Metadata.WorkflowTag)
		assert.Equal(t, "exec-xyz", capturedReq.Metadata.WorkflowExecutionID)

		var confReq confworkflowtypes.ConfidentialWorkflowRequest
		require.NoError(t, capturedReq.Payload.UnmarshalTo(&confReq))

		assert.Equal(t, "wf-abc", confReq.Execution.WorkflowId)
		assert.Equal(t, "https://example.com/wasm", confReq.Execution.BinaryUrl)
		assert.Equal(t, binaryHash, confReq.Execution.BinaryHash)

		assert.Equal(t, execReq.GetConfig(), confReq.Execution.SdkExecuteRequest.GetConfig())
	})
}

// collectMetric returns the aggregated value of a named instrument from the
// reader: total for a counter (Sum), total observation count for a histogram.
// The bool reports whether the instrument was emitted at all.
func collectMetric(t *testing.T, reader *sdkmetric.ManualReader, name string) (int64, bool) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				var total int64
				for _, dp := range d.DataPoints {
					total += dp.Value
				}
				return total, true
			case metricdata.Histogram[int64]:
				var count uint64
				for _, dp := range d.DataPoints {
					count += dp.Count
				}
				return int64(count), true
			}
		}
	}
	return 0, false
}

// collectCounterAttr returns the value of attribute key on the named counter's
// single data point, so tests can assert the failure classification label.
func collectCounterAttr(t *testing.T, reader *sdkmetric.ManualReader, name, key string) (string, bool) {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(context.Background(), &rm))
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			d, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			require.Len(t, d.DataPoints, 1, "expected a single data point for %s", name)
			v, found := d.DataPoints[0].Attributes.Value(attribute.Key(key))
			if !found {
				return "", false
			}
			return v.String(), true
		}
	}
	return "", false
}

func TestConfidentialModule_Execute_Metrics(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lggr := logger.Nop()
	execReq := &sdkpb.ExecuteRequest{Config: []byte("test-config")}

	confResp := &confworkflowtypes.ConfidentialWorkflowResponse{
		SdkExecutionResult: &sdkpb.ExecutionResult{
			Result: &sdkpb.ExecutionResult_Value{Value: valuespb.NewStringValue("out")},
		},
	}
	respPayload, err := anypb.New(confResp)
	require.NoError(t, err)

	// meteredModule builds a module and swaps its metrics for ones backed by a
	// ManualReader so emitted values can be read back.
	meteredModule := func(t *testing.T, capReg *regmocks.CapabilitiesRegistry) (*ConfidentialModule, *sdkmetric.ManualReader) {
		reader := sdkmetric.NewManualReader()
		mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		t.Cleanup(func() { require.NoError(t, mp.Shutdown(context.Background())) })
		mod := mustNewConfidentialModule(t, capReg, &confidentialrelay.ExecutionHandlers{},
			"https://example.com/binary.wasm", []byte("h"), "wf-123", "owner-abc", "my-workflow", "v1",
			limits.NewGateLimiter(true), lggr)
		m, mErr := newConfidentialModuleMetrics(mp.Meter("test"), mod.workflowID, mod.workflowOwner, mod.workflowName)
		require.NoError(t, mErr)
		mod.Close()
		mod.metrics = m
		mod.Start()
		return mod, reader
	}

	t.Run("success records duration and no failure", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		execCap := capmocks.NewExecutableCapability(t)
		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).Return(execCap, nil).Once()
		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Return(capabilities.CapabilityResponse{Payload: respPayload}, nil).Once()

		mod, reader := meteredModule(t, capReg)
		_, execErr := mod.Execute(ctx, execReq, &stubExecutionHelper{executionID: "exec-456"})
		require.NoError(t, execErr)

		durCount, ok := collectMetric(t, reader, "enclave_execution_time_ms")
		require.True(t, ok, "enclave_execution_time_ms should be recorded")
		assert.Equal(t, int64(1), durCount)

		_, failPresent := collectMetric(t, reader, "enclave_execution_failures")
		assert.False(t, failPresent, "no failure counter on success")
		assert.Equal(t, map[string]int64{"system": 0, "user": 0}, collectLastFailures(t, reader))
	})

	t.Run("failure increments counter and still records duration", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		execCap := capmocks.NewExecutableCapability(t)
		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).Return(execCap, nil).Once()
		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Return(capabilities.CapabilityResponse{}, errors.New("enclave unavailable")).Once()

		mod, reader := meteredModule(t, capReg)
		before := time.Now().Unix()
		_, execErr := mod.Execute(ctx, execReq, &stubExecutionHelper{})
		require.Error(t, execErr)

		failTotal, ok := collectMetric(t, reader, "enclave_execution_failures")
		require.True(t, ok, "enclave_execution_failures should be present")
		assert.Equal(t, int64(1), failTotal)

		errType, ok := collectCounterAttr(t, reader, "enclave_execution_failures", "error_type")
		require.True(t, ok, "enclave_execution_failures should carry error_type")
		assert.Equal(t, "system", errType, "an untyped error is the platform's")
		failures := collectLastFailures(t, reader)
		assert.GreaterOrEqual(t, failures["system"], before)
		assert.LessOrEqual(t, failures["system"], time.Now().Unix())
		assert.Zero(t, failures["user"])

		durCount, ok := collectMetric(t, reader, "enclave_execution_time_ms")
		require.True(t, ok, "duration recorded even on failure")
		assert.Equal(t, int64(1), durCount)
	})

	t.Run("user-origin failure is labelled user", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		execCap := capmocks.NewExecutableCapability(t)
		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).Return(execCap, nil).Once()
		// Mirrors the executor's wasm-timeout classification: a workflow that runs
		// over its execution budget is the author's problem, not the platform's.
		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Return(capabilities.CapabilityResponse{}, caperrors.NewPublicUserError(
				errors.New("enclave wasm execution timed out"), caperrors.DeadlineExceeded)).Once()

		mod, reader := meteredModule(t, capReg)
		_, execErr := mod.Execute(ctx, execReq, &stubExecutionHelper{})
		require.Error(t, execErr)

		failTotal, ok := collectMetric(t, reader, "enclave_execution_failures")
		require.True(t, ok, "enclave_execution_failures should be present")
		assert.Equal(t, int64(1), failTotal)

		errType, ok := collectCounterAttr(t, reader, "enclave_execution_failures", "error_type")
		require.True(t, ok, "enclave_execution_failures should carry error_type")
		assert.Equal(t, "user", errType)
		failures := collectLastFailures(t, reader)
		assert.Positive(t, failures["user"])
		assert.Zero(t, failures["system"])
	})

	t.Run("SDK error is not a failed enclave round-trip and success preserves prior failure", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		execCap := capmocks.NewExecutableCapability(t)
		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).Return(execCap, nil).Times(3)
		mod, reader := meteredModule(t, capReg)
		applicationError := &sdkpb.ExecutionResult{Result: &sdkpb.ExecutionResult_Error{Error: "pending: HTTP 404"}}
		payload, marshalErr := anypb.New(&confworkflowtypes.ConfidentialWorkflowResponse{SdkExecutionResult: applicationError})
		require.NoError(t, marshalErr)
		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Return(capabilities.CapabilityResponse{Payload: payload}, nil).Once()
		result, execErr := mod.Execute(ctx, execReq, &stubExecutionHelper{})
		require.NoError(t, execErr)
		assert.Equal(t, applicationError.GetError(), result.GetError())
		assert.Equal(t, map[string]int64{"system": 0, "user": 0}, collectLastFailures(t, reader))
		_, present := collectMetric(t, reader, "enclave_execution_failures")
		assert.False(t, present)

		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Return(capabilities.CapabilityResponse{}, errors.New("transport failure")).Once()
		_, execErr = mod.Execute(ctx, execReq, &stubExecutionHelper{})
		require.Error(t, execErr)
		failed := collectLastFailures(t, reader)
		require.Positive(t, failed["system"])

		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Return(capabilities.CapabilityResponse{Payload: respPayload}, nil).Once()
		_, execErr = mod.Execute(ctx, execReq, &stubExecutionHelper{})
		require.NoError(t, execErr)
		assert.Equal(t, failed, collectLastFailures(t, reader))
	})
}

func TestConfidentialModule_Tee(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lggr := logger.Nop()

	buildRespPayload := func(t *testing.T, tees []*sdkpb.TeeTypeAndRegions) *anypb.Any {
		t.Helper()
		payload, err := anypb.New(&confworkflowtypes.ProvidedTeesResponse{Tee: tees})
		require.NoError(t, err)
		return payload
	}

	anyRegionsTee := func(regions ...string) *sdkpb.Tee {
		return &sdkpb.Tee{
			Item: &sdkpb.Tee_AnyRegions{
				AnyRegions: &sdkpb.Regions{Regions: regions},
			},
		}
	}

	t.Run("matching region returns true", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		execCap := capmocks.NewExecutableCapability(t)

		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).
			Return(execCap, nil).Once()
		execCap.EXPECT().Execute(matches.AnyContext, mock.MatchedBy(func(req capabilities.CapabilityRequest) bool {
			return req.Method == "ProvidedTees" &&
				req.CapabilityId == confidentialWorkflowsCapabilityID &&
				req.Metadata.WorkflowExecutionID == ""
		})).Return(capabilities.CapabilityResponse{Payload: buildRespPayload(t, []*sdkpb.TeeTypeAndRegions{
			{Type: sdkpb.TeeType_TEE_TYPE_AWS_NITRO, Regions: []string{"us-east-1", "eu-west-1"}},
		})}, nil).Once()

		mod := mustNewConfidentialModule(t, capReg, &confidentialrelay.ExecutionHandlers{}, "https://example.com/binary.wasm", []byte("fakehash"), "wf-123", "owner-abc", "my-workflow", "v1", limits.NewGateLimiter(true), lggr)

		assert.True(t, mod.Tee(ctx, anyRegionsTee("us-east-1")))
	})

	t.Run("non-matching region returns false", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		execCap := capmocks.NewExecutableCapability(t)

		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).
			Return(execCap, nil).Once()
		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Return(capabilities.CapabilityResponse{Payload: buildRespPayload(t, []*sdkpb.TeeTypeAndRegions{
				{Type: sdkpb.TeeType_TEE_TYPE_AWS_NITRO, Regions: []string{"us-east-1"}},
			})}, nil).Once()

		mod := mustNewConfidentialModule(t, capReg, &confidentialrelay.ExecutionHandlers{}, "", nil, "wf", "owner", "name", "tag", limits.NewGateLimiter(true), lggr)
		assert.False(t, mod.Tee(ctx, anyRegionsTee("ap-southeast-1")))
	})

	t.Run("empty tees response returns false", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		execCap := capmocks.NewExecutableCapability(t)

		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).
			Return(execCap, nil).Once()
		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Return(capabilities.CapabilityResponse{Payload: buildRespPayload(t, nil)}, nil).Once()

		mod := mustNewConfidentialModule(t, capReg, &confidentialrelay.ExecutionHandlers{}, "", nil, "wf", "owner", "name", "tag", limits.NewGateLimiter(true), lggr)
		assert.False(t, mod.Tee(ctx, anyRegionsTee("us-east-1")))
	})

	t.Run("GetExecutable error returns false", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).
			Return(nil, errors.New("capability not found")).Once()

		mod := mustNewConfidentialModule(t, capReg, &confidentialrelay.ExecutionHandlers{}, "", nil, "wf", "owner", "name", "tag", limits.NewGateLimiter(true), lggr)
		assert.False(t, mod.Tee(ctx, anyRegionsTee("us-east-1")))
	})

	t.Run("capability Execute error returns false", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		execCap := capmocks.NewExecutableCapability(t)

		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).
			Return(execCap, nil).Once()
		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Return(capabilities.CapabilityResponse{}, errors.New("enclave unavailable")).Once()

		mod := mustNewConfidentialModule(t, capReg, &confidentialrelay.ExecutionHandlers{}, "", nil, "wf", "owner", "name", "tag", limits.NewGateLimiter(true), lggr)
		assert.False(t, mod.Tee(ctx, anyRegionsTee("us-east-1")))
	})

	t.Run("nil payload returns false", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		execCap := capmocks.NewExecutableCapability(t)

		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).
			Return(execCap, nil).Once()
		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Return(capabilities.CapabilityResponse{Payload: nil}, nil).Once()

		mod := mustNewConfidentialModule(t, capReg, &confidentialrelay.ExecutionHandlers{}, "", nil, "wf", "owner", "name", "tag", limits.NewGateLimiter(true), lggr)
		assert.False(t, mod.Tee(ctx, anyRegionsTee("us-east-1")))
	})

	t.Run("request fields are correct", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		execCap := capmocks.NewExecutableCapability(t)

		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).
			Return(execCap, nil).Once()

		var capturedReq capabilities.CapabilityRequest
		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Run(func(_ context.Context, req capabilities.CapabilityRequest) {
				capturedReq = req
			}).
			Return(capabilities.CapabilityResponse{Payload: buildRespPayload(t, nil)}, nil).Once()

		mod := mustNewConfidentialModule(t, capReg, &confidentialrelay.ExecutionHandlers{}, "https://example.com/wasm", []byte("hash"), "wf-xyz", "0xowner", "my-workflow", "v3", limits.NewGateLimiter(true), lggr)
		_ = mod.Tee(ctx, anyRegionsTee("us-east-1"))

		assert.Equal(t, "ProvidedTees", capturedReq.Method)
		assert.Equal(t, confidentialWorkflowsCapabilityID, capturedReq.CapabilityId)
		assert.Equal(t, "wf-xyz", capturedReq.Metadata.WorkflowID)
		assert.Equal(t, "0xowner", capturedReq.Metadata.WorkflowOwner)
		assert.Equal(t, "my-workflow", capturedReq.Metadata.WorkflowName)
		assert.Equal(t, "v3", capturedReq.Metadata.WorkflowTag)
		assert.Empty(t, capturedReq.Metadata.WorkflowExecutionID)

		var emptyMsg emptypb.Empty
		require.NoError(t, capturedReq.Payload.UnmarshalTo(&emptyMsg))
	})

	t.Run("caches provider across calls", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		execCap := capmocks.NewExecutableCapability(t)

		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).
			Return(execCap, nil).Once()
		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Return(capabilities.CapabilityResponse{Payload: buildRespPayload(t, []*sdkpb.TeeTypeAndRegions{
				{Type: sdkpb.TeeType_TEE_TYPE_AWS_NITRO, Regions: []string{"us-east-1"}},
			})}, nil).Once()

		mod := mustNewConfidentialModule(t, capReg, &confidentialrelay.ExecutionHandlers{}, "", nil, "wf", "owner", "name", "tag", limits.NewGateLimiter(true), lggr)

		assert.True(t, mod.Tee(ctx, anyRegionsTee("us-east-1")))
		assert.True(t, mod.Tee(ctx, anyRegionsTee("us-east-1")))
		assert.False(t, mod.Tee(ctx, anyRegionsTee("eu-west-1")))
	})
}

func TestConfidentialModule_SetRequirements(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lggr := logger.Nop()

	execReq := &sdkpb.ExecuteRequest{
		Config: []byte("test-config"),
	}

	expectedResult := &sdkpb.ExecutionResult{
		Result: &sdkpb.ExecutionResult_Value{
			Value: valuespb.NewStringValue("enclave-output"),
		},
	}

	confResp := &confworkflowtypes.ConfidentialWorkflowResponse{SdkExecutionResult: expectedResult}
	respPayload, err := anypb.New(confResp)
	require.NoError(t, err)

	t.Run("requirements forwarded in execute", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		execCap := capmocks.NewExecutableCapability(t)

		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).
			Return(execCap, nil).Once()

		var capturedReq capabilities.CapabilityRequest
		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Run(func(_ context.Context, req capabilities.CapabilityRequest) {
				capturedReq = req
			}).
			Return(capabilities.CapabilityResponse{Payload: respPayload}, nil).Once()

		mod := mustNewConfidentialModule(t, capReg, &confidentialrelay.ExecutionHandlers{}, "", nil, "wf", "owner", "name", "tag", limits.NewGateLimiter(true), lggr)

		requirements := &sdkpb.Requirements{
			Tee: &sdkpb.Tee{
				Item: &sdkpb.Tee_AnyRegions{
					AnyRegions: &sdkpb.Regions{Regions: []string{"us-east-1"}},
				},
			},
		}
		mod.SetRequirements("exec-789", requirements)

		result, err := mod.Execute(ctx, execReq, &stubExecutionHelper{executionID: "exec-789"})
		require.NoError(t, err)
		require.NotNil(t, result)

		var confReq confworkflowtypes.ConfidentialWorkflowRequest
		require.NoError(t, capturedReq.Payload.UnmarshalTo(&confReq))
		require.NotNil(t, confReq.Execution.Requirements)
		assert.NotNil(t, confReq.Execution.Requirements.Tee)
	})

	t.Run("requirements consumed after execute", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		execCap := capmocks.NewExecutableCapability(t)

		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).
			Return(execCap, nil).Times(2)

		var secondReq capabilities.CapabilityRequest
		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Return(capabilities.CapabilityResponse{Payload: respPayload}, nil).Once()
		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Run(func(_ context.Context, req capabilities.CapabilityRequest) {
				secondReq = req
			}).
			Return(capabilities.CapabilityResponse{Payload: respPayload}, nil).Once()

		mod := mustNewConfidentialModule(t, capReg, &confidentialrelay.ExecutionHandlers{}, "", nil, "wf", "owner", "name", "tag", limits.NewGateLimiter(true), lggr)
		mod.SetRequirements("exec-789", &sdkpb.Requirements{})

		_, err := mod.Execute(ctx, execReq, &stubExecutionHelper{executionID: "exec-789"})
		require.NoError(t, err)

		_, err = mod.Execute(ctx, execReq, &stubExecutionHelper{executionID: "exec-789"})
		require.NoError(t, err)

		var confReq confworkflowtypes.ConfidentialWorkflowRequest
		require.NoError(t, secondReq.Payload.UnmarshalTo(&confReq))
		assert.Nil(t, confReq.Execution.Requirements)
	})
}

func TestConfidentialModule_SetRestrictions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lggr := logger.Nop()

	execReq := &sdkpb.ExecuteRequest{
		Config: []byte("test-config"),
	}

	expectedResult := &sdkpb.ExecutionResult{
		Result: &sdkpb.ExecutionResult_Value{
			Value: valuespb.NewStringValue("enclave-output"),
		},
	}

	confResp := &confworkflowtypes.ConfidentialWorkflowResponse{SdkExecutionResult: expectedResult}
	respPayload, err := anypb.New(confResp)
	require.NoError(t, err)

	t.Run("restrictions forwarded in execute", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		execCap := capmocks.NewExecutableCapability(t)

		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).
			Return(execCap, nil).Once()

		var capturedReq capabilities.CapabilityRequest
		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Run(func(_ context.Context, req capabilities.CapabilityRequest) {
				capturedReq = req
			}).
			Return(capabilities.CapabilityResponse{Payload: respPayload}, nil).Once()

		mod := mustNewConfidentialModule(t, capReg, &confidentialrelay.ExecutionHandlers{}, "", nil, "wf", "owner", "name", "tag", limits.NewGateLimiter(true), lggr)

		restrictions := &sdkpb.Restrictions{
			Capabilities: &sdkpb.CapabilityRestrictions{
				MaxTotalCalls: 7,
			},
		}
		mod.SetRestrictions("exec-789", restrictions)

		result, err := mod.Execute(ctx, execReq, &stubExecutionHelper{executionID: "exec-789"})
		require.NoError(t, err)
		require.NotNil(t, result)

		var confReq confworkflowtypes.ConfidentialWorkflowRequest
		require.NoError(t, capturedReq.Payload.UnmarshalTo(&confReq))
		require.NotNil(t, confReq.Execution.Restrictions)
		require.NotNil(t, confReq.Execution.Restrictions.Capabilities)
		assert.Equal(t, uint32(7), confReq.Execution.Restrictions.Capabilities.MaxTotalCalls)
	})

	t.Run("restrictions consumed after execute", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		execCap := capmocks.NewExecutableCapability(t)

		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).
			Return(execCap, nil).Times(2)

		var secondReq capabilities.CapabilityRequest
		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Return(capabilities.CapabilityResponse{Payload: respPayload}, nil).Once()
		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Run(func(_ context.Context, req capabilities.CapabilityRequest) {
				secondReq = req
			}).
			Return(capabilities.CapabilityResponse{Payload: respPayload}, nil).Once()

		mod := mustNewConfidentialModule(t, capReg, &confidentialrelay.ExecutionHandlers{}, "", nil, "wf", "owner", "name", "tag", limits.NewGateLimiter(true), lggr)
		mod.SetRestrictions("exec-789", &sdkpb.Restrictions{})

		_, err := mod.Execute(ctx, execReq, &stubExecutionHelper{executionID: "exec-789"})
		require.NoError(t, err)

		_, err = mod.Execute(ctx, execReq, &stubExecutionHelper{executionID: "exec-789"})
		require.NoError(t, err)

		var confReq confworkflowtypes.ConfidentialWorkflowRequest
		require.NoError(t, secondReq.Payload.UnmarshalTo(&confReq))
		assert.Nil(t, confReq.Execution.Restrictions)
	})

	t.Run("restrictions isolated per execution id", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		execCap := capmocks.NewExecutableCapability(t)

		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).
			Return(execCap, nil).Once()

		var capturedReq capabilities.CapabilityRequest
		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Run(func(_ context.Context, req capabilities.CapabilityRequest) {
				capturedReq = req
			}).
			Return(capabilities.CapabilityResponse{Payload: respPayload}, nil).Once()

		mod := mustNewConfidentialModule(t, capReg, &confidentialrelay.ExecutionHandlers{}, "", nil, "wf", "owner", "name", "tag", limits.NewGateLimiter(true), lggr)
		mod.SetRestrictions("other-exec", &sdkpb.Restrictions{
			Capabilities: &sdkpb.CapabilityRestrictions{MaxTotalCalls: 99},
		})

		_, err := mod.Execute(ctx, execReq, &stubExecutionHelper{executionID: "exec-789"})
		require.NoError(t, err)

		var confReq confworkflowtypes.ConfidentialWorkflowRequest
		require.NoError(t, capturedReq.Payload.UnmarshalTo(&confReq))
		assert.Nil(t, confReq.Execution.Restrictions)
	})

	t.Run("requirements and restrictions forwarded together", func(t *testing.T) {
		t.Parallel()
		capReg := regmocks.NewCapabilitiesRegistry(t)
		execCap := capmocks.NewExecutableCapability(t)

		capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).
			Return(execCap, nil).Once()

		var capturedReq capabilities.CapabilityRequest
		execCap.EXPECT().Execute(matches.AnyContext, mock.Anything).
			Run(func(_ context.Context, req capabilities.CapabilityRequest) {
				capturedReq = req
			}).
			Return(capabilities.CapabilityResponse{Payload: respPayload}, nil).Once()

		mod := mustNewConfidentialModule(t, capReg, &confidentialrelay.ExecutionHandlers{}, "", nil, "wf", "owner", "name", "tag", limits.NewGateLimiter(true), lggr)
		mod.SetRequirements("exec-789", &sdkpb.Requirements{
			Tee: &sdkpb.Tee{
				Item: &sdkpb.Tee_AnyRegions{
					AnyRegions: &sdkpb.Regions{Regions: []string{"us-east-1"}},
				},
			},
		})
		mod.SetRestrictions("exec-789", &sdkpb.Restrictions{
			Capabilities: &sdkpb.CapabilityRestrictions{MaxTotalCalls: 3},
		})

		_, err := mod.Execute(ctx, execReq, &stubExecutionHelper{executionID: "exec-789"})
		require.NoError(t, err)

		var confReq confworkflowtypes.ConfidentialWorkflowRequest
		require.NoError(t, capturedReq.Payload.UnmarshalTo(&confReq))
		require.NotNil(t, confReq.Execution.Requirements)
		require.NotNil(t, confReq.Execution.Requirements.Tee)
		require.NotNil(t, confReq.Execution.Restrictions)
		require.NotNil(t, confReq.Execution.Restrictions.Capabilities)
		assert.Equal(t, uint32(3), confReq.Execution.Restrictions.Capabilities.MaxTotalCalls)
	})
}

type plainExecutionHelper struct {
	host.ExecutionHelper
	executionID string
}

func (p *plainExecutionHelper) GetWorkflowExecutionID() string { return p.executionID }

func TestConfidentialModule_ExecuteConsumesStateOnError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		gate   limits.GateLimiter
		helper host.ExecutionHelper
	}{
		{"gate closed", limits.NewGateLimiter(false), &stubExecutionHelper{executionID: "exec-1"}},
		{"helper without raw secrets", limits.NewGateLimiter(true), &plainExecutionHelper{executionID: "exec-1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mod := mustNewConfidentialModule(t, regmocks.NewCapabilitiesRegistry(t), &confidentialrelay.ExecutionHandlers{}, "", nil, "wf", "owner", "name", "tag", tt.gate, logger.Nop())
			mod.SetRequirements("exec-1", &sdkpb.Requirements{})
			mod.SetRestrictions("exec-1", &sdkpb.Restrictions{})

			_, err := mod.Execute(context.Background(), &sdkpb.ExecuteRequest{}, tt.helper)
			require.Error(t, err)

			_, ok := mod.requirements.Load("exec-1")
			assert.False(t, ok)
			_, ok = mod.restritions.Load("exec-1")
			assert.False(t, ok)
		})
	}
}

func TestConfidentialModule_InterfaceMethods(t *testing.T) {
	t.Parallel()
	mod := mustNewConfidentialModule(t, regmocks.NewCapabilitiesRegistry(t), &confidentialrelay.ExecutionHandlers{},
		"", nil, "wf", "owner", "name", "tag", limits.NewGateLimiter(true), logger.Test(t))
	mod.Start()
	mod.Close()
	mod.Close()
	mod.Start()
}

func TestConfidentialModule_EventMetadataGate(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	lggr := logger.Nop()
	execReq := &sdkpb.ExecuteRequest{Config: []byte("test-config")}
	confResp := &confworkflowtypes.ConfidentialWorkflowResponse{
		SdkExecutionResult: &sdkpb.ExecutionResult{
			Result: &sdkpb.ExecutionResult_Value{Value: valuespb.NewStringValue("out")},
		},
	}
	respPayload, err := anypb.New(confResp)
	require.NoError(t, err)

	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	window := settings.TimeRange(start, end).DefaultValue.String()

	for _, tc := range []struct {
		name               string
		activePeriod       string
		executionTimestamp time.Time
		populated          bool
	}{
		{name: "window inactive", executionTimestamp: start.Add(time.Hour)},
		{name: "timestamp outside window", activePeriod: window, executionTimestamp: end.Add(time.Second)},
		{name: "timestamp inside window", activePeriod: window, executionTimestamp: start.Add(time.Hour), populated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			capReg := regmocks.NewCapabilitiesRegistry(t)
			execCap := capmocks.NewExecutableCapability(t)
			capReg.EXPECT().GetExecutable(matches.AnyContext, confidentialWorkflowsCapabilityID).
				Return(execCap, nil).Once()
			execCap.EXPECT().Execute(matches.AnyContext, mock.MatchedBy(func(req capabilities.CapabilityRequest) bool {
				if tc.populated {
					return req.Metadata.WorkflowRegistryAddress == testWorkflowRegistryAddress &&
						req.Metadata.WorkflowRegistryChainSelector == testWorkflowRegistryChainSelector &&
						req.Metadata.EngineVersion == platform.ValueWorkflowVersionV2
				}
				return req.Metadata.WorkflowRegistryAddress == "" &&
					req.Metadata.WorkflowRegistryChainSelector == "" &&
					req.Metadata.EngineVersion == ""
			})).Return(capabilities.CapabilityResponse{Payload: respPayload}, nil).Once()

			mod := mustNewConfidentialModule(t,
				capReg,
				&confidentialrelay.ExecutionHandlers{},
				"https://example.com/binary.wasm",
				[]byte("fakehash"),
				"wf-123",
				"owner-abc",
				"my-workflow",
				"v1",
				limits.NewGateLimiter(true),
				lggr,
			)
			if tc.activePeriod != "" {
				mod.creSettingsGetter = staticSettingsGetter{
					key:   cresettings.Default.PerWorkflow.FeatureConfidentialWorkflowEventMetadataActivePeriod.GetKey(),
					value: tc.activePeriod,
				}
			}

			_, err := mod.Execute(ctx, execReq, &stubExecutionHelper{
				executionID:        "exec-456",
				executionTimestamp: tc.executionTimestamp,
			})
			require.NoError(t, err)
		})
	}
}

const (
	testWorkflowRegistryAddress       = "0x0000000000000000000000000000000000000001"
	testWorkflowRegistryChainSelector = "16015286601757825753"
)

type staticSettingsGetter struct {
	key   string
	value string
}

func (g staticSettingsGetter) GetScoped(_ context.Context, _ settings.Scope, key string) (string, error) {
	if key == g.key {
		return g.value, nil
	}
	return "", nil
}

func mustNewConfidentialModule(t *testing.T, capRegistry *regmocks.CapabilitiesRegistry, executionHandlers *confidentialrelay.ExecutionHandlers, binaryURL string, binaryHash []byte, workflowID, workflowOwner, workflowName, workflowTag string, enabledGate limits.GateLimiter, lggr logger.Logger) *ConfidentialModule {
	t.Helper()
	m, err := NewConfidentialModule(capRegistry, executionHandlers, binaryURL, binaryHash, workflowID, workflowOwner, workflowName, workflowTag, testWorkflowRegistryAddress, testWorkflowRegistryChainSelector, func(context.Context, string) (string, error) { return "org-test", nil }, enabledGate, nil, lggr)
	require.NoError(t, err)
	t.Cleanup(m.Close)
	return m
}

func TestNewConfidentialModule_NilGate(t *testing.T) {
	t.Parallel()
	capReg := regmocks.NewCapabilitiesRegistry(t)
	_, err := NewConfidentialModule(capReg, &confidentialrelay.ExecutionHandlers{}, "", nil, "wf", "owner", "name", "tag", "", "", func(context.Context, string) (string, error) { return "org-test", nil }, nil, nil, logger.Test(t))
	require.Error(t, err)
}
