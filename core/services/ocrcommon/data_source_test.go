package ocrcommon_test

import (
	"context"
	"encoding/json"
	"math/big"
	"strconv"
	"testing"
	"time"

	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/spf13/cast"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting/types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-common/pkg/services/servicetest"
	"github.com/smartcontractkit/chainlink-common/pkg/sqlutil"
	"github.com/smartcontractkit/chainlink/v2/core/logger"
	"github.com/smartcontractkit/chainlink/v2/core/services/job"
	"github.com/smartcontractkit/chainlink/v2/core/services/job/mocks"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocr2/plugins/median/config"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocrcommon"
	"github.com/smartcontractkit/chainlink/v2/core/services/pipeline"
	pipelinemocks "github.com/smartcontractkit/chainlink/v2/core/services/pipeline/mocks"
)

var (
	mockValue          = "100000000"
	jsonParseTaskValue = "1234"
)

func Test_InMemoryDataSource(t *testing.T) {
	runner := pipelinemocks.NewRunner(t)
	runner.On("ExecuteRun", mock.Anything, mock.AnythingOfType("pipeline.Spec"), mock.Anything, mock.Anything).
		Return(&pipeline.Run{}, pipeline.TaskRunResults{
			{
				Result: pipeline.Result{
					Value: mockValue,
					Error: nil,
				},
				Task: &pipeline.HTTPTask{},
			},
		}, nil)

	ds := ocrcommon.NewInMemoryDataSource(runner, job.Job{}, pipeline.Spec{}, logger.TestLogger(t))
	val, err := ds.Observe(t.Context(), types.ReportTimestamp{})
	require.NoError(t, err)
	assert.Equal(t, mockValue, val.String()) // returns expected value after pipeline run
}

// Test_InMemoryDataSource_SetsInMemorySpec verifies that synthetic data sources
// mark their spec InMemory so the pipeline runner excludes their bridge tasks from
// the persisted bridge response cache.
func Test_InMemoryDataSource_SetsInMemorySpec(t *testing.T) {
	t.Parallel()

	runner := pipelinemocks.NewRunner(t)
	var gotSpec pipeline.Spec
	runner.On("ExecuteRun",
		mock.MatchedBy(func(context.Context) bool { return true }),
		mock.AnythingOfType("pipeline.Spec"),
		mock.IsType(pipeline.Vars{})).
		Run(func(args mock.Arguments) {
			gotSpec = args.Get(1).(pipeline.Spec)
		}).
		Return(&pipeline.Run{}, pipeline.TaskRunResults{
			{
				Result: pipeline.Result{
					Value: mockValue,
					Error: nil,
				},
				Task: &pipeline.HTTPTask{},
			},
		}, nil)

	ds := ocrcommon.NewInMemoryDataSource(runner, job.Job{}, pipeline.Spec{ID: 42}, logger.TestLogger(t))
	_, err := ds.Observe(t.Context(), types.ReportTimestamp{})
	require.NoError(t, err)

	assert.True(t, gotSpec.InMemory)
	assert.Equal(t, int32(42), gotSpec.ID)
}

func Test_CachedInMemoryDataSourceErrHandling(t *testing.T) {
	if testing.Short() {
		t.Skip("too slow for testing.Short")
	}

	changeResultValue := func(runner *pipelinemocks.Runner, value string, returnErr, once bool) {
		result := pipeline.Result{
			Value: value,
			Error: nil,
		}
		if returnErr {
			result.Error = assert.AnError
		}

		call := runner.On("ExecuteRun", mock.Anything, mock.AnythingOfType("pipeline.Spec"), mock.Anything, mock.Anything).
			Return(&pipeline.Run{}, pipeline.TaskRunResults{
				{
					Result: result,
					Task:   &pipeline.HTTPTask{},
				},
			}, nil)
		// last mock can't be Once or test will panic because there are logs after it finished
		if once {
			call.Once()
		}
	}
	t.Run("test normal cache updater fail recovery", func(t *testing.T) {
		runner := pipelinemocks.NewRunner(t)
		ds := ocrcommon.NewInMemoryDataSource(runner, job.Job{}, pipeline.Spec{}, logger.TestLogger(t))
		mockKVStore := mocks.KVStore{}
		mockKVStore.On("Store", mock.Anything, mock.Anything, mock.Anything).Return(nil)
		mockKVStore.On("Get", mock.Anything, mock.Anything).Return(nil, nil)

		mockVal := int64(1)
		// Must register before servicetest.Run: updater() calls updateCache() immediately on Start(),
		// before the ticker fires, so the expectation must exist when the goroutine is created.
		changeResultValue(runner, strconv.FormatInt(mockVal, 10), false, true)

		dsCache, err := ocrcommon.NewInMemoryDataSourceCache(ds, &mockKVStore, &config.JuelsPerFeeCoinCache{UpdateInterval: sqlutil.Interval(time.Second * 2)})
		require.NoError(t, err)
		servicetest.Run(t, dsCache)

		// Test if Observe notices that cache updater failed and can refresh the cache on its own
		// 1. Initial value already registered above; wait for the first cache update to land
		var val *big.Int
		require.Eventually(t, func() bool {
			var valErr error
			val, valErr = dsCache.Observe(t.Context(), types.ReportTimestamp{})
			return valErr == nil && val.Int64() == mockVal
		}, time.Second*2, time.Millisecond*100)

		// 2. Set values again, but make it error in updater
		changeResultValue(runner, strconv.FormatInt(mockVal+1, 10), true, true)
		time.Sleep(time.Second*2 + time.Millisecond*100)
		// 3. Set value in between updates and call Observe (shouldn't flake because of huge wait time)
		changeResultValue(runner, strconv.FormatInt(mockVal+2, 10), false, false)
		val, err = dsCache.Observe(t.Context(), types.ReportTimestamp{})
		require.NoError(t, err)
		assert.Equal(t, mockVal+2, val.Int64())
	})

	t.Run("test total updater fail with persisted value recovery", func(t *testing.T) {
		runner := pipelinemocks.NewRunner(t)
		ds := ocrcommon.NewInMemoryDataSource(runner, job.Job{}, pipeline.Spec{}, logger.TestLogger(t))

		mockKVStore := mocks.KVStore{}
		persistedVal := sqlutil.NewI(1337)

		result, err := json.Marshal(&ocrcommon.ResultTimePair{Result: *persistedVal, Time: time.Now()})
		require.NoError(t, err)
		mockKVStore.On("Get", mock.Anything, mock.Anything).Return(result, nil)

		// set updater to a long time so that it doesn't log errors after the test is done
		dsCache, err := ocrcommon.NewInMemoryDataSourceCache(ds, &mockKVStore, &config.JuelsPerFeeCoinCache{UpdateInterval: sqlutil.Interval(time.Hour * 100)})
		require.NoError(t, err)
		changeResultValue(runner, "-1", true, false)
		servicetest.Run(t, dsCache)

		time.Sleep(time.Millisecond * 100)
		val, err := dsCache.Observe(t.Context(), types.ReportTimestamp{})
		require.NoError(t, err)
		assert.Equal(t, persistedVal.String(), val.String())
	})

	t.Run("test total updater fail with no persisted value ", func(t *testing.T) {
		runner := pipelinemocks.NewRunner(t)
		ds := ocrcommon.NewInMemoryDataSource(runner, job.Job{}, pipeline.Spec{}, logger.TestLogger(t))

		mockKVStore := mocks.KVStore{}
		mockKVStore.On("Get", mock.Anything, mock.Anything).Return(nil, assert.AnError)

		// set updater to a long time so that it doesn't log errors after the test is done
		dsCache, err := ocrcommon.NewInMemoryDataSourceCache(ds, &mockKVStore, &config.JuelsPerFeeCoinCache{UpdateInterval: sqlutil.Interval(time.Hour * 100)})
		require.NoError(t, err)
		changeResultValue(runner, "-1", true, false)
		servicetest.Run(t, dsCache)

		time.Sleep(time.Millisecond * 100)
		_, err = dsCache.Observe(t.Context(), types.ReportTimestamp{})
		require.Error(t, err)
	})
}

func Test_InMemoryDataSourceWithProm(t *testing.T) {
	runner := pipelinemocks.NewRunner(t)

	jsonParseTask := pipeline.JSONParseTask{
		BaseTask: pipeline.BaseTask{},
	}
	bridgeTask := pipeline.BridgeTask{
		BaseTask: pipeline.BaseTask{},
	}

	bridgeTask.BaseTask = pipeline.NewBaseTask(1, "ds1", []pipeline.TaskDependency{{
		PropagateResult: true,
		InputTask:       nil,
	}}, []pipeline.Task{&jsonParseTask}, 1)

	jsonParseTask.BaseTask = pipeline.NewBaseTask(2, "ds1_parse", []pipeline.TaskDependency{{
		PropagateResult: false,
		InputTask:       &bridgeTask,
	}}, []pipeline.Task{}, 2)

	runner.On("ExecuteRun", mock.Anything, mock.AnythingOfType("pipeline.Spec"), mock.Anything, mock.Anything).
		Return(&pipeline.Run{}, pipeline.TaskRunResults([]pipeline.TaskRunResult{
			{
				Task:   &bridgeTask,
				Result: pipeline.Result{},
			},
			{
				Result: pipeline.Result{Value: jsonParseTaskValue},
				Task:   &jsonParseTask,
			},
		}), nil)

	ds := ocrcommon.NewInMemoryDataSource(
		runner,
		job.Job{
			Type: "offchainreporting",
		},
		pipeline.Spec{},
		logger.TestLogger(t),
	)
	val, err := ds.Observe(t.Context(), types.ReportTimestamp{})
	require.NoError(t, err)

	assert.JSONEq(t, jsonParseTaskValue, val.String()) // returns expected value after pipeline run
	assert.InEpsilon(t, cast.ToFloat64(jsonParseTaskValue), promtestutil.ToFloat64(ocrcommon.PromOcrMedianValues), 1e-9)
	assert.InEpsilon(t, cast.ToFloat64(jsonParseTaskValue), promtestutil.ToFloat64(ocrcommon.PromBridgeJSONParseValues), 1e-9)
}

type mockSaver struct {
	r *pipeline.Run
}

func (ms *mockSaver) Save(r *pipeline.Run) {
	ms.r = r
}

func Test_NewDataSourceV2(t *testing.T) {
	runner := pipelinemocks.NewRunner(t)
	ms := &mockSaver{}
	runner.On("ExecuteRun", mock.Anything, mock.AnythingOfType("pipeline.Spec"), mock.Anything, mock.Anything).
		Return(&pipeline.Run{}, pipeline.TaskRunResults{
			{
				Result: pipeline.Result{
					Value: mockValue,
					Error: nil,
				},
				Task: &pipeline.HTTPTask{},
			},
		}, nil)

	ds := ocrcommon.NewDataSourceV2(runner, job.Job{}, pipeline.Spec{}, logger.TestLogger(t), ms, nil)
	val, err := ds.Observe(t.Context(), types.ReportTimestamp{})
	require.NoError(t, err)
	assert.Equal(t, mockValue, val.String()) // returns expected value after pipeline run
	assert.Equal(t, &pipeline.Run{}, ms.r)   // expected data properly passed to channel
}

func Test_NewDataSourceV1(t *testing.T) {
	runner := pipelinemocks.NewRunner(t)
	ms := &mockSaver{}
	runner.On("ExecuteRun", mock.Anything, mock.AnythingOfType("pipeline.Spec"), mock.Anything, mock.Anything).
		Return(&pipeline.Run{}, pipeline.TaskRunResults{
			{
				Result: pipeline.Result{
					Value: mockValue,
					Error: nil,
				},
				Task: &pipeline.HTTPTask{},
			},
		}, nil)

	ds := ocrcommon.NewDataSourceV1(runner, job.Job{}, pipeline.Spec{}, logger.TestLogger(t), ms, nil)
	val, err := ds.Observe(t.Context(), ocrtypes.ReportTimestamp{})
	require.NoError(t, err)
	assert.Equal(t, mockValue, new(big.Int).Set(val).String()) // returns expected value after pipeline run
	assert.Equal(t, &pipeline.Run{}, ms.r)                     // expected data properly passed to channel
}
