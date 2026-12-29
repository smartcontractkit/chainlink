package v2

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/types"
)

func planTestID(b byte) types.WorkflowID { return types.WorkflowID([32]byte{b}) }

func planTestView(b byte, status uint8) WorkflowMetadataView {
	return WorkflowMetadataView{WorkflowID: planTestID(b), Status: status, WorkflowName: "wf"}
}

func planTestEngine(b byte, source string) ServiceWithMetadata {
	return ServiceWithMetadata{WorkflowID: planTestID(b), Source: source, Service: &mockService{}}
}

func planTestSource(name string, desired ...WorkflowMetadataView) sourceView {
	return sourceView{Name: name, Identifier: name, Healthy: true, Registry: desired, Desired: desired}
}

func Test_plan(t *testing.T) {
	t.Parallel()
	const src = "src"

	t.Run("orders deletes before pauses before activations", func(t *testing.T) {
		t.Parallel()
		res := plan(planInput{
			Sources: []sourceView{planTestSource(src, planTestView(1, WorkflowStatusActive), planTestView(2, WorkflowStatusPaused))},
			Engines: []ServiceWithMetadata{planTestEngine(2, src), planTestEngine(3, src)},
		})
		require.Empty(t, res.Failed)
		require.Len(t, res.Actions, 3)
		require.Equal(t, []actionKind{actionDelete, actionPause, actionActivate},
			[]actionKind{res.Actions[0].key.kind, res.Actions[1].key.kind, res.Actions[2].key.kind})
		require.Equal(t, planTestID(3).Hex(), res.Actions[0].key.id)
	})

	t.Run("orders deletes before activations across sources", func(t *testing.T) {
		t.Parallel()
		res := plan(planInput{
			Sources: []sourceView{
				planTestSource("a", planTestView(1, WorkflowStatusActive)),
				planTestSource("b"),
			},
			Engines: []ServiceWithMetadata{planTestEngine(2, "b")},
		})
		require.Len(t, res.Actions, 2)
		require.Equal(t, actionDelete, res.Actions[0].key.kind)
		require.Equal(t, "b", res.Actions[0].source)
		require.Equal(t, actionActivate, res.Actions[1].key.kind)
		require.Equal(t, "a", res.Actions[1].source)
	})

	t.Run("is deterministic within a kind", func(t *testing.T) {
		t.Parallel()
		in := planInput{
			Sources: []sourceView{planTestSource(src)},
			Engines: []ServiceWithMetadata{planTestEngine(5, src), planTestEngine(2, src), planTestEngine(9, src), planTestEngine(1, src)},
		}
		first := plan(in).Actions
		for range 20 {
			require.Equal(t, first, plan(in).Actions)
		}
	})

	t.Run("a delete is a user change unless the shard filter dropped a listed workflow", func(t *testing.T) {
		t.Parallel()
		s := planTestSource(src)
		s.Registry = []WorkflowMetadataView{planTestView(1, WorkflowStatusActive), planTestView(2, WorkflowStatusPaused)}
		res := plan(planInput{
			Sources: []sourceView{s},
			Engines: []ServiceWithMetadata{planTestEngine(1, src), planTestEngine(2, src), planTestEngine(3, src)},
		})
		cause := map[string]EventCause{}
		for _, a := range res.Actions {
			cause[a.key.id] = a.event.Cause
		}
		require.Equal(t, CauseReassigned, cause[planTestID(1).Hex()])
		require.Equal(t, CauseUserPause, cause[planTestID(2).Hex()])
		require.Equal(t, CauseUserChange, cause[planTestID(3).Hex()])
	})

	t.Run("an activation of a workflow listed as active last tick is a reassignment", func(t *testing.T) {
		t.Parallel()
		res := plan(planInput{
			Sources:    []sourceView{planTestSource(src, planTestView(1, WorkflowStatusActive), planTestView(2, WorkflowStatusActive))},
			PrevActive: map[string]map[string]struct{}{src: {planTestID(1).Hex(): {}}},
		})
		require.Len(t, res.Actions, 2)
		require.Equal(t, CauseReassigned, res.Actions[0].event.Cause)
		require.Equal(t, CauseUserChange, res.Actions[1].event.Cause)
	})

	t.Run("an engine from another source is never touched", func(t *testing.T) {
		t.Parallel()
		res := plan(planInput{
			Sources: []sourceView{planTestSource(src, planTestView(1, WorkflowStatusPaused))},
			Engines: []ServiceWithMetadata{planTestEngine(1, "other"), planTestEngine(2, "other")},
		})
		require.Empty(t, res.Actions)
	})

	t.Run("an unhealthy source plans nothing and keeps its engines", func(t *testing.T) {
		t.Parallel()
		down := sourceView{Name: "down", Identifier: "down"}
		res := plan(planInput{
			Sources: []sourceView{down, planTestSource("up")},
			Engines: []ServiceWithMetadata{planTestEngine(1, "down"), planTestEngine(2, "up")},
		})
		require.Len(t, res.Actions, 1)
		require.Equal(t, "up", res.Actions[0].source)
		require.Contains(t, res.Planned, "up")
		require.NotContains(t, res.Planned, "down")
	})

	t.Run("a source that fails to plan does not stop the others", func(t *testing.T) {
		t.Parallel()
		res := plan(planInput{
			Sources: []sourceView{
				planTestSource("bad", planTestView(1, 9)),
				planTestSource("good", planTestView(2, WorkflowStatusActive)),
			},
		})
		require.ErrorContains(t, res.Failed["bad"], "invariant violation")
		require.Len(t, res.Actions, 1)
		require.Equal(t, "good", res.Actions[0].source)
		require.NotContains(t, res.Planned, "bad")
	})
}

func Test_plan_orphans(t *testing.T) {
	t.Parallel()
	live, orphan, attributed := planTestID(1), planTestID(2), planTestID(3)

	orphanActions := func(in planInput) []*action {
		var out []*action
		for _, a := range plan(in).Actions {
			if a.source == orphanSource {
				out = append(out, a)
			}
		}
		return out
	}
	ids := func(actions []*action) []string {
		var out []string
		for _, a := range actions {
			out = append(out, a.key.id)
		}
		return out
	}

	t.Run("engine-less specs absent from every source are released, the live one is kept", func(t *testing.T) {
		t.Parallel()
		got := orphanActions(planInput{
			Sources:   []sourceView{planTestSource("a", planTestView(1, WorkflowStatusActive))},
			Engines:   []ServiceWithMetadata{planTestEngine(1, "a")},
			Persisted: []types.WorkflowID{live, orphan, attributed},
		})
		require.ElementsMatch(t, []string{orphan.Hex(), attributed.Hex()}, ids(got))
		for _, a := range got {
			require.Equal(t, actionDelete, a.key.kind)
			require.Equal(t, CauseUserChange, a.event.Cause)
		}
	})

	t.Run("a spec listed by any source is retained", func(t *testing.T) {
		t.Parallel()
		got := orphanActions(planInput{
			Sources: []sourceView{
				planTestSource("a"),
				planTestSource("b", planTestView(2, WorkflowStatusActive)),
			},
			Engines:   []ServiceWithMetadata{planTestEngine(2, "b")},
			Persisted: []types.WorkflowID{orphan},
		})
		require.Empty(t, got)
	})

	t.Run("a spec an engine still owns is left to engine reconciliation", func(t *testing.T) {
		t.Parallel()
		got := orphanActions(planInput{
			Sources:   []sourceView{planTestSource("a")},
			Engines:   []ServiceWithMetadata{planTestEngine(2, "a")},
			Persisted: []types.WorkflowID{orphan},
		})
		require.Empty(t, got)
	})

	t.Run("a spec the shard filter dropped is a reassignment, not a user change", func(t *testing.T) {
		t.Parallel()
		s := planTestSource("a")
		s.Registry = []WorkflowMetadataView{planTestView(2, WorkflowStatusActive)}
		got := orphanActions(planInput{Sources: []sourceView{s}, Persisted: []types.WorkflowID{orphan}})
		require.Len(t, got, 1)
		require.Equal(t, CauseReassigned, got[0].event.Cause)
	})

	t.Run("nothing is released while any source is unhealthy", func(t *testing.T) {
		t.Parallel()
		res := plan(planInput{
			Sources:   []sourceView{planTestSource("a"), {Name: "down", Identifier: "down"}},
			Persisted: []types.WorkflowID{orphan},
		})
		require.Empty(t, res.Actions)
		require.NotContains(t, res.Planned, orphanSource)
	})

	t.Run("nothing is released when specs could not be listed", func(t *testing.T) {
		t.Parallel()
		res := plan(planInput{Sources: []sourceView{planTestSource("a")}})
		require.Empty(t, res.Actions)
		require.NotContains(t, res.Planned, orphanSource)
	})

	t.Run("a source that fails to plan does not block the orphan sweep", func(t *testing.T) {
		t.Parallel()
		res := plan(planInput{
			Sources:   []sourceView{planTestSource("bad", planTestView(1, 9))},
			Persisted: []types.WorkflowID{orphan},
		})
		require.Len(t, res.Actions, 1)
		require.Equal(t, orphanSource, res.Actions[0].source)
	})

	t.Run("an empty but known spec list plans orphan reconciliation with nothing to do", func(t *testing.T) {
		t.Parallel()
		res := plan(planInput{Sources: []sourceView{planTestSource("a")}, Persisted: []types.WorkflowID{}})
		require.Empty(t, res.Actions)
		require.Contains(t, res.Planned, orphanSource)
	})

	t.Run("duplicate persisted rows release once", func(t *testing.T) {
		t.Parallel()
		got := orphanActions(planInput{
			Sources:   []sourceView{planTestSource("a")},
			Persisted: []types.WorkflowID{orphan, orphan},
		})
		require.Len(t, got, 1)
	})
}
