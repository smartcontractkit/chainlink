package v2

import (
	"context"
	"encoding/hex"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	commoncap "github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/contexts"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/resourcemanager"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	"github.com/smartcontractkit/chainlink-common/pkg/services/orgresolver"
)

// Service-level metering constants for workflow state emission. The state
// event ID is namespaced under wf-state; the re-emit cadence matches the
// design's self-healing interval.
const (
	stateEventNamespace = "wf-state"
	// defaultStateReemitInterval is the full re-emit cadence: every workflow's
	// current level is re-sent so a lost record self-heals.
	defaultStateReemitInterval = 5 * time.Minute
)

// stateEventID builds a state fact's event ID:
// wf-state|<level>|<workflowID>|<createdAt>|<T>. Unlike the durable-resource
// deltas, the event ID is NOT cross-node-identical: T is each node's own
// observation time, and the consumer buckets on the T-stripped prefix.
func stateEventID(level int, workflowID string, createdAt, t int64) string {
	return fmt.Sprintf("%s|%d|%s|%d|%d", stateEventNamespace, level, workflowID, createdAt, t)
}

// observedState is the state meter's per-workflow belief: the last level
// emitted and the T it was stamped with (re-emits reuse it).
type observedState struct {
	level     int
	lastT     int64
	owner     string
	createdAt uint64
}

// stateTicker is the subset of *time.Ticker the re-emit loop uses; a test
// fake can drive it deterministically.
type stateTicker interface {
	C() <-chan time.Time
	Stop()
}

// realStateTicker adapts *time.Ticker (its C is a field, not a method).
type realStateTicker struct {
	t *time.Ticker
}

func (r *realStateTicker) C() <-chan time.Time { return r.t.C }

func (r *realStateTicker) Stop() { r.t.Stop() }

// StateMeter emits per-workflow registry state facts
// (METER_ACTION_WORKFLOW_STATE) on the syncer's behalf: the workflow's
// observed level (1 active / 0 paused or deleted), stamped with the node's
// observation time. Emission is driven by registry events plus a full
// re-emit every reemitInterval so a lost record self-heals.
type StateMeter struct {
	services.Service
	eng *services.Engine

	rm          *resourcemanager.ResourceManager
	identity    resourcemanager.ResourceIdentity
	orgResolver orgresolver.OrgResolver

	// resolvedDonID holds the workflow DON id once set via SetWorkflowDon.
	resolvedDonID atomic.Pointer[string]

	reemitTicker func(time.Duration) stateTicker

	mu          sync.Mutex
	levels      map[string]observedState
	reemitIntvl time.Duration
}

// NewStateMeter returns a StateMeter emitting through rm with the given coarse
// identity (the same node metering identity the SpecMeter uses).
func NewStateMeter(
	lggr logger.Logger,
	rm *resourcemanager.ResourceManager,
	identity resourcemanager.ResourceIdentity,
	orgResolver orgresolver.OrgResolver,
) *StateMeter {
	identity.Service = meterService
	identity.ResourcePool = meterResourcePool
	sm := &StateMeter{
		rm:           rm,
		identity:     identity,
		orgResolver:  orgResolver,
		reemitTicker: func(d time.Duration) stateTicker { return &realStateTicker{t: time.NewTicker(d)} },
		levels:       make(map[string]observedState),
		reemitIntvl:  defaultStateReemitInterval,
	}
	sm.Service, sm.eng = services.Config{
		Name:  "StateMeter",
		Start: sm.start,
		Close: sm.close,
	}.NewServiceEngine(lggr)
	return sm
}

func (sm *StateMeter) start(ctx context.Context) error {
	go sm.reemitLoop(ctx)
	return nil
}

func (sm *StateMeter) close() error {
	return nil
}

// SetWorkflowDon supplies the launcher-resolved workflow DON identity, mirroring
// SpecMeter.
func (sm *StateMeter) SetWorkflowDon(don commoncap.DON) {
	if sm == nil {
		return
	}
	donID := strconv.FormatUint(uint64(don.ID), 10)
	sm.resolvedDonID.Store(&donID)
}

// baseIdentity mirrors SpecMeter's: the meter's identity with the workflow DON
// id folded in once set.
func (sm *StateMeter) baseIdentity() resourcemanager.ResourceIdentity {
	id := sm.identity
	if donID := sm.resolvedDonID.Load(); donID != nil {
		nodeID := ""
		if id.Don != nil {
			nodeID = id.Don.NodeID
		}
		id.Don = &resourcemanager.DonIdentity{
			DonID:  *donID,
			NodeID: nodeID,
		}
	}
	return id
}

// EmitLevel emits the workflow's observed level immediately, unless the stored
// view already has it. T is the node's observation time (unix seconds) and is
// stored so re-emits carry the identical event ID.
func (sm *StateMeter) EmitLevel(ctx context.Context, workflowID string, owner string, createdAt uint64, level int) {
	if sm == nil {
		return
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if prev, ok := sm.levels[workflowID]; ok && prev.level == level {
		return
	}
	o := observedState{
		level:     level,
		lastT:     time.Now().Unix(),
		owner:     owner,
		createdAt: createdAt,
	}
	sm.emit(ctx, workflowID, o)
	sm.levels[workflowID] = o
}

// EmitDeleted emits the workflow's deletion as a level-0 fact, reusing the
// stored view's owner/createdAt/last-T. If the state path never observed the
// workflow there is nothing to release and nothing is sent.
func (sm *StateMeter) EmitDeleted(ctx context.Context, workflowID string) {
	if sm == nil {
		return
	}
	sm.mu.Lock()
	prev, ok := sm.levels[workflowID]
	if ok && prev.level == 0 {
		sm.mu.Unlock()
		return
	}
	o := prev
	if ok {
		o.level = 0
		o.lastT = time.Now().Unix()
	} else {
		// Never observed: no fact has asserted this workflow's +1, so a
		// level-0 fact carries no correction — skip until tombstones give
		// deletions a durable last-known T.
		sm.mu.Unlock()
		return
	}
	sm.emit(ctx, workflowID, o)
	sm.levels[workflowID] = o
	sm.mu.Unlock()
}

// reemitLoop re-sends every workflow's current level on the re-emit interval
// until ctx is cancelled: a lost record self-heals on the next pass.
func (sm *StateMeter) reemitLoop(ctx context.Context) {
	ticker := sm.reemitTicker(sm.reemitIntvl)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C():
			sm.reemitAll(ctx)
		}
	}
}

// reemitAll re-sends every stored level with its original T (unchanged facts
// carry the identical event ID; the consumer treats them as touches).
func (sm *StateMeter) reemitAll(ctx context.Context) {
	sm.mu.Lock()
	entries := make([]struct {
		id string
		o  observedState
	}, 0, len(sm.levels))
	for id, o := range sm.levels {
		entries = append(entries, struct {
			id string
			o  observedState
		}{id, o})
	}
	sm.mu.Unlock()
	for _, e := range entries {
		sm.emit(ctx, e.id, e.o)
	}
}

// emit sends one state record for the observed state.
func (sm *StateMeter) emit(ctx context.Context, workflowID string, o observedState) {
	orgID := contexts.CREValue(ctx).Org
	if orgID == "" && sm.orgResolver != nil && o.owner != "" {
		if resolved, err := sm.orgResolver.Get(ctx, o.owner); err != nil {
			sm.eng.Warnw("failed to resolve org ID for state metering", "owner", o.owner, "err", err)
		} else {
			orgID = resolved
		}
	}
	sm.rm.EmitState(ctx, sm.baseIdentity(), stateEventID(o.level, workflowID, int64(o.createdAt), o.lastT), resourcemanager.UtilizationFields{
		ResourceType: meterResourceType,
		ResourceID:   workflowID,
		OrgID:        orgID,
	})
}

// hexOwner formats a raw workflow owner the way EmitSpecDelta's callers do.
func hexOwner(owner []byte) string {
	return hex.EncodeToString(owner)
}

// levelFromStatus maps the registry's workflow status to its emitted level.
func levelFromStatus(status uint8) int {
	if status == WorkflowStatusActive {
		return 1
	}
	return 0
}
