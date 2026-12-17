package v2

import (
	"context"
	"encoding/hex"
	"runtime"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	wftypes "github.com/smartcontractkit/chainlink/v2/core/services/workflows/types"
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

type tickResult struct {
	Fetched int
	// Healthy is false when any source failed to fetch or filter.
	Healthy bool
	// Planned is false when any source failed to plan.
	Planned   bool
	Cancelled bool
}

// syncUsingReconciliationStrategy syncs workflow registry contract state by polling the workflow metadata state and comparing to local state.
// NOTE: Paused workflows are retained as tombstones (status=paused, artifact payload cleared).
// A failure in one source never affects the workflows of another.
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
			w.recordTickMetrics(ctx, state, res)
		}
	}
}

func (w *workflowRegistry) reconcileTick(ctx context.Context, don capabilities.DON, st *reconcileState) tickResult {
	w.lggr.Debugw("fetching workflow metadata from all sources", "don", don.Families)
	res := tickResult{Healthy: true, Planned: true}

	views := make([]sourceView, 0, len(w.workflowSources))
	for _, source := range w.workflowSources {
		views = append(views, w.fetchSource(ctx, source, don))
	}
	w.applyShard(ctx, views)
	for _, view := range views {
		res.Fetched += len(view.Registry)
		res.Healthy = res.Healthy && view.Healthy
	}

	pr := plan(planInput{
		Sources:    views,
		Engines:    w.engineRegistry.GetAll(),
		Persisted:  w.listPersisted(ctx, views),
		PrevActive: st.prevActive,
	})
	for source, err := range pr.Failed {
		res.Planned = false
		w.lggr.Errorw("Failed to plan reconciliation for source", "source", source, "error", err)
	}
	for _, view := range views {
		if _, ok := pr.Planned[view.Identifier]; ok {
			st.prevActive[view.Identifier], _ = registryStatuses(view.Registry)
		}
	}
	w.lggr.Debugw("Planned actions", "num", len(pr.Actions))

	w.dispatch(ctx, st.retries, views, pr)
	res.Cancelled = ctx.Err() != nil
	return res
}

// fetchSource lists metadata. A source that is not Healthy plans nothing this tick, so none
// of its engines are deleted. Desired starts as the full listing; applyShard narrows it.
func (w *workflowRegistry) fetchSource(ctx context.Context, source WorkflowMetadataSource, don capabilities.DON) sourceView {
	view := sourceView{Name: source.Name(), Identifier: source.SourceIdentifier()}
	start := time.Now()
	workflows, head, err := source.ListWorkflowMetadata(ctx, don)
	duration := time.Since(start)
	w.metrics.recordSourceFetch(ctx, view.Name, len(workflows), duration, err)
	if err != nil {
		w.lggr.Errorw("Failed to fetch from source, skipping reconciliation for this source",
			"source", view.Name, "error", err, "durationMs", duration.Milliseconds())
		return view
	}
	w.lggr.Debugw("Fetched workflows from source",
		"source", view.Name, "count", len(workflows), "durationMs", duration.Milliseconds())

	view.Head = toLocalHead(head)
	view.Registry = workflows
	view.Desired = workflows
	view.Healthy = true
	return view
}

// applyShard narrows Desired to the workflows this node owns, resolving every healthy
// source against one shard mapping so that all sources are planned against the same view.
// If the mapping is unavailable no source can be planned, so all of them become unhealthy.
func (w *workflowRegistry) applyShard(ctx context.Context, views []sourceView) {
	if !w.shardingEnabled {
		return
	}
	seen := make(map[wftypes.WorkflowID]struct{})
	var all []WorkflowMetadataView
	for _, v := range views {
		if !v.Healthy {
			continue
		}
		for _, wf := range v.Registry {
			if _, ok := seen[wf.WorkflowID]; !ok {
				seen[wf.WorkflowID] = struct{}{}
				all = append(all, wf)
			}
		}
	}
	owned, err := w.filterWorkflowsByShard(ctx, all)
	if err != nil {
		w.lggr.Errorw("failed to filter workflows by shard, skipping reconciliation for all sources", "err", err)
		for i := range views {
			views[i].Healthy = false
		}
		return
	}
	mine := make(map[wftypes.WorkflowID]struct{}, len(owned))
	for _, wf := range owned {
		mine[wf.WorkflowID] = struct{}{}
	}
	for i := range views {
		if !views[i].Healthy {
			continue
		}
		desired := make([]WorkflowMetadataView, 0, len(views[i].Registry))
		for _, wf := range views[i].Registry {
			if _, ok := mine[wf.WorkflowID]; ok {
				desired = append(desired, wf)
			}
		}
		views[i].Desired = desired
		w.lggr.Debugw("filtered workflows by shard",
			"total", len(views[i].Registry), "filtered", len(desired), "donID", w.myDonID, "source", views[i].Name)
	}
}

// listPersisted returns the persisted spec IDs, or nil when orphan reconciliation must be
// skipped this tick: a source is unhealthy, so the live set is incomplete, or listing failed.
func (w *workflowRegistry) listPersisted(ctx context.Context, views []sourceView) []wftypes.WorkflowID {
	if len(views) == 0 {
		return nil
	}
	for _, v := range views {
		if !v.Healthy {
			return nil
		}
	}
	specs, err := w.handler.ListWorkflowSpecs(ctx)
	if err != nil {
		w.lggr.Warnw("failed to list persisted workflow specs; skipping orphaned-spec reconciliation this tick", "err", err)
		return nil
	}
	ids := make([]wftypes.WorkflowID, 0, len(specs))
	for _, spec := range specs {
		if spec == nil || spec.WorkflowID == "" {
			continue
		}
		raw, derr := hex.DecodeString(spec.WorkflowID)
		if derr != nil || len(raw) != len(wftypes.WorkflowID{}) {
			w.lggr.Warnw("orphaned-spec reconciliation: skipping unparseable persisted workflow_id", "workflowID", spec.WorkflowID, "err", derr)
			continue
		}
		ids = append(ids, wftypes.WorkflowID(raw))
	}
	return ids
}

type sourceStats struct {
	name       string
	events     map[string]int
	dispatched int
	backoffs   int
	failed     int
	lastDone   time.Time
}

func (w *workflowRegistry) dispatch(ctx context.Context, rt *retryTracker, views []sourceView, pr planResult) {
	stats := make(map[string]*sourceStats, len(pr.Planned))
	for _, v := range views {
		if _, ok := pr.Planned[v.Identifier]; ok {
			stats[v.Identifier] = &sourceStats{name: v.Name, events: make(map[string]int)}
		}
	}
	if _, ok := pr.Planned[orphanSource]; ok {
		stats[orphanSource] = &sourceStats{name: orphanSource, events: make(map[string]int)}
	}
	for _, a := range pr.Actions {
		stats[a.source].events[string(a.event.Name)]++
	}

	rt.Sweep(pr.Planned, pr.Actions)
	adm := rt.Admit(pr.Actions)
	for _, a := range adm.Backoff {
		stats[a.source].backoffs++
		w.lggr.Debugw("skipping event, still in backoff", "event", a.event.Name, "id", a.key.id, "workflowInfo", a.event.Info)
	}

	var mu sync.Mutex
	var g errgroup.Group
	g.SetLimit(w.maxConcurrency)
	batchStart := time.Now()
	dispatched := 0
	for _, a := range adm.Run {
		if ctx.Err() != nil {
			break
		}
		w.lggr.Debugw("processing event", "source", a.sourceName, "event", a.event.Name, "id", a.key.id, "workflowInfo", a.event.Info)
		dispatched++
		stats[a.source].dispatched++
		g.Go(func() error {
			err := w.handleWithMetrics(ctx, a.event)
			out := rt.Record(a, err)

			mu.Lock()
			stats[a.source].lastDone = time.Now()
			if err != nil && !out.Abandoned {
				stats[a.source].failed++
			}
			mu.Unlock()

			switch {
			case err == nil:
			case out.Abandoned:
				w.reportAbandoned(ctx, a, out, err)
			default:
				w.lggr.Errorw("failed to handle event, backing off...", "err", err, "type", a.event.Name,
					"nextRetryAt", out.NextAt, "retryCount", out.Retries, "retryPolicy", out.Policy, "workflowInfo", a.event.Info)
			}
			return nil
		})
	}
	_ = g.Wait()

	// Prompt the GC to reclaim transient allocations from event handling that would otherwise
	// be delayed because the dominant CGo/wasmtime memory is invisible to the Go GC.
	if dispatched > 0 {
		runtime.GC()
	}

	for source, s := range stats {
		var duration time.Duration
		if s.dispatched > 0 {
			duration = s.lastDone.Sub(batchStart)
		}
		if source != orphanSource {
			w.metrics.recordReconcileBatch(ctx, s.name, s.dispatched, duration)
			if s.backoffs > 0 {
				w.metrics.recordReconcileBackoff(ctx, s.name, s.backoffs)
			}
		}
		w.lggr.Infow("reconciliation tick completed",
			"source", s.name,
			"dispatched", s.dispatched,
			"backoffs", s.backoffs,
			"failed", s.backoffs+s.failed,
			"durationMs", duration.Milliseconds(),
			"eventsByType", s.events,
		)
	}
}

// reportAbandoned records a failed activation the tracker has given up on. The tracker keeps
// the workflow skipped until the plan stops asking for it; a node restart also resets it.
func (w *workflowRegistry) reportAbandoned(ctx context.Context, a *action, out outcome, activationErr error) {
	reason := activationAbandonReasonMetricLabel(out.Reason)
	// TODO: activationDropped duplicates activationAbandoned; drop one once dashboards are checked.
	w.metrics.incrementActivationDropped(ctx, a.sourceName, reason)
	w.metrics.incrementActivationAbandoned(ctx, a.sourceName, reason)
	w.lggr.Errorw("abandoning workflow activation",
		"reason", reason,
		"retryCount", out.Retries,
		"maxActivationRetries", w.maxActivationRetries,
		"type", a.event.Name,
		"id", a.key.id,
		"workflowInfo", a.event.Info,
		"err", activationErr,
	)
	if err := w.handler.EmitActivationAbandoned(ctx, a.event, out.Reason, activationErr, activationRetryCountAsInt32(out.Retries)); err != nil {
		w.lggr.Errorw("failed to emit activation abandoned event", "err", err)
	}
}

func (w *workflowRegistry) recordTickMetrics(ctx context.Context, st *reconcileState, res tickResult) {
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
