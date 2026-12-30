package pipeline

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestInitializePipeline_InMemorySpecDisablesBridgeCache verifies that the runner
// propagates Spec.InMemory to the bridge task so synthetic (juels/gas) pipelines
// never touch the persisted bridge response cache.
func TestInitializePipeline_InMemorySpecDisablesBridgeCache(t *testing.T) {
	t.Parallel()

	r := &runner{}
	p, err := r.InitializePipeline(Spec{
		ID:           42,
		InMemory:     true,
		DotDagSource: `ds1 [type=bridge name="testbridge"];`,
	})
	require.NoError(t, err)

	bt := findBridgeTask(t, p)
	require.True(t, bt.cacheDisabled)
	require.Equal(t, int32(42), bt.specID)
}

// TestInitializePipeline_PersistedSpecKeepsBridgeCache is a regression guard: a
// normal (persisted) spec must still use the bridge response cache.
func TestInitializePipeline_PersistedSpecKeepsBridgeCache(t *testing.T) {
	t.Parallel()

	r := &runner{}
	p, err := r.InitializePipeline(Spec{
		ID:           7,
		DotDagSource: `ds1 [type=bridge name="testbridge"];`,
	})
	require.NoError(t, err)

	bt := findBridgeTask(t, p)
	require.False(t, bt.cacheDisabled)
	require.Equal(t, int32(7), bt.specID)
}

func findBridgeTask(t *testing.T, p *Pipeline) *BridgeTask {
	t.Helper()

	for _, task := range p.Tasks {
		if bt, ok := task.(*BridgeTask); ok {
			return bt
		}
	}
	require.FailNow(t, "no bridge task found in pipeline")
	return nil
}
