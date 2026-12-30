// Package queue contains the consensus queue OCR 3.1 reporting plugin, which makes a DON agree on which coordinated
// trigger events to execute, so that each runs once however many nodes saw it. The README has a diagram of a round.
//
// Each node has a local [triggers.Queue] of [triggers.CoordinatedEvent]. In Observation a node reports the events at the
// front of its queue (that it hasn't voted for already), broadcasting them in blobs, and how much it can run. StateTransition
// then turns the observations into one outcome, which is the same on every node:
//
//   - an event that F+1 nodes observed (so at least one is honest) joins the KV state's priority queue, ordered by deadline
//     (with nanosecond precision) and then by hash;
//   - each round, events are popped from the priority queue into the consensus events, as many as the capacity allows,
//     both overall and per workflow, and expired events are dropped. Capacity is the F+1th lowest reported, with a node
//     that doesn't report a workflow counting as zero, so F faulty nodes can't raise or starve it. Expiration is the median.
//
// Committed (and the next Observation, as Committed isn't guaranteed to run) fetches the blob of each consensus event and
// starts it with [triggers.Coordinator.StartExecution], without waiting for the execution, then removes it from the local
// queue. Starting is idempotent, as the workflow engine ignores an execution ID it has seen, and is not retried: once an
// event is in consensus it leaves the queue whether or not starting it worked.
//
// The KV state is bounded by the plugin's limits: events and blob handles are pruned, lowest priority first, to fit.
// A faulty node can't make the others spend unbounded CPU, storage or blob handles, as observations and the blobs they
// refer to are bounded, and each voter has one blob per event.
//
// FeatureConsensusQueueKVDrainActivePeriod is a recovery mode. While more than F nodes report it, rounds only work
// through the existing state: no new events are observed or queued, and every queued event is taken regardless of capacity.
//
// The plugin knows nothing of shadow mode: the coordinator decides whether StartExecution runs an event.
package queue

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sync"
	"time"

	"go.opentelemetry.io/otel/metric"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/smartcontractkit/libocr/commontypes"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
	"github.com/smartcontractkit/libocr/quorumhelper"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/pb"
	"github.com/smartcontractkit/chainlink-common/pkg/config"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/cresettings"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink-common/pkg/workflows"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocr3_1/plugins/queue/queuelimits"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocr3_1/plugins/queue/queuepb"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/types"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/v2/triggers"
)

const (
	maxObservedBlobHandles = queuelimits.MaxBlobHandlesPerObservation // sanity check on blobs in an observation
	maxObservedEvents      = queuelimits.MaxObservedEvents            // sanity check events in an observation
	maxKeyValueValueBytes  = ocr3_1types.MaxMaxKeyValueValueBytes
)

var _ ocr3_1types.ReportingPluginFactory[[]byte] = &consensusQueuePluginFactory{}

type consensusQueuePluginFactory struct {
	lggr               logger.Logger
	triggerCoordinator triggers.Coordinator
	triggerQueue       triggers.Queue
	expirationDur      func(context.Context) (time.Duration, error)
	kvDrain            func(ctx context.Context, at time.Time) (bool, error)
	meter              metric.Meter
}

// KVDrainActive returns a func that reports whether the KV drain recovery mode is on at a time, according to
// FeatureConsensusQueueKVDrainActivePeriod. The setting is read on every call, never cached, so a change applies to the
// next round without a restart. A read error is returned with false.
func KVDrainActive(lf limits.Factory) func(ctx context.Context, at time.Time) (bool, error) {
	return func(ctx context.Context, at time.Time) (bool, error) {
		period, err := cresettings.Default.FeatureConsensusQueueKVDrainActivePeriod.GetOrDefault(ctx, lf.Settings)
		if err != nil {
			return false, err
		}
		return period.Contains(config.NewTimestamp(at)), nil
	}
}

func NewConsensusQueuePluginFactory(
	lggr logger.Logger,
	limitsFactory limits.Factory,
	triggerCoordinator triggers.Coordinator,
	triggerQueue triggers.Queue,
	meter metric.Meter,
) (ocr3_1types.ReportingPluginFactory[[]byte], error) {
	if triggerCoordinator == nil {
		return nil, errors.New("triggerCoordinator cannot be nil")
	}
	if triggerQueue == nil {
		return nil, errors.New("triggerQueue cannot be nil")
	}
	if meter == nil {
		return nil, errors.New("meter cannot be nil")
	}
	return &consensusQueuePluginFactory{
		lggr:               lggr,
		triggerCoordinator: triggerCoordinator,
		triggerQueue:       triggerQueue,
		expirationDur:      triggers.ConsensusQueueExpirationGrace(limitsFactory),
		kvDrain:            KVDrainActive(limitsFactory),
		meter:              meter,
	}, nil
}

// NewReportingPlugin reads the plugin's OCR limits from config.OffchainConfig, which the config digest covers.
// Returns an error, without starting the plugin, if the offchain config is empty or invalid.
func (c *consensusQueuePluginFactory) NewReportingPlugin(ctx context.Context, config ocr3types.ReportingPluginConfig, fetcher ocr3_1types.BlobBroadcastFetcher) (ocr3_1types.ReportingPlugin[[]byte], ocr3_1types.ReportingPluginInfo, error) {
	pluginCfg, err := queuepb.Decode(config.OffchainConfig)
	if err != nil {
		return nil, ocr3_1types.ReportingPluginInfo1{}, fmt.Errorf("decode reporting plugin config: %w", err)
	}
	pluginLimits, err := pluginCfg.OCRLimits()
	if err != nil {
		return nil, ocr3_1types.ReportingPluginInfo1{}, err
	}
	if err = queuepb.ValidateForDon(pluginLimits, config.N, config.F); err != nil {
		return nil, ocr3_1types.ReportingPluginInfo1{}, fmt.Errorf("invalid consensus-queue limits: %w", err)
	}
	c.lggr.Infow("Creating consensus-queue reporting plugin", "configDigest", config.ConfigDigest.String(), "limits", pluginLimits)

	metrics, err := newPluginMetrics(c.meter, config.ConfigDigest.String())
	if err != nil {
		return nil, nil, err
	}

	plugin := newConsensusQueuePlugin(c.lggr, config, pluginLimits, c.triggerCoordinator, c.triggerQueue, c.expirationDur, fetcher, metrics)
	plugin.kvDrain = c.kvDrain
	pluginInfo := ocr3_1types.ReportingPluginInfo1{
		Name:   "ConsensusQueueReportingPlugin",
		Limits: pluginLimits,
	}
	return plugin, pluginInfo, plugin.Start(ctx)
}

var _ ocr3_1types.ReportingPlugin[[]byte] = &consensusQueuePlugin{}

type consensusQueuePlugin struct {
	services.Service
	eng                                 *services.Engine
	lggr                                logger.Logger
	onchainCfg                          ocr3types.ReportingPluginConfig
	limits                              ocr3_1types.ReportingPluginLimits
	blobHandleMarshalledBytesUpperBound int
	triggerCoordinator                  triggers.Coordinator
	triggerQueue                        triggers.Queue
	blobBroadcastFetcher                ocr3_1types.BlobBroadcastFetcher
	// blobTimeout bounds each blob fetch or broadcast. Zero means defaultBlobOpTimeout.
	blobTimeout time.Duration
	// inlineBudget is the most event bytes an observation carries inline, in place of a blob.
	inlineBudget  int
	expirationDur func(context.Context) (time.Duration, error)
	// kvDrain reports whether the KV drain recovery mode is on at a time. Nil means it never is.
	kvDrain func(ctx context.Context, at time.Time) (bool, error)
	metrics *pluginMetrics
}

func (c *consensusQueuePlugin) blobOpTimeout() time.Duration {
	if c.blobTimeout > 0 {
		return c.blobTimeout
	}
	return defaultBlobOpTimeout
}

// draining reports whether the KV drain recovery mode is on at a time. A failure to read the setting counts as off, and
// is logged, as the mode is for recovering and normal operation is the safe default.
//
// In this mode the plugin only works through the state it already has, without consensus on anything new: Observation
// reports no events, and discards those in the local queue, and StateTransition adds nothing to the state, and takes
// every queued event for execution, as well as dropping expired ones. Committed is unchanged.
//
// Each node checks at its own expiration time (the time of the round, less the grace period) and reports the result in
// its observation. StateTransition never reads the setting: it acts on the nodes' agreement, so that every node makes the
// same transition. See observations.kvDrain.
func (c *consensusQueuePlugin) draining(ctx context.Context, at time.Time) bool {
	if c.kvDrain == nil {
		return false
	}
	on, err := c.kvDrain(ctx, at)
	if err != nil {
		c.lggr.Warnw("Failed to check KV drain mode - treating it as off", "err", err)
		return false
	}
	return on
}

func newConsensusQueuePlugin(
	lggr logger.Logger, onchainCfg ocr3types.ReportingPluginConfig, limits ocr3_1types.ReportingPluginLimits, triggerCoordinator triggers.Coordinator,
	triggerQueue triggers.Queue, expirationGraceDur func(context.Context) (time.Duration, error),
	blobs ocr3_1types.BlobBroadcastFetcher, metrics *pluginMetrics,
) *consensusQueuePlugin {
	c := &consensusQueuePlugin{
		lggr:                                logger.Named(lggr, "ConsensusQueuePlugin"),
		onchainCfg:                          onchainCfg,
		limits:                              limits,
		blobHandleMarshalledBytesUpperBound: ocr3_1types.BlobHandleMarshalledBytesUpperBound(onchainCfg.N, onchainCfg.F),
		triggerCoordinator:                  triggerCoordinator,
		triggerQueue:                        triggerQueue,
		blobBroadcastFetcher:                blobs,
		blobTimeout:                         defaultBlobOpTimeout,
		expirationDur:                       expirationGraceDur,
		metrics:                             metrics,
	}
	// Inline events replace a blob: carry as many bytes as the handle of the blob they would have taken, but never more
	// than the queue can hold two full rounds of.
	c.inlineBudget = min(c.blobHandleMarshalledBytesUpperBound, queuelimits.MaxInlineBytes)
	c.Service, c.eng = services.Config{
		Name: "ConsensusQueueReportingPlugin",
	}.NewServiceEngine(lggr)
	return c
}

func (c *consensusQueuePlugin) Query(_ context.Context, _ uint64, _ ocr3_1types.KeyValueStateReader, _ ocr3_1types.BlobBroadcastFetcher) (ocrtypes.Query, error) {
	return nil, nil
}

func (c *consensusQueuePlugin) Observation(
	ctx context.Context, seqNr uint64, _ ocrtypes.AttributedQuery, kvReader ocr3_1types.KeyValueStateReader,
	blobBroadcaster ocr3_1types.BlobBroadcastFetcher,
) (ocrtypes.Observation, error) {
	// Always attempt to start any executions from the KV Store in the event Committed was not called. commitState is idempotent.
	queuedEvents, err := c.commitState(ctx, kvReader)
	if err != nil {
		return nil, fmt.Errorf("failed to commit state: %w", err)
	}

	observedEvents, _, err := readObservedEvents(kvReader)
	if err != nil {
		return nil, err
	}

	capacity, err := c.triggerCoordinator.AvailableCapacity(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get available capacity: %w", err)
	}

	expirationGraceDur, err := c.expirationDur(ctx)
	if err != nil {
		c.lggr.Warnw("Failed to get expiration grace duration - using default", "err", err)
	}

	expiration := time.Now().Add(-expirationGraceDur)
	obs := &pb.ConsensusQueueObservation{
		Expiration: timestamppb.New(expiration),
		Capacity:   clampUint32(capacity.Global),
	}

	if c.draining(ctx, expiration) {
		// No new events, so nothing to broadcast, and StateTransition ignores WorkflowCapacities in drain mode.
		// Omitting WorkflowCapacities guarantees drain recovery stays within MaxObservationBytes even with thousands
		// of distinct workflows in KV state. The local queue is emptied, or it would only fill up.
		obs.KvDrainActive = true
		if err = c.discardQueue(ctx); err != nil {
			return nil, err
		}
		c.metrics.recordObservation(ctx, 0)
		return proto.MarshalOptions{Deterministic: true}.Marshal(obs)
	}

	baseSize := proto.MarshalOptions{Deterministic: true}.Size(obs)
	obs.WorkflowCapacities = stateWorkflowCapacities(capacity, observedEvents, queuedEvents, c.limits.MaxObservationBytes-baseSize)
	kvWFCapacities := maps.Clone(obs.WorkflowCapacities) // in case we need to rebuild later
	// placeholder for accurate size calculation while assembling events
	obs.BlobHandles = slices.Repeat([][]byte{make([]byte, c.blobHandleMarshalledBytesUpperBound)}, maxObservedBlobHandles)

	events, err := c.assembleEvents(ctx, obs, observedEvents, capacity.PerWorkflow)
	if err != nil {
		return nil, err
	}
	obs.BlobHandles = nil // remove placeholders

	// Prefer carrying small events inline: no blob is broadcast, or fetched, for them.
	if inlined, inlineBytes := c.inlineObservation(obs, events); inlined {
		c.metrics.recordInlined(ctx, len(obs.Events), inlineBytes)
		c.metrics.recordObservation(ctx, len(obs.Events))
		return proto.MarshalOptions{Deterministic: true}.Marshal(obs)
	}

	fit, err := c.broadcastObservationBlobs(ctx, obs, blobBroadcaster, events, seqNr)
	if err != nil {
		return nil, err
	}
	if !fit { // events did not all fit, so rebuild the wf capacities
		obs.WorkflowCapacities = kvWFCapacities
		for _, event := range obs.Events {
			if _, ok := obs.WorkflowCapacities[event.WorkflowID]; !ok {
				obs.WorkflowCapacities[event.WorkflowID] = clampUint32(capacity.PerWorkflow[event.WorkflowID])
			}
		}
	}

	c.metrics.recordObservation(ctx, len(obs.Events))
	return proto.MarshalOptions{Deterministic: true}.Marshal(obs)
}

// inlineObservation carries the events in the observation instead of a blob when, together, they fit in the inline
// budget and the observation. If one does not fit, none do: the blob is needed anyway, for that one. It returns the
// bytes carried inline.
func (c *consensusQueuePlugin) inlineObservation(obs *pb.ConsensusQueueObservation, events []*pb.CoordinatedEvent) (inlined bool, inlineBytes int) {
	if c.inlineBudget <= 0 || len(events) == 0 || len(events) != len(obs.Events) {
		return false, 0
	}

	encoded := make([][]byte, len(events))
	for i, event := range events {
		b, err := proto.MarshalOptions{Deterministic: true}.Marshal(event)
		if err != nil {
			return false, 0 // cannot happen for a valid event; a blob is the safe fallback
		}
		encoded[i] = b
		inlineBytes += len(b)
		if inlineBytes > c.inlineBudget {
			return false, 0
		}
	}

	// Apply the inline bytes, then check the whole observation. If they do not fit, put the blob refs back.
	blobs := make([][]*pb.CoordinatedEventBlobHandle, len(obs.Events))
	for i := range obs.Events {
		blobs[i] = obs.Events[i].Blobs
		obs.Events[i].TimelessEvent = encoded[i]
		obs.Events[i].Blobs = nil
	}
	if proto.Size(obs) > c.limits.MaxObservationBytes {
		for i := range obs.Events {
			obs.Events[i].TimelessEvent = nil
			obs.Events[i].Blobs = blobs[i]
		}
		return false, 0
	}
	return true, inlineBytes
}

// discardQueue removes the events at the front of the local queue, without observing them.
func (c *consensusQueuePlugin) discardQueue(ctx context.Context) error {
	var executionIDs []string
	for _, event := range c.triggerQueue.Sorted(ctx, maxObservedEvents, c.maxEventBytes()) {
		id, err := workflows.GenerateExecutionIDWithTriggerIndex(event.WorkflowID, event.Event.Event.Id, int(event.TriggerIndex))
		if err != nil {
			return fmt.Errorf("failed to generate execution ID: %w", err)
		}
		executionIDs = append(executionIDs, id)
	}
	c.triggerQueue.Remove(ctx, slices.Values(executionIDs))
	c.metrics.recordDiscarded(ctx, len(executionIDs))
	return nil
}

func clampUint32(v int) uint32 { return uint32(max(0, min(v, math.MaxUint32))) }

const workflowCapacitiesFieldNumber = 5 // pb.ConsensusQueueObservation.WorkflowCapacities

// workflowCapacityEntrySize returns the exact protobuf wire size of one WorkflowCapacities map entry.
func workflowCapacityEntrySize(workflowID string, wfCap uint32) int {
	var entry int
	if len(workflowID) > 0 {
		entry += protowire.SizeTag(1) + protowire.SizeBytes(len(workflowID))
	}
	if wfCap != 0 {
		entry += protowire.SizeTag(2) + protowire.SizeVarint(uint64(wfCap))
	}
	return protowire.SizeTag(workflowCapacitiesFieldNumber) + protowire.SizeBytes(entry)
}

// stateWorkflowCapacities returns the capacity of workflows with queued or observed events in the KV state,
// prioritized by earliest queued deadline then highest observed vote count, bounded to maxBytes so Observation
// never exceeds MaxObservationBytes.
func stateWorkflowCapacities(
	capacity triggers.Capacity, observedEvents map[string]*pb.ConsensusQueueObservedEvent, queuedEvents []*pb.ConsensusQueueEvent, maxBytes int,
) map[string]uint32 {
	capacities := make(map[string]uint32)
	var used int
	add := func(workflowID string) bool {
		if _, exists := capacities[workflowID]; exists {
			return true
		}
		wfCap, ok := capacity.PerWorkflow[workflowID]
		if !ok {
			return true
		}
		clamped := clampUint32(wfCap)
		entrySize := workflowCapacityEntrySize(workflowID, clamped)
		if used+entrySize > maxBytes {
			return false
		}
		capacities[workflowID] = clamped
		used += entrySize
		return true
	}

	// Prioritize queued events by earliest deadline so workflows ready to execute get capacity first.
	sortedQueued := slices.Clone(queuedEvents)
	slices.SortFunc(sortedQueued, (*pb.ConsensusQueueEvent).CompareDeadline)
	for _, e := range sortedQueued {
		if !add(e.WorkflowID) {
			return capacities
		}
	}

	// Then prioritize observed events closest to reaching consensus (most votes first).
	for _, h := range slices.SortedFunc(maps.Keys(observedEvents), func(a, b string) int {
		return cmp.Or(cmp.Compare(len(observedEvents[b].NodeIds), len(observedEvents[a].NodeIds)), cmp.Compare(a, b))
	}) {
		if !add(observedEvents[h].WorkflowID) {
			return capacities
		}
	}
	return capacities
}

// assembleEvents adds the local queue's events to obs, in order, up to the observation size limit. It returns the
// events (without timestamps, as they will appear in blobs) to be broadcast.
func (c *consensusQueuePlugin) assembleEvents(
	ctx context.Context, obs *pb.ConsensusQueueObservation, observedEvents map[string]*pb.ConsensusQueueObservedEvent,
	wfCapacities map[string]int,
) ([]*pb.CoordinatedEvent, error) {
	// Account for events we already voted for in KV observed_events so Sorted doesn't stop early and starve fresh events.
	var alreadyVoted int
	myID := uint8(c.onchainCfg.OracleID)
	for _, obsEvent := range observedEvents {
		if slices.Contains(obsEvent.NodeIds, myID) {
			alreadyVoted++
		}
	}

	seenHashes := make(map[string]struct{})
	seenExecIDs := make(map[string]struct{})
	var events []*pb.CoordinatedEvent
	for timelessHash, event := range c.triggerQueue.Sorted(ctx, maxObservedEvents+alreadyVoted, c.maxEventBytes()) {
		if len(obs.Events) >= maxObservedEvents {
			break
		}
		if _, ok := seenHashes[string(timelessHash)]; ok {
			continue // ensure we don't observe duplicate events
		}
		seenHashes[string(timelessHash)] = struct{}{}

		// skip if kv observation exists already
		if obsEvent, ok := observedEvents[string(timelessHash)]; ok {
			if slices.Contains(obsEvent.NodeIds, myID) {
				continue
			}
		}

		execID, err := workflows.GenerateExecutionIDWithTriggerIndex(event.WorkflowID, event.GetEvent().GetEvent().GetId(), int(event.TriggerIndex))
		if err != nil {
			return nil, fmt.Errorf("failed to generate execution ID: %w", err)
		}
		if _, ok := seenExecIDs[execID]; ok {
			continue // ValidateObservation rejects duplicate execution IDs even when TimelessHash differs
		}
		seenExecIDs[execID] = struct{}{}

		events = append(events, event)
		newWF, err := observeEvent(obs, timelessHash, event, wfCapacities)
		if err != nil {
			return nil, err
		}
		// Reserve the worst-case non-zero blob index varint size (Blob=0 encodes to 0 bytes in proto3,
		// whereas broadcastObservationBlobs assigns Blob=0..maxObservedBlobHandles-1).
		obs.Events[len(obs.Events)-1].Blobs[0].Blob = maxObservedBlobHandles - 1

		if observationSize(obs) > c.limits.MaxObservationBytes {
			// too large, remove this one
			events = events[:len(events)-1]
			obs.Events = obs.Events[:len(obs.Events)-1]
			if newWF {
				delete(obs.WorkflowCapacities, event.WorkflowID)
			}
			break
		}
	}
	return events, nil
}

// observationSize returns the encoded size of an observation that grows as events are appended, without sizing every
// event again each time (which would make assembling an observation quadratic).
//
// It uses proto.MarshalOptions.UseCachedSize, which reuses the size a previous Size call stored in each message. That
// is only correct for a message that has not changed since it was sized, so it is not applied to obs itself, which does
// change. Instead it sizes a shallow copy, a new message whose own size was never cached, and which shares obs's fields
// (including any added to the message in the future). The events are unchanged since they were added, so their sizes
// are valid. An event not sized yet has no cached size, and is computed as usual.
//
// Callers must not modify events, or any message inside them, between calls. (Marshaling obs, which does not use
// cached sizes, recomputes and refreshes them, so modifying events afterwards is fine.)
func observationSize(obs *pb.ConsensusQueueObservation) int {
	m := obs.ProtoReflect()
	probe := m.New()
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		probe.Set(fd, v)
		return true
	})
	return proto.MarshalOptions{Deterministic: true, UseCachedSize: true}.Size(probe.Interface())
}

// observeEvent adds the event to the observation and updates the workflow capacities if required.
func observeEvent(
	obs *pb.ConsensusQueueObservation, timelessHash []byte, event *pb.CoordinatedEvent, wfCapacities map[string]int,
) (newWF bool, err error) {
	observedAt, deadline := event.ObservedAt, event.Deadline
	event.ObservedAt, event.Deadline = nil, nil // for consistent hashing

	executionID, err := workflows.GenerateExecutionIDWithTriggerIndex(event.WorkflowID, event.Event.Event.Id, int(event.TriggerIndex))
	if err != nil {
		return false, fmt.Errorf("failed to generate execution ID: %w", err)
	}

	idx := len(obs.Events)
	obs.Events = append(obs.Events, &pb.ConsensusQueueEvent{
		WorkflowID:   event.WorkflowID,
		ExecutionID:  executionID,
		ObservedAt:   observedAt,
		Deadline:     deadline,
		TimelessHash: timelessHash,
		Blobs: []*pb.CoordinatedEventBlobHandle{{
			Blob:    0,
			Element: uint32(idx), //nolint:gosec // G115: an index into at most maxObservedEvents events
		}},
	})

	if _, ok := obs.WorkflowCapacities[event.WorkflowID]; !ok {
		newWF = true
		obs.WorkflowCapacities[event.WorkflowID] = clampUint32(wfCapacities[event.WorkflowID])
	}

	return
}

// broadcastObservationBlobs broadcasts up to maxObservedBlobHandles blobs containing events, and updates the observation.
// It may not be able to broadcast all events, in which case the observed events will be truncated and false returned:
// the events that did not fit in the blobs are dropped, and so are those of a blob that failed to broadcast. The blobs
// that did broadcast are all kept, wherever they are among the failed ones.
// The events are divided between blobs first, so that the blobs can be broadcast concurrently.
// opt: remember blobs so we don't have to rebroadcast events <f+1
// opt: broadcast earlier so we don't block the round live
func (c *consensusQueuePlugin) broadcastObservationBlobs(
	ctx context.Context, obs *pb.ConsensusQueueObservation, blobBroadcaster ocr3_1types.BlobBroadcaster,
	events []*pb.CoordinatedEvent, seqNr uint64,
) (bool, error) {
	if len(events) == 0 {
		return true, nil
	}
	if len(events) != len(obs.Events) {
		return false, errors.New("number of events and observedEvents must match")
	}

	// ends[i] is the index after the last event of blob i. We verified space for maxObservedBlobHandles handles.
	var ends []int
	for start := 0; start < len(events) && len(ends) < maxObservedBlobHandles; {
		n := c.blobPrefix(events[start:])
		if n == 0 {
			break
		}
		start += n
		ends = append(ends, start)
	}
	if len(ends) == 0 {
		c.lggr.Warnw("No events fit in a blob - omitting events from observation", "events", len(events), "blobLimit", c.limits.MaxBlobPayloadBytes)
		obs.Events = obs.Events[:0]
		return false, nil
	}

	handles := make([][]byte, len(ends))
	errs := make([]error, len(ends))
	// At most maxObservedBlobHandles (10, the vault plugin's limit on concurrent broadcasts) are broadcast at once.
	var eg errgroup.Group
	for i, start := 0, 0; i < len(ends); i++ {
		batch := events[start:ends[i]]
		// The events have no timestamps (they are stripped before hashing and broadcasting), so take the blob's
		// deadline from the observation, which retains it, for the expiration hint.
		maxDeadline := latestDeadline(obs.Events[start:ends[i]])
		start = ends[i]
		eg.Go(func() error {
			// Bound each broadcast, so a stalled blob store or peer cannot hold this Observation. A timeout is a failed
			// broadcast: its events are omitted below, which must not fail Observation.
			bcastCtx, cancel := context.WithTimeout(ctx, c.blobOpTimeout())
			defer cancel()
			handles[i], errs[i] = c.broadcastBlob(bcastCtx, blobBroadcaster, batch, maxDeadline, seqNr)
			return nil
		})
	}
	_ = eg.Wait()
	if err := ctx.Err(); err != nil {
		return false, err // cancelled, so there is no point in observing at all
	}

	// Tolerate failed broadcasts since that must not fail Observation (see libocr BlobBroadcaster). The events of a blob
	// that failed are left out, and every blob that made it is kept, with its events, which stay in order.
	kept := make([]*pb.ConsensusQueueEvent, 0, len(obs.Events))
	for i, start := 0, 0; i < len(ends); start, i = ends[i], i+1 {
		if errs[i] != nil {
			c.lggr.Warnw("Failed to broadcast events blob - omitting its events from observation", "blob", i, "events", ends[i]-start, "err", errs[i])
			continue
		}

		blob := len(obs.BlobHandles) // the blob's index: after those kept so far
		obs.BlobHandles = append(obs.BlobHandles, handles[i])
		for j, e := range obs.Events[start:ends[i]] { // point every event at its blob and element
			e.Blobs[0].Blob, e.Blobs[0].Element = uint32(blob), uint32(j) //nolint:gosec // G115: at most maxObservedBlobHandles blobs, and maxObservedEvents events
			kept = append(kept, e)
		}
	}
	if len(kept) == 0 {
		obs.Events = obs.Events[:0]
		return false, nil
	}

	limited := len(kept) < len(obs.Events)
	obs.Events = kept // note: if limited, the caller will fix wfCapacity
	return !limited, nil
}

// errEventsNotSorted rejects an observation whose events are not in CompareDeadline order.
var errEventsNotSorted = errors.New("events must be sorted")

// ValidateObservation checks another node's observation, and counts it when it is rejected.
func (c *consensusQueuePlugin) ValidateObservation(
	ctx context.Context, seqNr uint64, aq ocrtypes.AttributedQuery, ao ocrtypes.AttributedObservation,
	kvReader ocr3_1types.KeyValueStateReader, blobFetcher ocr3_1types.BlobFetcher,
) error {
	err := c.validateObservation(ctx, seqNr, aq, ao, kvReader, blobFetcher)
	if err != nil {
		reason := rejectInvalid
		if errors.Is(err, errEventsNotSorted) {
			reason = rejectUnsorted
		}
		c.metrics.recordRejectedObservation(ctx, reason, ao.Observer)
	}
	return err
}

func (c *consensusQueuePlugin) validateObservation(
	ctx context.Context, _ uint64, _ ocrtypes.AttributedQuery, ao ocrtypes.AttributedObservation,
	kvReader ocr3_1types.KeyValueStateReader, blobFetcher ocr3_1types.BlobFetcher,
) error {
	var obs pb.ConsensusQueueObservation
	err := proto.Unmarshal(ao.Observation, &obs)
	if err != nil {
		return fmt.Errorf("failed to unmarshal observation: %w", err)
	}
	if len(obs.BlobHandles) > maxObservedBlobHandles {
		return fmt.Errorf("blob handles are limited to %d but got %d", maxObservedBlobHandles, len(obs.BlobHandles))
	}
	if obs.Expiration == nil {
		return errors.New("expiration is missing")
	}
	if err = obs.Expiration.CheckValid(); err != nil {
		return fmt.Errorf("invalid expiration: %w", err)
	}
	for i, handle := range obs.BlobHandles {
		if len(handle) > c.blobHandleMarshalledBytesUpperBound {
			return fmt.Errorf("blob handle %d is %d bytes, more than the maximum %d", i, len(handle), c.blobHandleMarshalledBytesUpperBound)
		}
	}

	if obs.KvDrainActive && (len(obs.Events) > 0 || len(obs.BlobHandles) > 0) {
		return fmt.Errorf("KV drain mode reports no new events, but got %d events and %d blob handles", len(obs.Events), len(obs.BlobHandles))
	}

	if len(obs.Events) > maxObservedEvents {
		return fmt.Errorf("events are limited to %d but got %d", maxObservedEvents, len(obs.Events))
	}

	// Inline bytes are limited, so that a peer cannot make everyone carry its junk.
	var inlineBytes int
	for _, event := range obs.Events {
		inlineBytes += len(event.TimelessEvent)
	}
	if inlineBytes > c.inlineBudget {
		return fmt.Errorf("inline events are limited to %d bytes but got %d", c.inlineBudget, inlineBytes)
	}

	// ensure no duplicate execution ID, timelessHash, or blob handle
	execIDs, timelessHashes := make(map[string]struct{}), make(map[string]struct{})
	type blobHandle struct{ blob, element uint32 }
	blobHandles := make(map[blobHandle]struct{})
	for i, event := range obs.Events {
		if _, ok := execIDs[event.ExecutionID]; ok {
			return fmt.Errorf("duplicate workflow execution ID: %s", event.ExecutionID)
		}
		execIDs[event.ExecutionID] = struct{}{}

		timelessHash := string(event.TimelessHash)
		if _, ok := timelessHashes[timelessHash]; ok {
			return fmt.Errorf("duplicate timeless hash: %x", event.TimelessHash)
		}
		timelessHashes[timelessHash] = struct{}{}
		if len(event.Blobs) > 0 {
			// note: validateObservedEvent will ensure there were no other blobs
			bh := blobHandle{event.Blobs[0].Blob, event.Blobs[0].Element}
			if _, ok := blobHandles[bh]; ok {
				return fmt.Errorf("duplicate blob handle in event %d: %d/%d", i, bh.blob, bh.element)
			}
			blobHandles[bh] = struct{}{}
		}
	}

	eg, egCtx := errgroup.WithContext(ctx)
	fetcher := blobCache{fetcher: blobFetcher, timeout: c.blobOpTimeout(), cache: make(map[string]func() ([]byte, error))}
	for i, event := range obs.Events {
		eg.Go(func() error {
			if verr := validateObservedEvent(egCtx, &fetcher, event, obs.BlobHandles); verr != nil {
				return fmt.Errorf("event %d failed validation: %w", i, verr)
			}
			return nil
		})
	}
	if err = eg.Wait(); err != nil {
		return err
	}

	// ensure every event has an entry in the capacity map
	for _, event := range obs.Events {
		if _, ok := obs.WorkflowCapacities[event.WorkflowID]; !ok {
			return fmt.Errorf("missing capacity for workflow ID %s", event.WorkflowID)
		}
	}

	// ensure the capacity map only covers workflows an honest node reports: those with events in this observation,
	// or with observed or queued events in the KV state
	allowed := make(map[string]struct{})
	for _, event := range obs.Events {
		allowed[event.WorkflowID] = struct{}{}
	}
	observedEvents, _, err := readObservedEvents(kvReader)
	if err != nil {
		return fmt.Errorf("failed to read observed events: %w", err)
	}
	for _, event := range observedEvents {
		allowed[event.WorkflowID] = struct{}{}
	}
	queuedEvents, err := readQueuedEvents(kvReader)
	if err != nil {
		return fmt.Errorf("failed to read queued events: %w", err)
	}
	for _, event := range queuedEvents {
		allowed[event.WorkflowID] = struct{}{}
	}
	for wf := range obs.WorkflowCapacities {
		if _, ok := allowed[wf]; !ok {
			return fmt.Errorf("unexpected capacity for workflow ID %s", wf)
		}
	}

	// wait to do this since we depend on every event being valid
	if !slices.IsSortedFunc(obs.Events, (*pb.ConsensusQueueEvent).CompareDeadline) {
		return errEventsNotSorted
	}

	return nil
}

func validateObservedEvent(ctx context.Context, fetcher *blobCache, event *pb.ConsensusQueueEvent, blobHandles [][]byte) error {
	if event.WorkflowID == "" {
		return errors.New("event workflow id is missing")
	}
	if _, err := types.WorkflowIDFromHex(event.WorkflowID); err != nil { // the format an execution requires, which also bounds its length
		return fmt.Errorf("invalid event workflow id: %w", err)
	}
	if event.ExecutionID == "" {
		return errors.New("event execution id is missing") // (the exact value is checked against the blob below)
	}
	if event.ObservedAt == nil {
		return errors.New("event observation ts is missing")
	} else if err := event.ObservedAt.CheckValid(); err != nil {
		return fmt.Errorf("invalid event observation ts: %w", err)
	}
	if event.Deadline == nil {
		return errors.New("event deadline is missing")
	} else if err := event.Deadline.CheckValid(); err != nil {
		return fmt.Errorf("invalid event deadline: %w", err)
	}
	if len(event.TimelessHash) == 0 {
		return errors.New("event blob hash is missing")
	} else if len(event.TimelessHash) != sha256.Size {
		return fmt.Errorf("event blob hash must be %d bytes but got %d", sha256.Size, len(event.TimelessHash))
	}

	var (
		coordEvent *pb.CoordinatedEvent
		pbBytes    []byte
		kind       = "blob"
	)
	if event.TimelessEvent != nil {
		// Inline: the event is in the observation, so there is nothing to fetch.
		kind = "inline"
		if len(event.Blobs) > 0 {
			return errors.New("event is inline, but has blobs")
		}
		coordEvent = &pb.CoordinatedEvent{}
		pbBytes = event.TimelessEvent
		if err := proto.Unmarshal(pbBytes, coordEvent); err != nil {
			return fmt.Errorf("failed to unmarshal inline event: %w", err)
		}
	} else {
		if len(event.Blobs) == 0 {
			return errors.New("event blob is missing")
		}
		if len(event.Blobs) > 1 {
			return errors.New("event has more than one blob")
		}

		blobIdx := int(event.Blobs[0].Blob)
		if blobIdx >= len(blobHandles) {
			return fmt.Errorf("event blob index %d is out of range", blobIdx)
		}

		var err error
		coordEvent, pbBytes, err = fetchCoordinatedEventFromBlob(ctx, fetcher, blobHandles[blobIdx], int(event.Blobs[0].Element))
		if err != nil {
			return fmt.Errorf("failed to fetch event from blob: %w", err)
		} else if coordEvent == nil {
			return errors.New("failed to fetch event from blob: event is nil")
		}
	}
	if coordEvent.GetEvent().GetEvent() == nil {
		return errors.New("blob trigger event is missing")
	}

	if coordEvent.WorkflowID != event.WorkflowID {
		return fmt.Errorf("%s workflow ID %s does not match event workflow ID %s", kind, coordEvent.WorkflowID, event.WorkflowID)
	}
	executionID, err := workflows.GenerateExecutionIDWithTriggerIndex(event.WorkflowID, coordEvent.GetEvent().GetEvent().GetId(), int(coordEvent.TriggerIndex))
	if err != nil {
		return fmt.Errorf("failed to generate execution ID: %w", err)
	}
	if executionID != event.ExecutionID {
		return fmt.Errorf("%s derived execution ID %s does not match event execution ID %s", kind, executionID, event.ExecutionID)
	}

	if coordEvent.ObservedAt != nil {
		return fmt.Errorf("%s observation timestamp is not nil: %v", kind, coordEvent.ObservedAt)
	}
	if coordEvent.Deadline != nil {
		return fmt.Errorf("%s deadline timestamp is not nil: %v", kind, coordEvent.Deadline)
	}

	if shaSum := sha256.Sum256(pbBytes); !bytes.Equal(shaSum[:], event.TimelessHash) {
		return fmt.Errorf("%s hash %x does not match observation hash %x", kind, shaSum, event.TimelessHash)
	}

	return nil
}

func (c *consensusQueuePlugin) ObservationQuorum(
	_ context.Context, _ uint64, _ ocrtypes.AttributedQuery, aos []ocrtypes.AttributedObservation,
	_ ocr3_1types.KeyValueStateReader, _ ocr3_1types.BlobFetcher,
) (quorumReached bool, err error) {
	return quorumhelper.ObservationCountReachesObservationQuorum(quorumhelper.QuorumTwoFPlusOne, c.onchainCfg.N, c.onchainCfg.F, aos), nil
}

func (c *consensusQueuePlugin) StateTransition(
	ctx context.Context, _ uint64, _ ocrtypes.AttributedQuery, aos []ocrtypes.AttributedObservation,
	kvReaderWriter ocr3_1types.KeyValueStateReadWriter, _ ocr3_1types.BlobFetcher,
) (ocr3_1types.ReportsPlusPrecursor, error) {
	// Aggregating the observations (CPU) and loading the state (KV) are independent, so they overlap: this takes
	// about 9ms off a 43ms full round at N=31. Wait returns only when both are done, so neither outlives the call.
	var (
		obs   observations
		state kvState
		eg    errgroup.Group
	)
	eg.Go(func() error {
		obs.aggregate(ctx, c.onchainCfg.F, aos) // reports cancellation as its error, so a partial result is never used
		if obs.err != nil {
			return fmt.Errorf("failed to aggregate observations: %w", obs.err)
		}
		return nil
	})
	eg.Go(func() error {
		if err := state.loadFrom(kvReaderWriter); err != nil {
			return fmt.Errorf("failed to read state: %w", err)
		}
		return nil
	})
	if err := eg.Wait(); err != nil {
		return nil, err
	}

	// update state
	state.pruneExpiredObservations(obs.medianExpiration)
	var queuedTimelessHashes []string // eligible for pruning later if necessary
	var admitted int
	if obs.kvDrain {
		state.pruneObservations(c.onchainCfg.F)
		// Recovery: nothing new is added, and everything queued is taken, whatever the capacity.
		state.popConsensusEvents(c.onchainCfg.F, math.MaxInt32, state.queuedWorkflowCapacities(math.MaxUint32), obs.medianExpiration, c.limits.MaxKeyValueModifiedKeysPlusValuesBytes, true)
	} else {
		state.addObservedEvents(c.onchainCfg.F, obs.newObservedEvents, obs.observedBlobs, func(event *pb.ConsensusQueueEvent) {
			queuedTimelessHashes = append(queuedTimelessHashes, string(event.TimelessHash))
			admitted++
		})
		state.pruneObservations(c.onchainCfg.F)
		state.popConsensusEvents(c.onchainCfg.F, int(obs.fPlus1thCap), obs.fPlus1thCapPerWF, obs.medianExpiration, c.limits.MaxKeyValueModifiedKeysPlusValuesBytes, false)
	}
	state.pruneObservedToFit(c.limits.MaxKeyValueModifiedKeysPlusValuesBytes)
	state.pruneBlobHandlesToFit(c.onchainCfg.F, c.limits.MaxKeyValueModifiedKeysPlusValuesBytes, true)
	state.pruneQueuedToFit(queuedTimelessHashes, c.limits.MaxKeyValueModifiedKeysPlusValuesBytes)
	state.pruneConsensusToFit(queuedTimelessHashes, c.limits.MaxKeyValueModifiedKeysPlusValuesBytes)
	state.recordDecided(obs.medianExpiration, c.limits.MaxKeyValueModifiedKeysPlusValuesBytes)

	writer := &stateWriter{kv: kvReaderWriter}
	if err := state.writeTo(writer); err != nil {
		return nil, err
	}
	c.recordTransition(ctx, &state, writer, admitted)
	c.metrics.recordQuorumMargin(ctx, len(aos), c.onchainCfg.F)

	// no report to return, executions start when committed
	return nil, nil
}

// recordTransition records what a state transition did, once its state is written.
func (c *consensusQueuePlugin) recordTransition(ctx context.Context, state *kvState, writer *stateWriter, admitted int) {
	t := transition{
		admitted:   admitted,
		consensus:  len(state.consensusEvents),
		stats:      state.stats,
		observed:   len(state.observedEvents),
		queuedByWF: make(map[string]int),
		stateBytes: map[string]int{
			stateObserved:  writer.sizes[observedEventsKey],
			stateQueued:    writer.sizes[queuedEventsKey],
			stateConsensus: writer.sizes[consensusEventsKey],
			stateBlobs:     writer.sizes[blobHandlesKey],
		},
	}
	if n, ok := writer.sizes[decidedEventsKey]; ok { // only in rounds that change it
		t.stateBytes[stateDecided] = n
	}
	for _, event := range state.queuedEvents {
		t.queuedByWF[event.WorkflowID]++
	}
	c.metrics.recordTransition(ctx, t, c.triggerCoordinator.WorkflowOrg)
}

type observations struct {
	medianExpiration time.Time
	fPlus1thCap      uint32
	fPlus1thCapPerWF map[string]uint32 // wf ID -> capacity
	// kvDrain is whether the KV drain recovery mode is on: F+1 nodes say so, so at least one of them is honest. A faulty
	// node alone can neither start it nor stop it. Near either end of the window nodes may disagree, and this decides.
	kvDrain           bool
	newObservedEvents map[string]*pb.ConsensusQueueObservedEvent // key: timeless hash
	observedBlobs     voterBlobs

	err error
}

func (res *observations) aggregate(ctx context.Context, f int, aos []ocrtypes.AttributedObservation) {
	res.fPlus1thCapPerWF = make(map[string]uint32)
	res.newObservedEvents = make(map[string]*pb.ConsensusQueueObservedEvent)
	res.observedBlobs = make(voterBlobs)

	// normalize the order, so that the outcome never depends on the order observations arrive in
	if len(aos) <= f { // quorum guarantees more, but never index out of range
		res.err = fmt.Errorf("need more than F=%d observations but got %d", f, len(aos))
		return
	}
	aos = slices.SortedFunc(slices.Values(aos), func(a, b ocrtypes.AttributedObservation) int { return cmp.Compare(a.Observer, b.Observer) })

	expirations := make([]*timestamppb.Timestamp, 0, len(aos))
	drainVotes := 0
	capacities := make([]uint32, 0, len(aos))
	wfCapacities := make(map[string][]uint32)
	for _, ao := range aos {
		if err := ctx.Err(); err != nil { // a cancelled aggregation is partial, so it must never look successful
			res.err = err
			return
		}
		var obs pb.ConsensusQueueObservation
		err := proto.Unmarshal(ao.Observation, &obs)
		if err != nil {
			res.err = fmt.Errorf("failed to unmarshal observation from oracle %d: %w", ao.Observer, err)
			return
		}
		expirations = append(expirations, obs.Expiration)
		if obs.KvDrainActive {
			drainVotes++
		}
		capacities = append(capacities, obs.Capacity)
		for wf, c := range obs.WorkflowCapacities {
			wfCapacities[wf] = append(wfCapacities[wf], c)
		}
		for _, event := range obs.Events {
			if err2 := ctx.Err(); err2 != nil {
				res.err = err2
				return
			}
			res.addEvent(ao.Observer, event, obs.BlobHandles)
		}
	}
	// An event carried inline needs no blob: drop the refs collected from voters that had one.
	for hash, event := range res.newObservedEvents {
		if event.TimelessEvent != nil {
			delete(res.observedBlobs, hash)
		}
	}
	res.medianExpiration = medianTimestamp(expirations).AsTime()
	res.kvDrain = drainVotes > f

	// If we used median, then honest nodes reporting reduced capacity would not be able to keep up.
	// Instead, we use the F+1th lowest value - the least honest value.
	res.fPlus1thCap = slices.Sorted(slices.Values(capacities))[f]
	for wf, caps := range wfCapacities {
		// A node that did not report a workflow counts as zero capacity. Otherwise up to F nodes (faulty, or just
		// without the workflow) could omit it and leave too few reports to ever run it.
		caps = append(caps, make([]uint32, len(aos)-len(caps))...)
		res.fPlus1thCapPerWF[wf] = slices.Sorted(slices.Values(caps))[f]
	}
}

// addEvent adds the observed event to the observation set, either merging it into an existing event or creating a new one.
func (res *observations) addEvent(obs commontypes.OracleID, event *pb.ConsensusQueueEvent, blobHandles [][]byte) {
	if len(event.Blobs) > 0 {
		// Validation ensures the index is in range; do not panic if a future caller skips it.
		if blobIdx := int(event.Blobs[0].Blob); blobIdx < len(blobHandles) {
			res.observedBlobs.add(string(event.TimelessHash), uint8(obs), string(blobHandles[blobIdx]), event.Blobs[0].Element)
		}
	}
	aggregated, ok := res.newObservedEvents[string(event.TimelessHash)]
	if !ok {
		res.newObservedEvents[string(event.TimelessHash)] = &pb.ConsensusQueueObservedEvent{
			WorkflowID:    event.WorkflowID,
			ExecutionID:   event.ExecutionID,
			NodeIds:       []uint8{uint8(obs)},
			ObservedAts:   []*timestamppb.Timestamp{event.ObservedAt},
			Deadlines:     []*timestamppb.Timestamp{event.Deadline},
			TimelessEvent: event.TimelessEvent,
			Blobs:         nil, // res.observedBlobs tracks these while in memory
		}
	} else {
		// note: trigger event and workflow ID alignment is ensured by ValidateObservation
		aggregated.NodeIds = append(aggregated.NodeIds, uint8(obs))
		aggregated.ObservedAts = append(aggregated.ObservedAts, event.ObservedAt)
		aggregated.Deadlines = append(aggregated.Deadlines, event.Deadline)
		if aggregated.TimelessEvent == nil {
			aggregated.TimelessEvent = event.TimelessEvent
		}
		// note: res.observedBlobs tracks blobs while in memory
	}
}

func (c *consensusQueuePlugin) Committed(ctx context.Context, _ uint64, kvReader ocr3_1types.KeyValueStateReader) error {
	_, err := c.commitState(ctx, kvReader)
	return err
}

// commitState executes the consensus events, and remove events from the trigger queue that have been queued or executed.
// Starting an execution is best effort: once an event is in consensus, it leaves the local queue whether or not starting
// it succeeds, and a failure is only logged. (Committed and the next Observation each try, as consensus events stay in
// KV until the next StateTransition, but the queue never holds an event to retry it.)
//
// It also removes the decided events. consensus_events holds only the latest round, so without them a node that skipped
// the rounds deciding an event (a follower that lost a round to state sync sits out its epoch) would keep it, and
// observe it again every round until its deadline.
func (c *consensusQueuePlugin) commitState(ctx context.Context, kvReader ocr3_1types.KeyValueStateReader) ([]*pb.ConsensusQueueEvent, error) {
	consensusEvents, blobHandles, err := readConsensusState(kvReader)
	if err != nil {
		return nil, fmt.Errorf("failed to read consensus state: %w", err)
	}

	done := make(chan struct{})
	defer func() { <-done }()
	go c.tryStartExecutions(ctx, done, consensusEvents, blobHandles)

	c.triggerQueue.Remove(ctx, func(yield func(string) bool) {
		for _, e := range consensusEvents {
			if !yield(e.ExecutionID) {
				break
			}
		}
	})
	queuedEvents, err := readQueuedEvents(kvReader)
	if err != nil {
		return nil, fmt.Errorf("failed to read queued events: %w", err)
	}
	c.triggerQueue.Remove(ctx, func(yield func(string) bool) {
		for _, e := range queuedEvents {
			if !yield(e.ExecutionID) {
				break
			}
		}
	})

	decidedEvents, _, err := readDecidedEvents(kvReader)
	if err != nil {
		return nil, err
	}
	// This round's consensus events are already gone, so what this removes was decided in a round this node skipped.
	caughtUp := c.triggerQueue.Remove(ctx, func(yield func(string) bool) {
		for _, e := range decidedEvents {
			if !yield(e.ExecutionId) {
				break
			}
		}
	})
	c.metrics.recordCaughtUp(ctx, caughtUp)
	return queuedEvents, nil
}

// tryStartExecutions calls StartExecution asynchronously on the corresponding engine for each trigger event.
// It is idempotent, thus safe to call from Observation and Committed.
func (c *consensusQueuePlugin) tryStartExecutions(ctx context.Context, done chan struct{}, consensusEvents []*pb.ConsensusQueueEvent, blobHandles [][]byte) {
	defer close(done)
	fetcher := blobCache{fetcher: c.blobBroadcastFetcher, timeout: c.blobOpTimeout(), cache: make(map[string]func() ([]byte, error))}
	var wg sync.WaitGroup
	for _, consensusEvent := range consensusEvents {
		wg.Add(1)
		// The commit's ctx is used throughout, not the one that the goroutine for the event is given, which ends with it.
		// Attempts to read the event's blobs outlive it, and share the fetch of a blob with other events.
		c.eng.GoCtx(ctx, func(context.Context) {
			defer wg.Done()

			if err2 := c.tryStartExecution(ctx, &fetcher, consensusEvent, blobHandles); err2 != nil {
				c.lggr.Errorw("Failed to execute event", "executionID", consensusEvent.ExecutionID, "err", err2)
				return
			}
		})
	}

	wg.Wait()
}

func (c *consensusQueuePlugin) tryStartExecution(ctx context.Context, fetcher *blobCache, consensusEvent *pb.ConsensusQueueEvent, blobHandles [][]byte) error {
	pbEvent, err := c.fetchEvent(ctx, fetcher, consensusEvent, blobHandles)
	if err != nil {
		return err
	}

	// fill in medianized timestamps
	pbEvent.ObservedAt = consensusEvent.ObservedAt
	pbEvent.Deadline = consensusEvent.Deadline

	var event triggers.CoordinatedEvent
	if err := event.FromProto(pbEvent); err != nil {
		return fmt.Errorf("failed to convert CoordinatedEvent from proto: %w", err)
	}

	// StartExecution returns once the execution has started, not when it finishes.
	return c.triggerCoordinator.StartExecution(ctx, event)
}

// fetchEvent returns the event from the first of its blobs to provide it. Any blob will do, since each holds the same
// event, but not every voter's blob is to be relied on: one may be slow, expired, or gone. So they are all tried at
// once, which means that a bad one cannot hold up a good one, however it sorts.
//
// The attempts that are not needed are left to finish, not cancelled, because the cache shares one fetch of a blob
// between every event that uses it. A cancellation is not kept as the result (see blobCache.fetchBlob), but cancelling
// would still make the others sharing the fetch start it again. So ctx must outlive this event: it is the commit's,
// which they end with.
func (c *consensusQueuePlugin) fetchEvent(ctx context.Context, fetcher *blobCache, consensusEvent *pb.ConsensusQueueEvent, blobHandles [][]byte) (*pb.CoordinatedEvent, error) {
	if len(consensusEvent.TimelessEvent) > 0 {
		// Inline: the event came with the observation, so there is no blob to fetch.
		var event pb.CoordinatedEvent
		if err := proto.Unmarshal(consensusEvent.TimelessEvent, &event); err != nil {
			return nil, fmt.Errorf("failed to unmarshal inline event: %w", err)
		}
		return &event, nil
	}

	type result struct {
		event *pb.CoordinatedEvent
		err   error
	}
	results := make(chan result, len(consensusEvent.Blobs)) // buffered, so that attempts that are late do not block

	var attempts int
	for _, blob := range consensusEvent.Blobs {
		if int(blob.Blob) >= len(blobHandles) {
			c.lggr.Errorw("Blob handle index out of bounds", "index", int(blob.Blob), "len", len(blobHandles))
			continue
		}

		attempts++
		handle, element := blobHandles[blob.Blob], int(blob.Element)
		c.eng.GoCtx(ctx, func(ctx context.Context) {
			event, _, err := fetchCoordinatedEventFromBlob(ctx, fetcher, handle, element)
			if err != nil {
				c.lggr.Debugw("Failed to fetch event from blob", "handle", handle, "index", element, "err", err)
			}
			results <- result{event, err}
		})
	}

	var errs []error
	for range attempts {
		r := <-results
		if r.err == nil {
			return r.event, nil
		}
		errs = append(errs, r.err)
	}
	return nil, fmt.Errorf("failed to fetch blob from all %d handles: %w", len(consensusEvent.Blobs), errors.Join(errs...))
}

func (c *consensusQueuePlugin) Reports(ctx context.Context, _ uint64, _ ocr3_1types.ReportsPlusPrecursor) ([]ocr3types.ReportPlus[[]byte], error) {
	return nil, nil
}

func (c *consensusQueuePlugin) ShouldAcceptAttestedReport(ctx context.Context, _ uint64, _ ocr3types.ReportWithInfo[[]byte]) (bool, error) {
	return false, nil
}

func (c *consensusQueuePlugin) ShouldTransmitAcceptedReport(ctx context.Context, _ uint64, _ ocr3types.ReportWithInfo[[]byte]) (bool, error) {
	return false, nil
}
