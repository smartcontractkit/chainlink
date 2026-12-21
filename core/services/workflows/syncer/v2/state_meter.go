package v2

import (
	"context"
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
	// tombstoneTTL is how long a deleted workflow's level-0 fact keeps being
	// re-emitted before its tombstone row is pruned.
	tombstoneTTL = 24 * time.Hour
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

// StateTombstone is a deleted workflow's durable record: the identity needed
// to re-emit its level-0 fact with the T persisted when it was last emitted.
type StateTombstone struct {
	WorkflowID      string
	Owner           string
	CreatedAt       uint64
	StateObservedAt int64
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
// (METER_ACTION_STATE_UPDATE) on the syncer's behalf: the workflow's
// observed level (1 active / 0 paused or deleted), stamped with the node's
// observation time. Emission is driven by registry events plus a full
// re-emit every reemitInterval so a lost record self-heals.
//
// Each emitted T is persisted through the optional persist callback. A deleted
// workflow leaves the in-memory view and is re-emitted at level 0 from its
// tombstone (listed through the optional tombstone callback) with the
// persisted T until the tombstone is pruned. Persistence and tombstone
// listing are fail-open: errors are logged and metering continues.
type StateMeter struct {
	services.Service
	eng *services.Engine

	rm          *resourcemanager.ResourceManager
	identity    resourcemanager.ResourceIdentity
	orgResolver orgresolver.OrgResolver

	// resolvedDonID holds the workflow DON id once set via SetWorkflowDon.
	resolvedDonID atomic.Pointer[string]

	reemitTicker func(time.Duration) stateTicker

	// persist records a workflow's last emitted T; tombstones lists deleted
	// workflows still inside their re-emit window. Both are optional.
	persist    func(ctx context.Context, workflowID string, t int64) error
	tombstones func(ctx context.Context) ([]StateTombstone, error)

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
	// Without persistence a deleted workflow's level-0 fact emits once and a
	// lost record never self-heals — the re-emit has nothing to read from.
	if sm.persist == nil || sm.tombstones == nil {
		sm.eng.Warnw("state meter persistence not wired: deleted workflows will not self-heal")
	}
	go sm.reemitLoop(ctx)
	return nil
}

func (sm *StateMeter) close() error {
	return nil
}

// SetPersistence wires the callbacks that persist each emitted T and list
// deleted-workflow tombstones for re-emission. Either may be nil. Call before
// the meter starts.
func (sm *StateMeter) SetPersistence(
	persist func(ctx context.Context, workflowID string, t int64) error,
	tombstones func(ctx context.Context) ([]StateTombstone, error),
) {
	if sm == nil {
		return
	}
	sm.persist = persist
	sm.tombstones = tombstones
}

// LastT returns the T of the workflow's last emitted fact, or 0 if none, so a
// freshly created spec row can start with it.
func (sm *StateMeter) LastT(workflowID string) int64 {
	if sm == nil {
		return 0
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.levels[workflowID].lastT
}

// persistT records t for the workflow, fail-open.
func (sm *StateMeter) persistT(ctx context.Context, workflowID string, t int64) {
	if sm.persist == nil {
		return
	}
	if err := sm.persist(ctx, workflowID, t); err != nil {
		sm.eng.Warnw("failed to persist state T", "workflowID", workflowID, "err", err)
	}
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
func (sm *StateMeter) EmitLevel(
	ctx context.Context,
	workflowID string,
	owner string,
	createdAt uint64,
	level int,
) {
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
	sm.persistT(ctx, workflowID, o.lastT)
}

// EmitDeleted emits the workflow's deletion as a level-0 fact (unless it was
// already at level 0), persists its T, and hands the workflow over to the
// tombstone re-emit: it leaves the in-memory view. Owner/createdAt are reused
// from the stored view. If the state path never observed the workflow there is
// nothing to release and nothing is sent.
func (sm *StateMeter) EmitDeleted(ctx context.Context, workflowID string) {
	if sm == nil {
		return
	}
	sm.mu.Lock()
	defer sm.mu.Unlock()
	prev, ok := sm.levels[workflowID]
	if !ok {
		// Not observed since start: a persisted tombstone (if any) re-emits
		// with its stored T.
		return
	}
	delete(sm.levels, workflowID)
	if prev.level == 0 {
		// Already emitted at level 0 (paused): the tombstone re-emits the
		// identical fact from the persisted T.
		return
	}
	o := prev
	o.level = 0
	o.lastT = time.Now().Unix()
	sm.emit(ctx, workflowID, o)
	sm.persistT(ctx, workflowID, o.lastT)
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
// carry the identical event ID; the consumer treats them as touches), then
// every live deletion tombstone at level 0 with its persisted T.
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
	sm.reemitTombstones(ctx)
}

// reemitTombstones re-sends level 0 for each deleted workflow still inside its
// window. Rows never observed (T == 0) carry no fact to correct and are skipped,
// as are workflows the in-memory view has re-observed since.
func (sm *StateMeter) reemitTombstones(ctx context.Context) {
	if sm.tombstones == nil {
		return
	}
	tombs, err := sm.tombstones(ctx)
	if err != nil {
		sm.eng.Warnw("failed to list state tombstones", "err", err)
		return
	}
	for _, tb := range tombs {
		if tb.StateObservedAt == 0 {
			continue
		}
		sm.mu.Lock()
		_, live := sm.levels[tb.WorkflowID]
		sm.mu.Unlock()
		if live {
			continue
		}
		sm.emit(
			ctx,
			tb.WorkflowID,
			observedState{level: 0, lastT: tb.StateObservedAt, owner: tb.Owner, createdAt: tb.CreatedAt},
		)
	}
}

// emit sends one state record for the observed state.
func (sm *StateMeter) emit(ctx context.Context, workflowID string, o observedState) {
	orgID := contexts.CREValue(ctx).Org
	if orgID == "" && sm.orgResolver != nil && o.owner != "" {
		if resolved, err := sm.orgResolver.Get(ctx, o.owner); err != nil {
			sm.eng.Warnw(
				"failed to resolve org ID for state metering",
				"owner",
				o.owner,
				"err",
				err,
			)
		} else {
			orgID = resolved
		}
	}
	sm.rm.EmitState(
		ctx,
		sm.baseIdentity(),
		stateEventID(o.level, workflowID, int64(o.createdAt), o.lastT),
		resourcemanager.UtilizationFields{
			ResourceType: meterResourceType,
			ResourceID:   workflowID,
			OrgID:        orgID,
		},
	)
}

// levelFromStatus maps the registry's workflow status to its emitted level.
func levelFromStatus(status uint8) int {
	if status == WorkflowStatusActive {
		return 1
	}
	return 0
}
