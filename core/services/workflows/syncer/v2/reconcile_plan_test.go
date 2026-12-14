package v2

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/types"
)

func Test_plan(t *testing.T) {
	t.Parallel()
	const src = "src"
	id := func(b byte) types.WorkflowID { return types.WorkflowID([32]byte{b}) }
	engine := func(b byte, source string) ServiceWithMetadata {
		return ServiceWithMetadata{WorkflowID: id(b), Source: source, Service: &mockService{}}
	}
	view := func(b byte, status uint8) WorkflowMetadataView {
		return WorkflowMetadataView{WorkflowID: id(b), Status: status, WorkflowName: "wf"}
	}
	run := func(in planInput) []*action {
		in.Source = src
		if in.Registry == nil {
			in.Registry = in.Desired
		}
		actions, err := plan(in)
		require.NoError(t, err)
		return actions
	}

	t.Run("orders deletes before pauses before activations", func(t *testing.T) {
		t.Parallel()
		actions := run(planInput{
			Desired: []WorkflowMetadataView{view(1, WorkflowStatusActive), view(2, WorkflowStatusPaused)},
			Engines: []ServiceWithMetadata{engine(2, src), engine(3, src)},
		})
		require.Len(t, actions, 3)
		require.Equal(t, []actionKind{actionDelete, actionPause, actionActivate},
			[]actionKind{actions[0].key.kind, actions[1].key.kind, actions[2].key.kind})
		require.Equal(t, id(3).Hex(), actions[0].key.id)
	})

	t.Run("is deterministic within a kind", func(t *testing.T) {
		t.Parallel()
		in := planInput{Engines: []ServiceWithMetadata{engine(5, src), engine(2, src), engine(9, src), engine(1, src)}}
		first := run(in)
		for range 20 {
			require.Equal(t, first, run(in))
		}
	})

	t.Run("a delete is a user change unless the shard filter dropped a listed workflow", func(t *testing.T) {
		t.Parallel()
		actions := run(planInput{
			Registry: []WorkflowMetadataView{view(1, WorkflowStatusActive), view(2, WorkflowStatusPaused)},
			Desired:  nil,
			Engines:  []ServiceWithMetadata{engine(1, src), engine(2, src), engine(3, src)},
		})
		cause := map[string]EventCause{}
		for _, a := range actions {
			cause[a.key.id] = a.event.Cause
		}
		require.Equal(t, CauseReassigned, cause[id(1).Hex()])
		require.Equal(t, CauseUserPause, cause[id(2).Hex()])
		require.Equal(t, CauseUserChange, cause[id(3).Hex()])
	})

	t.Run("an activation of a workflow listed as active last tick is a reassignment", func(t *testing.T) {
		t.Parallel()
		d := []WorkflowMetadataView{view(1, WorkflowStatusActive), view(2, WorkflowStatusActive)}
		actions := run(planInput{
			Desired:    d,
			PrevActive: map[string]struct{}{id(1).Hex(): {}},
		})
		require.Len(t, actions, 2)
		require.Equal(t, CauseReassigned, actions[0].event.Cause)
		require.Equal(t, CauseUserChange, actions[1].event.Cause)
	})

	t.Run("an engine from another source is never touched", func(t *testing.T) {
		t.Parallel()
		actions := run(planInput{
			Desired: []WorkflowMetadataView{view(1, WorkflowStatusPaused)},
			Engines: []ServiceWithMetadata{engine(1, "other"), engine(2, "other")},
		})
		require.Empty(t, actions)
	})

	t.Run("rejects an unknown status", func(t *testing.T) {
		t.Parallel()
		_, err := plan(planInput{Source: src, Desired: []WorkflowMetadataView{view(1, 9)}})
		require.ErrorContains(t, err, "invariant violation")
	})
}
