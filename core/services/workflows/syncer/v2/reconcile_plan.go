package v2

import (
	"cmp"
	"encoding/hex"
	"fmt"
	"slices"

	wftypes "github.com/smartcontractkit/chainlink/v2/core/services/workflows/types"
)

type actionKind int

// The order is the dispatch order: engines are released before new ones are started.
const (
	actionDelete actionKind = iota
	actionPause
	actionActivate
)

func (k actionKind) eventName() WorkflowRegistryEventName {
	switch k {
	case actionDelete:
		return WorkflowDeleted
	case actionPause:
		return WorkflowPaused
	default:
		return WorkflowActivated
	}
}

// attemptKey identifies what an action is trying to achieve. A retry is only a
// retry of the same attemptKey; a different key starts from a clean slate.
type attemptKey struct {
	kind   actionKind
	id     string
	status uint8
}

type action struct {
	key   attemptKey
	event Event
}

type planInput struct {
	Source string
	Head   Head
	// Registry is everything the source listed; Desired is Registry after the shard filter.
	Registry []WorkflowMetadataView
	Desired  []WorkflowMetadataView
	// Engines is every running engine, whichever source started it.
	Engines []ServiceWithMetadata
	// PrevActive holds the workflow IDs the source listed as active on the previous tick.
	PrevActive map[string]struct{}
}

// plan diffs desired state against running engines for a single source. It is
// pure and level-triggered: it returns everything that still has to happen,
// regardless of earlier attempts. Retry and backoff are the retryTracker's concern.
//
// A source may only stop engines it started: an engine matching only by a reused
// WorkflowID belongs to another source and is reconciled there.
func plan(in planInput) ([]*action, error) {
	engines := make(map[wftypes.WorkflowID]ServiceWithMetadata, len(in.Engines))
	for _, e := range in.Engines {
		engines[e.WorkflowID] = e
	}
	active, paused := registryStatuses(in.Registry)

	var actions []*action
	keep := make(map[string]struct{}, len(in.Desired))

	for _, m := range in.Desired {
		id := m.WorkflowID.Hex()
		engine, running := engines[m.WorkflowID]
		owned := running && engine.Source == in.Source

		switch m.Status {
		case WorkflowStatusActive:
			if !running {
				// An activation and a registration are indistinguishable without persisted state.
				a := newAction(actionActivate, m, in)
				if _, wasActive := in.PrevActive[id]; wasActive {
					a.event.Cause = CauseReassigned
				}
				actions = append(actions, a)
				keep[id] = struct{}{}
				break
			}
			if owned {
				drifted, err := reconcileKeyDrifted(engine, m)
				if err != nil {
					return nil, err
				}
				if drifted {
					// Not kept: the stale engine is deleted, and the next tick starts the new record.
					break
				}
			}
			keep[id] = struct{}{}
		case WorkflowStatusPaused:
			if owned {
				actions = append(actions, newAction(actionPause, m, in))
				keep[id] = struct{}{}
			}
		default:
			return nil, fmt.Errorf("invariant violation: unable to determine difference from workflow metadata (status=%d)", m.Status)
		}
	}

	for _, e := range in.Engines {
		if e.Source != in.Source {
			continue
		}
		id := e.WorkflowID.Hex()
		if _, ok := keep[id]; ok {
			continue
		}
		actions = append(actions, newDeleteAction(e.WorkflowID, in, deleteCause(id, active, paused)))
	}

	slices.SortFunc(actions, func(a, b *action) int {
		return cmp.Or(cmp.Compare(a.key.kind, b.key.kind), cmp.Compare(a.key.id, b.key.id))
	})
	return actions, nil
}

func newAction(kind actionKind, m WorkflowMetadataView, in planInput) *action {
	id := m.WorkflowID.Hex()
	info := fmt.Sprintf("[ID: %s, Name: %s, Owner: %s, Source: %s]", id, m.WorkflowName, hex.EncodeToString(m.Owner), in.Source)
	ev := Event{Name: kind.eventName(), Head: in.Head, Info: info}
	switch kind {
	case actionPause:
		ev.Data = WorkflowPausedEvent{
			WorkflowID:    m.WorkflowID,
			WorkflowOwner: m.Owner,
			CreatedAt:     m.CreatedAt,
			Status:        m.Status,
			WorkflowName:  m.WorkflowName,
			WorkflowTag:   m.Tag,
			Source:        m.Source,
		}
	default:
		ev.Data = WorkflowActivatedEvent{
			WorkflowID:    m.WorkflowID,
			WorkflowOwner: m.Owner,
			CreatedAt:     m.CreatedAt,
			Status:        m.Status,
			WorkflowName:  m.WorkflowName,
			WorkflowTag:   m.Tag,
			BinaryURL:     m.BinaryURL,
			ConfigURL:     m.ConfigURL,
			Attributes:    m.Attributes,
			Source:        m.Source,
		}
	}
	return &action{key: attemptKey{kind: kind, id: id, status: m.Status}, event: ev}
}

func newDeleteAction(wfID wftypes.WorkflowID, in planInput, cause EventCause) *action {
	id := wfID.Hex()
	return &action{
		key: attemptKey{kind: actionDelete, id: id},
		event: Event{
			Name:  WorkflowDeleted,
			Data:  WorkflowDeletedEvent{WorkflowID: wfID, Source: in.Source},
			Head:  in.Head,
			Info:  fmt.Sprintf("[ID: %s, Source: %s]", id, in.Source),
			Cause: cause,
		},
	}
}

// deleteCause tells a deletion caused by a registry change apart from one caused by a
// shard move, using the registry listing from before the shard filter.
func deleteCause(id string, active, paused map[string]struct{}) EventCause {
	if _, ok := active[id]; ok {
		return CauseReassigned
	}
	if _, ok := paused[id]; ok {
		return CauseUserPause
	}
	return CauseUserChange
}

func reconcileKeyDrifted(engine ServiceWithMetadata, m WorkflowMetadataView) (bool, error) {
	if engine.ReconcileKey == "" {
		return false, nil
	}
	want, err := ReconcileKey(m.Owner, m.WorkflowName)
	if err != nil {
		return false, fmt.Errorf("failed to compute reconcile key: %w", err)
	}
	return engine.ReconcileKey != want, nil
}

func registryStatuses(views []WorkflowMetadataView) (active, paused map[string]struct{}) {
	active = make(map[string]struct{}, len(views))
	paused = make(map[string]struct{})
	for _, v := range views {
		switch v.Status {
		case WorkflowStatusActive:
			active[v.WorkflowID.Hex()] = struct{}{}
		case WorkflowStatusPaused:
			paused[v.WorkflowID.Hex()] = struct{}{}
		}
	}
	return active, paused
}
