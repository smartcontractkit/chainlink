package v2

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jonboulle/clockwork"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/smartcontractkit/cre-sdk-go/internal_testing/capabilities/basicaction"
	"github.com/smartcontractkit/cre-sdk-go/internal_testing/capabilities/basictrigger"

	"github.com/smartcontractkit/chainlink-common/keystore/corekeys/workflowkey"
	"github.com/smartcontractkit/chainlink-common/pkg/beholder/beholdertest"
	commoncap "github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	caperrors "github.com/smartcontractkit/chainlink-common/pkg/capabilities/errors"
	capreg "github.com/smartcontractkit/chainlink-common/pkg/capabilities/registry"
	confworkflowtypes "github.com/smartcontractkit/chainlink-common/pkg/capabilities/v2/actions/confidentialworkflow"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/v2/actions/confidentialworkflow/server"
	commonconfig "github.com/smartcontractkit/chainlink-common/pkg/config"
	"github.com/smartcontractkit/chainlink-common/pkg/contexts"
	"github.com/smartcontractkit/chainlink-common/pkg/custmsg"
	"github.com/smartcontractkit/chainlink-common/pkg/resourcemanager"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	"github.com/smartcontractkit/chainlink-common/pkg/services/orgresolver"
	"github.com/smartcontractkit/chainlink-common/pkg/services/servicetest"
	"github.com/smartcontractkit/chainlink-common/pkg/settings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/cresettings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink-common/pkg/types/core"
	pkgworkflows "github.com/smartcontractkit/chainlink-common/pkg/workflows"
	"github.com/smartcontractkit/chainlink-protos/cre/go/sdk"
	linkingclient "github.com/smartcontractkit/chainlink-protos/linking-service/go/v1"
	storage_service "github.com/smartcontractkit/chainlink-protos/storage-service/go"
	eventsv2 "github.com/smartcontractkit/chainlink-protos/workflows/go/v2"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/confidentialrelay"
	"github.com/smartcontractkit/chainlink/v2/core/internal/testutils"
	"github.com/smartcontractkit/chainlink/v2/core/internal/testutils/pgtest"
	"github.com/smartcontractkit/chainlink/v2/core/internal/testutils/wasmtest"
	"github.com/smartcontractkit/chainlink/v2/core/logger"
	ghcapabilities "github.com/smartcontractkit/chainlink/v2/core/services/gateway/handlers/capabilities"
	"github.com/smartcontractkit/chainlink/v2/core/services/job"
	artifacts "github.com/smartcontractkit/chainlink/v2/core/services/workflows/artifacts/v2"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/events"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/ratelimiter"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/shardownership"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/store"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/syncer/v2/mocks"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/syncerlimiter"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/types"
	v2 "github.com/smartcontractkit/chainlink/v2/core/services/workflows/v2"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/v2/triggers"
)

type mockFetchResp struct {
	Body []byte
	Err  error
}

type mockFetcher struct {
	responseMap map[string]mockFetchResp
	calledMap   map[string]int
}

func (m *mockFetcher) Fetch(_ context.Context, mid string, req ghcapabilities.Request) ([]byte, error) {
	m.calledMap[req.URL]++
	return m.responseMap[req.URL].Body, m.responseMap[req.URL].Err
}

func (m *mockFetcher) RetrieveURL(ctx context.Context, req *storage_service.DownloadArtifactRequest) (string, error) {
	m.calledMap[req.Id]++
	return string(m.responseMap[req.Id+"-"+req.Type.String()].Body), m.responseMap[req.Id+"-"+req.Type.String()].Err
}

func (m *mockFetcher) Calls(identifier string) int {
	return m.calledMap[identifier]
}

func (m *mockFetcher) FetcherFunc() types.FetcherFunc {
	return m.Fetch
}

func (m *mockFetcher) RetrieverFunc() types.LocationRetrieverFunc {
	return m.RetrieveURL
}

func newMockFetcher(m map[string]mockFetchResp) *mockFetcher {
	return &mockFetcher{responseMap: m, calledMap: map[string]int{}}
}

type mockEngine struct {
	CloseErr error
	ReadyErr error
	StartErr error
}

func (m *mockEngine) Ready() error {
	return m.ReadyErr
}

func (m *mockEngine) Close() error {
	return m.CloseErr
}

func (m *mockEngine) Start(_ context.Context) error {
	return m.StartErr
}

func (m *mockEngine) HealthReport() map[string]error { return nil }

func (m *mockEngine) Name() string { return "mockEngine" }

func (m *mockEngine) ExecuteTrigger(context.Context, triggers.CoordinatedEvent) error { return nil }

func (m *mockEngine) Subscribe(context.Context) ([]*sdk.TriggerSubscription, error) {
	return nil, nil
}

func (m *mockEngine) Tenant() contexts.CRE { return contexts.CRE{} }

func (m *mockEngine) SdkName() string { return "" }

func (m *mockEngine) Drain() bool { return false }

func (m *mockEngine) ActiveExecutions() int32 { return 0 }

func (m *mockEngine) DrainStartedAt() (time.Time, bool) { return time.Time{}, false }

func (m *mockEngine) IsCoordinated() bool { return false }

type mockDrainableEngine struct {
	mockEngine
	draining         atomic.Bool
	activeExecutions atomic.Int32
	drainCalls       atomic.Int32
	closeCalls       atomic.Int32
	drainStartedAtNs atomic.Int64
}

func (m *mockDrainableEngine) Drain() bool {
	started := m.draining.CompareAndSwap(false, true)
	m.draining.Store(true)
	m.drainCalls.Add(1)
	m.drainStartedAtNs.CompareAndSwap(0, time.Now().UnixNano())
	return started
}

func (m *mockDrainableEngine) ActiveExecutions() int32 {
	return m.activeExecutions.Load()
}

func (m *mockDrainableEngine) DrainStartedAt() (time.Time, bool) {
	ns := m.drainStartedAtNs.Load()
	if ns == 0 {
		return time.Time{}, false
	}

	return time.Unix(0, ns), true
}

func (m *mockDrainableEngine) Close() error {
	m.closeCalls.Add(1)
	return m.CloseErr
}

// mockEngineFactory returns a standard mock engine factory for tests.
// It sends nil to initDone to signal successful initialization.
func mockEngineFactory(ctx context.Context, wfid, owner string, name types.WorkflowName, tag string, config, binary []byte, binaryURL string, cachedTriggerSubs []byte, initDone chan<- error) (v2.WorkflowEngine, error) {
	if initDone != nil {
		initDone <- nil
	}
	return &mockEngine{}, nil
}

func Test_Handler(t *testing.T) {
	t.Parallel()
	t.Run("fails with unsupported event type", func(t *testing.T) {
		t.Parallel()
		lggr := logger.TestLogger(t)
		lf := limits.Factory{Logger: lggr}
		emitter := custmsg.NewLabeler()
		wfStore := store.NewInMemoryStore(lggr, clockwork.NewFakeClock())
		registry := capreg.NewRegistry(lggr)
		registry.SetRegistryMetadata(&capreg.TestRegistryMetadata{})
		workflowEncryptionKey := workflowkey.MustNewXXXTestingOnly(big.NewInt(1))

		mockORM := mocks.NewORM(t)
		ctx := t.Context()
		limiters, err := v2.NewLimiters(lf, nil)
		require.NoError(t, err)
		rl, err := ratelimiter.NewRateLimiter(rlConfig)
		require.NoError(t, err)
		workflowLimits, err := syncerlimiter.NewWorkflowLimits(lggr, syncerlimiter.Config{Global: 200, PerOwner: 200}, lf)
		require.NoError(t, err)

		giveEvent := Event{
			Head: Head{
				Hash:      "0x123",
				Height:    "123",
				Timestamp: 1234567890,
			},
		}
		retriever := func(_ context.Context, _ *storage_service.DownloadArtifactRequest) (string, error) {
			return "", nil
		}
		fetcher := func(_ context.Context, _ string, _ ghcapabilities.Request) ([]byte, error) {
			return []byte("contents"), nil
		}

		store, err := artifacts.NewStore(lggr, mockORM, fetcher, retriever, clockwork.NewFakeClock(), workflowkey.Key{}, custmsg.NewLabeler(), lf, artifacts.WithConfig(artifacts.StoreConfig{
			ArtifactStorageHost: "example.com",
		}))
		require.NoError(t, err)

		featureFlags, err := v2.NewFeatureFlags(lf, nil)
		require.NoError(t, err)

		h, err := NewEventHandler(lggr, wfStore, nil, true, registry, &confidentialrelay.ExecutionHandlers{}, NewEngineRegistry(), emitter, limiters, featureFlags, rl, workflowLimits, store, workflowEncryptionKey, &testDonNotifier{})
		require.NoError(t, err)

		err = h.Handle(ctx, giveEvent)
		require.Error(t, err)
		require.Contains(t, err.Error(), "event type unsupported")
	})
}

const (
	binaryCmd    = "core/services/workflows/test/wasm/v2/cmd/without_tee"
	noTeeV2Cmd   = "core/services/workflows/test/wasm/v2/cmd/without_tee"
	withTeeV2Cmd = "core/services/workflows/test/wasm/v2/cmd/with_tee"
)

func Test_workflowRegisteredHandler(t *testing.T) {
	t.Parallel()
	binaryURLFactory := func(wfID string) string {
		return "http://example.com/" + wfID + "/binary"
	}
	configURLFactory := func(wfID string) string {
		return "http://example.com/" + wfID + "/config"
	}
	config := []byte("")
	wfOwner := testutils.NewAddress().Bytes()

	binary := wasmtest.GetTestBinary(t, binaryCmd, true)
	encodedBinary := []byte(base64.StdEncoding.EncodeToString(binary))
	workflowTag := "workflow-tag"
	signedURLParameter := "?auth=abc123"

	cachedSubsPayload, err := proto.Marshal(&sdk.TriggerSubscriptionRequest{
		Subscriptions: []*sdk.TriggerSubscription{{Id: "id_0", Method: "method"}},
	})
	require.NoError(t, err)

	defaultValidationFn := func(t *testing.T, ctx context.Context, event WorkflowRegisteredEvent, h *eventHandler, s *artifacts.Store, wfOwner []byte, wfName string, wfID types.WorkflowID, _ *mockFetcher) {
		err := h.workflowRegisteredEvent(ctx, event)
		require.NoError(t, err)

		// Verify the record is updated in the database
		dbSpec, err := s.GetWorkflowSpec(ctx, wfID.Hex())
		require.NoError(t, err)
		require.Equal(t, hex.EncodeToString(wfOwner), dbSpec.WorkflowOwner)
		require.Equal(t, wfName, dbSpec.WorkflowName)
		require.Equal(t, workflowTag, dbSpec.WorkflowTag)
		require.Equal(t, job.WorkflowSpecStatusActive, dbSpec.Status)

		// Verify the engine is started
		engine, ok := h.engineRegistry.Get(wfID)
		require.True(t, ok)
		err = engine.Ready()
		require.NoError(t, err)
	}

	defaultValidationFnWithFetch := func(t *testing.T, ctx context.Context, event WorkflowRegisteredEvent, h *eventHandler, s *artifacts.Store, wfOwner []byte, wfName string, wfID types.WorkflowID, fetcher *mockFetcher, binaryURL, configURL string) {
		defaultValidationFn(t, ctx, event, h, s, wfOwner, wfName, wfID, fetcher)

		// Verify that the URLs have been called
		require.Equal(t, 1, fetcher.Calls(binaryURL+signedURLParameter))
		require.Equal(t, 1, fetcher.Calls(configURL+signedURLParameter))
	}

	tt := []testCase{
		{
			Name: "success with active workflow registered",
			fetcherFactory: func(wfID []byte) *mockFetcher {
				wfIDString := hex.EncodeToString(wfID)
				signedBinaryURL := binaryURLFactory(wfIDString) + signedURLParameter
				signedConfigURL := configURLFactory(wfIDString) + signedURLParameter
				return newMockFetcher(map[string]mockFetchResp{
					wfIDString + "-ARTIFACT_TYPE_BINARY": {Body: []byte(signedBinaryURL), Err: nil},
					wfIDString + "-ARTIFACT_TYPE_CONFIG": {Body: []byte(signedConfigURL), Err: nil},
					signedBinaryURL:                      {Body: encodedBinary, Err: nil},
					signedConfigURL:                      {Body: config, Err: nil},
				})
			},
			engineFactoryFn:  mockEngineFactory,
			GiveConfig:       config,
			ConfigURLFactory: configURLFactory,
			BinaryURLFactory: binaryURLFactory,
			GiveBinary:       binary,
			WFOwner:          wfOwner,
			Event: func(wfID []byte, wfName string, wfOwner []byte) WorkflowRegisteredEvent {
				wfIDString := hex.EncodeToString(wfID)
				return WorkflowRegisteredEvent{
					Status:        WorkflowStatusActive,
					WorkflowID:    [32]byte(wfID),
					WorkflowOwner: wfOwner,
					WorkflowName:  wfName,
					WorkflowTag:   workflowTag,
					BinaryURL:     binaryURLFactory(wfIDString),
					ConfigURL:     configURLFactory(wfIDString),
				}
			},
			validationFn: defaultValidationFnWithFetch,
		},
		{
			Name: "correctly generates the workflow name",
			fetcherFactory: func(wfID []byte) *mockFetcher {
				wfIDString := hex.EncodeToString(wfID)
				signedBinaryURL := binaryURLFactory(wfIDString) + signedURLParameter
				signedConfigURL := configURLFactory(wfIDString) + signedURLParameter
				return newMockFetcher(map[string]mockFetchResp{
					wfIDString + "-ARTIFACT_TYPE_BINARY": {Body: []byte(signedBinaryURL), Err: nil},
					wfIDString + "-ARTIFACT_TYPE_CONFIG": {Body: []byte(signedConfigURL), Err: nil},
					signedBinaryURL:                      {Body: encodedBinary, Err: nil},
					signedConfigURL:                      {Body: config, Err: nil},
				})
			},
			engineFactoryFn: func(ctx context.Context, wfid, owner string, name types.WorkflowName, tag string, config, binary []byte, binaryURL string, cachedTriggerSubs []byte, initDone chan<- error) (v2.WorkflowEngine, error) {
				if _, err := hex.DecodeString(name.Hex()); err != nil {
					return nil, fmt.Errorf("invalid workflow name: %w", err)
				}
				want := hex.EncodeToString([]byte(pkgworkflows.HashTruncateName(name.String())))
				if want != name.Hex() {
					return nil, fmt.Errorf("invalid workflow name: doesn't match, got %s, want %s", name.Hex(), want)
				}
				if initDone != nil {
					initDone <- nil
				}
				return &mockEngine{}, nil
			},
			GiveConfig:       config,
			ConfigURLFactory: configURLFactory,
			BinaryURLFactory: binaryURLFactory,
			GiveBinary:       binary,
			WFOwner:          wfOwner,
			Event: func(wfID []byte, wfName string, wfOwner []byte) WorkflowRegisteredEvent {
				return WorkflowRegisteredEvent{
					Status:        WorkflowStatusActive,
					WorkflowID:    [32]byte(wfID),
					WorkflowOwner: wfOwner,
					WorkflowName:  wfName,
					WorkflowTag:   workflowTag,
					BinaryURL:     binaryURLFactory(hex.EncodeToString(wfID)),
					ConfigURL:     configURLFactory(hex.EncodeToString(wfID)),
				}
			},
			validationFn: defaultValidationFnWithFetch,
		},
		{
			Name: "fails to start engine",
			fetcherFactory: func(wfID []byte) *mockFetcher {
				wfIDString := hex.EncodeToString(wfID)
				signedBinaryURL := binaryURLFactory(wfIDString) + signedURLParameter
				signedConfigURL := configURLFactory(wfIDString) + signedURLParameter
				return newMockFetcher(map[string]mockFetchResp{
					wfIDString + "-ARTIFACT_TYPE_BINARY": {Body: []byte(signedBinaryURL), Err: nil},
					wfIDString + "-ARTIFACT_TYPE_CONFIG": {Body: []byte(signedConfigURL), Err: nil},
					signedBinaryURL:                      {Body: encodedBinary, Err: nil},
					signedConfigURL:                      {Body: config, Err: nil},
				})
			},
			engineFactoryFn: func(ctx context.Context, wfid, owner string, name types.WorkflowName, tag string, config, binary []byte, binaryURL string, cachedTriggerSubs []byte, initDone chan<- error) (v2.WorkflowEngine, error) {
				if initDone != nil {
					initDone <- nil
				}
				return &mockEngine{StartErr: assert.AnError}, nil
			},
			GiveConfig:       config,
			ConfigURLFactory: configURLFactory,
			BinaryURLFactory: binaryURLFactory,
			GiveBinary:       binary,
			WFOwner:          wfOwner,
			Event: func(wfID []byte, wfName string, wfOwner []byte) WorkflowRegisteredEvent {
				return WorkflowRegisteredEvent{
					Status:        WorkflowStatusActive,
					WorkflowID:    [32]byte(wfID),
					WorkflowOwner: wfOwner,
					WorkflowName:  wfName,
					WorkflowTag:   workflowTag,
					BinaryURL:     binaryURLFactory(hex.EncodeToString(wfID)),
					ConfigURL:     configURLFactory(hex.EncodeToString(wfID)),
				}
			},
			validationFn: func(t *testing.T, ctx context.Context, event WorkflowRegisteredEvent, h *eventHandler,
				s *artifacts.Store, wfOwner []byte, wfName string, wfID types.WorkflowID, fetcher *mockFetcher, binaryURL, configURL string,
			) {
				err := h.workflowRegisteredEvent(ctx, event)
				require.Error(t, err)
				require.ErrorIs(t, err, assert.AnError)
			},
		},
		{
			Name: "succeeds if correct engine already exists",
			fetcherFactory: func(wfID []byte) *mockFetcher {
				wfIDString := hex.EncodeToString(wfID)
				signedBinaryURL := binaryURLFactory(wfIDString) + signedURLParameter
				signedConfigURL := configURLFactory(wfIDString) + signedURLParameter
				return newMockFetcher(map[string]mockFetchResp{
					wfIDString + "-ARTIFACT_TYPE_BINARY": {Body: []byte(signedBinaryURL), Err: nil},
					wfIDString + "-ARTIFACT_TYPE_CONFIG": {Body: []byte(signedConfigURL), Err: nil},
					signedBinaryURL:                      {Body: encodedBinary, Err: nil},
					signedConfigURL:                      {Body: config, Err: nil},
				})
			},
			GiveConfig:       config,
			ConfigURLFactory: configURLFactory,
			BinaryURLFactory: binaryURLFactory,
			GiveBinary:       binary,
			WFOwner:          wfOwner,
			Event: func(wfID []byte, wfName string, wfOwner []byte) WorkflowRegisteredEvent {
				return WorkflowRegisteredEvent{
					Status:        WorkflowStatusActive,
					WorkflowID:    [32]byte(wfID),
					WorkflowOwner: wfOwner,
					WorkflowName:  wfName,
					WorkflowTag:   workflowTag,
					BinaryURL:     binaryURLFactory(hex.EncodeToString(wfID)),
					ConfigURL:     configURLFactory(hex.EncodeToString(wfID)),
				}
			},
			validationFn: func(t *testing.T, ctx context.Context, event WorkflowRegisteredEvent, h *eventHandler, s *artifacts.Store, wfOwner []byte, wfName string, wfID types.WorkflowID, fetcher *mockFetcher, binaryURL, configURL string) {
				me := &mockEngine{}
				err := h.engineRegistry.Add(wfID, event.Source, me)
				require.NoError(t, err)
				err = h.workflowRegisteredEvent(ctx, event)
				require.NoError(t, err)
			},
		},
		{
			Name: "handles incorrect engine already exists",
			fetcherFactory: func(wfID []byte) *mockFetcher {
				wfIDString := hex.EncodeToString(wfID)
				signedBinaryURL := binaryURLFactory(wfIDString) + signedURLParameter
				signedConfigURL := configURLFactory(wfIDString) + signedURLParameter
				return newMockFetcher(map[string]mockFetchResp{
					wfIDString + "-ARTIFACT_TYPE_BINARY": {Body: []byte(signedBinaryURL), Err: nil},
					wfIDString + "-ARTIFACT_TYPE_CONFIG": {Body: []byte(signedConfigURL), Err: nil},
					signedBinaryURL:                      {Body: encodedBinary, Err: nil},
					signedConfigURL:                      {Body: config, Err: nil},
				})
			},
			GiveConfig:       config,
			ConfigURLFactory: configURLFactory,
			BinaryURLFactory: binaryURLFactory,
			GiveBinary:       binary,
			WFOwner:          wfOwner,
			Event: func(wfID []byte, wfName string, wfOwner []byte) WorkflowRegisteredEvent {
				return WorkflowRegisteredEvent{
					Status:        WorkflowStatusActive,
					WorkflowID:    [32]byte(wfID),
					WorkflowOwner: wfOwner,
					WorkflowName:  wfName,
					WorkflowTag:   workflowTag,
					BinaryURL:     binaryURLFactory(hex.EncodeToString(wfID)),
					ConfigURL:     configURLFactory(hex.EncodeToString(wfID)),
				}
			},
			engineFactoryFn: mockEngineFactory,
			validationFn: func(t *testing.T, ctx context.Context, event WorkflowRegisteredEvent, h *eventHandler, s *artifacts.Store, wfOwner []byte, wfName string, wfID types.WorkflowID, fetcher *mockFetcher, binaryURL, configURL string) {
				me := &mockEngine{}
				oldWfIDBytes := [32]byte{0, 1, 2, 3, 5}
				err := h.engineRegistry.Add(oldWfIDBytes, event.Source, me)
				require.NoError(t, err)
				err = h.workflowRegisteredEvent(ctx, event)
				require.NoError(t, err)
				engineInRegistry, ok := h.engineRegistry.Get(wfID)
				assert.True(t, ok)
				require.Equal(t, engineInRegistry.WorkflowID, wfID)
			},
		},
		{
			Name: "success with paused workflow registered",
			fetcherFactory: func(wfID []byte) *mockFetcher {
				wfIDString := hex.EncodeToString(wfID)
				signedBinaryURL := binaryURLFactory(wfIDString) + signedURLParameter
				signedConfigURL := configURLFactory(wfIDString) + signedURLParameter
				return newMockFetcher(map[string]mockFetchResp{
					wfIDString + "-ARTIFACT_TYPE_BINARY": {Body: []byte(signedBinaryURL), Err: nil},
					wfIDString + "-ARTIFACT_TYPE_CONFIG": {Body: []byte(signedConfigURL), Err: nil},
					signedBinaryURL:                      {Body: encodedBinary, Err: nil},
					signedConfigURL:                      {Body: config, Err: nil},
				})
			},
			GiveConfig:       config,
			ConfigURLFactory: configURLFactory,
			BinaryURLFactory: binaryURLFactory,
			GiveBinary:       binary,
			WFOwner:          wfOwner,
			Event: func(wfID []byte, wfName string, wfOwner []byte) WorkflowRegisteredEvent {
				return WorkflowRegisteredEvent{
					Status:        WorkflowStatusPaused,
					WorkflowID:    [32]byte(wfID),
					WorkflowOwner: wfOwner,
					WorkflowName:  wfName,
					WorkflowTag:   workflowTag,
					BinaryURL:     binaryURLFactory(hex.EncodeToString(wfID)),
					ConfigURL:     configURLFactory(hex.EncodeToString(wfID)),
				}
			},
			validationFn: func(t *testing.T, ctx context.Context, event WorkflowRegisteredEvent, h *eventHandler,
				s *artifacts.Store, wfOwner []byte, wfName string, wfID types.WorkflowID, fetcher *mockFetcher, binaryURL, configURL string,
			) {
				err := h.workflowRegisteredEvent(ctx, event)
				require.NoError(t, err)

				// Verify the record is updated in the database
				dbSpec, err := s.GetWorkflowSpec(ctx, wfID.Hex())
				require.NoError(t, err)
				require.Equal(t, hex.EncodeToString(wfOwner), dbSpec.WorkflowOwner)
				require.Equal(t, wfName, dbSpec.WorkflowName)
				require.Equal(t, job.WorkflowSpecStatusPaused, dbSpec.Status)

				// Verify there is no running engine
				_, ok := h.engineRegistry.Get(wfID)
				assert.False(t, ok)
			},
		},
		{
			Name: "same wf ID, different status",
			fetcherFactory: func(wfID []byte) *mockFetcher {
				wfIDString := hex.EncodeToString(wfID)
				signedBinaryURL := binaryURLFactory(wfIDString) + signedURLParameter
				signedConfigURL := configURLFactory(wfIDString) + signedURLParameter
				return newMockFetcher(map[string]mockFetchResp{
					wfIDString + "-ARTIFACT_TYPE_BINARY": {Body: []byte(signedBinaryURL), Err: nil},
					wfIDString + "-ARTIFACT_TYPE_CONFIG": {Body: []byte(signedConfigURL), Err: nil},
					signedBinaryURL:                      {Body: encodedBinary, Err: nil},
					signedConfigURL:                      {Body: config, Err: nil},
				})
			},
			GiveConfig:       config,
			ConfigURLFactory: configURLFactory,
			BinaryURLFactory: binaryURLFactory,
			GiveBinary:       binary,
			WFOwner:          wfOwner,
			Event: func(wfID []byte, wfName string, wfOwner []byte) WorkflowRegisteredEvent {
				return WorkflowRegisteredEvent{
					Status:        WorkflowStatusActive,
					WorkflowID:    [32]byte(wfID),
					WorkflowOwner: wfOwner,
					WorkflowName:  wfName,
					WorkflowTag:   workflowTag,
					BinaryURL:     binaryURLFactory(hex.EncodeToString(wfID)),
					ConfigURL:     configURLFactory(hex.EncodeToString(wfID)),
				}
			},
			engineFactoryFn: mockEngineFactory,
			validationFn: func(t *testing.T, ctx context.Context, event WorkflowRegisteredEvent, h *eventHandler,
				s *artifacts.Store, wfOwner []byte, wfName string, wfID types.WorkflowID, fetcher *mockFetcher, binaryURL, configURL string,
			) {
				// Create the record in the database
				entry := &job.WorkflowSpec{
					Workflow:      hex.EncodeToString(binary),
					Config:        string(config),
					WorkflowID:    event.WorkflowID.Hex(),
					Status:        job.WorkflowSpecStatusPaused,
					WorkflowOwner: hex.EncodeToString(event.WorkflowOwner),
					WorkflowName:  event.WorkflowName,
					SpecType:      job.WASMFile,
					BinaryURL:     event.BinaryURL,
					ConfigURL:     event.ConfigURL,
				}
				_, err := s.UpsertWorkflowSpec(ctx, entry)
				require.NoError(t, err)

				err = h.workflowRegisteredEvent(ctx, event)
				require.NoError(t, err)

				// Verify the record is updated in the database
				dbSpec, err := s.GetWorkflowSpec(ctx, wfID.Hex())
				require.NoError(t, err)
				require.Equal(t, hex.EncodeToString(wfOwner), dbSpec.WorkflowOwner)
				require.Equal(t, wfName, dbSpec.WorkflowName)

				// This reflects the event status, not what was previously stored in the DB
				require.Equal(t, job.WorkflowSpecStatusActive, dbSpec.Status)

				_, ok := h.engineRegistry.Get(wfID)
				assert.True(t, ok)
			},
		},
		{
			Name:             "skips fetch if config url is missing",
			GiveConfig:       make([]byte, 0),
			ConfigURLFactory: func(string) string { return "" },
			BinaryURLFactory: binaryURLFactory,
			GiveBinary:       binary,
			WFOwner:          wfOwner,
			fetcherFactory: func(wfID []byte) *mockFetcher {
				wfIDString := hex.EncodeToString(wfID)
				signedBinaryURL := binaryURLFactory(wfIDString) + signedURLParameter
				return newMockFetcher(map[string]mockFetchResp{
					wfIDString + "-ARTIFACT_TYPE_BINARY": {Body: []byte(signedBinaryURL), Err: nil},
					signedBinaryURL:                      {Body: encodedBinary, Err: nil},
				})
			},
			engineFactoryFn: mockEngineFactory,
			validationFn: func(t *testing.T, ctx context.Context, event WorkflowRegisteredEvent, h *eventHandler, s *artifacts.Store, wfOwner []byte, wfName string, wfID types.WorkflowID, fetcher *mockFetcher, binaryURL, configURL string) {
				defaultValidationFn(t, ctx, event, h, s, wfOwner, wfName, wfID, fetcher)

				// Verify that the URLs have been called
				require.Equal(t, 1, fetcher.Calls(binaryURL+signedURLParameter))
				require.Equal(t, 0, fetcher.Calls(configURL+signedURLParameter))
			},
			Event: func(wfID []byte, wfName string, wfOwner []byte) WorkflowRegisteredEvent {
				return WorkflowRegisteredEvent{
					Status:        WorkflowStatusActive,
					WorkflowID:    [32]byte(wfID),
					WorkflowOwner: wfOwner,
					WorkflowName:  wfName,
					WorkflowTag:   workflowTag,
					BinaryURL:     binaryURLFactory(hex.EncodeToString(wfID)),
				}
			},
		},
		{
			Name:             "skips fetching if same DB entry exists",
			GiveConfig:       config,
			ConfigURLFactory: configURLFactory,
			BinaryURLFactory: binaryURLFactory,
			GiveBinary:       binary,
			WFOwner:          wfOwner,
			fetcherFactory: func(wfID []byte) *mockFetcher {
				wfIDString := hex.EncodeToString(wfID)
				signedBinaryURL := binaryURLFactory(wfIDString) + signedURLParameter
				signedConfigURL := configURLFactory(wfIDString) + signedURLParameter
				return newMockFetcher(map[string]mockFetchResp{
					wfIDString + "-ARTIFACT_TYPE_BINARY": {Body: []byte(signedBinaryURL), Err: nil},
					wfIDString + "-ARTIFACT_TYPE_CONFIG": {Body: []byte(signedConfigURL), Err: nil},
					signedBinaryURL:                      {Body: encodedBinary, Err: nil},
					signedConfigURL:                      {Body: config, Err: nil},
				})
			},
			engineFactoryFn: mockEngineFactory,
			validationFn: func(t *testing.T, ctx context.Context, event WorkflowRegisteredEvent, h *eventHandler, s *artifacts.Store, wfOwner []byte, wfName string, wfID types.WorkflowID, fetcher *mockFetcher, binaryURL, configURL string) {
				// Create the record in the database
				entry := &job.WorkflowSpec{
					Workflow:      hex.EncodeToString(binary),
					Config:        string(config),
					WorkflowID:    hex.EncodeToString(event.WorkflowID[:]),
					Status:        job.WorkflowSpecStatusActive,
					WorkflowOwner: hex.EncodeToString(event.WorkflowOwner),
					WorkflowName:  event.WorkflowName,
					WorkflowTag:   workflowTag,
					SpecType:      job.WASMFile,
					BinaryURL:     binaryURL,
					ConfigURL:     configURL,
				}
				_, err := s.UpsertWorkflowSpec(ctx, entry)
				require.NoError(t, err)

				defaultValidationFn(t, ctx, event, h, s, wfOwner, wfName, wfID, fetcher)

				// Verify that the URLs have not been called
				require.Equal(t, 0, fetcher.Calls(binaryURL+signedURLParameter))
				require.Equal(t, 0, fetcher.Calls(configURL+signedURLParameter))
			},
			Event: func(wfID []byte, wfName string, wfOwner []byte) WorkflowRegisteredEvent {
				return WorkflowRegisteredEvent{
					Status:        WorkflowStatusActive,
					WorkflowID:    [32]byte(wfID),
					WorkflowOwner: wfOwner,
					WorkflowName:  wfName,
					BinaryURL:     binaryURLFactory(hex.EncodeToString(wfID)),
					ConfigURL:     configURLFactory(hex.EncodeToString(wfID)),
				}
			},
		},
		{
			// Regression: pausing tombstones the spec row (status=paused, artifact payload
			// cleared). Re-activation must refetch from the URLs; serving the tombstone as a
			// cache hit restores empty artifacts and the activation dies on the workflowID
			// check with a non-retryable "workflowID mismatch".
			Name:             "re-activates a paused workflow by refetching cleared artifacts",
			GiveConfig:       config,
			ConfigURLFactory: configURLFactory,
			BinaryURLFactory: binaryURLFactory,
			GiveBinary:       binary,
			WFOwner:          wfOwner,
			fetcherFactory: func(wfID []byte) *mockFetcher {
				wfIDString := hex.EncodeToString(wfID)
				signedBinaryURL := binaryURLFactory(wfIDString) + signedURLParameter
				signedConfigURL := configURLFactory(wfIDString) + signedURLParameter
				return newMockFetcher(map[string]mockFetchResp{
					wfIDString + "-ARTIFACT_TYPE_BINARY": {Body: []byte(signedBinaryURL), Err: nil},
					wfIDString + "-ARTIFACT_TYPE_CONFIG": {Body: []byte(signedConfigURL), Err: nil},
					signedBinaryURL:                      {Body: encodedBinary, Err: nil},
					signedConfigURL:                      {Body: config, Err: nil},
				})
			},
			engineFactoryFn: mockEngineFactory,
			validationFn: func(t *testing.T, ctx context.Context, event WorkflowRegisteredEvent, h *eventHandler, s *artifacts.Store, wfOwner []byte, wfName string, wfID types.WorkflowID, fetcher *mockFetcher, binaryURL, configURL string) {
				defaultValidationFn(t, ctx, event, h, s, wfOwner, wfName, wfID, fetcher)

				require.NoError(t, h.workflowPausedEvent(ctx, WorkflowPausedEvent{WorkflowID: wfID}))
				paused, err := s.GetWorkflowSpec(ctx, wfID.Hex())
				require.NoError(t, err)
				require.Equal(t, job.WorkflowSpecStatusPaused, paused.Status)
				require.Empty(t, paused.Workflow, "pause must clear the artifact payload")

				require.NoError(t, h.workflowActivatedEvent(ctx, WorkflowActivatedEvent(event)))

				restored, err := s.GetWorkflowSpec(ctx, wfID.Hex())
				require.NoError(t, err)
				require.Equal(t, job.WorkflowSpecStatusActive, restored.Status)
				require.Equal(t, hex.EncodeToString(binary), restored.Workflow, "artifacts must be refetched, not restored empty")

				engine, ok := h.engineRegistry.Get(wfID)
				require.True(t, ok)
				require.NoError(t, engine.Ready())

				// One fetch for the initial activation, one for the post-pause restore.
				require.Equal(t, 2, fetcher.Calls(binaryURL+signedURLParameter))
				require.Equal(t, 2, fetcher.Calls(configURL+signedURLParameter))
			},
			Event: func(wfID []byte, wfName string, wfOwner []byte) WorkflowRegisteredEvent {
				wfIDString := hex.EncodeToString(wfID)
				return WorkflowRegisteredEvent{
					Status:        WorkflowStatusActive,
					WorkflowID:    [32]byte(wfID),
					WorkflowOwner: wfOwner,
					WorkflowName:  wfName,
					WorkflowTag:   workflowTag,
					BinaryURL:     binaryURLFactory(wfIDString),
					ConfigURL:     configURLFactory(wfIDString),
				}
			},
		},
		{
			// A trigger subscription payload persisted by a previous engine
			// start (workflow_specs_v2.trigger_subscriptions) must reach the
			// engine factory when a registration event recreates the engine.
			Name:                              "passes persisted trigger subscriptions to the engine factory",
			cachedTriggerSubscriptionsEnabled: true,
			GiveConfig:                        config,
			ConfigURLFactory:                  configURLFactory,
			BinaryURLFactory:                  binaryURLFactory,
			GiveBinary:                        binary,
			WFOwner:                           wfOwner,
			fetcherFactory: func(wfID []byte) *mockFetcher {
				wfIDString := hex.EncodeToString(wfID)
				signedBinaryURL := binaryURLFactory(wfIDString) + signedURLParameter
				signedConfigURL := configURLFactory(wfIDString) + signedURLParameter
				return newMockFetcher(map[string]mockFetchResp{
					wfIDString + "-ARTIFACT_TYPE_BINARY": {Body: []byte(signedBinaryURL), Err: nil},
					wfIDString + "-ARTIFACT_TYPE_CONFIG": {Body: []byte(signedConfigURL), Err: nil},
					signedBinaryURL:                      {Body: encodedBinary, Err: nil},
					signedConfigURL:                      {Body: config, Err: nil},
				})
			},
			engineFactoryFn: func(ctx context.Context, wfid, owner string, name types.WorkflowName, tag string, config, binary []byte, binaryURL string, cachedTriggerSubs []byte, initDone chan<- error) (v2.WorkflowEngine, error) {
				require.Equal(t, cachedSubsPayload, cachedTriggerSubs, "engine factory must receive the persisted trigger subscription payload")
				if initDone != nil {
					initDone <- nil
				}
				return &mockEngine{}, nil
			},
			validationFn: func(t *testing.T, ctx context.Context, event WorkflowRegisteredEvent, h *eventHandler, s *artifacts.Store, wfOwner []byte, wfName string, wfID types.WorkflowID, fetcher *mockFetcher, binaryURL, configURL string) {
				// Pre-populate the spec row (matching the event) plus a cached
				// trigger subscription payload, simulating a node restart after
				// a previous engine start cached this workflow's subs.
				entry := &job.WorkflowSpec{
					Workflow:      hex.EncodeToString(binary),
					Config:        string(config),
					WorkflowID:    wfID.Hex(),
					Status:        job.WorkflowSpecStatusActive,
					WorkflowOwner: hex.EncodeToString(wfOwner),
					WorkflowName:  wfName,
					WorkflowTag:   workflowTag,
					SpecType:      job.WASMFile,
					BinaryURL:     binaryURL,
					ConfigURL:     configURL,
				}
				_, err := s.UpsertWorkflowSpec(ctx, entry)
				require.NoError(t, err)
				require.NoError(t, s.SaveTriggerSubscriptions(ctx, wfID.Hex(), cachedSubsPayload))

				require.NoError(t, h.workflowRegisteredEvent(ctx, event))

				engine, ok := h.engineRegistry.Get(wfID)
				require.True(t, ok)
				require.NoError(t, engine.Ready())

				// The pre-populated spec row matched the event, so no artifact fetch was needed.
				require.Equal(t, 0, fetcher.Calls(binaryURL+signedURLParameter))
				require.Equal(t, 0, fetcher.Calls(configURL+signedURLParameter))
			},
			Event: func(wfID []byte, wfName string, wfOwner []byte) WorkflowRegisteredEvent {
				wfIDString := hex.EncodeToString(wfID)
				return WorkflowRegisteredEvent{
					Status:        WorkflowStatusActive,
					WorkflowID:    [32]byte(wfID),
					WorkflowOwner: wfOwner,
					WorkflowName:  wfName,
					WorkflowTag:   workflowTag,
					BinaryURL:     binaryURLFactory(wfIDString),
					ConfigURL:     configURLFactory(wfIDString),
				}
			},
		},
	}

	for _, tc := range tt {
		testRunningWorkflow(t, tc)
	}
}

func Test_workflowRegisteredHandler_confidentialRouting(t *testing.T) {
	t.Parallel()
	payload, err := anypb.New(&basictrigger.Outputs{CoolOutput: "foo"})
	require.NoError(t, err)

	triggerResponse := commoncap.TriggerResponse{
		Event: commoncap.TriggerEvent{
			TriggerType: "basic-test-capture",
			ID:          "id",
			Payload:     payload,
		},
	}

	t.Run("confidential workflow module is hooked correctly", func(t *testing.T) {
		t.Parallel()
		var (
			ctx                   = t.Context()
			lggr                  = logger.TestLogger(t)
			lf                    = limits.Factory{Logger: lggr}
			db                    = pgtest.NewSqlxDB(t)
			orm                   = artifacts.NewWorkflowRegistryDS(db, lggr)
			emitter               = custmsg.NewLabeler()
			binary                = wasmtest.GetTestBinary(t, withTeeV2Cmd, true)
			encodedBinary         = []byte(base64.StdEncoding.EncodeToString(binary))
			config                = []byte("")
			workflowName          = testutils.RandomizeName(t.Name())
			workflowEncryptionKey = workflowkey.MustNewXXXTestingOnly(big.NewInt(1))
		)
		wfOwner := testutils.NewAddress().Bytes()

		generatedWorkflowID, err := pkgworkflows.GenerateWorkflowID(wfOwner, workflowName, binary, config, "")
		require.NoError(t, err)
		wfIDString := hex.EncodeToString(generatedWorkflowID[:])

		binaryURL := "http://example.com/" + wfIDString + "/binary"
		configURL := "http://example.com/" + wfIDString + "/config"
		signedURLParameter := "?auth=abc123"
		signedBinaryURL := binaryURL + signedURLParameter
		signedConfigURL := configURL + signedURLParameter

		fetcher := newMockFetcher(map[string]mockFetchResp{
			wfIDString + "-ARTIFACT_TYPE_BINARY": {Body: []byte(signedBinaryURL), Err: nil},
			wfIDString + "-ARTIFACT_TYPE_CONFIG": {Body: []byte(signedConfigURL), Err: nil},
			signedBinaryURL:                      {Body: encodedBinary, Err: nil},
			signedConfigURL:                      {Body: config, Err: nil},
		})
		artifactStore, err := artifacts.NewStore(lggr, orm, fetcher.FetcherFunc(), fetcher.RetrieverFunc(), clockwork.NewFakeClock(), workflowkey.Key{}, custmsg.NewLabeler(), lf, artifacts.WithConfig(artifacts.StoreConfig{
			ArtifactStorageHost: "example.com",
		}))
		require.NoError(t, err)

		er := NewEngineRegistry()

		wfStore := store.NewInMemoryStore(lggr, clockwork.NewFakeClock())
		registry := capreg.NewRegistry(lggr)
		registry.SetRegistryMetadata(&capreg.TestRegistryMetadata{})
		trigger := &fireOnceTrigger{testActionBase{CapabilityInfo: commoncap.MustNewCapabilityInfo("basic-test-trigger@1.0.0", commoncap.CapabilityTypeCombined, "test capture")}, triggerResponse}
		require.NoError(t, registry.Add(ctx, trigger))
		action := &captureAction{
			t:              t,
			testActionBase: testActionBase{CapabilityInfo: commoncap.MustNewCapabilityInfo("basic-test-action@1.0.0", commoncap.CapabilityTypeCombined, "test action")},
		}
		require.NoError(t, registry.Add(ctx, action))

		// Build the expected request from the deployment and trigger identities.
		executionID, err := pkgworkflows.GenerateExecutionIDWithTriggerIndex(wfIDString, triggerResponse.Event.ID, 0)
		require.NoError(t, err)
		localNode, err := registry.LocalNode(ctx)
		require.NoError(t, err)
		executeRequest := &sdk.ExecuteRequest{
			Config:          config,
			Request:         &sdk.ExecuteRequest_Trigger{Trigger: &sdk.Trigger{Payload: payload}},
			MaxResponseSize: 100000,
			ExecutionMetadata: &sdk.WorkflowExecutionMetadata{
				WorkflowId:    wfIDString,
				ExecutionId:   executionID,
				WorkflowOwner: hex.EncodeToString(wfOwner),
				DonId:         localNode.WorkflowDON.ID,
				DonF:          uint32(localNode.WorkflowDON.F),
			},
		}

		confidential := &confidentialCap{
			CapabilityInfo: commoncap.MustNewCapabilityInfo("confidential-workflows@1.0.0-alpha", commoncap.CapabilityTypeCombined, "test confidential cap"),
			t:              t,
			expected: &confworkflowtypes.ConfidentialWorkflowRequest{
				Execution: &confworkflowtypes.WorkflowExecution{
					WorkflowId:        wfIDString,
					ExecutionId:       executionID,
					BinaryHash:        v2.ComputeBinaryHash(binary),
					SdkExecuteRequest: executeRequest,
					Owner:             hex.EncodeToString(wfOwner),
					OrgId:             testOrgID,
					BinaryUrl:         binaryURL,
					Requirements:      &sdk.Requirements{Tee: &sdk.Tee{Item: &sdk.Tee_AnyRegions{}}},
				},
			},
		}

		require.NoError(t, registry.Add(ctx, server.NewClientServer(confidential)))
		// Confidential workflows are disabled by default; enable the gate so the
		// confidential module routes and executes in this test.
		limiters, err := v2.NewLimiters(lf, func(w *cresettings.Workflows) {
			w.ConfidentialWorkflows.Enabled.DefaultValue = true
			w.FeatureExecutionMetadataActivePeriod.DefaultValue = settings.TimeRange(time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)).DefaultValue
		})
		require.NoError(t, err)
		rl, err := ratelimiter.NewRateLimiter(rlConfig)
		require.NoError(t, err)
		workflowLimits, err := syncerlimiter.NewWorkflowLimits(lggr, syncerlimiter.Config{Global: 200, PerOwner: 200}, lf)
		require.NoError(t, err)
		featureFlags, err := v2.NewFeatureFlags(lf, nil)
		require.NoError(t, err)

		h, err := NewEventHandler(lggr, wfStore, nil, true, registry, &confidentialrelay.ExecutionHandlers{}, er, emitter, limiters, featureFlags, rl, workflowLimits, artifactStore, workflowEncryptionKey, &testDonNotifier{},
			WithEngineRegistry(er),
			withTestOrgResolver(),
		)
		require.NoError(t, err)
		servicetest.Run(t, h)

		event := WorkflowRegisteredEvent{
			Status:        WorkflowStatusActive,
			WorkflowID:    generatedWorkflowID,
			WorkflowOwner: wfOwner,
			WorkflowName:  workflowName,
			WorkflowTag:   "workflow-tag",
			BinaryURL:     binaryURL,
			ConfigURL:     configURL,
		}

		ctx = contexts.WithCRE(ctx, contexts.CRE{Owner: hex.EncodeToString(wfOwner), Workflow: wfIDString})
		err = h.workflowRegisteredEvent(ctx, event)
		require.NoError(t, err)

		assert.Eventually(t, confidential.ran.Load, 10*time.Second, time.Millisecond)

		// The workflow run is delegated, and we simulate that delegation.
		// Therefore, no callback is made during this test unless something went wrong.
		assert.False(t, action.ran.Load())
	})

	t.Run("non-confidential workflow module is hooked correctly", func(t *testing.T) {
		t.Parallel()
		var (
			ctx     = t.Context()
			lggr    = logger.TestLogger(t)
			lf      = limits.Factory{Logger: lggr}
			db      = pgtest.NewSqlxDB(t)
			orm     = artifacts.NewWorkflowRegistryDS(db, lggr)
			emitter = custmsg.NewLabeler()

			binary                = wasmtest.GetTestBinary(t, noTeeV2Cmd, true)
			encodedBinary         = []byte(base64.StdEncoding.EncodeToString(binary))
			config                = []byte("")
			wfOwner               = testutils.NewAddress().Bytes()
			workflowName          = testutils.RandomizeName(t.Name())
			workflowEncryptionKey = workflowkey.MustNewXXXTestingOnly(big.NewInt(1))
		)

		giveWFID, err := pkgworkflows.GenerateWorkflowID(wfOwner, workflowName, binary, config, "")
		require.NoError(t, err)
		wfIDString := hex.EncodeToString(giveWFID[:])

		binaryURL := "http://example.com/" + wfIDString + "/binary"
		configURL := "http://example.com/" + wfIDString + "/config"
		signedURLParameter := "?auth=abc123"
		signedBinaryURL := binaryURL + signedURLParameter
		signedConfigURL := configURL + signedURLParameter

		fetcher := newMockFetcher(map[string]mockFetchResp{
			wfIDString + "-ARTIFACT_TYPE_BINARY": {Body: []byte(signedBinaryURL), Err: nil},
			wfIDString + "-ARTIFACT_TYPE_CONFIG": {Body: []byte(signedConfigURL), Err: nil},
			signedBinaryURL:                      {Body: encodedBinary, Err: nil},
			signedConfigURL:                      {Body: config, Err: nil},
		})
		artifactStore, err := artifacts.NewStore(lggr, orm, fetcher.FetcherFunc(), fetcher.RetrieverFunc(), clockwork.NewFakeClock(), workflowkey.Key{}, custmsg.NewLabeler(), lf, artifacts.WithConfig(artifacts.StoreConfig{
			ArtifactStorageHost: "example.com",
		}))
		require.NoError(t, err)

		er := NewEngineRegistry()

		wfStore := store.NewInMemoryStore(lggr, clockwork.NewFakeClock())
		registry := capreg.NewRegistry(lggr)
		registry.SetRegistryMetadata(&capreg.TestRegistryMetadata{})
		trigger := &fireOnceTrigger{testActionBase{CapabilityInfo: commoncap.MustNewCapabilityInfo("basic-test-trigger@1.0.0", commoncap.CapabilityTypeCombined, "test capture")}, triggerResponse}
		require.NoError(t, registry.Add(ctx, trigger))
		action := &captureAction{
			t:              t,
			testActionBase: testActionBase{CapabilityInfo: commoncap.MustNewCapabilityInfo("basic-test-action@1.0.0", commoncap.CapabilityTypeCombined, "test action")},
		}
		action.shouldRun.Store(true)
		require.NoError(t, registry.Add(ctx, action))

		limiters, err := v2.NewLimiters(lf, nil)
		require.NoError(t, err)
		rl, err := ratelimiter.NewRateLimiter(rlConfig)
		require.NoError(t, err)
		workflowLimits, err := syncerlimiter.NewWorkflowLimits(lggr, syncerlimiter.Config{Global: 200, PerOwner: 200}, lf)
		require.NoError(t, err)
		featureFlags, err := v2.NewFeatureFlags(lf, nil)
		require.NoError(t, err)

		h, err := NewEventHandler(lggr, wfStore, nil, true, registry, &confidentialrelay.ExecutionHandlers{}, er, emitter, limiters, featureFlags, rl, workflowLimits, artifactStore, workflowEncryptionKey, &testDonNotifier{},
			WithEngineRegistry(er),
			withTestOrgResolver(),
		)
		require.NoError(t, err)
		servicetest.Run(t, h)

		event := WorkflowRegisteredEvent{
			Status:        WorkflowStatusActive,
			WorkflowID:    giveWFID,
			WorkflowOwner: wfOwner,
			WorkflowName:  workflowName,
			WorkflowTag:   "workflow-tag",
			BinaryURL:     binaryURL,
			ConfigURL:     configURL,
		}

		ctx = contexts.WithCRE(ctx, contexts.CRE{Owner: hex.EncodeToString(wfOwner), Workflow: wfIDString})
		err = h.workflowRegisteredEvent(ctx, event)
		require.NoError(t, err)

		assert.Eventually(t, action.ran.Load, 10*time.Second, time.Millisecond)
	})
}

// Test_workflowRegisteredHandler_ModuleEngineVersion verifies the handler-level
// wiring of WithModuleEngineVersion: the version supplied at construction must
// be persisted alongside the cached module binary, carried by the
// EvictableModule the engine runs on, and enforced on disk reload.
func Test_workflowRegisteredHandler_ModuleEngineVersion(t *testing.T) {
	t.Parallel()
	payload, err := anypb.New(&basictrigger.Outputs{CoolOutput: "foo"})
	require.NoError(t, err)

	var (
		ctx           = t.Context()
		lggr          = logger.TestLogger(t)
		lf            = limits.Factory{Logger: lggr}
		db            = pgtest.NewSqlxDB(t)
		orm           = artifacts.NewWorkflowRegistryDS(db, lggr)
		emitter       = custmsg.NewLabeler()
		engineVersion = "2.99.0-test"

		binary                = wasmtest.GetTestBinary(t, noTeeV2Cmd, true)
		encodedBinary         = []byte(base64.StdEncoding.EncodeToString(binary))
		config                = []byte("")
		wfOwner               = testutils.NewAddress().Bytes()
		workflowName          = testutils.RandomizeName(t.Name())
		workflowEncryptionKey = workflowkey.MustNewXXXTestingOnly(big.NewInt(1))
	)

	giveWFID, err := pkgworkflows.GenerateWorkflowID(wfOwner, workflowName, binary, config, "")
	require.NoError(t, err)
	wfIDString := hex.EncodeToString(giveWFID[:])

	binaryURL := "http://example.com/" + wfIDString + "/binary"
	configURL := "http://example.com/" + wfIDString + "/config"
	signedBinaryURL := binaryURL + "?auth=abc123"
	signedConfigURL := configURL + "?auth=abc123"

	fetcher := newMockFetcher(map[string]mockFetchResp{
		wfIDString + "-ARTIFACT_TYPE_BINARY": {Body: []byte(signedBinaryURL), Err: nil},
		wfIDString + "-ARTIFACT_TYPE_CONFIG": {Body: []byte(signedConfigURL), Err: nil},
		signedBinaryURL:                      {Body: encodedBinary, Err: nil},
		signedConfigURL:                      {Body: config, Err: nil},
	})
	artifactStore, err := artifacts.NewStore(lggr, orm, fetcher.FetcherFunc(), fetcher.RetrieverFunc(), clockwork.NewFakeClock(), workflowkey.Key{}, custmsg.NewLabeler(), lf, artifacts.WithConfig(artifacts.StoreConfig{
		ArtifactStorageHost: "example.com",
	}))
	require.NoError(t, err)

	moduleStore, err := artifacts.NewFileModuleStore(t.TempDir(), false)
	require.NoError(t, err)
	cacheMetrics, err := NewCacheMetrics()
	require.NoError(t, err)
	moduleLRU := NewModuleLRU(clockwork.NewFakeClock(), WithMaxLoadedModules(10))

	er := NewEngineRegistry()
	wfStore := store.NewInMemoryStore(lggr, clockwork.NewFakeClock())
	registry := capreg.NewRegistry(lggr)
	registry.SetRegistryMetadata(&capreg.TestRegistryMetadata{})
	triggerResponse := commoncap.TriggerResponse{
		Event: commoncap.TriggerEvent{
			TriggerType: "basic-test-capture",
			ID:          "id",
			Payload:     payload,
		},
	}
	trigger := &fireOnceTrigger{testActionBase{CapabilityInfo: commoncap.MustNewCapabilityInfo("basic-test-trigger@1.0.0", commoncap.CapabilityTypeCombined, "test capture")}, triggerResponse}
	require.NoError(t, registry.Add(ctx, trigger))
	action := &captureAction{
		t:              t,
		testActionBase: testActionBase{CapabilityInfo: commoncap.MustNewCapabilityInfo("basic-test-action@1.0.0", commoncap.CapabilityTypeCombined, "test action")},
	}
	action.shouldRun.Store(true)
	require.NoError(t, registry.Add(ctx, action))

	limiters, err := v2.NewLimiters(lf, nil)
	require.NoError(t, err)
	rl, err := ratelimiter.NewRateLimiter(rlConfig)
	require.NoError(t, err)
	workflowLimits, err := syncerlimiter.NewWorkflowLimits(lggr, syncerlimiter.Config{Global: 200, PerOwner: 200}, lf)
	require.NoError(t, err)
	featureFlags, err := v2.NewFeatureFlags(lf, nil)
	require.NoError(t, err)

	h, err := NewEventHandler(lggr, wfStore, nil, true, registry, &confidentialrelay.ExecutionHandlers{}, er, emitter, limiters, featureFlags, rl, workflowLimits, artifactStore, workflowEncryptionKey, &testDonNotifier{},
		WithEngineRegistry(er),
		withTestOrgResolver(),
		WithModuleLRU(moduleLRU),
		WithModuleStore(moduleStore),
		WithModuleCacheMetrics(cacheMetrics),
		WithModuleEngineVersion(engineVersion),
	)
	require.NoError(t, err)
	servicetest.Run(t, h)

	event := WorkflowRegisteredEvent{
		Status:        WorkflowStatusActive,
		WorkflowID:    giveWFID,
		WorkflowOwner: wfOwner,
		WorkflowName:  workflowName,
		WorkflowTag:   "workflow-tag",
		BinaryURL:     binaryURL,
		ConfigURL:     configURL,
	}

	ctx = contexts.WithCRE(ctx, contexts.CRE{Owner: hex.EncodeToString(wfOwner), Workflow: wfIDString})
	require.NoError(t, h.workflowRegisteredEvent(ctx, event))

	assert.Eventually(t, action.ran.Load, 10*time.Second, time.Millisecond)

	_, cachedVersion, ok, err := moduleStore.GetModule(wfIDString)
	require.NoError(t, err)
	require.True(t, ok, "module binary must be cached on registration")
	require.Equal(t, engineVersion, cachedVersion)

	moduleLRU.mu.Lock()
	em := moduleLRU.modules[wfIDString]
	moduleLRU.mu.Unlock()
	require.NotNil(t, em, "workflow module must be registered with the module LRU")
	require.Equal(t, engineVersion, em.engineVersion)

	// Enforcement: a cached binary persisted by a different engine version
	// must be rejected on reload, not reused across process upgrades.
	em.forceEvictForTest()
	require.NoError(t, moduleStore.StoreModule(wfIDString, binary, "older-engine-version"))
	_, err = em.ensureLoaded(ctx)
	require.ErrorIs(t, err, ErrEngineVersionMismatch)
	_, _, ok, err = moduleStore.GetModule(wfIDString)
	require.NoError(t, err)
	require.False(t, ok, "stale cached module must be deleted after a version mismatch")
}

// Test_buildEngineConfig_RecordsModuleCreateDuration covers the module create
// histogram: one sample per module built, none when host.NewModule fails.
//
//nolint:paralleltest // asserts deltas on a process-global syncer metric
func Test_buildEngineConfig_RecordsModuleCreateDuration(t *testing.T) {
	const name = "platform_workflow_registry_syncer_module_create_duration_ms"
	lggr := logger.TestLogger(t)
	limiters, err := v2.NewLimiters(limits.Factory{Logger: lggr}, nil)
	require.NoError(t, err)
	h := &eventHandler{
		lggr:              lggr,
		capRegistry:       capreg.NewRegistry(lggr),
		executionHandlers: &confidentialrelay.ExecutionHandlers{},
		engineLimiters:    limiters,
		emitter:           custmsg.NewLabeler(),
		metrics:           newTestRegistryMetrics(t),
	}
	wfName, err := types.NewWorkflowName("module-create-test")
	require.NoError(t, err)
	binary := wasmtest.GetTestBinary(t, noTeeV2Cmd, true)
	ctx := contexts.WithCRE(t.Context(), contexts.CRE{Owner: "aabbccdd", Workflow: "wf"})
	before := syncerHistogramCounts(t, name)

	_, err = h.buildEngineConfig(ctx, "wf", "aabbccdd", wfName, "tag", nil, binary, "url", nil, nil)
	require.NoError(t, err)
	_, err = h.buildEngineConfig(ctx, "wf", "aabbccdd", wfName, "tag", nil, []byte("not wasm"), "url", nil, nil)
	require.Error(t, err)

	after := syncerHistogramCounts(t, name)
	require.Equal(t, uint64(1), after[""]-before[""], "one sample per module built")
}

type testCase struct {
	Name             string
	BinaryURLFactory func(string) string
	GiveBinary       []byte
	GiveConfig       []byte
	ConfigURLFactory func(string) string
	WFOwner          []byte
	// cachedTriggerSubscriptionsEnabled enables the CRE.CachedTriggerSubscriptionsEnabled
	// gate on the handler under test.
	cachedTriggerSubscriptionsEnabled bool
	fetcherFactory                    func(wfID []byte) *mockFetcher
	Event                             func(wfID []byte, wfName string, wfOwner []byte) WorkflowRegisteredEvent
	validationFn                      func(t *testing.T, ctx context.Context, event WorkflowRegisteredEvent, h *eventHandler, s *artifacts.Store, wfOwner []byte, wfName string, wfID types.WorkflowID, fetcher *mockFetcher, binaryURL, configURL string)
	engineFactoryFn                   func(ctx context.Context, wfid, owner string, name types.WorkflowName, tag string, config, binary []byte, binaryURL string, cachedTriggerSubs []byte, initDone chan<- error) (v2.WorkflowEngine, error)
}

func testRunningWorkflow(t *testing.T, tc testCase) {
	t.Helper()
	t.Run(tc.Name, func(t *testing.T) {
		t.Parallel()
		var (
			ctx     = t.Context()
			lggr    = logger.TestLogger(t)
			lf      = limits.Factory{Logger: lggr}
			db      = pgtest.NewSqlxDB(t)
			orm     = artifacts.NewWorkflowRegistryDS(db, lggr)
			emitter = custmsg.NewLabeler()

			binary                = tc.GiveBinary
			config                = tc.GiveConfig
			workflowName          = testutils.RandomizeName(t.Name())
			workflowEncryptionKey = workflowkey.MustNewXXXTestingOnly(big.NewInt(1))

			fetcherFactory = tc.fetcherFactory
		)
		wfOwner := testutils.NewAddress().Bytes()

		giveWFID, err := pkgworkflows.GenerateWorkflowID(wfOwner, workflowName, binary, config, "")
		require.NoError(t, err)

		event := tc.Event(giveWFID[:], workflowName, wfOwner)

		er := NewEngineRegistry()
		opts := []func(*eventHandler){
			WithEngineRegistry(er),
			withTestOrgResolver(),
			WithCachedTriggerSubscriptionsEnabled(tc.cachedTriggerSubscriptionsEnabled),
		}
		if tc.engineFactoryFn != nil {
			opts = append(opts, WithEngineFactoryFn(tc.engineFactoryFn))
		}

		store := store.NewInMemoryStore(lggr, clockwork.NewFakeClock())
		registry := capreg.NewRegistry(lggr)
		registry.SetRegistryMetadata(&capreg.TestRegistryMetadata{})
		limiters, err := v2.NewLimiters(lf, nil)
		require.NoError(t, err)
		rl, err := ratelimiter.NewRateLimiter(rlConfig)
		require.NoError(t, err)
		workflowLimits, err := syncerlimiter.NewWorkflowLimits(lggr, syncerlimiter.Config{Global: 200, PerOwner: 200}, lf)
		require.NoError(t, err)

		fetcher := fetcherFactory(giveWFID[:])
		artifactStore, err := artifacts.NewStore(lggr, orm, fetcher.FetcherFunc(), fetcher.RetrieverFunc(), clockwork.NewFakeClock(), workflowkey.Key{}, custmsg.NewLabeler(), lf, artifacts.WithConfig(artifacts.StoreConfig{
			ArtifactStorageHost: "example.com",
		}))
		require.NoError(t, err)

		h, err := NewEventHandler(lggr, store, nil, true, registry, &confidentialrelay.ExecutionHandlers{}, NewEngineRegistry(), emitter, limiters, nil, rl, workflowLimits, artifactStore, workflowEncryptionKey, &testDonNotifier{}, opts...)
		require.NoError(t, err)
		servicetest.Run(t, h)

		ctx = contexts.WithCRE(ctx, contexts.CRE{Owner: hex.EncodeToString(wfOwner), Workflow: hex.EncodeToString(giveWFID[:])})
		tc.validationFn(t, ctx, event, h, artifactStore, wfOwner, workflowName, giveWFID, fetcher, tc.BinaryURLFactory(hex.EncodeToString(giveWFID[:])), tc.ConfigURLFactory(hex.EncodeToString(giveWFID[:])))
	})
}

func Test_customerFacingError(t *testing.T) {
	t.Parallel()
	t.Run("nil error returns nil", func(t *testing.T) {
		t.Parallel()
		assert.NoError(t, customerFacingError(nil))
	})

	t.Run("ArtifactFetchError returns deterministic customer message", func(t *testing.T) {
		t.Parallel()
		fetchErr := &types.ArtifactFetchError{
			ArtifactType: "binary",
			URL:          "https://storage.example.com/binary.wasm?Expires=123&Signature=nodeSpecificSig",
			Err:          errors.New("connection refused"),
		}
		got := customerFacingError(fetchErr)
		require.Error(t, got)
		assert.Equal(t, "Internal error: failed to fetch workflow binary from storage. Contact support if this persists.", got.Error())
	})

	t.Run("wrapped ArtifactFetchError is still detected", func(t *testing.T) {
		t.Parallel()
		fetchErr := &types.ArtifactFetchError{
			ArtifactType: "config",
			URL:          "https://storage.example.com/config.yaml?Expires=456&Signature=abc",
			Err:          errors.New("timeout"),
		}
		wrapped := fmt.Errorf("createWorkflowSpec: %w", fetchErr)
		got := customerFacingError(wrapped)
		assert.Contains(t, got.Error(), "workflow config")
		assert.NotContains(t, got.Error(), "Expires")
	})

	t.Run("non-ArtifactFetchError passes through unchanged", func(t *testing.T) {
		t.Parallel()
		original := errors.New("some other error")
		assert.Equal(t, original, customerFacingError(original))
	})
}

type mockArtifactStore struct {
	artifactStore              *artifacts.Store
	deleteWorkflowArtifactsErr error
}

func (m *mockArtifactStore) FetchWorkflowArtifacts(ctx context.Context, workflowID, binaryURL, configURL string) ([]byte, []byte, error) {
	return m.artifactStore.FetchWorkflowArtifacts(ctx, workflowID, binaryURL, configURL)
}

func (m *mockArtifactStore) GetWorkflowSpec(ctx context.Context, workflowID string) (*job.WorkflowSpec, error) {
	return m.artifactStore.GetWorkflowSpec(ctx, workflowID)
}

func (m *mockArtifactStore) UpsertWorkflowSpec(ctx context.Context, spec *job.WorkflowSpec) (int64, error) {
	return m.artifactStore.UpsertWorkflowSpec(ctx, spec)
}

func (m *mockArtifactStore) DeleteWorkflowArtifacts(ctx context.Context, workflowID string) (*job.WorkflowSpec, error) {
	if m.deleteWorkflowArtifactsErr != nil {
		return nil, m.deleteWorkflowArtifactsErr
	}
	return m.artifactStore.DeleteWorkflowArtifacts(ctx, workflowID)
}

func (m *mockArtifactStore) PauseWorkflowArtifacts(ctx context.Context, workflowID string) error {
	return m.artifactStore.PauseWorkflowArtifacts(ctx, workflowID)
}

func (m *mockArtifactStore) ListWorkflowSpecs(ctx context.Context) ([]*job.WorkflowSpec, error) {
	return m.artifactStore.ListWorkflowSpecs(ctx)
}

func (m *mockArtifactStore) DeleteWorkflowArtifactsBatch(ctx context.Context, workflowIDs []string) error {
	return m.artifactStore.DeleteWorkflowArtifactsBatch(ctx, workflowIDs)
}

func (m *mockArtifactStore) SaveTriggerSubscriptions(ctx context.Context, workflowID string, payload []byte) error {
	return m.artifactStore.SaveTriggerSubscriptions(ctx, workflowID, payload)
}

func newMockArtifactStore(as *artifacts.Store, deleteWorkflowArtifactsErr error) WorkflowArtifactsStore {
	return &mockArtifactStore{
		artifactStore:              as,
		deleteWorkflowArtifactsErr: deleteWorkflowArtifactsErr,
	}
}

func Test_workflowDeletedHandler(t *testing.T) {
	t.Parallel()
	t.Run("success deleting existing engine and spec", func(t *testing.T) {
		t.Parallel()
		var (
			ctx     = t.Context()
			lggr    = logger.TestLogger(t)
			lf      = limits.Factory{Logger: lggr}
			db      = pgtest.NewSqlxDB(t)
			orm     = artifacts.NewWorkflowRegistryDS(db, lggr)
			emitter = custmsg.NewLabeler()

			binary        = wasmtest.GetTestBinary(t, binaryCmd, true)
			encodedBinary = []byte(base64.StdEncoding.EncodeToString(binary))
			config        = []byte("")
			workflowName  = testutils.RandomizeName(t.Name())

			workflowEncryptionKey = workflowkey.MustNewXXXTestingOnly(big.NewInt(1))
		)
		wfOwner := testutils.NewAddress().Bytes()

		giveWFID, err := pkgworkflows.GenerateWorkflowID(wfOwner, workflowName, binary, config, "")
		require.NoError(t, err)
		wfIDString := hex.EncodeToString(giveWFID[:])

		var (
			binaryURL          = "http://example.com/" + wfIDString + "/binary"
			configURL          = "http://example.com/" + wfIDString + "/config"
			signedURLParameter = "?auth=abc123"
			signedBinaryURL    = binaryURL + signedURLParameter
			signedConfigURL    = configURL + signedURLParameter
			fetcher            = newMockFetcher(map[string]mockFetchResp{
				wfIDString + "-ARTIFACT_TYPE_BINARY": {Body: []byte(signedBinaryURL), Err: nil},
				wfIDString + "-ARTIFACT_TYPE_CONFIG": {Body: []byte(signedConfigURL), Err: nil},
				signedBinaryURL:                      {Body: encodedBinary, Err: nil},
				signedConfigURL:                      {Body: config, Err: nil},
			})
		)

		require.NoError(t, err)

		active := WorkflowRegisteredEvent{
			Status:        WorkflowStatusActive,
			WorkflowID:    giveWFID,
			WorkflowOwner: wfOwner,
			WorkflowName:  workflowName,
			WorkflowTag:   "workflow-tag",
			BinaryURL:     binaryURL,
			ConfigURL:     configURL,
		}

		er := NewEngineRegistry()
		store := store.NewInMemoryStore(lggr, clockwork.NewFakeClock())
		registry := capreg.NewRegistry(lggr)
		registry.SetRegistryMetadata(&capreg.TestRegistryMetadata{})
		limiters, err := v2.NewLimiters(lf, nil)
		require.NoError(t, err)
		rl, err := ratelimiter.NewRateLimiter(rlConfig)
		require.NoError(t, err)
		workflowLimits, err := syncerlimiter.NewWorkflowLimits(lggr, syncerlimiter.Config{Global: 200, PerOwner: 200}, lf)
		require.NoError(t, err)

		artifactStore, err := artifacts.NewStore(lggr, orm, fetcher.FetcherFunc(), fetcher.RetrieverFunc(), clockwork.NewFakeClock(), workflowkey.Key{}, custmsg.NewLabeler(), lf, artifacts.WithConfig(artifacts.StoreConfig{
			ArtifactStorageHost: "example.com",
		}))
		require.NoError(t, err)

		h, err := NewEventHandler(lggr, store, nil, true, registry, &confidentialrelay.ExecutionHandlers{}, NewEngineRegistry(), emitter, limiters, nil, rl, workflowLimits, artifactStore, workflowEncryptionKey, &testDonNotifier{},
			WithEngineRegistry(er),
			WithEngineFactoryFn(mockEngineFactory),
			withTestOrgResolver(),
		)
		require.NoError(t, err)
		ctx = contexts.WithCRE(ctx, contexts.CRE{Owner: hex.EncodeToString(wfOwner), Workflow: wfIDString})
		err = h.workflowRegisteredEvent(ctx, active)
		require.NoError(t, err)

		// Verify the record is updated in the database
		dbSpec, err := orm.GetWorkflowSpec(ctx, types.WorkflowID(giveWFID).Hex())
		require.NoError(t, err)
		require.Equal(t, hex.EncodeToString(wfOwner), dbSpec.WorkflowOwner)
		require.Equal(t, workflowName, dbSpec.WorkflowName)
		require.Equal(t, job.WorkflowSpecStatusActive, dbSpec.Status)

		// Verify the engine is started
		engine, ok := h.engineRegistry.Get(types.WorkflowID(giveWFID))
		assert.True(t, ok)
		err = engine.Ready()
		require.NoError(t, err)

		deleteEvent := WorkflowDeletedEvent{
			WorkflowID: giveWFID,
		}
		err = h.workflowDeletedEvent(ctx, deleteEvent, "")
		require.NoError(t, err)

		// Verify the record is deleted in the database
		_, err = orm.GetWorkflowSpec(ctx, types.WorkflowID(giveWFID).Hex())
		require.Error(t, err)

		// Verify the engine is deleted
		_, ok = h.engineRegistry.Get(types.WorkflowID(giveWFID))
		assert.False(t, ok)
	})

	t.Run("success deleting non-existing workflow spec", func(t *testing.T) {
		t.Parallel()
		var (
			ctx     = t.Context()
			lggr    = logger.TestLogger(t)
			lf      = limits.Factory{Logger: lggr}
			db      = pgtest.NewSqlxDB(t)
			orm     = artifacts.NewWorkflowRegistryDS(db, lggr)
			emitter = custmsg.NewLabeler()

			binary                = wasmtest.GetTestBinary(t, binaryCmd, true)
			config                = []byte("")
			workflowName          = testutils.RandomizeName(t.Name())
			workflowEncryptionKey = workflowkey.MustNewXXXTestingOnly(big.NewInt(1))
		)
		wfOwner := testutils.NewAddress().Bytes()

		fetcher := newMockFetcher(map[string]mockFetchResp{})

		giveWFID, err := pkgworkflows.GenerateWorkflowID(wfOwner, workflowName, binary, config, "")
		require.NoError(t, err)

		er := NewEngineRegistry()
		store := store.NewInMemoryStore(lggr, clockwork.NewFakeClock())
		registry := capreg.NewRegistry(lggr)
		registry.SetRegistryMetadata(&capreg.TestRegistryMetadata{})
		limiters, err := v2.NewLimiters(lf, nil)
		require.NoError(t, err)
		rl, err := ratelimiter.NewRateLimiter(rlConfig)
		require.NoError(t, err)
		workflowLimits, err := syncerlimiter.NewWorkflowLimits(lggr, syncerlimiter.Config{Global: 200, PerOwner: 200}, lf)
		require.NoError(t, err)
		artifactStore, err := artifacts.NewStore(lggr, orm, fetcher.FetcherFunc(), fetcher.RetrieverFunc(), clockwork.NewFakeClock(), workflowkey.Key{}, custmsg.NewLabeler(), lf, artifacts.WithConfig(artifacts.StoreConfig{
			ArtifactStorageHost: "example.com",
		}))
		require.NoError(t, err)

		h, err := NewEventHandler(lggr, store, nil, true, registry, &confidentialrelay.ExecutionHandlers{}, NewEngineRegistry(), emitter, limiters, nil, rl, workflowLimits, artifactStore, workflowEncryptionKey, &testDonNotifier{}, WithEngineRegistry(er))
		require.NoError(t, err)

		deleteEvent := WorkflowDeletedEvent{
			WorkflowID: giveWFID,
		}
		err = h.workflowDeletedEvent(ctx, deleteEvent, "")
		require.NoError(t, err)

		// Verify the record is deleted in the database
		_, err = orm.GetWorkflowSpec(ctx, types.WorkflowID(giveWFID).Hex())
		require.Error(t, err)
	})

	t.Run("removes from DB before engine registry", func(t *testing.T) {
		t.Parallel()
		var (
			ctx     = t.Context()
			lggr    = logger.TestLogger(t)
			lf      = limits.Factory{Logger: lggr}
			db      = pgtest.NewSqlxDB(t)
			orm     = artifacts.NewWorkflowRegistryDS(db, lggr)
			emitter = custmsg.NewLabeler()

			binary                = wasmtest.GetTestBinary(t, binaryCmd, true)
			encodedBinary         = []byte(base64.StdEncoding.EncodeToString(binary))
			config                = []byte("")
			workflowName          = testutils.RandomizeName(t.Name())
			workflowEncryptionKey = workflowkey.MustNewXXXTestingOnly(big.NewInt(1))

			failWith = "mocked fail DB delete"
		)
		wfOwner := testutils.NewAddress().Bytes()

		giveWFID, err := pkgworkflows.GenerateWorkflowID(wfOwner, workflowName, binary, config, "")

		require.NoError(t, err)
		wfIDString := hex.EncodeToString(giveWFID[:])

		var (
			binaryURL          = "http://example.com/" + wfIDString + "/binary"
			configURL          = "http://example.com/" + wfIDString + "/config"
			signedURLParameter = "?auth=abc123"
			signedBinaryURL    = binaryURL + signedURLParameter
			signedConfigURL    = configURL + signedURLParameter
			fetcher            = newMockFetcher(map[string]mockFetchResp{
				wfIDString + "-ARTIFACT_TYPE_BINARY": {Body: []byte(signedBinaryURL), Err: nil},
				wfIDString + "-ARTIFACT_TYPE_CONFIG": {Body: []byte(signedConfigURL), Err: nil},
				signedBinaryURL:                      {Body: encodedBinary, Err: nil},
				signedConfigURL:                      {Body: config, Err: nil},
			})
		)

		active := WorkflowRegisteredEvent{
			Status:        WorkflowStatusActive,
			WorkflowID:    giveWFID,
			WorkflowOwner: wfOwner,
			WorkflowName:  workflowName,
			WorkflowTag:   "workflow-tag",
			BinaryURL:     binaryURL,
			ConfigURL:     configURL,
		}

		er := NewEngineRegistry()
		store := store.NewInMemoryStore(lggr, clockwork.NewFakeClock())
		registry := capreg.NewRegistry(lggr)
		registry.SetRegistryMetadata(&capreg.TestRegistryMetadata{})
		limiters, err := v2.NewLimiters(lf, nil)
		require.NoError(t, err)
		rl, err := ratelimiter.NewRateLimiter(rlConfig)
		require.NoError(t, err)
		workflowLimits, err := syncerlimiter.NewWorkflowLimits(lggr, syncerlimiter.Config{Global: 200, PerOwner: 200}, lf)
		require.NoError(t, err)

		artifactStore, err := artifacts.NewStore(lggr, orm, fetcher.FetcherFunc(), fetcher.RetrieverFunc(), clockwork.NewFakeClock(), workflowkey.Key{}, custmsg.NewLabeler(), lf, artifacts.WithConfig(artifacts.StoreConfig{
			ArtifactStorageHost: "example.com",
		}))
		require.NoError(t, err)

		mockAS := newMockArtifactStore(artifactStore, errors.New(failWith))

		h, err := NewEventHandler(lggr, store, nil, true, registry, &confidentialrelay.ExecutionHandlers{}, NewEngineRegistry(), emitter, limiters, nil, rl, workflowLimits, mockAS, workflowEncryptionKey, &testDonNotifier{},
			WithEngineRegistry(er),
			WithEngineFactoryFn(mockEngineFactory),
			withTestOrgResolver(),
		)
		require.NoError(t, err)
		ctx = contexts.WithCRE(ctx, contexts.CRE{Owner: hex.EncodeToString(wfOwner), Workflow: wfIDString})
		err = h.workflowRegisteredEvent(ctx, active)
		require.NoError(t, err)

		// Verify the record is updated in the database
		dbSpec, err := orm.GetWorkflowSpec(ctx, types.WorkflowID(giveWFID).Hex())
		require.NoError(t, err)
		require.Equal(t, hex.EncodeToString(wfOwner), dbSpec.WorkflowOwner)
		require.Equal(t, workflowName, dbSpec.WorkflowName)
		require.Equal(t, job.WorkflowSpecStatusActive, dbSpec.Status)

		// Verify the engine is started
		engine, ok := h.engineRegistry.Get(types.WorkflowID(giveWFID))
		assert.True(t, ok)
		err = engine.Ready()
		require.NoError(t, err)

		deleteEvent := WorkflowDeletedEvent{
			WorkflowID: giveWFID,
		}
		err = h.workflowDeletedEvent(ctx, deleteEvent, "")
		require.Error(t, err, failWith)

		// Verify the record is still in the DB
		_, err = orm.GetWorkflowSpec(ctx, types.WorkflowID(giveWFID).Hex())
		require.NoError(t, err)

		// Verify the engine is still running
		_, ok = h.engineRegistry.Get(giveWFID)
		assert.True(t, ok)
	})
}

type stubWorkflowArtifactsStore struct {
	spec             *job.WorkflowSpec
	specs            []*job.WorkflowSpec
	persistUpserts   bool
	upsertErr        error
	deleteErr        error
	listErr          error
	getSpecErr       error
	deleteCalls      atomic.Int32
	pauseCalls       atomic.Int32
	fetchCalls       atomic.Int32
	saveSubsCalls    atomic.Int32
	savedSubsID      string
	savedSubsPayload []byte
}

func (s *stubWorkflowArtifactsStore) FetchWorkflowArtifacts(context.Context, string, string, string) ([]byte, []byte, error) {
	s.fetchCalls.Add(1)
	return []byte("binary"), []byte("config"), nil
}

func (s *stubWorkflowArtifactsStore) GetWorkflowSpec(context.Context, string) (*job.WorkflowSpec, error) {
	if s.getSpecErr != nil {
		return nil, s.getSpecErr
	}
	if s.spec == nil {
		return nil, sql.ErrNoRows
	}
	return s.spec, nil
}

func (s *stubWorkflowArtifactsStore) UpsertWorkflowSpec(_ context.Context, spec *job.WorkflowSpec) (int64, error) {
	if s.upsertErr != nil {
		return 0, s.upsertErr
	}
	if s.persistUpserts {
		cp := *spec
		s.spec = &cp
	}
	return 1, nil
}

func (s *stubWorkflowArtifactsStore) ListWorkflowSpecs(context.Context) ([]*job.WorkflowSpec, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.specs, nil
}

func (s *stubWorkflowArtifactsStore) DeleteWorkflowArtifacts(context.Context, string) (*job.WorkflowSpec, error) {
	s.deleteCalls.Add(1)
	if s.deleteErr != nil {
		return nil, s.deleteErr
	}
	if s.spec == nil {
		return nil, nil
	}
	deleted := *s.spec
	s.spec = nil
	return &deleted, nil
}

func (s *stubWorkflowArtifactsStore) PauseWorkflowArtifacts(context.Context, string) error {
	s.pauseCalls.Add(1)
	if s.spec != nil {
		s.spec.Status = job.WorkflowSpecStatusPaused
		s.spec.Workflow = ""
		s.spec.Config = ""
	}
	return nil
}

func (s *stubWorkflowArtifactsStore) DeleteWorkflowArtifactsBatch(context.Context, []string) error {
	return nil
}

func (s *stubWorkflowArtifactsStore) SaveTriggerSubscriptions(_ context.Context, workflowID string, payload []byte) error {
	// Set the plain fields before the atomic counter: callers poll the
	// counter to learn the save (which now runs on a detached goroutine)
	// completed, and must only then read the fields below.
	s.savedSubsID = workflowID
	s.savedSubsPayload = payload
	s.saveSubsCalls.Add(1)
	return nil
}

func Test_workflowDeletedEvent_DrainInProgress(t *testing.T) {
	t.Parallel()

	workflowID := types.WorkflowID{1}
	drainable := &mockDrainableEngine{}
	drainable.activeExecutions.Store(2)
	artifactStore := &stubWorkflowArtifactsStore{}
	registry := NewEngineRegistry()
	require.NoError(t, registry.Add(workflowID, "test-source", drainable))

	h := &eventHandler{
		lggr:                   logger.TestLogger(t),
		engineRegistry:         registry,
		workflowArtifactsStore: artifactStore,
	}

	err := h.workflowDeletedEvent(t.Context(), WorkflowDeletedEvent{WorkflowID: workflowID}, "")
	require.Error(t, err)
	require.ErrorIs(t, err, ErrDrainInProgress)
	assert.Equal(t, int32(1), drainable.drainCalls.Load())
	assert.Equal(t, int32(0), drainable.closeCalls.Load())
	assert.Equal(t, int32(0), artifactStore.deleteCalls.Load())
	_, ok := registry.Get(workflowID)
	assert.True(t, ok)
}

func Test_workflowDeletedEvent_IgnoresErrAlreadyStopped(t *testing.T) {
	t.Parallel()

	workflowID := types.WorkflowID{2}
	drainable := &mockDrainableEngine{}
	drainable.CloseErr = services.ErrAlreadyStopped
	artifactStore := &stubWorkflowArtifactsStore{}
	registry := NewEngineRegistry()
	require.NoError(t, registry.Add(workflowID, "test-source", drainable))

	h := &eventHandler{
		lggr:                   logger.TestLogger(t),
		engineRegistry:         registry,
		workflowArtifactsStore: artifactStore,
	}

	err := h.workflowDeletedEvent(t.Context(), WorkflowDeletedEvent{WorkflowID: workflowID}, "")
	require.NoError(t, err)
	assert.Equal(t, int32(1), drainable.closeCalls.Load())
	assert.Equal(t, int32(1), artifactStore.deleteCalls.Load())
	_, ok := registry.Get(workflowID)
	assert.False(t, ok)
}

func Test_parseCachedTriggerSubscriptions(t *testing.T) {
	t.Parallel()

	subs := []*sdk.TriggerSubscription{{Id: "id_0", Method: "method"}}
	payload, err := proto.Marshal(&sdk.TriggerSubscriptionRequest{Subscriptions: subs})
	require.NoError(t, err)

	newHandler := func(enabled bool) *eventHandler {
		return &eventHandler{
			lggr:                              logger.TestLogger(t),
			cachedTriggerSubscriptionsEnabled: enabled,
		}
	}

	t.Run("caching enabled with a valid payload: returns the cached subscriptions", func(t *testing.T) {
		t.Parallel()
		got := newHandler(true).parseCachedTriggerSubscriptions("wf-id", payload)
		require.NotNil(t, got)
		require.Len(t, got, len(subs))
		for i := range subs {
			assert.True(t, proto.Equal(subs[i], got[i]))
		}
	})

	t.Run("caching disabled: payload is ignored", func(t *testing.T) {
		t.Parallel()
		assert.Nil(t, newHandler(false).parseCachedTriggerSubscriptions("wf-id", payload))
	})

	t.Run("empty payload: returns nil", func(t *testing.T) {
		t.Parallel()
		assert.Nil(t, newHandler(true).parseCachedTriggerSubscriptions("wf-id", nil))
	})

	t.Run("invalid payload: returns nil so the engine falls back to WASM", func(t *testing.T) {
		t.Parallel()
		assert.Nil(t, newHandler(true).parseCachedTriggerSubscriptions("wf-id", []byte("not-a-protobuf-payload")))
	})
}

func Test_wireTriggerSubscriptionCacheHook(t *testing.T) {
	t.Parallel()

	subs := []*sdk.TriggerSubscription{{Id: "id_0", Method: "method"}, {Id: "id_1", Method: "method"}}
	wantPayload, err := proto.Marshal(&sdk.TriggerSubscriptionRequest{Subscriptions: subs})
	require.NoError(t, err)

	t.Run("caching enabled, fresh subscriptions: hook saves the marshaled payload and chains any existing hook", func(t *testing.T) {
		t.Parallel()
		store := &stubWorkflowArtifactsStore{}
		h := &eventHandler{
			lggr:                              logger.TestLogger(t),
			workflowArtifactsStore:            store,
			cachedTriggerSubscriptionsEnabled: true,
		}
		cfg := &v2.EngineConfig{}
		chained := false
		cfg.Hooks.OnSubscriptionsReady = func(_ []*sdk.TriggerSubscription, _ contexts.CRE, _ bool) error {
			chained = true
			return nil
		}

		h.wireTriggerSubscriptionCacheHook(cfg, "wf-id")
		require.NotNil(t, cfg.Hooks.OnSubscriptionsReady)
		require.NoError(t, cfg.Hooks.OnSubscriptionsReady(subs, contexts.CRE{}, false))

		// The save runs on a detached best-effort goroutine, so it may not
		// have completed yet when the hook returns.
		require.Eventually(t, func() bool { return store.saveSubsCalls.Load() == 1 }, time.Second, time.Millisecond)
		assert.Equal(t, "wf-id", store.savedSubsID)
		assert.Equal(t, wantPayload, store.savedSubsPayload)
		assert.True(t, chained)
	})

	t.Run("caching enabled, subscriptions from cache: hook chains but does not re-save", func(t *testing.T) {
		t.Parallel()
		store := &stubWorkflowArtifactsStore{}
		h := &eventHandler{
			lggr:                              logger.TestLogger(t),
			workflowArtifactsStore:            store,
			cachedTriggerSubscriptionsEnabled: true,
		}
		cfg := &v2.EngineConfig{}
		chained := false
		cfg.Hooks.OnSubscriptionsReady = func(_ []*sdk.TriggerSubscription, _ contexts.CRE, fromCache bool) error {
			chained = fromCache
			return nil
		}

		h.wireTriggerSubscriptionCacheHook(cfg, "wf-id")
		require.NotNil(t, cfg.Hooks.OnSubscriptionsReady)
		require.NoError(t, cfg.Hooks.OnSubscriptionsReady(subs, contexts.CRE{}, true))

		assert.Equal(t, int32(0), store.saveSubsCalls.Load())
		assert.True(t, chained)
	})

	t.Run("caching disabled: no hook is wired", func(t *testing.T) {
		t.Parallel()
		store := &stubWorkflowArtifactsStore{}
		h := &eventHandler{
			lggr:                   logger.TestLogger(t),
			workflowArtifactsStore: store,
		}
		cfg := &v2.EngineConfig{}

		h.wireTriggerSubscriptionCacheHook(cfg, "wf-id")

		assert.Nil(t, cfg.Hooks.OnSubscriptionsReady)
		assert.Equal(t, int32(0), store.saveSubsCalls.Load())
	})
}

func Test_eventHandler_StartsAndStopsWorkflowStore(t *testing.T) {
	t.Parallel()

	lggr := logger.TestLogger(t)
	lf := limits.Factory{Logger: lggr}
	emitter := custmsg.NewLabeler()
	registry := capreg.NewRegistry(lggr)
	registry.SetRegistryMetadata(&capreg.TestRegistryMetadata{})
	workflowEncryptionKey := workflowkey.MustNewXXXTestingOnly(big.NewInt(1))
	limiters, err := v2.NewLimiters(lf, nil)
	require.NoError(t, err)
	rl, err := ratelimiter.NewRateLimiter(rlConfig)
	require.NoError(t, err)
	workflowLimits, err := syncerlimiter.NewWorkflowLimits(lggr, syncerlimiter.Config{Global: 200, PerOwner: 200}, lf)
	require.NoError(t, err)

	// Short prune interval on a fake clock so pruning is only observable once the store has been
	// started as a sub-service of the handler.
	fakeClock := clockwork.NewFakeClock()
	wfStore := store.NewInMemoryStoreWithPruneConfiguration(lggr, fakeClock, 100*time.Millisecond, 100*time.Millisecond, time.Hour)

	h, err := NewEventHandler(lggr, wfStore, nil, true, registry, &confidentialrelay.ExecutionHandlers{},
		NewEngineRegistry(), emitter, limiters, nil, rl, workflowLimits, &stubWorkflowArtifactsStore{},
		workflowEncryptionKey, &testDonNotifier{})
	require.NoError(t, err)
	// servicetest.Run starts the handler (and its sub-services, including the store) and closes
	// them on cleanup.
	servicetest.Run(t, h)

	ctx := t.Context()
	_, err = wfStore.Add(ctx, nil, "exec-1", "wf-1", store.StatusStarted)
	require.NoError(t, err)
	_, err = wfStore.FinishExecution(ctx, "exec-1", store.StatusCompleted)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		fakeClock.Advance(200 * time.Millisecond)
		_, getErr := wfStore.Get(ctx, "exec-1")
		return getErr != nil
	}, 2*time.Second, 10*time.Millisecond)
}

func Test_tryEngineCleanup_ClosesEngineThenRemovesFromRegistry(t *testing.T) {
	t.Parallel()

	workflowID := types.WorkflowID{9}
	engine := &mockDrainableEngine{}
	registry := NewEngineRegistry()
	require.NoError(t, registry.Add(workflowID, "test-source", engine))

	h := &eventHandler{
		lggr:           logger.TestLogger(t),
		engineRegistry: registry,
	}

	require.NoError(t, h.tryEngineCleanup(t.Context(), workflowID))
	assert.Equal(t, int32(1), engine.closeCalls.Load())
	_, ok := registry.Get(workflowID)
	assert.False(t, ok, "engine should be removed from the registry after a successful close")

	// Cleanup for an already-removed workflow is a no-op and does not close again.
	require.NoError(t, h.tryEngineCleanup(t.Context(), workflowID))
	assert.Equal(t, int32(1), engine.closeCalls.Load())
}

func Test_tryEngineCleanup_KeepsEngineInRegistryOnCloseFailure(t *testing.T) {
	t.Parallel()

	workflowID := types.WorkflowID{9}
	engine := &mockDrainableEngine{}
	engine.CloseErr = assert.AnError
	registry := NewEngineRegistry()
	require.NoError(t, registry.Add(workflowID, "test-source", engine))

	h := &eventHandler{
		lggr:           logger.TestLogger(t),
		engineRegistry: registry,
	}

	// A failing close leaves the engine in the registry so the cleanup can be retried later.
	require.Error(t, h.tryEngineCleanup(t.Context(), workflowID))
	_, ok := registry.Get(workflowID)
	require.True(t, ok, "engine must remain in the registry so the close can be retried")

	// Once the (spurious) failure clears, the retry succeeds and only then is the engine removed.
	engine.CloseErr = nil
	require.NoError(t, h.tryEngineCleanup(t.Context(), workflowID))
	assert.Equal(t, int32(2), engine.closeCalls.Load())
	_, ok = registry.Get(workflowID)
	assert.False(t, ok)
}

func Test_tryEngineCleanup_ToleratesErrAlreadyStopped(t *testing.T) {
	t.Parallel()

	workflowID := types.WorkflowID{9}
	engine := &mockDrainableEngine{}
	engine.CloseErr = services.ErrAlreadyStopped
	registry := NewEngineRegistry()
	require.NoError(t, registry.Add(workflowID, "test-source", engine))

	h := &eventHandler{
		lggr:           logger.TestLogger(t),
		engineRegistry: registry,
	}

	// ErrAlreadyStopped means the engine was already closed on a prior attempt; treat it as
	// success and remove the registry entry.
	require.NoError(t, h.tryEngineCleanup(t.Context(), workflowID))
	_, ok := registry.Get(workflowID)
	assert.False(t, ok)
}

func Test_workflowRegisteredEvent_DrainingEngineNotTreatedAsHealthy(t *testing.T) {
	t.Parallel()

	workflowID := types.WorkflowID{3}
	drainable := &mockDrainableEngine{
		mockEngine: mockEngine{
			CloseErr: assert.AnError,
		},
	}
	require.True(t, drainable.Drain())

	registry := NewEngineRegistry()
	require.NoError(t, registry.Add(workflowID, "test-source", drainable))

	artifactStore := &stubWorkflowArtifactsStore{
		spec: &job.WorkflowSpec{
			WorkflowID: workflowID.Hex(),
			Status:     job.WorkflowSpecStatusActive,
			Workflow:   hex.EncodeToString([]byte("binary")),
		},
	}
	h := &eventHandler{
		lggr:                   logger.TestLogger(t),
		engineRegistry:         registry,
		workflowArtifactsStore: artifactStore,
		tracer:                 noop.NewTracerProvider().Tracer(""),
	}

	err := h.workflowRegisteredEvent(t.Context(), WorkflowRegisteredEvent{
		Status:     WorkflowStatusActive,
		WorkflowID: workflowID,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "could not clean up old engine")
	assert.Equal(t, int32(1), drainable.closeCalls.Load())
}

// testOrgResolver is a test double for orgresolver.OrgResolver.
type testOrgResolver struct {
	orgID string
	err   error
}

func (m *testOrgResolver) Get(context.Context, string) (string, error) {
	return m.orgID, m.err
}

func (m *testOrgResolver) Start(context.Context) error { return nil }

func (m *testOrgResolver) Close() error { return nil }

func (m *testOrgResolver) HealthReport() map[string]error {
	return map[string]error{"TestOrgResolver": nil}
}

func (m *testOrgResolver) Name() string { return "TestOrgResolver" }

func (m *testOrgResolver) Ready() error { return nil }

const testOrgID = "test-org"

func withTestOrgResolver() func(*eventHandler) {
	return WithOrgResolver(&testOrgResolver{orgID: testOrgID})
}

// mockLinkingService implements the LinkingServiceServer interface for testing
type mockLinkingService struct {
	linkingclient.UnimplementedLinkingServiceServer
	orgID string
}

func (m *mockLinkingService) GetOrganizationFromWorkflowOwner(ctx context.Context, req *linkingclient.GetOrganizationFromWorkflowOwnerRequest) (*linkingclient.GetOrganizationFromWorkflowOwnerResponse, error) {
	return &linkingclient.GetOrganizationFromWorkflowOwnerResponse{
		OrganizationId: m.orgID,
	}, nil
}

func Test_Handler_OrganizationID(t *testing.T) {
	t.Parallel()

	if testing.Short() {
		t.Skip("too slow for testing.Short")
	}

	rec := beholdertest.NewRecorder()
	emitter := custmsg.NewLabelerWithEmitter(rec)
	ctx := t.Context()

	// Set up mock gRPC server for linking service
	mockLinking := &mockLinkingService{orgID: "test-org"}
	lis, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "localhost:0")
	require.NoError(t, err)
	s := grpc.NewServer()
	linkingclient.RegisterLinkingServiceServer(s, mockLinking)
	go func() {
		if serveErr := s.Serve(lis); serveErr != nil && !errors.Is(serveErr, grpc.ErrServerStopped) {
			if !assert.NoError(t, serveErr) {
				return
			}
		}
	}()
	t.Cleanup(s.Stop)
	linkingURL := lis.Addr().String()

	var (
		lggr          = logger.TestLogger(t)
		lf            = limits.Factory{Logger: lggr}
		mockORM       = mocks.NewORM(t)
		binary        = wasmtest.GetTestBinary(t, binaryCmd, true)
		encodedBinary = []byte(base64.StdEncoding.EncodeToString(binary))
		config        = []byte("")
		workflowName  = testutils.RandomizeName(t.Name())

		workflowEncryptionKey = workflowkey.MustNewXXXTestingOnly(big.NewInt(1))
	)
	wfOwner := testutils.NewAddress().Bytes()

	giveWFID, err := pkgworkflows.GenerateWorkflowID(wfOwner, workflowName, binary, config, "")

	require.NoError(t, err)
	wfIDString := hex.EncodeToString(giveWFID[:])

	// Set up artifact fetcher using existing mockFetcher pattern
	signedBinaryURL := "http://example.com/" + wfIDString + "/binary?auth=abc123"
	signedConfigURL := "http://example.com/" + wfIDString + "/config?auth=abc123"

	fetcher := newMockFetcher(map[string]mockFetchResp{
		wfIDString + "-ARTIFACT_TYPE_BINARY": {Body: []byte(signedBinaryURL), Err: nil},
		wfIDString + "-ARTIFACT_TYPE_CONFIG": {Body: []byte(signedConfigURL), Err: nil},
		signedBinaryURL:                      {Body: encodedBinary, Err: nil},
		signedConfigURL:                      {Body: config, Err: nil},
	})

	// Mock ORM responses
	mockORM.EXPECT().GetWorkflowSpec(mock.Anything, types.WorkflowID(giveWFID).Hex()).Return(nil, sql.ErrNoRows)
	mockORM.EXPECT().UpsertWorkflowSpec(mock.Anything, mock.AnythingOfType("*job.WorkflowSpec")).Return(int64(1), nil)

	// Set up handler
	er := NewEngineRegistry()
	store := store.NewInMemoryStore(lggr, clockwork.NewFakeClock())
	registry := capreg.NewRegistry(lggr)
	registry.SetRegistryMetadata(&capreg.TestRegistryMetadata{})
	limiters, err := v2.NewLimiters(lf, nil)
	require.NoError(t, err)
	rl, err := ratelimiter.NewRateLimiter(rlConfig)
	require.NoError(t, err)
	workflowLimits, err := syncerlimiter.NewWorkflowLimits(lggr, syncerlimiter.Config{Global: 200, PerOwner: 200}, lf)
	require.NoError(t, err)

	artifactStore, err := artifacts.NewStore(lggr, mockORM, fetcher.FetcherFunc(), fetcher.RetrieverFunc(), clockwork.NewFakeClock(), workflowkey.Key{}, emitter, lf, artifacts.WithConfig(artifacts.StoreConfig{
		ArtifactStorageHost: "example.com",
	}))
	require.NoError(t, err)

	// Create gRPC client and orgResolver
	conn, err := grpc.NewClient(linkingURL, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })

	linkingClient := linkingclient.NewLinkingServiceClient(conn)
	orgResolverConfig := orgresolver.Config{
		URL:        linkingURL,
		TLSEnabled: false,
	}
	orgResolver, err := orgresolver.NewOrgResolverWithClient(orgResolverConfig, linkingClient, lggr)
	require.NoError(t, err)
	t.Cleanup(func() { orgResolver.Close() })

	h, err := NewEventHandler(lggr, store, nil, true, registry, &confidentialrelay.ExecutionHandlers{}, er, emitter, limiters, nil, rl, workflowLimits, artifactStore, workflowEncryptionKey, &testDonNotifier{},
		WithEngineRegistry(er),
		WithEngineFactoryFn(mockEngineFactory),
		WithOrgResolver(orgResolver),
		WithEventEmitter(events.NewEmitter(rec, events.WithNoDurableEmit())),
		WithShardIndex(3),
		WithShardResolver(&fakeShardResolver{shards: []uint32{11, 12}}),
	)
	require.NoError(t, err)
	h.SetWorkflowDon(commoncap.DON{ID: 7})

	// Handle workflow registered event
	event := WorkflowRegisteredEvent{
		Status:        WorkflowStatusActive,
		WorkflowID:    giveWFID,
		WorkflowOwner: wfOwner,
		WorkflowName:  workflowName,
		WorkflowTag:   "workflow-tag",
		BinaryURL:     "http://example.com/" + wfIDString + "/binary",
		ConfigURL:     "http://example.com/" + wfIDString + "/config",
	}
	// Convert to WorkflowActivatedEvent and call through Handle method to test the full flow
	activatedEvent := WorkflowActivatedEvent(event)
	err = h.Handle(ctx, Event{
		Name: WorkflowActivated,
		Data: activatedEvent,
		Head: Head{
			Hash:      "0x123",
			Height:    "123",
			Timestamp: 1234567890,
		},
	})
	require.NoError(t, err)

	// Verify that WorkflowActivated message was emitted with orgID
	allMessages := rec.Messages(t, "beholder_entity", "workflows.v2.WorkflowActivated")

	var orgIDFound bool
	for _, msg := range allMessages {
		var payload eventsv2.WorkflowActivated
		require.NoError(t, proto.Unmarshal(msg.Body, &payload))

		if payload.Workflow != nil && payload.Workflow.WorkflowKey != nil && payload.Workflow.WorkflowKey.OrganizationID == "test-org" {
			orgIDFound = true
			require.Equal(t, int32(7), payload.CreInfo.DonID)
			require.Equal(t, int32(7), payload.CreInfo.WorkflowDonID)
			require.Equal(t, uint32(3), payload.CreInfo.ShardIndex)
			require.Equal(t, uint32(11), payload.CreInfo.PrimaryDonID)
			require.Equal(t, uint32(12), payload.CreInfo.SecondaryDonID)
			break
		}
	}
	require.True(t, orgIDFound, "Expected WorkflowActivated message with orgID to be emitted")

	// Test deletion event
	t.Run("WorkflowDeleted event includes org ID in labels", func(t *testing.T) {
		t.Parallel()

		deleteRec := beholdertest.NewRecorder()
		deleteEmitter := custmsg.NewLabelerWithEmitter(deleteRec)

		mockDeleteORM := mocks.NewORM(t)
		spec := &job.WorkflowSpec{
			WorkflowID:    hex.EncodeToString(giveWFID[:]),
			WorkflowOwner: hex.EncodeToString(wfOwner),
			WorkflowName:  workflowName,
		}

		mockDeleteORM.EXPECT().GetWorkflowSpec(mock.Anything, types.WorkflowID(giveWFID).Hex()).Return(spec, nil)
		mockDeleteORM.EXPECT().DeleteWorkflowSpec(mock.Anything, types.WorkflowID(giveWFID).Hex()).Return(&job.WorkflowSpec{}, nil)

		deleteArtifactStore, err := artifacts.NewStore(lggr, mockDeleteORM, fetcher.FetcherFunc(), fetcher.RetrieverFunc(), clockwork.NewFakeClock(), workflowkey.Key{}, deleteEmitter, lf, artifacts.WithConfig(artifacts.StoreConfig{
			ArtifactStorageHost: "example.com",
		}))
		require.NoError(t, err)

		hDelete, err := NewEventHandler(lggr, store, nil, true, registry, &confidentialrelay.ExecutionHandlers{}, er, deleteEmitter, limiters, nil, rl, workflowLimits, deleteArtifactStore, workflowEncryptionKey, &testDonNotifier{},
			WithEngineRegistry(er),
			WithEngineFactoryFn(mockEngineFactory),
			WithOrgResolver(orgResolver),
			WithEventEmitter(events.NewEmitter(deleteRec, events.WithNoDurableEmit())),
			WithShardIndex(3),
			WithShardResolver(&fakeShardResolver{shards: []uint32{11, 12}}),
		)
		require.NoError(t, err)
		hDelete.SetWorkflowDon(commoncap.DON{ID: 7})

		err = hDelete.Handle(ctx, Event{
			Name: WorkflowDeleted,
			Data: WorkflowDeletedEvent{WorkflowID: giveWFID},
			Head: Head{
				Hash:      "0x456",
				Height:    "456",
				Timestamp: 1234567890,
			},
		})
		require.NoError(t, err)

		// Verify that WorkflowDeleted message was emitted with orgID
		deleteMessages := deleteRec.Messages(t, "beholder_entity", "workflows.v2.WorkflowDeleted")
		var deleteOrgIDFound bool
		for _, msg := range deleteMessages {
			var payload eventsv2.WorkflowDeleted
			require.NoError(t, proto.Unmarshal(msg.Body, &payload))

			if payload.Workflow != nil && payload.Workflow.WorkflowKey != nil && payload.Workflow.WorkflowKey.OrganizationID == "test-org" {
				deleteOrgIDFound = true
				require.Equal(t, int32(7), payload.CreInfo.DonID)
				require.Equal(t, int32(7), payload.CreInfo.WorkflowDonID)
				require.Equal(t, uint32(3), payload.CreInfo.ShardIndex)
				require.Equal(t, uint32(11), payload.CreInfo.PrimaryDonID)
				require.Equal(t, uint32(12), payload.CreInfo.SecondaryDonID)
				break
			}
		}
		require.True(t, deleteOrgIDFound, "Expected WorkflowDeleted message with orgID to be emitted")
	})
}

// allShardsErroringResolver satisfies AllShardsResolver but fails every
// lookup, as an unparseable assignment settings blob would.
type allShardsErroringResolver struct{ erroringShardResolver }

func (allShardsErroringResolver) ResolveAllShards(context.Context, string, string) ([]uint32, bool, error) {
	return nil, false, errors.New("shard assignment unavailable")
}

func Test_Handler_EmitActivationAbandoned_AssignmentDonIDs(t *testing.T) {
	t.Parallel()

	lggr := logger.TestLogger(t)
	lf := limits.Factory{Logger: lggr}
	ctx := t.Context()

	wfStore := store.NewInMemoryStore(lggr, clockwork.NewFakeClock())
	registry := capreg.NewRegistry(lggr)
	registry.SetRegistryMetadata(&capreg.TestRegistryMetadata{})
	limiters, err := v2.NewLimiters(lf, nil)
	require.NoError(t, err)
	rl, err := ratelimiter.NewRateLimiter(rlConfig)
	require.NoError(t, err)
	workflowLimits, err := syncerlimiter.NewWorkflowLimits(lggr, syncerlimiter.Config{Global: 200, PerOwner: 200}, lf)
	require.NoError(t, err)
	featureFlags, err := v2.NewFeatureFlags(lf, nil)
	require.NoError(t, err)

	retriever := func(_ context.Context, _ *storage_service.DownloadArtifactRequest) (string, error) {
		return "", nil
	}
	fetcher := func(_ context.Context, _ string, _ ghcapabilities.Request) ([]byte, error) {
		return []byte("contents"), nil
	}
	artifactStore, err := artifacts.NewStore(lggr, mocks.NewORM(t), fetcher, retriever, clockwork.NewFakeClock(), workflowkey.Key{}, custmsg.NewLabeler(), lf, artifacts.WithConfig(artifacts.StoreConfig{
		ArtifactStorageHost: "example.com",
	}))
	require.NoError(t, err)

	tests := []struct {
		name          string
		resolver      shardownership.ShardResolver
		wantPrimary   uint32
		wantSecondary uint32
	}{
		{"two-don assignment", &fakeShardResolver{shards: []uint32{11, 12}}, 11, 12},
		{"assignment list missing the secondary slot", &fakeShardResolver{shards: []uint32{11}}, 0, 0},
		{"assignment not found", &fakeShardResolver{}, 0, 0},
		{"resolver error", allShardsErroringResolver{}, 0, 0},
		{"ring resolver has no assignment list", shardownership.NewRingOCRShardResolver(nil, lggr), 0, 0},
		{"no resolver wired", nil, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rec := beholdertest.NewRecorder()
			h, err := NewEventHandler(lggr, wfStore, nil, true, registry, &confidentialrelay.ExecutionHandlers{}, NewEngineRegistry(), custmsg.NewLabeler(), limiters, featureFlags, rl, workflowLimits, artifactStore, workflowkey.MustNewXXXTestingOnly(big.NewInt(1)), &testDonNotifier{},
				WithEventEmitter(events.NewEmitter(rec, events.WithNoDurableEmit())),
				WithShardResolver(tt.resolver),
			)
			require.NoError(t, err)

			event := Event{
				Name: WorkflowActivated,
				Data: WorkflowActivatedEvent{
					WorkflowID:    types.WorkflowID{1},
					WorkflowOwner: testutils.NewAddress().Bytes(),
					WorkflowName:  "assignment-claims",
				},
				Head: Head{
					Hash:      "0x123",
					Height:    "123",
					Timestamp: 1234567890,
				},
			}
			require.NoError(t, h.EmitActivationAbandoned(ctx, event, eventsv2.ActivationAbandonReason_ACTIVATION_ABANDON_REASON_NON_RETRYABLE, nil, 1))

			msgs := rec.Messages(t, "beholder_entity", "workflows.v2.WorkflowActivationAbandoned")
			require.Len(t, msgs, 1)
			var payload eventsv2.WorkflowActivationAbandoned
			require.NoError(t, proto.Unmarshal(msgs[0].Body, &payload))
			require.Equal(t, tt.wantPrimary, payload.CreInfo.PrimaryDonID)
			require.Equal(t, tt.wantSecondary, payload.CreInfo.SecondaryDonID)
		})
	}
}

type testActionBase struct {
	commoncap.CapabilityInfo
}

var _ commoncap.ExecutableAndTriggerCapability = (*testActionBase)(nil)

func (t *testActionBase) AckEvent(_ context.Context, _, _, _ string) error { return nil }

func (t *testActionBase) RegisterTrigger(_ context.Context, _ commoncap.TriggerRegistrationRequest) (<-chan commoncap.TriggerResponse, error) {
	panic("not implemented for this test")
}

func (t *testActionBase) UnregisterTrigger(_ context.Context, _ commoncap.TriggerRegistrationRequest) error {
	return nil
}

func (t *testActionBase) RegisterToWorkflow(_ context.Context, _ commoncap.RegisterToWorkflowRequest) error {
	return nil
}

func (t *testActionBase) UnregisterFromWorkflow(_ context.Context, _ commoncap.UnregisterFromWorkflowRequest) error {
	return nil
}

func (t *testActionBase) Execute(_ context.Context, _ commoncap.CapabilityRequest) (commoncap.CapabilityResponse, error) {
	panic("not implemented for this test")
}

type fireOnceTrigger struct {
	testActionBase
	triggerResponse commoncap.TriggerResponse
}

func (t *fireOnceTrigger) RegisterTrigger(_ context.Context, _ commoncap.TriggerRegistrationRequest) (<-chan commoncap.TriggerResponse, error) {
	ch := make(chan commoncap.TriggerResponse, 1)
	ch <- t.triggerResponse
	return ch, nil
}

type captureAction struct {
	ran       atomic.Bool
	shouldRun atomic.Bool
	t         *testing.T
	testActionBase
}

var _ commoncap.ExecutableAndTriggerCapability = (*captureAction)(nil)

func (t *captureAction) Execute(_ context.Context, _ commoncap.CapabilityRequest) (commoncap.CapabilityResponse, error) {
	assert.True(t.t, t.shouldRun.Load(), "Execute was called when it should not have been")
	t.ran.Store(true)
	result, err := anypb.New(&basicaction.Outputs{AdaptedThing: "result"})
	require.NoError(t.t, err)
	return commoncap.CapabilityResponse{Payload: result}, nil
}

type confidentialCap struct {
	commoncap.CapabilityInfo
	t        *testing.T
	ran      atomic.Bool
	expected *confworkflowtypes.ConfidentialWorkflowRequest
}

func (c *confidentialCap) Execute(_ context.Context, _ commoncap.RequestMetadata, input *confworkflowtypes.ConfidentialWorkflowRequest) (*commoncap.ResponseAndMetadata[*confworkflowtypes.ConfidentialWorkflowResponse], caperrors.Error) {
	assert.True(c.t, proto.Equal(c.expected, input), "WorkflowExecution mismatch: want %v, got %v", c.expected, input)
	c.ran.Store(true)

	triggerPayload, err := anypb.New(&basictrigger.Config{Name: "test", Number: 0})
	require.NoError(c.t, err)
	execResult := &sdk.ExecutionResult{
		Result: &sdk.ExecutionResult_TriggerSubscriptions{
			TriggerSubscriptions: &sdk.TriggerSubscriptionRequest{
				Subscriptions: []*sdk.TriggerSubscription{
					{
						Id:      "basic-test-capture@1.0.0",
						Payload: triggerPayload,
						Method:  "Trigger",
					},
				},
			},
		},
	}

	return &commoncap.ResponseAndMetadata[*confworkflowtypes.ConfidentialWorkflowResponse]{
		Response: &confworkflowtypes.ConfidentialWorkflowResponse{SdkExecutionResult: execResult},
	}, nil
}

func (c *confidentialCap) ProvidedTees(_ context.Context, _ commoncap.RequestMetadata, _ *emptypb.Empty) (*commoncap.ResponseAndMetadata[*confworkflowtypes.ProvidedTeesResponse], caperrors.Error) {
	return &commoncap.ResponseAndMetadata[*confworkflowtypes.ProvidedTeesResponse]{
		Response: &confworkflowtypes.ProvidedTeesResponse{Tee: []*sdk.TeeTypeAndRegions{{Type: sdk.TeeType_TEE_TYPE_AWS_NITRO, Regions: []string{"us-west-2"}}}},
	}, nil
}

func (c *confidentialCap) Start(_ context.Context) error {
	return nil
}

func (c *confidentialCap) Close() error {
	return nil
}

func (c *confidentialCap) HealthReport() map[string]error {
	return map[string]error{}
}

func (c *confidentialCap) Name() string {
	return "confidential workflow"
}

func (c *confidentialCap) Description() string {
	return "confidential workflow"
}

func (c *confidentialCap) Ready() error {
	return nil
}

func (c *confidentialCap) Initialise(_ context.Context, _ core.StandardCapabilitiesDependencies) error {
	return nil
}

var _ server.ClientCapability = &confidentialCap{}

// assertStubState checks the in-memory stub's spec state.
func assertStubState(t *testing.T, s *stubWorkflowArtifactsStore, exists bool, status job.WorkflowSpecStatus, artifactsEmpty bool, registeredAt int64) {
	t.Helper()
	if !exists {
		assert.Nil(t, s.spec, "spec should not exist")
		return
	}
	require.NotNil(t, s.spec, "spec should exist")
	assert.Equal(t, status, s.spec.Status)
	if artifactsEmpty {
		assert.Empty(t, s.spec.Workflow, "workflow artifacts should be empty")
		assert.Empty(t, s.spec.Config, "config artifacts should be empty")
	} else {
		assert.NotEmpty(t, s.spec.Workflow, "workflow artifacts should be present")
	}
	assert.Equal(t, registeredAt, s.spec.RegisteredAt)
}

// Test_specStorage_StateMachine exercises the storage state machine across
// (row state × event) transitions, verifying row existence, Status, artifact
// presence, RegisteredAt, engine-registry contents, and fetch call counts.
func Test_specStorage_StateMachine(t *testing.T) {
	t.Parallel()

	owner := []byte{0xaa, 0xbb, 0xcc, 0xdd}
	binaryData := []byte("binary")
	configData := []byte("config")
	wfIDBytes, err := pkgworkflows.GenerateWorkflowID(owner, "wf-name", binaryData, configData, "")
	require.NoError(t, err)
	wfID := types.WorkflowID(wfIDBytes)
	hexWorkflow := hex.EncodeToString(binaryData)
	createdAt := uint64(999)
	createdAtI64 := int64(createdAt)

	makeHandler := func(store *stubWorkflowArtifactsStore) *eventHandler {
		return newMeteringTestHandler(t, store, nil)
	}
	activePayload := WorkflowRegisteredEvent{
		Status:        WorkflowStatusActive,
		WorkflowID:    wfID,
		WorkflowOwner: owner,
		WorkflowName:  "wf-name",
		CreatedAt:     createdAt,
	}

	t.Run("absent + Activated → fetch, insert, engine started", func(t *testing.T) {
		t.Parallel()
		store := &stubWorkflowArtifactsStore{persistUpserts: true}
		h := makeHandler(store)
		require.NoError(t, h.workflowActivatedEvent(t.Context(), WorkflowActivatedEvent(activePayload)))
		assertStubState(t, store, true, job.WorkflowSpecStatusActive, false, createdAtI64)
		_, ok := h.engineRegistry.Get(wfID)
		assert.True(t, ok, "engine should be started")
		assert.Equal(t, int32(1), store.fetchCalls.Load(), "exactly one fetch")
	})

	t.Run("active + Paused → tombstone, engine popped; redelivery no-op", func(t *testing.T) {
		t.Parallel()
		store := &stubWorkflowArtifactsStore{persistUpserts: true}
		h := makeHandler(store)
		require.NoError(t, h.workflowRegisteredEvent(t.Context(), activePayload))
		require.NoError(t, h.workflowPausedEvent(t.Context(), WorkflowPausedEvent{WorkflowID: wfID}))
		assertStubState(t, store, true, job.WorkflowSpecStatusPaused, true, createdAtI64)
		_, ok := h.engineRegistry.Get(wfID)
		assert.False(t, ok, "engine should be popped")
		// Redelivery
		require.NoError(t, h.workflowPausedEvent(t.Context(), WorkflowPausedEvent{WorkflowID: wfID}))
		assertStubState(t, store, true, job.WorkflowSpecStatusPaused, true, createdAtI64)
	})

	t.Run("tombstone + Activated → fetch, full restore, engine started", func(t *testing.T) {
		t.Parallel()
		store := &stubWorkflowArtifactsStore{persistUpserts: true}
		h := makeHandler(store)
		require.NoError(t, h.workflowRegisteredEvent(t.Context(), activePayload))
		require.NoError(t, h.workflowPausedEvent(t.Context(), WorkflowPausedEvent{WorkflowID: wfID}))
		fetchBefore := store.fetchCalls.Load()
		require.NoError(t, h.workflowActivatedEvent(t.Context(), WorkflowActivatedEvent(activePayload)))
		assertStubState(t, store, true, job.WorkflowSpecStatusActive, false, createdAtI64)
		_, ok := h.engineRegistry.Get(wfID)
		assert.True(t, ok, "engine should be started")
		assert.Equal(t, fetchBefore+1, store.fetchCalls.Load(), "exactly one new fetch for restore")
	})

	t.Run("tombstone + Deleted → row removed, engine steps no-op", func(t *testing.T) {
		t.Parallel()
		store := &stubWorkflowArtifactsStore{persistUpserts: true}
		h := makeHandler(store)
		require.NoError(t, h.workflowRegisteredEvent(t.Context(), activePayload))
		require.NoError(t, h.workflowPausedEvent(t.Context(), WorkflowPausedEvent{WorkflowID: wfID}))
		require.NoError(t, h.workflowDeletedEvent(t.Context(), WorkflowDeletedEvent{WorkflowID: wfID}, "aabbccdd"))
		assertStubState(t, store, false, "", true, 0)
		_, ok := h.engineRegistry.Get(wfID)
		assert.False(t, ok, "engine should be absent")
	})

	t.Run("paused+artifacts + Activated → status flip, no fetch", func(t *testing.T) {
		t.Parallel()
		store := &stubWorkflowArtifactsStore{
			persistUpserts: true,
			spec: &job.WorkflowSpec{
				WorkflowID:    wfID.Hex(),
				Status:        job.WorkflowSpecStatusPaused,
				WorkflowOwner: "aabbccdd",
				Workflow:      hexWorkflow,
				Config:        string(configData),
				RegisteredAt:  createdAtI64,
			},
		}
		h := makeHandler(store)
		require.NoError(t, h.workflowActivatedEvent(t.Context(), WorkflowActivatedEvent(activePayload)))
		assertStubState(t, store, true, job.WorkflowSpecStatusActive, false, createdAtI64)
	})

	t.Run("absent + Paused → no-op, no error", func(t *testing.T) {
		t.Parallel()
		store := &stubWorkflowArtifactsStore{}
		h := makeHandler(store)
		require.NoError(t, h.workflowPausedEvent(t.Context(), WorkflowPausedEvent{WorkflowID: wfID}))
		assertStubState(t, store, false, "", true, 0)
	})

	t.Run("absent + Deleted → no-op, no error", func(t *testing.T) {
		t.Parallel()
		store := &stubWorkflowArtifactsStore{}
		h := makeHandler(store)
		require.NoError(t, h.workflowDeletedEvent(t.Context(), WorkflowDeletedEvent{WorkflowID: wfID}, ""))
		assertStubState(t, store, false, "", true, 0)
	})

	t.Run("active RegisteredAt==0 + Activated (no status change) → backfill", func(t *testing.T) {
		t.Parallel()
		store := &stubWorkflowArtifactsStore{
			persistUpserts: true,
			spec: &job.WorkflowSpec{
				WorkflowID:    wfID.Hex(),
				Status:        job.WorkflowSpecStatusActive,
				WorkflowOwner: "aabbccdd",
				Workflow:      hexWorkflow,
				Config:        string(configData),
				RegisteredAt:  0,
			},
		}
		h := makeHandler(store)
		require.NoError(t, h.workflowActivatedEvent(t.Context(), WorkflowActivatedEvent(activePayload)))
		assertStubState(t, store, true, job.WorkflowSpecStatusActive, false, createdAtI64)
	})

	// alwaysActive returns EngineFeatureFlags with a WorkflowTagBackfill limiter
	// whose active window covers every possible time — used to simulate the ops
	// team narrowing the cresettings window to include time.Now().
	alwaysActive := func() *v2.EngineFeatureFlags {
		return &v2.EngineFeatureFlags{
			WorkflowTagBackfill: limits.NewRangeLimiter[commonconfig.Timestamp](settings.Range[commonconfig.Timestamp]{
				Lower: 0,
				Upper: commonconfig.Timestamp(time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC).Unix()),
			}),
		}
	}
	// farFuture mirrors the cresettings default: window sits in the 22nd century
	// so time.Now() never falls inside, matching a fresh-deploy no-op.
	farFuture := func() *v2.EngineFeatureFlags {
		return &v2.EngineFeatureFlags{
			WorkflowTagBackfill: limits.NewRangeLimiter[commonconfig.Timestamp](settings.Range[commonconfig.Timestamp]{
				Lower: commonconfig.Timestamp(time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).Unix()),
				Upper: commonconfig.Timestamp(time.Date(2101, 1, 1, 0, 0, 0, 0, time.UTC).Unix()),
			}),
		}
	}

	t.Run("flag inactive (default window): stale tag + Activated → no backfill", func(t *testing.T) {
		t.Parallel()
		store := &stubWorkflowArtifactsStore{
			persistUpserts: true,
			spec: &job.WorkflowSpec{
				WorkflowID:    wfID.Hex(),
				Status:        job.WorkflowSpecStatusActive,
				WorkflowOwner: "aabbccdd",
				WorkflowName:  "wf-name",
				Workflow:      hexWorkflow,
				Config:        string(configData),
				RegisteredAt:  createdAtI64,
				WorkflowTag:   "",
			},
		}
		payload := activePayload
		payload.WorkflowTag = "v1.2.3"
		h := makeHandler(store)
		h.featureFlags = farFuture()
		require.NoError(t, h.workflowActivatedEvent(t.Context(), WorkflowActivatedEvent(payload)))
		require.NotNil(t, store.spec)
		assert.Empty(t, store.spec.WorkflowTag, "window in 2100+: local tag must remain untouched")
	})

	t.Run("flag active: empty tag + Activated → backfill tag", func(t *testing.T) {
		t.Parallel()
		store := &stubWorkflowArtifactsStore{
			persistUpserts: true,
			spec: &job.WorkflowSpec{
				WorkflowID:    wfID.Hex(),
				Status:        job.WorkflowSpecStatusActive,
				WorkflowOwner: "aabbccdd",
				WorkflowName:  "wf-name",
				Workflow:      hexWorkflow,
				Config:        string(configData),
				RegisteredAt:  createdAtI64,
				WorkflowTag:   "",
			},
		}
		payload := activePayload
		payload.WorkflowTag = "v1.2.3"
		h := makeHandler(store)
		h.featureFlags = alwaysActive()
		require.NoError(t, h.workflowActivatedEvent(t.Context(), WorkflowActivatedEvent(payload)))
		require.NotNil(t, store.spec)
		assert.Equal(t, "v1.2.3", store.spec.WorkflowTag, "flag active: empty local tag should be backfilled from payload")
	})

	t.Run("flag active: stale tag + Activated → tag refreshed", func(t *testing.T) {
		t.Parallel()
		store := &stubWorkflowArtifactsStore{
			persistUpserts: true,
			spec: &job.WorkflowSpec{
				WorkflowID:    wfID.Hex(),
				Status:        job.WorkflowSpecStatusActive,
				WorkflowOwner: "aabbccdd",
				WorkflowName:  "wf-name",
				Workflow:      hexWorkflow,
				Config:        string(configData),
				RegisteredAt:  createdAtI64,
				WorkflowTag:   "v1.0.0",
			},
		}
		payload := activePayload
		payload.WorkflowTag = "v2.0.0"
		h := makeHandler(store)
		h.featureFlags = alwaysActive()
		require.NoError(t, h.workflowActivatedEvent(t.Context(), WorkflowActivatedEvent(payload)))
		require.NotNil(t, store.spec)
		assert.Equal(t, "v2.0.0", store.spec.WorkflowTag, "flag active: stale local tag should be refreshed from payload")
	})

	t.Run("flag active: local set + payload empty → local preserved", func(t *testing.T) {
		t.Parallel()
		store := &stubWorkflowArtifactsStore{
			persistUpserts: true,
			spec: &job.WorkflowSpec{
				WorkflowID:    wfID.Hex(),
				Status:        job.WorkflowSpecStatusActive,
				WorkflowOwner: "aabbccdd",
				WorkflowName:  "wf-name",
				Workflow:      hexWorkflow,
				Config:        string(configData),
				RegisteredAt:  createdAtI64,
				WorkflowTag:   "v1.0.0",
			},
		}
		payload := activePayload
		payload.WorkflowTag = ""
		h := makeHandler(store)
		h.featureFlags = alwaysActive()
		require.NoError(t, h.workflowActivatedEvent(t.Context(), WorkflowActivatedEvent(payload)))
		require.NotNil(t, store.spec)
		assert.Equal(t, "v1.0.0", store.spec.WorkflowTag, "empty payload tag must not clobber a good local tag")
	})

	t.Run("flag inactive → active: retro-backfill on next event", func(t *testing.T) {
		t.Parallel()
		store := &stubWorkflowArtifactsStore{
			persistUpserts: true,
			spec: &job.WorkflowSpec{
				WorkflowID:    wfID.Hex(),
				Status:        job.WorkflowSpecStatusActive,
				WorkflowOwner: "aabbccdd",
				WorkflowName:  "wf-name",
				Workflow:      hexWorkflow,
				Config:        string(configData),
				RegisteredAt:  createdAtI64,
				WorkflowTag:   "",
			},
		}
		payload := activePayload
		payload.WorkflowTag = "v3.0.0"
		h := makeHandler(store)

		// First pass: window in far future, no backfill.
		h.featureFlags = farFuture()
		require.NoError(t, h.workflowActivatedEvent(t.Context(), WorkflowActivatedEvent(payload)))
		require.NotNil(t, store.spec)
		require.Empty(t, store.spec.WorkflowTag, "before flip: tag stays empty")

		// Ops narrows the window to cover time.Now(); redeliver → backfill fires.
		h.featureFlags = alwaysActive()
		require.NoError(t, h.workflowActivatedEvent(t.Context(), WorkflowActivatedEvent(payload)))
		assert.Equal(t, "v3.0.0", store.spec.WorkflowTag, "after flip: tag backfilled")
	})
}

// Test_handler_SourceParity_PauseActivateCycle runs a full register→pause→
// activate→delete cycle twice with contract-style and gRPC-style source
// identifiers, asserting identical storage outcomes, engine-registry source
// scoping, and identical metering records/ids.
func Test_handler_SourceParity_PauseActivateCycle(t *testing.T) {
	t.Parallel()
	owner := []byte{0xaa, 0xbb, 0xcc, 0xdd}
	binaryData := []byte("binary")
	configData := []byte("config")
	wfIDBytes, err := pkgworkflows.GenerateWorkflowID(owner, "wf-name", binaryData, configData, "")
	require.NoError(t, err)
	wfID := types.WorkflowID(wfIDBytes)
	createdAt := uint64(777)
	createdAtI64 := int64(createdAt)
	sources := []string{
		"contract:42:0xabcdef1234567890",
		"grpc:centralized-registry:v1",
	}

	for _, source := range sources {
		t.Run(source, func(t *testing.T) {
			t.Parallel()
			emitter := &recordingEmitter{}
			store := &stubWorkflowArtifactsStore{persistUpserts: true}
			h := newMeteringTestHandler(t, store, newMeteringResourceManager(t, true, emitter))

			payload := WorkflowRegisteredEvent{
				Status:        WorkflowStatusActive,
				WorkflowID:    wfID,
				WorkflowOwner: owner,
				WorkflowName:  "wf-name",
				CreatedAt:     createdAt,
				Source:        source,
			}

			require.NoError(t, h.workflowRegisteredEvent(t.Context(), payload))
			// Verify engine is registered with the correct source
			entry, ok := h.engineRegistry.Get(wfID)
			require.True(t, ok)
			assert.Equal(t, source, entry.Source)

			require.NoError(t, h.workflowPausedEvent(t.Context(), WorkflowPausedEvent{WorkflowID: wfID, Source: source}))
			assertStubState(t, store, true, job.WorkflowSpecStatusPaused, true, createdAtI64)

			require.NoError(t, h.workflowActivatedEvent(t.Context(), WorkflowActivatedEvent(payload)))
			assertStubState(t, store, true, job.WorkflowSpecStatusActive, false, createdAtI64)
			entry, ok = h.engineRegistry.Get(wfID)
			require.True(t, ok)
			assert.Equal(t, source, entry.Source)

			require.NoError(t, h.workflowDeletedEvent(t.Context(), WorkflowDeletedEvent{WorkflowID: wfID, Source: source}, "aabbccdd"))
			assertStubState(t, store, false, "", true, 0)

			// Both sources produce identical metering: one +pair at register,
			// one -pair at delete, same ids per billing unit.
			records := emitter.Records()
			require.Len(t, records, 4)
			wantRegisterID := resourcemanager.EventID("workflow-spec-register", wfID.Hex(), strconv.FormatUint(createdAt, 10))
			requireSpecDelta(t, records[0], "1", wfID.Hex(), wantRegisterID)
			requireSpecBytesDelta(t, records[1], "12", wfID.Hex(), meteringBytesEventID(wantRegisterID))
			wantDeleteID := resourcemanager.EventID("workflow-spec-delete", wfID.Hex(), strconv.FormatUint(createdAt, 10))
			requireSpecDelta(t, records[2], "-1", wfID.Hex(), wantDeleteID)
			requireSpecBytesDelta(t, records[3], "-12", wfID.Hex(), meteringBytesEventID(wantDeleteID))
		})
	}
}

// Test_Handler_EventCauseStatusEmit checks that the cause of an event picks the
// external lifecycle event and the customer messages, while the engine work
// always follows the event name. Both handler paths fail here, since customer
// messages are only sent on failure.
func Test_Handler_EventCauseStatusEmit(t *testing.T) {
	t.Parallel()

	wfID := types.WorkflowID{0x42}
	owner := []byte{0xaa, 0xbb, 0xcc, 0xdd}

	newHandler := func(t *testing.T, orm *mocks.ORM) (h *eventHandler, statusRec, custMsgRec *beholdertest.Recorder) {
		t.Helper()
		lggr := logger.TestLogger(t)
		lf := limits.Factory{Logger: lggr}
		custMsgRec = beholdertest.NewRecorder()
		custMsgEmitter := custmsg.NewLabelerWithEmitter(custMsgRec)
		statusRec = beholdertest.NewRecorder()

		er := NewEngineRegistry()
		registry := capreg.NewRegistry(lggr)
		registry.SetRegistryMetadata(&capreg.TestRegistryMetadata{})
		limiters, err := v2.NewLimiters(lf, nil)
		require.NoError(t, err)
		rl, err := ratelimiter.NewRateLimiter(rlConfig)
		require.NoError(t, err)
		workflowLimits, err := syncerlimiter.NewWorkflowLimits(lggr, syncerlimiter.Config{Global: 200, PerOwner: 200}, lf)
		require.NoError(t, err)
		fetcher := newMockFetcher(map[string]mockFetchResp{})
		artifactStore, err := artifacts.NewStore(lggr, orm, fetcher.FetcherFunc(), fetcher.RetrieverFunc(), clockwork.NewFakeClock(), workflowkey.Key{}, custMsgEmitter, lf, artifacts.WithConfig(artifacts.StoreConfig{
			ArtifactStorageHost: "example.com",
		}))
		require.NoError(t, err)

		h, err = NewEventHandler(lggr, store.NewInMemoryStore(lggr, clockwork.NewFakeClock()), nil, true, registry, &confidentialrelay.ExecutionHandlers{}, er, custMsgEmitter, limiters, nil, rl, workflowLimits, artifactStore, workflowkey.MustNewXXXTestingOnly(big.NewInt(1)), &testDonNotifier{},
			WithEngineRegistry(er),
			WithEngineFactoryFn(mockEngineFactory),
			withTestOrgResolver(),
			WithEventEmitter(events.NewEmitter(statusRec, events.WithNoDurableEmit())),
		)
		require.NoError(t, err)
		return h, statusRec, custMsgRec
	}

	deletedCases := []struct {
		name       string
		cause      EventCause
		wantEntity string // empty: no lifecycle event and no customer message
	}{
		{"WorkflowDeleted/user change", CauseUserChange, "workflows.v2.WorkflowDeleted"},
		{"WorkflowDeleted/user pause", CauseUserPause, "workflows.v2.WorkflowPaused"},
		{"WorkflowDeleted/reassigned", CauseReassigned, ""},
	}
	for _, tc := range deletedCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			orm := mocks.NewORM(t)
			orm.EXPECT().GetWorkflowSpec(mock.Anything, wfID.Hex()).Return(&job.WorkflowSpec{
				WorkflowID:    wfID.Hex(),
				WorkflowOwner: hex.EncodeToString(owner),
				WorkflowName:  "wf",
			}, nil)
			orm.EXPECT().DeleteWorkflowSpec(mock.Anything, wfID.Hex()).Return(nil, assert.AnError)
			h, statusRec, custMsgRec := newHandler(t, orm)

			require.Error(t, h.Handle(t.Context(), Event{
				Name:  WorkflowDeleted,
				Data:  WorkflowDeletedEvent{WorkflowID: wfID},
				Cause: tc.cause,
			}))

			// The spec release is attempted for every cause (asserted by the ORM mock); only the external signals differ.
			if tc.wantEntity == "" {
				assert.Zero(t, statusRec.Len(t), "shard moves must not emit a lifecycle event")
				assert.Zero(t, custMsgRec.Len(t), "shard moves must not send customer messages")
				return
			}
			assert.Equal(t, 1, statusRec.Len(t), "exactly one lifecycle event")
			assert.Equal(t, 1, statusRec.Len(t, "beholder_entity", tc.wantEntity))
			assert.Positive(t, custMsgRec.Len(t))
		})
	}

	for _, cause := range []EventCause{CauseUserChange, CauseReassigned} {
		t.Run(fmt.Sprintf("WorkflowActivated/reassigned=%t", cause == CauseReassigned), func(t *testing.T) {
			t.Parallel()
			orm := mocks.NewORM(t)
			orm.EXPECT().GetWorkflowSpec(mock.Anything, wfID.Hex()).Return(nil, assert.AnError)
			h, statusRec, custMsgRec := newHandler(t, orm)

			require.Error(t, h.Handle(t.Context(), Event{
				Name: WorkflowActivated,
				Data: WorkflowActivatedEvent{
					WorkflowID:    wfID,
					WorkflowOwner: owner,
					WorkflowName:  "wf",
					Status:        WorkflowStatusActive,
				},
				Cause: cause,
			}))

			if cause == CauseReassigned {
				assert.Zero(t, statusRec.Len(t), "shard moves must not emit a lifecycle event")
				assert.Zero(t, custMsgRec.Len(t), "shard moves must not send customer messages")
			} else {
				assert.Positive(t, statusRec.Len(t, "beholder_entity", "workflows.v2.WorkflowActivated"))
				assert.Positive(t, custMsgRec.Len(t))
			}
		})
	}
}
