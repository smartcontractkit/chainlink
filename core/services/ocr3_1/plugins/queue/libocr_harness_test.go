package queue

// This file runs the consensus-queue plugin on a DON of real libocr OCR3.1 oracles in one process: ragep2p on
// loopback, libocr's in-memory KV store, and a real CentralQueue and a recording coordinator per node. The other tests
// in this package call the plugin's methods directly, so nothing there decides which rounds a node takes part in. This
// harness lets libocr decide, which is what a test needs when the bug is in how a node follows rounds.
//
// Tests force outcomes with gates, never with timing. Every wait is for something an oracle recorded (a plugin call or
// a libocr log line), and waitBound only turns a hang into a failure.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"math/big"
	"net"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"
	"golang.org/x/crypto/curve25519"
	"google.golang.org/protobuf/proto"

	"github.com/smartcontractkit/libocr/commontypes"
	"github.com/smartcontractkit/libocr/networking"
	ocr "github.com/smartcontractkit/libocr/offchainreporting2plus"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/chains/evmutil"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/confighelper"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1confighelper"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3_1types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocr3types"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/ocrintegrationtesthelpers"
	"github.com/smartcontractkit/libocr/offchainreporting2plus/types"
	ragetypes "github.com/smartcontractkit/libocr/ragep2p/types"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/settings/limits"
	"github.com/smartcontractkit/chainlink-common/pkg/workflows"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocr3_1/plugins/queue/queuelimits"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocr3_1/plugins/queue/queuepb"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/v2/triggers"
)

const (
	donN = 4
	donF = 1
	// waitBound bounds every wait. It only turns a hang into a failure; no outcome depends on it.
	waitBound = 60 * time.Second
	// eventLifetime is how long the tests' events live. It only needs to outlast waitBound, so that nothing expires
	// while a test runs.
	eventLifetime = time.Hour
)

// The libocr log messages the tests wait on. A libocr bump that rewords any of these breaks the tests.
const (
	msgEpochStart    = "starting new epoch"
	msgFollowerRound = "starting new follower round"
	msgSummary       = "received messageStateSyncSummary"
	msgReplayed      = "StateBlockReplay: 🐌✅ committed"
	msgKVTxnFailed   = "could not create kv read/write transaction"
)

// beforeObservation runs on entry to every Observation call, before the plugin's own. It may block, which is how a
// test holds an oracle at a chosen round until it releases it.
type beforeObservation func(ctx context.Context, oracle int, seqNr uint64) error

// libocrNode is one oracle's plugin dependencies, which the test reads and writes directly.
type libocrNode struct {
	queue *triggers.CentralQueue
	coord *recCoordinator
}

// libocrDON is a running DON of donN oracles sharing one recorder.
type libocrDON struct {
	rec   *recorder
	nodes []libocrNode
}

// startLibOCRDON starts the oracles and waits until every one of them has committed a few rounds itself. before may be
// nil.
func startLibOCRDON(t *testing.T, rec *recorder, before beforeObservation) *libocrDON {
	t.Helper()
	d := &libocrDON{rec: rec}

	type peerSetup struct {
		offchain *offchainKeyring
		onchain  onchainKeyring
		peerID   string
		addr     string
		factory  types.BinaryNetworkEndpoint2Factory
	}
	peers := make([]peerSetup, donN)
	for i := range peers {
		_, peerKey, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		addr := freeLoopbackAddr(t)
		peer, err := networking.NewPeer(networking.PeerConfig{
			PeerKeyring:          peerKeyring{peerKey},
			Logger:               oracleLogger{oracle: i, rec: rec},
			V2ListenAddresses:    []string{addr},
			V2DeltaReconcile:     time.Second,
			V2DeltaDial:          100 * time.Millisecond,
			V2DiscovererDatabase: newMemDiscovererDB(),
			V2EndpointConfig: networking.EndpointConfigV2{
				IncomingMessageBufferSize: 100,
				OutgoingMessageBufferSize: 100,
			},
			MetricsRegisterer:         prometheus.NewRegistry(),
			EnableExperimentalRageP2P: networking.DangerDangerEnableExperimentalRageP2P,
		})
		require.NoError(t, err)
		t.Cleanup(func() { _ = peer.Close() })
		f := peer.OCR3_1BinaryNetworkEndpointFactory()
		peers[i] = peerSetup{offchain: newOffchainKeyring(t), onchain: newOnchainKeyring(i), peerID: f.PeerID(), addr: addr, factory: f}
	}

	identities := make([]confighelper.OracleIdentityExtra, donN)
	for i, p := range peers {
		identities[i] = confighelper.OracleIdentityExtra{
			OracleIdentity: confighelper.OracleIdentity{
				OffchainPublicKey: p.offchain.OffchainPublicKey(),
				OnchainPublicKey:  p.onchain.address.Bytes(),
				PeerID:            p.peerID,
				TransmitAccount:   types.Account(p.onchain.address.Hex()),
			},
			ConfigEncryptionPublicKey: p.offchain.ConfigEncryptionPublicKey(),
		}
	}
	// Rounds run fast and an epoch lasts rMax rounds. These set the pace, not which round anything happens in.
	// deltaProgress outlasts every wait, so an epoch ends after rMax rounds and never because a gate held a round open.
	const (
		deltaProgress = 10 * waitBound
		deltaRound    = 100 * time.Millisecond
		deltaGrace    = 50 * time.Millisecond
		deltaStage    = time.Second
		rMax          = libocrRMax
		maxDurInit    = 5 * time.Second
		warn          = time.Second // the warn durations, and the ShouldAccept and ShouldTransmit bounds
	)
	signers, transmitters, f, onchainConfig, offchainVersion, offchainConfig, err := ocr3_1confighelper.ContractSetConfigArgsForTests(
		ocr3_1confighelper.CheckPublicConfigLevelDangerInsaneForProduction,
		identities, donF, deltaProgress, deltaRound, deltaGrace, rMax, deltaStage, []int{donN},
		libocrPluginConfig(t), nil, maxDurInit,
		warn, warn, warn, warn, warn, warn, warn, warn,
		ocr3_1confighelper.ContractSetConfigArgsOptionalConfig{
			// State sync can't decide how to catch up until it has summaries from its peers. The default (5s) would
			// leave a node unable to replay anything for the first seconds of a test.
			DeltaStateSyncSummaryInterval: new(200 * time.Millisecond),
		},
	)
	require.NoError(t, err)

	digester := evmutil.EVMOffchainConfigDigester{ChainID: 1337, ContractAddress: common.HexToAddress("0x1000000000000000000000000000000000000001")}
	tracker := ocrintegrationtesthelpers.NewMockContractConfigTracker(digester)
	require.NoError(t, tracker.SetConfig(signers, transmitters, f, onchainConfig, offchainVersion, offchainConfig))

	lggr := logger.Test(t)
	for i, p := range peers {
		node := libocrNode{
			queue: newCentralQueue(t, 1000, lggr),
			coord: &recCoordinator{capacity: triggers.Capacity{Global: 100, PerWorkflow: map[string]int{testWF: 100}}},
		}
		d.nodes = append(d.nodes, node)
		inner, err := NewConsensusQueuePluginFactory(lggr, limits.Factory{}, node.coord, node.queue, noop.NewMeterProvider().Meter("test"))
		require.NoError(t, err)

		var bootstrappers []commontypes.BootstrapperLocator
		for j, other := range peers {
			if j != i {
				bootstrappers = append(bootstrappers, commontypes.BootstrapperLocator{PeerID: other.peerID, Addrs: []string{other.addr}})
			}
		}
		oracle, err := ocr.NewOracle(ocr.OCR3_1OracleArgs3[[]byte]{
			BinaryNetworkEndpointFactory: p.factory,
			V2Bootstrappers:              bootstrappers,
			ContractConfigTracker:        tracker,
			ContractTransmitter:          transmitter{account: types.Account(p.onchain.address.Hex())},
			Database:                     newMemDatabase(),
			KeyValueDatabaseFactory:      ocrintegrationtesthelpers.NewStatelessInMemoryKeyValueDatabaseFactory(),
			LocalConfig: types.LocalConfig{
				BlockchainTimeout:                  time.Second,
				ContractConfigConfirmations:        1,
				SkipContractConfigConfirmations:    true,
				ContractConfigTrackerPollInterval:  100 * time.Millisecond,
				ContractConfigLoadTimeout:          time.Second,
				ContractTransmitterTransmitTimeout: time.Second,
				DatabaseTimeout:                    time.Second,
				DefaultMaxDurationInitialization:   5 * time.Second,
				DevelopmentMode:                    types.EnableDangerousDevelopmentMode,
			},
			Logger:                 oracleLogger{oracle: i, rec: rec},
			MetricsRegisterer:      prometheus.NewRegistry(),
			MonitoringEndpoint:     noopMonitoring{},
			OffchainConfigDigester: digester,
			OffchainKeyring:        p.offchain,
			OnchainKeyring:         p.onchain,
			ReportingPluginFactory: &recordedFactory{oracle: i, rec: rec, before: before, inner: inner},
		})
		require.NoError(t, err)
		require.NoError(t, oracle.Start())
		t.Cleanup(func() { _ = oracle.Close() }) // runs before the peers close, as cleanups run last in, first out
	}
	t.Cleanup(func() {
		if t.Failed() {
			rec.dump(t)
		}
	})

	for i := range donN {
		rec.waitFor(t, fmt.Sprintf("oracle %d to commit a round itself", i), func(e event) bool {
			return e.oracle == i && e.kind == kindReturn && e.method == "Committed" && e.seqNr >= 3
		})
	}
	return d
}

// libocrRMax is the number of rounds in an epoch.
const libocrRMax = 12

// putEverywhere puts the events with the given trigger event IDs into every node's local queue, as if each node's
// trigger had fired, and returns their execution IDs.
func (d *libocrDON) putEverywhere(t *testing.T, eventIDs ...string) []string {
	t.Helper()
	now := time.Now()
	execIDs := make([]string, 0, len(eventIDs))
	for _, id := range eventIDs {
		execID, err := workflows.GenerateExecutionIDWithTriggerIndex(testWF, id, 0)
		require.NoError(t, err)
		execIDs = append(execIDs, execID)
		for _, n := range d.nodes {
			require.NoError(t, n.queue.Put(t.Context(), triggers.CoordinatedEvent{
				WorkflowID:      testWF,
				TriggerCapID:    "trigger@1.0.0",
				ObservedAt:      now,
				Deadline:        now.Add(eventLifetime),
				Event:           capabilities.TriggerResponse{Event: capabilities.TriggerEvent{ID: id}},
				ConsensusRouted: true,
			}))
		}
	}
	return execIDs
}

// queued returns the execution IDs in the node's local queue.
func (n libocrNode) queued(t *testing.T) []string {
	t.Helper()
	var ids []string
	for _, e := range n.queue.Sorted(t.Context(), 1000, 0) {
		id, err := workflows.GenerateExecutionIDWithTriggerIndex(e.WorkflowID, e.GetEvent().GetEvent().GetId(), int(e.TriggerIndex))
		require.NoError(t, err)
		ids = append(ids, id)
	}
	return ids
}

// libocrPluginConfig is the plugin's offchain config, with limits that ValidateForDon accepts for the DON.
func libocrPluginConfig(t *testing.T) []byte {
	t.Helper()
	b, err := proto.Marshal(&queuepb.ReportingPluginConfig{
		Limits: &queuepb.ReportingPluginLimits{
			MaxObservationBytes:                             512 * 1024,
			MaxKeyValueModifiedKeys:                         queuelimits.NumKVKeys,
			MaxKeyValueModifiedKeysPlusValuesBytes:          10 * 1024 * 1024,
			MaxBlobPayloadBytes:                             5 * 1024 * 1024,
			MaxPerOracleUnexpiredBlobCumulativePayloadBytes: 100 * 1024 * 1024,
			MaxPerOracleUnexpiredBlobCount:                  1000,
		},
	})
	require.NoError(t, err)
	return b
}

// recordedFactory builds the real plugin and wraps it so the test sees, and can hold, its calls.
type recordedFactory struct {
	oracle int
	rec    *recorder
	before beforeObservation
	inner  ocr3_1types.ReportingPluginFactory[[]byte]
}

var _ ocr3_1types.ReportingPluginFactory2[[]byte] = (*recordedFactory)(nil)

func (f *recordedFactory) NewReportingPlugin(ctx context.Context, cfg ocr3types.ReportingPluginConfig, fetcher ocr3_1types.BlobBroadcastFetcher, _ ocr3_1types.ReadOnlyKeyValueState) (ocr3_1types.ReportingPlugin[[]byte], ocr3_1types.ReportingPluginInfo, error) {
	p, info, err := f.inner.NewReportingPlugin(ctx, cfg, fetcher)
	if err != nil {
		return nil, info, err
	}
	return &recordedPlugin{ReportingPlugin: p, oracle: f.oracle, rec: f.rec, before: f.before}, info, nil
}

// recordedPlugin records the calls libocr makes into the real plugin that drive rounds. It records what Observation
// returns, and for Committed the consensus events in the state being committed, so a test can tell which round decided
// an event.
type recordedPlugin struct {
	ocr3_1types.ReportingPlugin[[]byte]
	oracle int
	rec    *recorder
	before beforeObservation
}

func (p *recordedPlugin) Observation(ctx context.Context, seqNr uint64, aq types.AttributedQuery, kv ocr3_1types.KeyValueStateReader, blobs ocr3_1types.BlobBroadcastFetcher) (types.Observation, error) {
	p.rec.add(event{oracle: p.oracle, kind: kindCall, method: "Observation", seqNr: seqNr})
	if p.before != nil {
		if err := p.before(ctx, p.oracle, seqNr); err != nil {
			return nil, err
		}
	}
	obs, err := p.ReportingPlugin.Observation(ctx, seqNr, aq, kv, blobs)
	p.rec.add(event{oracle: p.oracle, kind: kindReturn, method: "Observation", seqNr: seqNr, obs: obs, err: err})
	return obs, err
}

func (p *recordedPlugin) StateTransition(ctx context.Context, seqNr uint64, aq types.AttributedQuery, aos []types.AttributedObservation, kv ocr3_1types.KeyValueStateReadWriter, blobs ocr3_1types.BlobFetcher) (ocr3_1types.ReportsPlusPrecursor, error) {
	p.rec.add(event{oracle: p.oracle, kind: kindCall, method: "StateTransition", seqNr: seqNr})
	rpp, err := p.ReportingPlugin.StateTransition(ctx, seqNr, aq, aos, kv, blobs)
	p.rec.add(event{oracle: p.oracle, kind: kindReturn, method: "StateTransition", seqNr: seqNr, err: err})
	return rpp, err
}

func (p *recordedPlugin) Committed(ctx context.Context, seqNr uint64, kv ocr3_1types.KeyValueStateReader) error {
	var consensus []string
	if events, _, err := readConsensusState(kv); err == nil {
		for _, e := range events {
			consensus = append(consensus, e.ExecutionID)
		}
	}
	p.rec.add(event{oracle: p.oracle, kind: kindCall, method: "Committed", seqNr: seqNr})
	err := p.ReportingPlugin.Committed(ctx, seqNr, kv)
	p.rec.add(event{oracle: p.oracle, kind: kindReturn, method: "Committed", seqNr: seqNr, consensus: consensus, err: err})
	return err
}

const (
	kindCall   = "call"   // a plugin method was entered
	kindReturn = "return" // a plugin method returned
	kindLog    = "log"    // libocr logged a line
)

// event is one thing an oracle did. Events from one oracle are recorded in the order that oracle produced them, because
// libocr logs synchronously from the goroutine doing the work and the wrapper records a call before and after it.
type event struct {
	idx       int
	oracle    int
	kind      string
	method    string            // for calls and returns
	seqNr     uint64            // for calls and returns, and for logs that carry a seqNr field
	obs       types.Observation // for returns from Observation
	consensus []string          // for returns from Committed: the execution IDs in consensus in the committed state
	err       error             // for returns
	level     string            // for logs
	msg       string            // for logs
	fields    commontypes.LogFields
}

func (e event) String() string {
	if e.kind == kindLog {
		return fmt.Sprintf("#%d o%d %s %q %v", e.idx, e.oracle, e.level, e.msg, e.fields)
	}
	return fmt.Sprintf("#%d o%d %s %s(%d) consensus=%d err=%v", e.idx, e.oracle, e.kind, e.method, e.seqNr, len(e.consensus), e.err)
}

func callOf(oracle int, kind, method string) func(event) bool {
	return func(e event) bool { return e.oracle == oracle && e.kind == kind && e.method == method }
}

func logAt(oracle int, msg string, seqNr uint64) func(event) bool {
	return func(e event) bool { return e.oracle == oracle && e.kind == kindLog && e.msg == msg && e.seqNr == seqNr }
}

// recorder keeps every event of every oracle and lets a test wait for one.
type recorder struct {
	mu     sync.Mutex
	cond   *sync.Cond
	events []event
}

func newRecorder() *recorder {
	r := &recorder{}
	r.cond = sync.NewCond(&r.mu)
	return r
}

func (r *recorder) add(e event) {
	r.mu.Lock()
	e.idx = len(r.events)
	r.events = append(r.events, e)
	r.mu.Unlock()
	r.cond.Broadcast()
}

// waitFor blocks until an event matching pred exists, and returns the first one. It fails the test after waitBound.
func (r *recorder) waitFor(t *testing.T, desc string, pred func(event) bool) event {
	t.Helper()
	deadline := time.Now().Add(waitBound)
	stop := time.AfterFunc(waitBound, r.cond.Broadcast)
	defer stop.Stop()

	r.mu.Lock()
	defer r.mu.Unlock()
	for {
		if i := slices.IndexFunc(r.events, pred); i >= 0 {
			return r.events[i]
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("timed out waiting for %s", desc) // the DON's cleanup dumps the events
		}
		r.cond.Wait()
	}
}

func (r *recorder) snapshot() []event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.events)
}

// maxEpoch returns the highest epoch any oracle has started.
func (r *recorder) maxEpoch() uint64 {
	var highest uint64
	for _, e := range r.snapshot() {
		if e.kind == kindLog && e.msg == msgEpochStart {
			if ep, ok := fieldUint(e.fields, "epoch"); ok {
				highest = max(highest, ep)
			}
		}
	}
	return highest
}

// epochState is where an oracle is, from its own events: the epoch it last started, that epoch's leader (once known),
// and the seqNr of its first round in that epoch (once started).
type epochState struct {
	epoch      uint64
	leader     uint64
	leaderOK   bool
	firstSeqNr uint64
	firstOK    bool
}

// epochOf works out an oracle's current epoch from its own events.
func (r *recorder) epochOf(oracle int) (epochState, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	last := -1
	for i, e := range r.events {
		if e.oracle == oracle && e.kind == kindLog && e.msg == msgEpochStart {
			last = i
		}
	}
	if last < 0 {
		return epochState{}, false
	}
	st := epochState{}
	st.epoch, _ = fieldUint(r.events[last].fields, "epoch")
	for _, e := range r.events[last+1:] {
		if e.oracle != oracle || e.kind != kindLog {
			continue
		}
		if ep, ok := fieldUint(e.fields, "e"); !ok || ep != st.epoch {
			continue
		}
		if l, ok := fieldUint(e.fields, "l"); ok && !st.leaderOK {
			st.leader, st.leaderOK = l, true
		}
		if e.msg == msgFollowerRound && !st.firstOK {
			if s, ok := fieldUint(e.fields, "seqNr"); ok {
				st.firstSeqNr, st.firstOK = s, true
			}
		}
	}
	return st, true
}

// dump logs the plugin calls, libocr's warnings and errors, and the libocr lines tests wait on, for a failed test.
func (r *recorder) dump(t *testing.T) {
	t.Helper()
	for _, e := range r.snapshot() {
		switch {
		case e.kind != kindLog, e.level == "warn", e.level == "error", e.level == "critical",
			e.msg == msgEpochStart, e.msg == msgReplayed, e.msg == msgKVTxnFailed:
			t.Log(e.String())
		}
	}
}

func fieldUint(f commontypes.LogFields, key string) (uint64, bool) {
	v, ok := f[key]
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseUint(fmt.Sprint(v), 10, 64)
	return n, err == nil
}

// oracleLogger records an oracle's libocr log lines. It is the Logger given to that oracle and its peer.
type oracleLogger struct {
	oracle int
	rec    *recorder
}

func (l oracleLogger) log(level, msg string, fields commontypes.LogFields) {
	e := event{oracle: l.oracle, kind: kindLog, level: level, msg: msg, fields: fields}
	if s, ok := fieldUint(fields, "seqNr"); ok {
		e.seqNr = s
	}
	l.rec.add(e)
}

func (l oracleLogger) Trace(msg string, f commontypes.LogFields)    { l.log("trace", msg, f) }
func (l oracleLogger) Debug(msg string, f commontypes.LogFields)    { l.log("debug", msg, f) }
func (l oracleLogger) Info(msg string, f commontypes.LogFields)     { l.log("info", msg, f) }
func (l oracleLogger) Warn(msg string, f commontypes.LogFields)     { l.log("warn", msg, f) }
func (l oracleLogger) Error(msg string, f commontypes.LogFields)    { l.log("error", msg, f) }
func (l oracleLogger) Critical(msg string, f commontypes.LogFields) { l.log("critical", msg, f) }

// freeLoopbackAddr returns a loopback address that was free a moment ago. libocr takes addresses, not listeners, so
// another process could take the port in between; that fails a test at startup, never at an assertion.
func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return addr
}

// offchainKeyring signs protocol messages with ed25519 and does config DH with curve25519.
type offchainKeyring struct {
	sign ed25519.PrivateKey
	dh   [32]byte
}

func newOffchainKeyring(t *testing.T) *offchainKeyring {
	t.Helper()
	_, sk, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	k := &offchainKeyring{sign: sk}
	_, err = rand.Read(k.dh[:])
	require.NoError(t, err)
	return k
}

func (k *offchainKeyring) OffchainSign(msg []byte) ([]byte, error) {
	return ed25519.Sign(k.sign, msg), nil
}

func (k *offchainKeyring) ConfigDiffieHellman(point [curve25519.PointSize]byte) ([curve25519.PointSize]byte, error) {
	var out [curve25519.PointSize]byte
	shared, err := curve25519.X25519(k.dh[:], point[:])
	if err != nil {
		return out, err
	}
	copy(out[:], shared)
	return out, nil
}

func (k *offchainKeyring) OffchainPublicKey() types.OffchainPublicKey {
	var pk types.OffchainPublicKey
	copy(pk[:], k.sign.Public().(ed25519.PublicKey))
	return pk
}

func (k *offchainKeyring) ConfigEncryptionPublicKey() types.ConfigEncryptionPublicKey {
	var pk types.ConfigEncryptionPublicKey
	pub, _ := curve25519.X25519(k.dh[:], curve25519.Basepoint)
	copy(pk[:], pub)
	return pk
}

// onchainKeyring is never asked to sign anything that matters: the plugin makes no reports.
type onchainKeyring struct{ address common.Address }

func newOnchainKeyring(i int) onchainKeyring {
	return onchainKeyring{address: common.BigToAddress(big.NewInt(int64(i + 1)))}
}

var _ ocr3types.OnchainKeyring2[[]byte] = onchainKeyring{}

func (k onchainKeyring) Sign(types.ConfigDigest, uint64, ocr3types.ReportWithInfo[[]byte]) ([]byte, error) {
	return make([]byte, 65), nil
}

func (k onchainKeyring) Verify(types.OnchainPublicKey, types.ConfigDigest, uint64, ocr3types.ReportWithInfo[[]byte], []byte) bool {
	return true
}

func (k onchainKeyring) Has(pk types.OnchainPublicKey) bool {
	return common.BytesToAddress(pk) == k.address
}
func (k onchainKeyring) MaxSignatureLength() int { return 65 }
func (k onchainKeyring) DebugIdentifier() string { return k.address.Hex() }

type transmitter struct{ account types.Account }

func (tr transmitter) Transmit(context.Context, types.ConfigDigest, uint64, ocr3types.ReportWithInfo[[]byte], []types.AttributedOnchainSignature) error {
	return nil
}

func (tr transmitter) FromAccount(context.Context) (types.Account, error) { return tr.account, nil }

// memDatabase is the oracle's config and protocol-state database, in memory.
type memDatabase struct {
	mu     sync.Mutex
	config *types.ContractConfig
	state  map[string][]byte
}

func newMemDatabase() *memDatabase { return &memDatabase{state: map[string][]byte{}} }

func (m *memDatabase) ReadConfig(context.Context) (*types.ContractConfig, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.config, nil
}

func (m *memDatabase) WriteConfig(_ context.Context, c types.ContractConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.config = &c
	return nil
}

func (m *memDatabase) ReadProtocolState(_ context.Context, cd types.ConfigDigest, key string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state[cd.Hex()+key], nil
}

func (m *memDatabase) WriteProtocolState(_ context.Context, cd types.ConfigDigest, key string, value []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if value == nil {
		delete(m.state, cd.Hex()+key)
		return nil
	}
	m.state[cd.Hex()+key] = value
	return nil
}

// memDiscovererDB stores peer announcements for ragedisco, in memory.
type memDiscovererDB struct {
	mu   sync.Mutex
	anns map[string][]byte
}

func newMemDiscovererDB() *memDiscovererDB { return &memDiscovererDB{anns: map[string][]byte{}} }

func (m *memDiscovererDB) StoreAnnouncement(_ context.Context, peerID string, ann []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.anns[peerID] = ann
	return nil
}

func (m *memDiscovererDB) ReadAnnouncements(_ context.Context, peerIDs []string) (map[string][]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string][]byte{}
	for _, id := range peerIDs {
		if a, ok := m.anns[id]; ok {
			out[id] = a
		}
	}
	return out, nil
}

// peerKeyring signs for the oracle's p2p peer.
type peerKeyring struct{ key ed25519.PrivateKey }

func (k peerKeyring) Sign(msg []byte) ([]byte, error) { return ed25519.Sign(k.key, msg), nil }

func (k peerKeyring) PublicKey() ragetypes.PeerPublicKey {
	var pk ragetypes.PeerPublicKey
	copy(pk[:], k.key.Public().(ed25519.PublicKey))
	return pk
}

type noopMonitoring struct{}

func (noopMonitoring) SendLog([]byte) {}
