package v2

import (
	"context"
	"runtime"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/types"
	eventsv2 "github.com/smartcontractkit/chainlink-protos/workflows/go/v2"
)

// reconcileState is everything that survives between ticks.
type reconcileState struct {
	retries             *retryTracker
	prevActive          map[string]map[string]struct{} // source -> workflow IDs listed as active last tick
	initialSyncRecorded bool
}

func (w *workflowRegistry) newReconcileState() *reconcileState {
	return &reconcileState{
		retries:    newRetryTracker(w.clock, w.retryInterval, w.maxRetryInterval, w.maxActivationRetries),
		prevActive: make(map[string]map[string]struct{}),
	}
}

type sourceSnapshot struct {
	Name       string
	Identifier string
	Head       *types.Head
	// Registry is everything the source listed; Desired is what this node should run after the shard filter.
	Registry []WorkflowMetadataView
	Desired  []WorkflowMetadataView
}

type tickResult struct {
	Fetched int
	// Healthy is false when any source failed to fetch or filter, so no orphan sweep may run.
	Healthy bool
	// Planned is false when any source failed to plan.
	Planned   bool
	Cancelled bool
	// MetadataUnion holds every source's post-shard workflow IDs, UnfilteredIDs the same IDs
	// before the shard filter, in any status.
	MetadataUnion map[string]struct{}
	UnfilteredIDs map[string]struct{}
}

func newTickResult() tickResult {
	return tickResult{
		Healthy:       true,
		Planned:       true,
		MetadataUnion: make(map[string]struct{}),
		UnfilteredIDs: make(map[string]struct{}),
	}
}

func (r *tickResult) observe(snap sourceSnapshot) {
	for _, m := range snap.Registry {
		r.UnfilteredIDs[m.WorkflowID.Hex()] = struct{}{}
	}
	for _, m := range snap.Desired {
		r.MetadataUnion[m.WorkflowID.Hex()] = struct{}{}
	}
}

type dispatchStats struct {
	Dispatched   int
	Backoffs     int
	Failed       int
	EventsByType map[string]int
}

// syncUsingReconciliationStrategy syncs workflow registry contract state by polling the workflow metadata state and comparing to local state.
// NOTE: Paused workflows are retained as tombstones (status=paused, artifact payload cleared).
// Each source is processed independently so that a failure in one doesn't affect workflows from other sources.
func (w *workflowRegistry) syncUsingReconciliationStrategy(ctx context.Context) {
	ticker := w.getTicker(w.syncTickInterval)
	state := w.newReconcileState()
	w.lggr.Debug("running readRegistryStateLoop")
	for {
		select {
		case <-ctx.Done():
			w.lggr.Debug("shutting down readRegistryStateLoop")
			return
		case <-ticker:
			don, err := w.workflowDonNotifier.WaitForDon(ctx)
			if err != nil {
				w.lggr.Errorw("failed to get don from notifier", "err", err)
				continue
			}
			res := w.reconcileTick(ctx, don, state)
			if res.Cancelled {
				w.lggr.Debug("readRegistryStateLoop stopped during processing")
				return
			}
			w.finishTick(ctx, state, res)
		}
	}
}

func (w *workflowRegistry) reconcileTick(ctx context.Context, don capabilities.DON, st *reconcileState) tickResult {
	w.lggr.Debugw("fetching workflow metadata from all sources", "don", don.Families)
	res := newTickResult()
	for _, source := range w.workflowSources {
		snap, err := w.fetchSource(ctx, source, don)
		res.Fetched += len(snap.Registry)
		if err != nil {
			res.Healthy = false
			continue
		}
		res.observe(snap)

		actions, err := plan(planInput{
			Source:     snap.Identifier,
			Head:       toLocalHead(snap.Head),
			Registry:   snap.Registry,
			Desired:    snap.Desired,
			Engines:    w.engineRegistry.GetAll(),
			PrevActive: st.prevActive[snap.Identifier],
		})
		if err != nil {
			res.Planned = false
			w.lggr.Errorw("Failed to plan reconciliation for source", "source", snap.Name, "error", err)
			continue
		}
		st.prevActive[snap.Identifier], _ = registryStatuses(snap.Registry)
		w.lggr.Debugw("Planned actions for source", "source", snap.Name, "num", len(actions))

		w.beginDrains(ctx, actions)
		w.dispatch(ctx, snap, st.retries, actions)
		if ctx.Err() != nil {
			res.Cancelled = true
			return res
		}
	}
	return res
}

// fetchSource lists metadata and applies the shard filter. An error means the source
// is skipped for this tick: no actions are planned, so nothing is deleted.
func (w *workflowRegistry) fetchSource(ctx context.Context, source WorkflowMetadataSource, don capabilities.DON) (sourceSnapshot, error) {
	name := source.Name()
	start := time.Now()
	workflows, head, err := source.ListWorkflowMetadata(ctx, don)
	duration := time.Since(start)
	w.metrics.recordSourceFetch(ctx, name, len(workflows), duration, err)
	if err != nil {
		w.lggr.Errorw("Failed to fetch from source, skipping reconciliation for this source",
			"source", name, "error", err, "durationMs", duration.Milliseconds())
		return sourceSnapshot{}, err
	}
	w.lggr.Debugw("Fetched workflows from source",
		"source", name, "count", len(workflows), "durationMs", duration.Milliseconds())

	snap := sourceSnapshot{
		Name:       name,
		Identifier: source.SourceIdentifier(),
		Head:       head,
		Registry:   workflows,
		Desired:    workflows,
	}
	if !w.shardingEnabled {
		return snap, nil
	}
	snap.Desired, err = w.filterWorkflowsByShard(ctx, workflows)
	if err != nil {
		w.lggr.Errorw("failed to filter workflows by shard, skipping reconciliation for this source",
			"err", err, "source", name)
		return snap, err
	}
	w.lggr.Debugw("filtered workflows by shard",
		"total", len(workflows), "filtered", len(snap.Desired), "donID", w.myDonID, "source", name)
	return snap, nil
}

// beginDrains starts draining the target of every delete before any handler runs,
// including deletes still in backoff, so executions wind down while a retry waits.
func (w *workflowRegistry) beginDrains(ctx context.Context, actions []*action) {
	for _, a := range actions {
		if a.key.kind != actionDelete {
			continue
		}
		deleted, ok := a.event.Data.(WorkflowDeletedEvent)
		if !ok {
			w.lggr.Warnw("skipping pre-dispatch drain due to invalid event payload type", "eventID", a.key.id, "eventType", a.event.Name)
			continue
		}
		engine, exists := w.engineRegistry.Get(deleted.WorkflowID)
		if !exists {
			continue
		}
		drainable, isDrainable := engine.Service.(DrainableService)
		if !isDrainable {
			continue
		}
		if started := drainable.Drain(); started {
			w.metrics.incrementDrainStarted(ctx)
		}
	}
}

func (w *workflowRegistry) dispatch(ctx context.Context, snap sourceSnapshot, rt *retryTracker, actions []*action) dispatchStats {
	stats := dispatchStats{EventsByType: make(map[string]int)}
	for _, a := range actions {
		stats.EventsByType[string(a.event.Name)]++
	}

	rt.Sweep(snap.Identifier, actions)
	adm := rt.Admit(snap.Identifier, actions)
	for _, ex := range adm.Exhausted {
		w.abandonActivation(ctx, snap.Name, ex.action, ex.retries,
			eventsv2.ActivationAbandonReason_ACTIVATION_ABANDON_REASON_RETRY_LIMIT_EXCEEDED, nil)
	}
	for _, a := range adm.Backoff {
		w.lggr.Debugw("skipping event, still in backoff", "event", a.event.Name, "id", a.key.id, "workflowInfo", a.event.Info)
	}
	stats.Backoffs = len(adm.Backoff)

	var failed atomic.Int32
	batchStart := time.Now()
	var g errgroup.Group
	g.SetLimit(w.maxConcurrency)
	for _, a := range adm.Run {
		if ctx.Err() != nil {
			break
		}
		w.lggr.Debugw("processing event", "source", snap.Name, "event", a.event.Name, "id", a.key.id, "workflowInfo", a.event.Info)
		stats.Dispatched++
		g.Go(func() error {
			err := w.handleWithMetrics(ctx, a.event)
			out := rt.Record(snap.Identifier, a, err)
			switch {
			case err == nil:
			case out.Abandoned:
				w.abandonActivation(ctx, snap.Name, a, out.Retries, out.Reason, err)
			default:
				failed.Add(1)
				w.lggr.Errorw("failed to handle event, backing off...", "err", err, "type", a.event.Name,
					"nextRetryAt", out.NextAt, "retryCount", out.Retries, "retryPolicy", out.Policy, "workflowInfo", a.event.Info)
			}
			return nil
		})
	}
	_ = g.Wait()
	stats.Failed = int(failed.Load())

	// Prompt the GC to reclaim transient allocations from event handling that would otherwise
	// be delayed because the dominant CGo/wasmtime memory is invisible to the Go GC.
	if stats.Dispatched > 0 {
		runtime.GC()
	}

	batchDuration := time.Since(batchStart)
	w.metrics.recordReconcileBatch(ctx, snap.Name, stats.Dispatched, batchDuration)
	if stats.Backoffs > 0 {
		w.metrics.recordReconcileBackoff(ctx, snap.Name, stats.Backoffs)
	}
	w.lggr.Infow("reconciliation tick completed",
		"source", snap.Name,
		"dispatched", stats.Dispatched,
		"backoffs", stats.Backoffs,
		"failed", stats.Backoffs+stats.Failed,
		"durationMs", batchDuration.Milliseconds(),
		"eventsByType", stats.EventsByType,
	)
	return stats
}

func (w *workflowRegistry) finishTick(ctx context.Context, st *reconcileState, res tickResult) {
	if res.Healthy && len(w.workflowSources) > 0 {
		// Listed after the engines reconciled, so a spec deleted in this tick is not swept again.
		// A listing failure skips only orphan reconciliation this tick; engines still reconcile.
		persistedSpecs, err := w.handler.ListWorkflowSpecs(ctx)
		if err != nil {
			persistedSpecs = nil
			w.lggr.Warnw("failed to list persisted workflow specs; skipping orphaned-spec reconciliation this tick", "err", err)
		}
		w.reconcileOrphanedSpecs(ctx, persistedSpecs, res.MetadataUnion, res.UnfilteredIDs)
	}

	w.metrics.recordFetchedWorkflows(ctx, res.Fetched)

	running := w.engineRegistry.GetAll()
	w.metrics.recordRunningWorkflows(ctx, len(running))
	counts := countEngines(running)
	w.metrics.recordDrainingWorkflows(ctx, counts.draining)
	w.metrics.recordRunningEngines(ctx, counts.coordinated, counts.legacy)
	w.metrics.incrementCompletedSyncs(ctx)
	if !st.initialSyncRecorded && res.Healthy && res.Planned {
		w.metrics.recordInitialSync(ctx, w.clock.Since(w.startedAt))
		st.initialSyncRecorded = true
	}
}
