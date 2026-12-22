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

// orphanSource attributes the deletes of persisted specs that no source lists.
const orphanSource = "orphans"

type action struct {
	source     string // source identifier, the retry tracker's key
	sourceName string
	key        attemptKey
	event      Event
}

type sourceView struct {
	Name       string
	Identifier string
	Head       Head
	// Healthy is false when the source failed to fetch or shard-filter this tick.
	Healthy bool
	// Registry is everything the source listed; Desired is Registry after the shard filter.
	Registry []WorkflowMetadataView
	Desired  []WorkflowMetadataView
}

type planInput struct {
	Sources []sourceView
	// Engines is every running engine, whichever source started it.
	Engines []ServiceWithMetadata
	// Persisted holds the workflow IDs of the persisted specs. Nil means the specs could not
	// be listed, which skips orphan reconciliation.
	Persisted []wftypes.WorkflowID
	// PrevActive holds, per source, the workflow IDs listed as active on the previous tick.
	PrevActive map[string]map[string]struct{}
}

type planResult struct {
	Actions []*action
	// Planned is the set of sources (and orphanSource) whose actions are complete this tick,
	// i.e. whose absence of an action means nothing is wanted.
	Planned map[string]struct{}
	Failed  map[string]error
}

// plan diffs desired state against running engines for every source and returns all
// actions for the tick, ordered delete, pause, activate. It is pure and level-triggered:
// it returns everything that still has to happen, regardless of earlier attempts. Retry
// and backoff are the retryTracker's concern.
//
// An unhealthy source plans nothing, so none of its engines are touched. Persisted specs
// are only reconciled when every source is healthy, because a spec is live if any source
// lists it.
func plan(in planInput) planResult {
	engines := make(map[wftypes.WorkflowID]ServiceWithMetadata, len(in.Engines))
	for _, e := range in.Engines {
		engines[e.WorkflowID] = e
	}

	res := planResult{Planned: make(map[string]struct{}), Failed: make(map[string]error)}
	healthy := len(in.Sources) > 0
	for _, s := range in.Sources {
		if !s.Healthy {
			healthy = false
			continue
		}
		actions, err := planSource(s, engines, in.Engines, in.PrevActive[s.Identifier])
		if err != nil {
			res.Failed[s.Identifier] = err
			continue
		}
		res.Planned[s.Identifier] = struct{}{}
		res.Actions = append(res.Actions, actions...)
	}

	if healthy && in.Persisted != nil {
		res.Planned[orphanSource] = struct{}{}
		res.Actions = append(res.Actions, planOrphans(in.Sources, engines, in.Persisted)...)
	}

	slices.SortFunc(res.Actions, func(a, b *action) int {
		return cmp.Or(cmp.Compare(a.key.kind, b.key.kind), cmp.Compare(a.source, b.source), cmp.Compare(a.key.id, b.key.id))
	})
	return res
}

// planSource plans a single source. A source may only stop engines it started: an engine
// matching only by a reused WorkflowID belongs to another source and is reconciled there.
func planSource(
	s sourceView,
	engines map[wftypes.WorkflowID]ServiceWithMetadata,
	all []ServiceWithMetadata,
	prevActive map[string]struct{},
) ([]*action, error) {
	active, paused := registryStatuses(s.Registry)

	var actions []*action
	keep := make(map[string]struct{}, len(s.Desired))

	for _, m := range s.Desired {
		id := m.WorkflowID.Hex()
		engine, running := engines[m.WorkflowID]
		owned := running && engine.Source == s.Identifier

		switch m.Status {
		case WorkflowStatusActive:
			if !running {
				// An activation and a registration are indistinguishable without persisted state.
				a := newAction(actionActivate, m, s)
				if _, wasActive := prevActive[id]; wasActive {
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
				actions = append(actions, newAction(actionPause, m, s))
				keep[id] = struct{}{}
			}
		default:
			return nil, fmt.Errorf("invariant violation: unable to determine difference from workflow metadata (status=%d)", m.Status)
		}
	}

	for _, e := range all {
		if e.Source != s.Identifier {
			continue
		}
		id := e.WorkflowID.Hex()
		if _, ok := keep[id]; ok {
			continue
		}
		actions = append(actions, newDeleteAction(e.WorkflowID, s, deleteCause(id, active, paused)))
	}
	return actions, nil
}

// planOrphans releases persisted specs that no source lists and no engine owns. This
// catches workflows deleted while the node was down: with no engine there is nothing for
// planSource to delete. A spec a source still lists before the shard filter was moved to
// another shard, not deleted.
func planOrphans(sources []sourceView, engines map[wftypes.WorkflowID]ServiceWithMetadata, persisted []wftypes.WorkflowID) []*action {
	live := make(map[string]struct{})
	listed := make(map[string]struct{})
	for _, s := range sources {
		for _, m := range s.Desired {
			live[m.WorkflowID.Hex()] = struct{}{}
		}
		for _, m := range s.Registry {
			listed[m.WorkflowID.Hex()] = struct{}{}
		}
	}

	var actions []*action
	seen := make(map[string]struct{}, len(persisted))
	for _, wfID := range persisted {
		id := wfID.Hex()
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		if _, ok := live[id]; ok {
			continue
		}
		if _, running := engines[wfID]; running {
			continue // engine reconciliation deletes it, with the drain machinery
		}
		cause := CauseUserChange
		if _, ok := listed[id]; ok {
			cause = CauseReassigned
		}
		actions = append(actions, &action{
			source:     orphanSource,
			sourceName: orphanSource,
			key:        attemptKey{kind: actionDelete, id: id},
			event: Event{
				Name:  WorkflowDeleted,
				Data:  WorkflowDeletedEvent{WorkflowID: wfID},
				Cause: cause,
			},
		})
	}
	return actions
}

func newAction(kind actionKind, m WorkflowMetadataView, s sourceView) *action {
	id := m.WorkflowID.Hex()
	info := fmt.Sprintf("[ID: %s, Name: %s, Owner: %s, Source: %s]", id, m.WorkflowName, hex.EncodeToString(m.Owner), s.Identifier)
	ev := Event{Name: kind.eventName(), Head: s.Head, Info: info}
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
	return &action{source: s.Identifier, sourceName: s.Name, key: attemptKey{kind: kind, id: id, status: m.Status}, event: ev}
}

func newDeleteAction(wfID wftypes.WorkflowID, s sourceView, cause EventCause) *action {
	id := wfID.Hex()
	return &action{
		source:     s.Identifier,
		sourceName: s.Name,
		key:        attemptKey{kind: actionDelete, id: id},
		event: Event{
			Name:  WorkflowDeleted,
			Data:  WorkflowDeletedEvent{WorkflowID: wfID, Source: s.Identifier},
			Head:  s.Head,
			Info:  fmt.Sprintf("[ID: %s, Source: %s]", id, s.Identifier),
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
