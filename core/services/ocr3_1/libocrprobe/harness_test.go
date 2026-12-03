// Package libocrprobe runs real libocr OCR3.1 oracles in one process, with a toy plugin, to check how a follower
// behaves when its own processing of a round loses to state sync. It depends only on libocr; nothing from CRE runs.
package libocrprobe

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"math/big"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/curve25519"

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
)

const (
	nOracles = 4
	fFaulty  = 1
	// waitBound bounds every wait. It only turns a hang into a failure; no outcome depends on it.
	waitBound = 60 * time.Second
)

// timing is the DON's OCR3.1 timing. The scenarios force their outcome with gates, so these only set how fast rounds
// go and how long an epoch is; they are not what makes a follower win or lose a race.
type timing struct {
	deltaRound time.Duration
	deltaGrace time.Duration
	rMax       uint64
}

var defaultTiming = timing{deltaRound: 100 * time.Millisecond, deltaGrace: 50 * time.Millisecond, rMax: 12}

// don is four running oracles sharing one recorder.
type don struct {
	rec       *recorder
	tm        timing
	factories []*toyFactory
	oracles   []ocr.Oracle
	peers     []interface{ Close() error }
}

// startDON starts the oracles and waits until every one of them has committed a few rounds itself.
func startDON(t *testing.T, tm timing, h hook) *don {
	t.Helper()
	rec := newRecorder()
	d := &don{rec: rec, tm: tm}

	type node struct {
		offchain *offchainKeyring
		onchain  onchainKeyring
		peerID   string
		addr     string
		factory  types.BinaryNetworkEndpoint2Factory
	}
	nodes := make([]node, nOracles)
	for i := range nodes {
		_, peerKey, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		addr := freeLoopbackAddr(t)
		peer, err := networking.NewPeer(networking.PeerConfig{
			PeerKeyring:          peerKeyring{peerKey},
			Logger:               oracleLogger{oracle: i, rec: rec, t: t, verbose: verboseLogs},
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
		d.peers = append(d.peers, peer)
		f := peer.OCR3_1BinaryNetworkEndpointFactory()
		nodes[i] = node{offchain: newOffchainKeyring(t), onchain: newOnchainKeyring(i), peerID: f.PeerID(), addr: addr, factory: f}
	}

	identities := make([]confighelper.OracleIdentityExtra, nOracles)
	for i, n := range nodes {
		identities[i] = confighelper.OracleIdentityExtra{
			OracleIdentity: confighelper.OracleIdentity{
				OffchainPublicKey: n.offchain.OffchainPublicKey(),
				OnchainPublicKey:  n.onchain.address.Bytes(),
				PeerID:            n.peerID,
				TransmitAccount:   types.Account(n.onchain.address.Hex()),
			},
			ConfigEncryptionPublicKey: n.offchain.ConfigEncryptionPublicKey(),
		}
	}
	signers, transmitters, f, onchainConfig, offchainVersion, offchainConfig, err := ocr3_1confighelper.ContractSetConfigArgsForTests(
		ocr3_1confighelper.CheckPublicConfigLevelDangerInsaneForProduction,
		identities,
		fFaulty,
		10*time.Second, // deltaProgress: long, so epochs change only after rMax rounds
		tm.deltaRound,
		tm.deltaGrace,
		tm.rMax,
		time.Second, // deltaStage
		[]int{nOracles},
		nil, nil,
		5*time.Second,                                                                // maxDurationInitialization
		time.Second, time.Second, time.Second, time.Second, time.Second, time.Second, // warn durations
		time.Second, time.Second,
		ocr3_1confighelper.ContractSetConfigArgsOptionalConfig{
			// State sync can't decide how to catch up until it has summaries from its peers. The default (5s) would leave
			// a node unable to replay anything for the first seconds of the test.
			DeltaStateSyncSummaryInterval: new(200 * time.Millisecond),
		},
	)
	require.NoError(t, err)

	digester := evmutil.EVMOffchainConfigDigester{ChainID: 1337, ContractAddress: common.HexToAddress("0x1000000000000000000000000000000000000001")}
	tracker := ocrintegrationtesthelpers.NewMockContractConfigTracker(digester)
	require.NoError(t, tracker.SetConfig(signers, transmitters, f, onchainConfig, offchainVersion, offchainConfig))

	for i, n := range nodes {
		var bootstrappers []commontypes.BootstrapperLocator
		for j, m := range nodes {
			if j != i {
				bootstrappers = append(bootstrappers, commontypes.BootstrapperLocator{PeerID: m.peerID, Addrs: []string{m.addr}})
			}
		}
		factory := &toyFactory{oracle: i, rec: rec, hook: h, kv: make(chan ocr3_1types.ReadOnlyKeyValueState, 1)}
		d.factories = append(d.factories, factory)
		oracle, err := ocr.NewOracle(ocr.OCR3_1OracleArgs3[struct{}]{
			BinaryNetworkEndpointFactory: n.factory,
			V2Bootstrappers:              bootstrappers,
			ContractConfigTracker:        tracker,
			ContractTransmitter:          transmitter{account: types.Account(n.onchain.address.Hex())},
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
			Logger:                 oracleLogger{oracle: i, rec: rec, t: t, verbose: verboseLogs},
			MetricsRegisterer:      prometheus.NewRegistry(),
			MonitoringEndpoint:     noopMonitoring{},
			OffchainConfigDigester: digester,
			OffchainKeyring:        n.offchain,
			OnchainKeyring:         n.onchain,
			ReportingPluginFactory: factory,
		})
		require.NoError(t, err)
		require.NoError(t, oracle.Start())
		d.oracles = append(d.oracles, oracle)
	}
	t.Cleanup(func() {
		for _, o := range d.oracles {
			_ = o.Close()
		}
		for _, p := range d.peers {
			_ = p.Close()
		}
		if t.Failed() {
			rec.dump(t)
		}
	})

	for i := range nOracles {
		rec.waitFor(t, fmt.Sprintf("oracle %d to commit a round itself", i), func(e event) bool {
			return e.oracle == i && e.kind == "call" && e.method == "Committed" && e.seqNr >= 3
		})
	}
	return d
}

// committedSeqNr reads an oracle's latest committed seqNr from outside the plugin, the way a plugin's own goroutine
// would with ReadOnlyKeyValueState.
func (d *don) committedSeqNr(t *testing.T, oracle int) uint64 {
	t.Helper()
	kv := <-d.factories[oracle].kv
	d.factories[oracle].kv <- kv
	txn, err := kv.NewReadTransaction(context.Background())
	require.NoError(t, err)
	defer txn.Discard()
	return txn.SeqNr()
}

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

// onchainKeyring is never asked to sign anything that matters: the toy plugin makes no reports.
type onchainKeyring struct{ address common.Address }

func newOnchainKeyring(i int) onchainKeyring {
	return onchainKeyring{address: common.BigToAddress(big.NewInt(int64(i + 1)))}
}

var _ ocr3types.OnchainKeyring2[struct{}] = onchainKeyring{}

func (k onchainKeyring) Sign(types.ConfigDigest, uint64, ocr3types.ReportWithInfo[struct{}]) ([]byte, error) {
	return make([]byte, 65), nil
}

func (k onchainKeyring) Verify(types.OnchainPublicKey, types.ConfigDigest, uint64, ocr3types.ReportWithInfo[struct{}], []byte) bool {
	return true
}

func (k onchainKeyring) Has(pk types.OnchainPublicKey) bool {
	return common.BytesToAddress(pk) == k.address
}
func (k onchainKeyring) MaxSignatureLength() int { return 65 }
func (k onchainKeyring) DebugIdentifier() string { return k.address.Hex() }

type transmitter struct{ account types.Account }

func (tr transmitter) Transmit(context.Context, types.ConfigDigest, uint64, ocr3types.ReportWithInfo[struct{}], []types.AttributedOnchainSignature) error {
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

// verboseLogs prints every oracle's warnings and errors as they happen. Set LIBOCRPROBE_VERBOSE=1.
var verboseLogs = os.Getenv("LIBOCRPROBE_VERBOSE") != ""
