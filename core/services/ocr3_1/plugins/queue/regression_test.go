package queue

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"google.golang.org/protobuf/types/known/wrapperspb"

	"github.com/smartcontractkit/libocr/commontypes"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/capabilities/pb"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/metrics"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink-common/pkg/workflows"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocr3_1/plugins/queue/queuepb"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/monitoring"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/v2/triggers"
)

// capCoordinator is a Coordinator stub that returns a configurable Capacity snapshot.
type capCoordinator struct {
	noopCoordinator
	cap triggers.Capacity
}

func (c capCoordinator) AvailableCapacity(context.Context) (triggers.Capacity, error) {
	return c.cap, nil
}

// limitCheckingKV wraps memKV and enforces libocr's SemanticOCR3_1KeyValueDatabase write limits:
// per-value MaxMaxKeyValueValueBytes, MaxKeyValueModifiedKeys, and MaxKeyValueModifiedKeysPlusValuesBytes.
type limitCheckingKV struct {
	memKV
	maxKeys       int
	maxTotalBytes int

	written map[string][]byte
}

func newLimitCheckingKV(base memKV, maxKeys, maxTotalBytes int) *limitCheckingKV {
	if base == nil {
		base = memKV{}
	}
	return &limitCheckingKV{
		memKV:         base,
		maxKeys:       maxKeys,
		maxTotalBytes: maxTotalBytes,
		written:       make(map[string][]byte),
	}
}

func (l *limitCheckingKV) Write(k, v []byte) error {
	if len(v) > ocr3_1types.MaxMaxKeyValueValueBytes {
		return fmt.Errorf("value length %d exceeds maximum %d", len(v), ocr3_1types.MaxMaxKeyValueValueBytes)
	}
	l.written[string(k)] = append([]byte(nil), v...)
	if len(l.written) > l.maxKeys {
		return fmt.Errorf("modified keys %d exceeds limit %d", len(l.written), l.maxKeys)
	}
	var total int
	for wk, wv := range l.written {
		total += len(wk) + len(wv)
	}
	if total > l.maxTotalBytes {
		return fmt.Errorf("modified keys+values %d exceeds limit %d", total, l.maxTotalBytes)
	}
	return l.memKV.Write(k, v)
}

// realisticBlobHandle encodes a valid ocr3_1types.BlobHandle (LightCertifiedBlob variant)
// with the specified ID, payload length, expirySeqNr, submitter, and Ed25519 signature count.
func realisticBlobHandle(t testing.TB, id uint64, payloadLen, expirySeqNr uint64, submitter uint32, numSigs int) []byte {
	t.Helper()
	var seed [8]byte
	binary.BigEndian.PutUint64(seed[:], id)
	root := sha256.Sum256(seed[:])

	var pbBytes []byte
	pbBytes = protowire.AppendTag(pbBytes, 1, protowire.BytesType)
	pbBytes = protowire.AppendBytes(pbBytes, root[:])
	if payloadLen > 0 {
		pbBytes = protowire.AppendTag(pbBytes, 2, protowire.VarintType)
		pbBytes = protowire.AppendVarint(pbBytes, payloadLen)
	}
	if expirySeqNr > 0 {
		pbBytes = protowire.AppendTag(pbBytes, 3, protowire.VarintType)
		pbBytes = protowire.AppendVarint(pbBytes, expirySeqNr)
	}
	if submitter > 0 {
		pbBytes = protowire.AppendTag(pbBytes, 4, protowire.VarintType)
		pbBytes = protowire.AppendVarint(pbBytes, uint64(submitter))
	}
	sigBytes := make([]byte, ed25519.SignatureSize)
	for i := range numSigs {
		var sigMsg []byte
		sigMsg = protowire.AppendTag(sigMsg, 1, protowire.BytesType)
		sigMsg = protowire.AppendBytes(sigMsg, sigBytes)
		if i > 0 {
			sigMsg = protowire.AppendTag(sigMsg, 2, protowire.VarintType)
			sigMsg = protowire.AppendVarint(sigMsg, uint64(i))
		}
		pbBytes = protowire.AppendTag(pbBytes, 5, protowire.BytesType)
		pbBytes = protowire.AppendBytes(pbBytes, sigMsg)
	}

	raw := append([]byte{1}, pbBytes...) // variant tag 1 = LightCertifiedBlob
	var bh ocr3_1types.BlobHandle
	require.NoError(t, bh.UnmarshalBinary(raw), "generated handle must be a valid libocr BlobHandle")
	return raw
}

// realisticMemBlobs returns realistic N-signer LightCertifiedBlob handles from BroadcastBlob.
type realisticMemBlobs struct {
	t       testing.TB
	numSigs int

	mu       sync.Mutex
	nextID   uint64
	byHandle map[string][]byte
}

func (m *realisticMemBlobs) BroadcastBlob(_ context.Context, payload []byte, hint ocr3_1types.BlobExpirationHint) (ocr3_1types.BlobHandle, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextID++
	var expiry uint64
	if h, ok := hint.(ocr3_1types.BlobExpirationHintSequenceNumber); ok {
		expiry = h.SeqNr
	}
	raw := realisticBlobHandle(m.t, m.nextID, uint64(len(payload)), expiry, 0, m.numSigs)
	var bh ocr3_1types.BlobHandle
	if err := bh.UnmarshalBinary(raw); err != nil {
		return ocr3_1types.BlobHandle{}, err
	}
	if m.byHandle == nil {
		m.byHandle = make(map[string][]byte)
	}
	m.byHandle[string(raw)] = payload
	return bh, nil
}

func (m *realisticMemBlobs) FetchBlob(_ context.Context, h ocr3_1types.BlobHandle) ([]byte, error) {
	raw, err := h.MarshalBinary()
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.byHandle[string(raw)]
	if !ok {
		return nil, errors.New("unknown blob handle")
	}
	return p, nil
}

// TestObservationBoundsWorkflowCapacities asserts the workflow-capacities map is bounded at libocr's
// maximum limits (MaxObservationBytes = 512 KiB, MaxKeyValueModifiedKeysPlusValuesBytes = 10 MiB):
// Observation pre-populates obs.WorkflowCapacities for every registered workflow in KV state, and an
// unbounded map would make libocr reject every honest observation, in normal and KV drain recovery
// mode alike.
func TestObservationBoundsWorkflowCapacities(t *testing.T) {
	t.Parallel()

	// 7,500 distinct workflows fit easily in queued_events (<= 2 MiB) but their WorkflowCapacities
	// map entries (~72 B each = ~540 KiB) exceed libocr's hard MaxMaxObservationBytes (512 KiB).
	const numWorkflows = 7500
	perWF := make(map[string]int, numWorkflows)
	st := newKVState()
	h := handleBytes(1)
	for i := range numWorkflows {
		wf := hexID("wf", i)
		perWF[wf] = 1
		hash := sha256.Sum256([]byte(fmt.Sprintf("evt-%d", i)))
		st.queuedEvents.push(&pb.ConsensusQueueEvent{
			WorkflowID:   wf,
			ExecutionID:  hexID("exec", i),
			ObservedAt:   ts(1000),
			Deadline:     ts(2000),
			TimelessHash: hash[:],
		})
		st.queuedBlobs.add(string(hash[:]), string(h), 0)
	}
	require.LessOrEqual(t, st.sizeOfQueuedEvents(), maxKeyValueValueBytes, "precondition: queued_events fits in 2 MiB KV value")
	require.LessOrEqual(t, st.sizeOf(), ocr3_1types.MaxMaxKeyValueModifiedKeysPlusValuesBytes, "precondition: state fits in 10 MiB KV limit")

	kv := memKV{}
	require.NoError(t, st.writeTo(&stateWriter{kv: kv}))

	newMaxLimitPlugin := func(drain bool) *consensusQueuePlugin {
		maxLimits := ocr3_1types.ReportingPluginLimits{
			MaxObservationBytes:                             ocr3_1types.MaxMaxObservationBytes,
			MaxKeyValueModifiedKeys:                         ocr3_1types.MaxMaxKeyValueModifiedKeys,
			MaxKeyValueModifiedKeysPlusValuesBytes:          ocr3_1types.MaxMaxKeyValueModifiedKeysPlusValuesBytes,
			MaxBlobPayloadBytes:                             ocr3_1types.MaxMaxBlobPayloadBytes,
			MaxPerOracleUnexpiredBlobCount:                  1000,
			MaxPerOracleUnexpiredBlobCumulativePayloadBytes: 100 << 20,
		}
		require.NoError(t, queuepb.ValidateConfig(maxLimits))
		require.NoError(t, queuepb.ValidateForDon(maxLimits, 31, 10))
		p := newConsensusQueuePlugin(
			logger.Test(t),
			ocr3types.ReportingPluginConfig{N: 31, F: 10, OracleID: 0, EstimatedRoundInterval: time.Second},
			maxLimits,
			capCoordinator{cap: triggers.Capacity{Global: 100, PerWorkflow: perWF}},
			sliceQueue{},
			func(context.Context) (time.Duration, error) { return time.Minute, nil },
			&memBlobs{},
			testMetrics(t),
		)
		if drain {
			p.kvDrain = func(context.Context, time.Time) (bool, error) { return true, nil }
		}
		return p
	}

	t.Run("normal mode exceeds MaxMaxObservationBytes even with zero new events", func(t *testing.T) {
		t.Parallel()
		p := newMaxLimitPlugin(false)
		obsBytes, err := p.Observation(t.Context(), 1, ocrtypes.AttributedQuery{}, kv, &memBlobs{})
		require.NoError(t, err)
		assert.LessOrEqual(t, len(obsBytes), p.limits.MaxObservationBytes,
			"Observation must never exceed MaxObservationBytes (%d), otherwise libocr rejects it and halts consensus",
			p.limits.MaxObservationBytes)
	})

	t.Run("KV drain recovery mode also exceeds MaxMaxObservationBytes despite ignoring WorkflowCapacities", func(t *testing.T) {
		t.Parallel()
		p := newMaxLimitPlugin(true)
		obsBytes, err := p.Observation(t.Context(), 1, ocrtypes.AttributedQuery{}, kv, &memBlobs{})
		require.NoError(t, err)
		assert.LessOrEqual(t, len(obsBytes), p.limits.MaxObservationBytes,
			"KV drain recovery Observation must stay within MaxObservationBytes (%d) so the DON can recover",
			p.limits.MaxObservationBytes)
	})
}

// TestStateTransitionRespectsKVLimits covers configurations accepted by queuepb.ValidateConfig where
// MaxKeyValueModifiedKeysPlusValuesBytes < 6 MiB. Setting it to libocr's 10 MiB maximum exercises the
// other side: 4 * MaxMaxKeyValueValueBytes (8 MiB) < 10 MiB and 2 * 2 MiB (4 MiB) < 5 MiB.
func TestStateTransitionRespectsKVLimits(t *testing.T) {
	t.Parallel()

	t.Run("StateTransition exceeds MaxKeyValueModifiedKeysPlusValuesBytes when newly queued events are popped into consensus", func(t *testing.T) {
		t.Parallel()

		const maxTotalBytes = 256 << 10 // 256 KiB: valid under queuepb.ValidateConfig
		cfgLimits := ocr3_1types.ReportingPluginLimits{
			MaxObservationBytes:                             ocr3_1types.MaxMaxObservationBytes,
			MaxKeyValueModifiedKeys:                         numKVKeys,
			MaxKeyValueModifiedKeysPlusValuesBytes:          maxTotalBytes,
			MaxBlobPayloadBytes:                             ocr3_1types.MaxMaxBlobPayloadBytes,
			MaxPerOracleUnexpiredBlobCount:                  1000,
			MaxPerOracleUnexpiredBlobCumulativePayloadBytes: 100 << 20,
		}
		require.NoError(t, queuepb.ValidateConfig(cfgLimits))
		require.NoError(t, queuepb.ValidateForDon(cfgLimits, 4, 1))

		// Fill queued_events to ~65% of maxTotalBytes with a zero-capacity workflow (wfStalled).
		wfStalled := hexID("wf-stalled", 0)
		wfActive := hexID("wf-active", 0)
		st := newKVState()
		hOld := realisticBlobHandle(t, 1, 1024, 1000, 0, 3)
		for i := range 1050 {
			hash := sha256.Sum256([]byte(fmt.Sprintf("old-%d", i)))
			st.queuedEvents.push(&pb.ConsensusQueueEvent{
				WorkflowID:   wfStalled,
				ExecutionID:  hexID("old-exec", i),
				ObservedAt:   ts(1000),
				Deadline:     ts(5000),
				TimelessHash: hash[:],
			})
			st.queuedBlobs.add(string(hash[:]), string(hOld), uint32(i))
		}
		require.Greater(t, st.sizeOfQueuedEvents(), maxTotalBytes/2, "precondition: old queued_events > 50%% of maxTotalBytes")
		require.Less(t, st.sizeOf(), maxTotalBytes, "precondition: initial KV state fits")

		baseKV := memKV{}
		require.NoError(t, st.writeTo(&stateWriter{kv: baseKV}))

		// Round R: 2F+1 = 3 nodes observe 500 new events for wfActive (which has full capacity).
		// popConsensusEvents pops them into consensus_events; consensus+blobs <= maxTotalBytes/2 passes
		// trimConsensusEvents, while oldQueued+consensus+blobs > maxTotalBytes. pruneQueuedToFit cannot
		// find those newlyQueued events in s.queuedEvents, so writeTo exceeds maxTotalBytes.
		newEvents := make([]*pb.ConsensusQueueEvent, 500)
		for i := range newEvents {
			hash := sha256.Sum256([]byte(fmt.Sprintf("new-%d", i)))
			newEvents[i] = &pb.ConsensusQueueEvent{
				WorkflowID:   wfActive,
				ExecutionID:  hexID("new-exec", i),
				ObservedAt:   ts(1000),
				Deadline:     ts(4000),
				TimelessHash: hash[:],
				Blobs:        []*pb.CoordinatedEventBlobHandle{{Blob: 0, Element: uint32(i)}},
			}
		}
		aos := make([]ocrtypes.AttributedObservation, 0, 3)
		for oracle := range commontypes.OracleID(3) {
			obs := &pb.ConsensusQueueObservation{
				Events:             newEvents,
				BlobHandles:        [][]byte{realisticBlobHandle(t, 100+uint64(oracle), 1024, 1000, uint32(oracle), 3)},
				Expiration:         ts(1500),
				Capacity:           1000,
				WorkflowCapacities: map[string]uint32{wfStalled: 0, wfActive: 1000},
			}
			b, err := proto.MarshalOptions{Deterministic: true}.Marshal(obs)
			require.NoError(t, err)
			aos = append(aos, ocrtypes.AttributedObservation{Observer: oracle, Observation: b})
		}

		p := newConsensusQueuePlugin(
			logger.Test(t),
			ocr3types.ReportingPluginConfig{N: 4, F: 1, OracleID: 0, EstimatedRoundInterval: time.Second},
			cfgLimits, noopCoordinator{}, sliceQueue{},
			func(context.Context) (time.Duration, error) { return time.Minute, nil }, &memBlobs{}, testMetrics(t),
		)

		kv := newLimitCheckingKV(baseKV, cfgLimits.MaxKeyValueModifiedKeys, cfgLimits.MaxKeyValueModifiedKeysPlusValuesBytes)
		_, err := p.StateTransition(t.Context(), 2, ocrtypes.AttributedQuery{}, aos, kv, &memBlobs{})
		require.NoError(t, err, "StateTransition must enforce MaxKeyValueModifiedKeysPlusValuesBytes so libocr never rejects the write set")
	})

	t.Run("KV drain recovery freezes at zero consensus events when blob_handles exceeds half of maxTotalBytes", func(t *testing.T) {
		t.Parallel()

		const maxTotalBytes = 200 << 10 // 200 KiB: valid under queuepb.ValidateConfig
		cfgLimits := ocr3_1types.ReportingPluginLimits{
			MaxObservationBytes:                             ocr3_1types.MaxMaxObservationBytes,
			MaxKeyValueModifiedKeys:                         numKVKeys,
			MaxKeyValueModifiedKeysPlusValuesBytes:          maxTotalBytes,
			MaxBlobPayloadBytes:                             ocr3_1types.MaxMaxBlobPayloadBytes,
			MaxPerOracleUnexpiredBlobCount:                  1000,
			MaxPerOracleUnexpiredBlobCumulativePayloadBytes: 100 << 20,
		}
		require.NoError(t, queuepb.ValidateConfig(cfgLimits))

		// Build a valid KV state where blob_handles > maxTotalBytes/2 while total <= maxTotalBytes.
		st := newKVState()
		wf := hexID("wf-drain", 0)
		for i := range 60 {
			hash := sha256.Sum256([]byte(fmt.Sprintf("drain-evt-%d", i)))
			st.queuedEvents.push(&pb.ConsensusQueueEvent{
				WorkflowID:   wf,
				ExecutionID:  hexID("drain-exec", i),
				ObservedAt:   ts(1000),
				Deadline:     ts(5000),
				TimelessHash: hash[:],
			})
			// 3 distinct 21-signer blob handles per event (~1.54 KiB each => ~110 KiB > 100 KiB = maxTotalBytes/2).
			for v := range 2 {
				bh := realisticBlobHandle(t, uint64(i*10+v+1), 1024, 1000, uint32(v), 21)
				st.queuedBlobs.add(string(hash[:]), string(bh), 0)
			}
		}
		require.Greater(t, st.sizeOfBlobHandles(), maxTotalBytes/2, "precondition: blob_handles > maxTotalBytes/2")
		require.Less(t, st.sizeOf(), maxTotalBytes, "precondition: total state fits in maxTotalBytes")

		kv := memKV{}
		require.NoError(t, st.writeTo(&stateWriter{kv: kv}))

		aos := make([]ocrtypes.AttributedObservation, 0, 3)
		for oracle := range commontypes.OracleID(3) {
			b, err := proto.Marshal(&pb.ConsensusQueueObservation{
				Expiration:    ts(1500),
				KvDrainActive: true,
			})
			require.NoError(t, err)
			aos = append(aos, ocrtypes.AttributedObservation{Observer: oracle, Observation: b})
		}

		p := newConsensusQueuePlugin(
			logger.Test(t),
			ocr3types.ReportingPluginConfig{N: 4, F: 1, OracleID: 0, EstimatedRoundInterval: time.Second},
			cfgLimits, noopCoordinator{}, sliceQueue{},
			func(context.Context) (time.Duration, error) { return time.Minute, nil }, &memBlobs{}, testMetrics(t),
		)

		_, err := p.StateTransition(t.Context(), 2, ocrtypes.AttributedQuery{}, aos, kv, &memBlobs{})
		require.NoError(t, err)

		consensusEvents, _, err := readConsensusState(kv)
		require.NoError(t, err)
		assert.NotEmpty(t, consensusEvents,
			"KV drain mode must make progress and pop queued events into consensus_events even when blob_handles > maxTotalBytes/2")
	})
}

// TestBlobHandleFragmentationDoesNotStarveWorkflow runs at libocr's maximum limits (10 MiB KV total,
// 2 MiB per value, N=31, F=10). F=10 Byzantine nodes fragment 10 queued events/round across 10
// separate blobs (100 handles/round), filling the 2 MiB blob_handles::index in ~12 rounds with only
// ~120 queued events. A brand-new urgent event for a healthy workflow with full capacity must still
// be admitted.
func TestBlobHandleFragmentationDoesNotStarveWorkflow(t *testing.T) {
	t.Parallel()

	const (
		n = 31
		f = 10
	)
	maxLimits := ocr3_1types.ReportingPluginLimits{
		MaxObservationBytes:                             ocr3_1types.MaxMaxObservationBytes,
		MaxKeyValueModifiedKeys:                         ocr3_1types.MaxMaxKeyValueModifiedKeys,
		MaxKeyValueModifiedKeysPlusValuesBytes:          ocr3_1types.MaxMaxKeyValueModifiedKeysPlusValuesBytes,
		MaxBlobPayloadBytes:                             ocr3_1types.MaxMaxBlobPayloadBytes,
		MaxPerOracleUnexpiredBlobCount:                  10000,
		MaxPerOracleUnexpiredBlobCumulativePayloadBytes: 1 << 30,
	}
	require.NoError(t, queuepb.ValidateConfig(maxLimits))
	require.NoError(t, queuepb.ValidateForDon(maxLimits, n, f))

	p := newConsensusQueuePlugin(
		logger.Test(t),
		ocr3types.ReportingPluginConfig{N: n, F: f, OracleID: 0, EstimatedRoundInterval: time.Second},
		maxLimits, noopCoordinator{}, sliceQueue{},
		func(context.Context) (time.Duration, error) { return time.Minute, nil }, &memBlobs{}, testMetrics(t),
	)

	kv := memKV{}
	wfStalled := hexID("wf-stalled", 0)
	wfHealthy := hexID("wf-healthy", 0)
	var nextHandleID uint64 = 1

	// Run rounds where 10 events/round for wfStalled (capacity 0) reach 2F+1 = 21 votes:
	// 11 honest nodes pack all 10 events into 1 blob each (11 handles), while 10 Byzantine nodes
	// split the 10 events into 10 separate 1-event blobs each (100 handles = 10x amplification).
	for round := uint64(1); round <= 13; round++ {
		events := make([]struct {
			hash   []byte
			execID string
		}, maxObservedBlobHandles)
		for i := range events {
			h := sha256.Sum256([]byte(fmt.Sprintf("r%d-e%d", round, i)))
			events[i].hash = h[:]
			events[i].execID = hexID(fmt.Sprintf("r%d-exec", round), i)
		}

		aos := make([]ocrtypes.AttributedObservation, 0, 2*f+1)
		for oracle := range commontypes.OracleID(2*f + 1) {
			isByzantine := oracle >= f+1
			obs := &pb.ConsensusQueueObservation{
				Expiration:         ts(1000),
				Capacity:           100,
				WorkflowCapacities: map[string]uint32{wfStalled: 0},
			}
			if !isByzantine {
				// Honest node: 1 packed blob for all 10 events.
				bh := realisticBlobHandle(t, nextHandleID, 1024, 10000, uint32(oracle), 2*f+1)
				nextHandleID++
				obs.BlobHandles = [][]byte{bh}
				for i, ev := range events {
					obs.Events = append(obs.Events, &pb.ConsensusQueueEvent{
						WorkflowID:   wfStalled,
						ExecutionID:  ev.execID,
						ObservedAt:   ts(1000),
						Deadline:     ts(5000 + int64(round)),
						TimelessHash: ev.hash,
						Blobs:        []*pb.CoordinatedEventBlobHandle{{Blob: 0, Element: uint32(i)}},
					})
				}
			} else {
				// Byzantine node: 10 separate 1-event blobs (valid under maxObservedBlobHandles=10).
				for i, ev := range events {
					bh := realisticBlobHandle(t, nextHandleID, 256, 10000, uint32(oracle), 2*f+1)
					nextHandleID++
					obs.BlobHandles = append(obs.BlobHandles, bh)
					obs.Events = append(obs.Events, &pb.ConsensusQueueEvent{
						WorkflowID:   wfStalled,
						ExecutionID:  ev.execID,
						ObservedAt:   ts(1000),
						Deadline:     ts(5000 + int64(round)),
						TimelessHash: ev.hash,
						Blobs:        []*pb.CoordinatedEventBlobHandle{{Blob: uint32(i), Element: 0}},
					})
				}
			}
			b, err := proto.MarshalOptions{Deterministic: true}.Marshal(obs)
			require.NoError(t, err)
			aos = append(aos, ocrtypes.AttributedObservation{Observer: oracle, Observation: b})
		}

		_, err := p.StateTransition(t.Context(), round, ocrtypes.AttributedQuery{}, aos, kv, &memBlobs{})
		require.NoError(t, err)
	}

	// Confirm blob_handles::index is now saturated near 2 MiB despite only ~130 queued events.
	rawHandles, err := kv.Read([]byte(blobHandlesKey))
	require.NoError(t, err)
	t.Logf("after 13 rounds of Byzantine fragmentation: blob_handles::index = %d / %d bytes", len(rawHandles), maxKeyValueValueBytes)

	// Now all 2F+1 = 21 honest nodes submit 1 urgent event (earliest deadline = 2000) for wfHealthy
	// with full capacity. Even with full capacity and earliest deadline, the event is dropped!
	urgentHash := sha256.Sum256([]byte("urgent-healthy-event"))
	urgentExecID := hexID("urgent-exec", 0)
	healthyAOs := make([]ocrtypes.AttributedObservation, 0, 2*f+1)
	for oracle := range commontypes.OracleID(2*f + 1) {
		bh := realisticBlobHandle(t, nextHandleID, 256, 10000, uint32(oracle), 2*f+1)
		nextHandleID++
		obs := &pb.ConsensusQueueObservation{
			Expiration:         ts(1000),
			Capacity:           100,
			WorkflowCapacities: map[string]uint32{wfStalled: 0, wfHealthy: 10},
			BlobHandles:        [][]byte{bh},
			Events: []*pb.ConsensusQueueEvent{{
				WorkflowID:   wfHealthy,
				ExecutionID:  urgentExecID,
				ObservedAt:   ts(1000),
				Deadline:     ts(2000), // earliest deadline in the entire queue
				TimelessHash: urgentHash[:],
				Blobs:        []*pb.CoordinatedEventBlobHandle{{Blob: 0, Element: 0}},
			}},
		}
		var b []byte
		b, err = proto.MarshalOptions{Deterministic: true}.Marshal(obs)
		require.NoError(t, err)
		healthyAOs = append(healthyAOs, ocrtypes.AttributedObservation{Observer: oracle, Observation: b})
	}

	_, err = p.StateTransition(t.Context(), 14, ocrtypes.AttributedQuery{}, healthyAOs, kv, &memBlobs{})
	require.NoError(t, err)

	consensusEvents, _, err := readConsensusState(kv)
	require.NoError(t, err)
	assert.Len(t, consensusEvents, 1,
		"urgent event for a healthy workflow with full capacity must not be blackholed by Byzantine blob-handle fragmentation")
}

// TestHeadOfLineBlockingDoesNotBlindObservation runs at libocr's maximum limits: assembleEvents pulls
// at most maxObservedEvents (1000) from triggerQueue.Sorted before skipping events already voted for
// in KV observed_events. When 1000 earlier-deadline events sit in observed_events, an honest node
// must still emit fresh events waiting behind them.
func TestHeadOfLineBlockingDoesNotBlindObservation(t *testing.T) {
	t.Parallel()

	lggr := logger.Test(t)
	localQueue := newCentralQueue(t, 2000, lggr)

	// Put 1,000 earlier-deadline events into the local queue and record them in KV observed_events
	// as already voted on by OracleID 0 (sitting at F+1=2 votes, below 2F+1=3).
	st := newKVState()
	h := handleBytes(1)
	for i := range maxObservedEvents {
		evtID := fmt.Sprintf("stuck-%04d", i)
		ce := triggers.CoordinatedEvent{
			WorkflowID:   testWF,
			TriggerCapID: "trigger@1.0.0",
			TriggerIndex: 0,
			ObservedAt:   time.Unix(1000, 0),
			Deadline:     time.Unix(2000+int64(i), 0),
			Event:        capabilities.TriggerResponse{Event: capabilities.TriggerEvent{ID: evtID}},
		}
		require.NoError(t, localQueue.Put(t.Context(), ce))

		pbe := ce.ToProto()
		timeless, err := pbe.MarshalTimeless()
		require.NoError(t, err)
		sum := sha256.Sum256(timeless)
		execID, err := workflows.GenerateExecutionIDWithTriggerIndex(testWF, evtID, 0)
		require.NoError(t, err)
		st.observedEvents[string(sum[:])] = obsEvent(testWF, execID, 2000+int64(i), 0, 1)
		st.observedBlobs.add(string(sum[:]), 0, string(h), 0)
		st.observedBlobs.add(string(sum[:]), 1, string(h), 0)
	}

	// Put 1 brand-new unvoted event with a later deadline behind the 1,000 stuck events.
	freshEvent := triggers.CoordinatedEvent{
		WorkflowID:   testWF,
		TriggerCapID: "trigger@1.0.0",
		TriggerIndex: 0,
		ObservedAt:   time.Unix(1000, 0),
		Deadline:     time.Unix(5000, 0),
		Event:        capabilities.TriggerResponse{Event: capabilities.TriggerEvent{ID: "fresh-event"}},
	}
	require.NoError(t, localQueue.Put(t.Context(), freshEvent))

	kv := memKV{}
	require.NoError(t, st.writeTo(&stateWriter{kv: kv}))

	blobs := &memBlobs{}
	p := newConsensusQueuePlugin(
		lggr,
		ocr3types.ReportingPluginConfig{N: 4, F: 1, OracleID: 0, EstimatedRoundInterval: time.Second},
		ocr3_1types.ReportingPluginLimits{
			MaxObservationBytes:                    ocr3_1types.MaxMaxObservationBytes,
			MaxBlobPayloadBytes:                    ocr3_1types.MaxMaxBlobPayloadBytes,
			MaxKeyValueModifiedKeysPlusValuesBytes: ocr3_1types.MaxMaxKeyValueModifiedKeysPlusValuesBytes,
		},
		capCoordinator{cap: triggers.Capacity{Global: 100, PerWorkflow: map[string]int{testWF: 100}}},
		localQueue,
		func(context.Context) (time.Duration, error) { return time.Minute, nil },
		blobs,
		testMetrics(t),
	)

	obsBytes, err := p.Observation(t.Context(), 2, ocrtypes.AttributedQuery{}, kv, blobs)
	require.NoError(t, err)

	var obs pb.ConsensusQueueObservation
	require.NoError(t, proto.Unmarshal(obsBytes, &obs))
	assert.Len(t, obs.Events, 1,
		"honest node must observe the fresh unvoted event instead of being blinded by 1000 already-voted events in observed_events")
}

// TestDuplicateExecutionIDWithDifferentTimelessHashRejected runs at libocr's maximum limits:
// CentralQueue accepts two events with the same ExecutionID and different TimelessHash (e.g. from a
// reorg or trigger redelivery with altered payload/metadata). assembleEvents must not emit both,
// since peers would reject the observation ("duplicate workflow execution ID").
func TestDuplicateExecutionIDWithDifferentTimelessHashRejected(t *testing.T) {
	t.Parallel()

	lggr := logger.Test(t)
	localQueue := newCentralQueue(t, 100, lggr)

	// Same (WorkflowID, Event.ID, TriggerIndex) => identical ExecutionID, but different TriggerType => different TimelessHash.
	for _, triggerType := range []string{"evm-v1", "evm-v2"} {
		require.NoError(t, localQueue.Put(t.Context(), triggers.CoordinatedEvent{
			WorkflowID:   testWF,
			TriggerCapID: "evm@1.0.0",
			TriggerIndex: 0,
			ObservedAt:   time.Unix(1000, 0),
			Deadline:     time.Unix(2000, 0),
			Event: capabilities.TriggerResponse{
				Event: capabilities.TriggerEvent{
					TriggerType: triggerType,
					ID:          "shared-event-id",
				},
			},
		}))
	}

	blobs := &memBlobs{}
	p := newConsensusQueuePlugin(
		lggr,
		ocr3types.ReportingPluginConfig{N: 4, F: 1, OracleID: 0, EstimatedRoundInterval: time.Second},
		ocr3_1types.ReportingPluginLimits{
			MaxObservationBytes:                    ocr3_1types.MaxMaxObservationBytes,
			MaxBlobPayloadBytes:                    ocr3_1types.MaxMaxBlobPayloadBytes,
			MaxKeyValueModifiedKeysPlusValuesBytes: ocr3_1types.MaxMaxKeyValueModifiedKeysPlusValuesBytes,
		},
		capCoordinator{cap: triggers.Capacity{Global: 10, PerWorkflow: map[string]int{testWF: 10}}},
		localQueue,
		func(context.Context) (time.Duration, error) { return time.Minute, nil },
		blobs,
		testMetrics(t),
	)

	kv := memKV{}
	obsBytes, err := p.Observation(t.Context(), 1, ocrtypes.AttributedQuery{}, kv, blobs)
	require.NoError(t, err)

	err = p.ValidateObservation(t.Context(), 1, ocrtypes.AttributedQuery{},
		ocrtypes.AttributedObservation{Observer: 0, Observation: obsBytes}, kv, blobs)
	assert.NoError(t, err, "an honest node's Observation must always pass ValidateObservation")
}

// TestZeroBlobPlaceholderFitsObservation runs at libocr's maximum MaxObservationBytes (512 KiB) for
// N=4, F=1: observeEvent uses Blob=0 (0 bytes in proto3) during assembleEvents's size check, then
// broadcastObservationBlobs rewrites Blob=1..9 (+1..2 bytes per event across 9 blobs). The final
// observation must still fit MaxObservationBytes.
func TestZeroBlobPlaceholderFitsObservation(t *testing.T) {
	t.Parallel()

	const (
		n = 4
		f = 1
	)
	// Pre-populate KV queued_events with distinct workflows so obs.WorkflowCapacities fills enough
	// of the 512 KiB observation budget that ~900 new events pack right up to the 512 KiB boundary.
	const existingWFs = 5200
	perWF := make(map[string]int, existingWFs+1)
	perWF[testWF] = 1000
	st := newKVState()
	hOld := handleBytes(1)
	for i := range existingWFs {
		wf := hexID("wf-bg", i)
		perWF[wf] = 1
		hash := sha256.Sum256([]byte(fmt.Sprintf("bg-%d", i)))
		st.queuedEvents.push(&pb.ConsensusQueueEvent{
			WorkflowID:   wf,
			ExecutionID:  hexID("bg-exec", i),
			ObservedAt:   ts(1000),
			Deadline:     ts(5000),
			TimelessHash: hash[:],
		})
		st.queuedBlobs.add(string(hash[:]), string(hOld), 0)
	}
	kv := memKV{}
	require.NoError(t, st.writeTo(&stateWriter{kv: kv}))

	// Create 1,000 events with ~56 KiB payload each so blobPrefix packs ~90 events per 5 MiB blob,
	// producing 10 full blobs (Blob indices 0..9).
	bigPayload, err := anypb.New(wrapperspb.Bytes(make([]byte, 56<<10)))
	require.NoError(t, err)
	qEvents := make([]hashedEvent, 0, maxObservedEvents)
	for i := range maxObservedEvents {
		ev := &pb.CoordinatedEvent{
			WorkflowID:   testWF,
			TriggerCapID: "trigger@1.0.0",
			Event: &pb.TriggerResponse{
				Event: &pb.TriggerEvent{
					Id:      fmt.Sprintf("big-%04d", i),
					Payload: bigPayload,
				},
			},
		}
		var b []byte
		b, err = ev.MarshalTimeless()
		require.NoError(t, err)
		sum := sha256.Sum256(b)
		ev.ObservedAt = ts(1000)
		ev.Deadline = ts(2000 + int64(i))
		qEvents = append(qEvents, hashedEvent{hash: sum[:], event: ev})
	}

	blobs := &realisticMemBlobs{t: t, numSigs: n} // realistic 4-signer handles (~325 B vs 385 B upper bound)
	p := newConsensusQueuePlugin(
		logger.Test(t),
		ocr3types.ReportingPluginConfig{N: n, F: f, OracleID: 0, EstimatedRoundInterval: time.Second},
		ocr3_1types.ReportingPluginLimits{
			MaxObservationBytes:                    ocr3_1types.MaxMaxObservationBytes,
			MaxBlobPayloadBytes:                    ocr3_1types.MaxMaxBlobPayloadBytes,
			MaxKeyValueModifiedKeysPlusValuesBytes: ocr3_1types.MaxMaxKeyValueModifiedKeysPlusValuesBytes,
		},
		capCoordinator{cap: triggers.Capacity{Global: 1000, PerWorkflow: perWF}},
		sliceQueue{events: qEvents},
		func(context.Context) (time.Duration, error) { return time.Minute, nil },
		blobs,
		testMetrics(t),
	)

	obsBytes, err := p.Observation(t.Context(), 1, ocrtypes.AttributedQuery{}, kv, blobs)
	require.NoError(t, err)
	t.Logf("observation bytes = %d (MaxMaxObservationBytes = %d, delta = %+d)",
		len(obsBytes), ocr3_1types.MaxMaxObservationBytes, len(obsBytes)-ocr3_1types.MaxMaxObservationBytes)
	assert.LessOrEqual(t, len(obsBytes), ocr3_1types.MaxMaxObservationBytes,
		"Observation must never exceed MaxObservationBytes after rewriting Blob=0 placeholders to 1..9")
}

// TestValidateObservationAndMetricsHardening covers the low-severity validation and metric defects.
func TestValidateObservationAndMetricsHardening(t *testing.T) {
	t.Parallel()

	t.Run("nil Event inside CoordinatedEvent blob passes ValidateObservation", func(t *testing.T) {
		t.Parallel()
		ev := &pb.CoordinatedEvent{
			WorkflowID:   testWF,
			TriggerCapID: "trigger@1.0.0",
			Event:        nil, // malformed: missing TriggerResponse
		}
		pbBytes, err := ev.MarshalTimeless()
		require.NoError(t, err)
		hash := sha256.Sum256(pbBytes)
		execID, err := workflows.GenerateExecutionIDWithTriggerIndex(testWF, "", 0)
		require.NoError(t, err)

		blobPayload, err := proto.MarshalOptions{Deterministic: true}.Marshal(&pb.CoordinatedEventList{Events: []*pb.CoordinatedEvent{ev}})
		require.NoError(t, err)
		blobs := &memBlobs{}
		bh, err := blobs.BroadcastBlob(t.Context(), blobPayload, ocr3_1types.BlobExpirationHintSequenceNumber{SeqNr: 100})
		require.NoError(t, err)
		rawHandle, err := bh.MarshalBinary()
		require.NoError(t, err)

		obsBytes, err := proto.Marshal(&pb.ConsensusQueueObservation{
			Expiration:         ts(1000),
			Capacity:           10,
			WorkflowCapacities: map[string]uint32{testWF: 10},
			BlobHandles:        [][]byte{rawHandle},
			Events: []*pb.ConsensusQueueEvent{{
				WorkflowID:   testWF,
				ExecutionID:  execID,
				ObservedAt:   ts(1000),
				Deadline:     ts(2000),
				TimelessHash: hash[:],
				Blobs:        []*pb.CoordinatedEventBlobHandle{{Blob: 0, Element: 0}},
			}},
		})
		require.NoError(t, err)

		p := testPlugin(t, sliceQueue{}, blobs, ocr3_1types.MaxMaxObservationBytes)
		err = p.ValidateObservation(t.Context(), 1, ocrtypes.AttributedQuery{},
			ocrtypes.AttributedObservation{Observer: 1, Observation: obsBytes}, memKV{}, blobs)
		assert.Error(t, err, "ValidateObservation should reject a CoordinatedEvent with nil Event")
	})

	t.Run("ValidateObservation blocks on slow sibling blob fetches after an immediate validation error", func(t *testing.T) {
		t.Parallel()
		slowFetcher := &ctxFetcher{payload: []byte("never"), gate: make(chan struct{})}
		defer close(slowFetcher.gate)

		p := testPlugin(t, sliceQueue{}, &memBlobs{}, ocr3_1types.MaxMaxObservationBytes)
		p.blobTimeout = 500 * time.Millisecond

		obsBytes, err := proto.Marshal(&pb.ConsensusQueueObservation{
			Expiration:         ts(1000),
			Capacity:           10,
			WorkflowCapacities: map[string]uint32{testWF: 10},
			BlobHandles:        [][]byte{handleBytes(1)},
			Events: []*pb.ConsensusQueueEvent{
				{
					// Event 0 fails immediately on invalid WorkflowID (no network fetch needed).
					WorkflowID:   "not-a-valid-hex-workflow-id",
					ExecutionID:  "e0",
					ObservedAt:   ts(1000),
					Deadline:     ts(2000),
					TimelessHash: make([]byte, sha256.Size),
					Blobs:        []*pb.CoordinatedEventBlobHandle{{Blob: 0, Element: 0}},
				},
				{
					// Event 1 triggers a slow FetchBlob on handleBytes(1).
					WorkflowID:   testWF,
					ExecutionID:  "e1",
					ObservedAt:   ts(1000),
					Deadline:     ts(2001),
					TimelessHash: append([]byte{1}, make([]byte, sha256.Size-1)...),
					Blobs:        []*pb.CoordinatedEventBlobHandle{{Blob: 0, Element: 1}},
				},
			},
		})
		require.NoError(t, err)

		start := time.Now()
		err = p.ValidateObservation(t.Context(), 1, ocrtypes.AttributedQuery{},
			ocrtypes.AttributedObservation{Observer: 1, Observation: obsBytes}, memKV{}, slowFetcher)
		elapsed := time.Since(start)
		require.Error(t, err)
		assert.Less(t, elapsed, 200*time.Millisecond,
			"ValidateObservation should cancel sibling blob fetches on the first error instead of waiting %s", elapsed)
	})

	t.Run("expired observed event with Byzantine far-future deadline is not counted in stats.expiredObserved", func(t *testing.T) {
		t.Parallel()
		st := newKVState()
		hash := string(sha256.New().Sum(nil))
		st.observedEvents[hash] = &pb.ConsensusQueueObservedEvent{
			WorkflowID:  testWF,
			ExecutionID: hexID("exec", 0),
			NodeIds:     []byte{0, 1}, // 0 = honest (expired), 1 = Byzantine (year 9999)
			ObservedAts: []*timestamppb.Timestamp{ts(1000), ts(1000)},
			Deadlines:   []*timestamppb.Timestamp{ts(1500), timestamppb.New(time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC))},
		}
		st.observedBlobs.add(hash, 0, string(handleBytes(1)), 0)
		st.observedBlobs.add(hash, 1, string(handleBytes(2)), 0)

		st.pruneExpiredObservations(time.Unix(2000, 0))
		st.pruneObservations(1)

		assert.Empty(t, st.observedEvents, "event is dropped once honest votes expire and fewer than F+1 remain")
		assert.Equal(t, 1, st.stats.expiredObserved,
			"dropping an observed event because its honest votes expired should be counted in expiredObserved")
	})
}

// fixedIntLimiter is a minimal limits.BoundLimiter[int] stub for CentralQueue tests.
type fixedIntLimiter int

func (f fixedIntLimiter) Limit(context.Context) (int, error) { return int(f), nil }
func (f fixedIntLimiter) Check(context.Context, int) error   { return nil }
func (f fixedIntLimiter) Close() error                       { return nil }

func newCentralQueue(t testing.TB, capLimit int, lggr logger.Logger) *triggers.CentralQueue {
	t.Helper()
	qm, err := monitoring.NewCentralTriggerQueueMetrics(noop.NewMeterProvider().Meter("test"))
	require.NoError(t, err)
	labeler := monitoring.NewCentralTriggerQueueMetricLabeler(metrics.NewLabeler(), qm)
	return triggers.NewQueue(limits.BoundLimiter[int](fixedIntLimiter(capLimit)), labeler, lggr)
}
