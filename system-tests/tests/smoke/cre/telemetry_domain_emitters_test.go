package cre

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudevents/sdk-go/binding/format/protobuf/v2/pb"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tc "github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"google.golang.org/grpc/metadata"

	chainselectors "github.com/smartcontractkit/chain-selectors"

	chippb "github.com/smartcontractkit/chainlink-common/pkg/chipingress/pb"
	t_helpers "github.com/smartcontractkit/chainlink/system-tests/tests/test-helpers"
	ttypes "github.com/smartcontractkit/chainlink/system-tests/tests/test-helpers/configuration"
)

// noAckEvent is one event received via PublishBatchNoAck, with the RPC's metadata.
type noAckEvent struct {
	domain  string
	nopInfo []string
	event   *pb.CloudEvent
}

//nolint:paralleltest // uses the shared environment
func Test_CRE_TelemetryManagerDomainEmitters(t *testing.T) {
	startUnsupportedTelemetryAnvil(t)
	testEnv := t_helpers.SetupTestEnvironmentWithConfig(t,
		t_helpers.GetTestConfig(t, "/configs/workflow-gateway-capabilities-don-telemetry-domains.toml"))
	ExecuteTelemetryDomainEmittersTest(t, testEnv)
}

// startUnsupportedTelemetryAnvil provides a real RPC endpoint whose chain ID is
// absent from chain-selectors. It must start before the CRE nodes load their config.
func startUnsupportedTelemetryAnvil(t *testing.T) {
	t.Helper()
	container, err := tc.GenericContainer(context.Background(), tc.GenericContainerRequest{
		ContainerRequest: tc.ContainerRequest{
			Image:        "ghcr.io/foundry-rs/foundry:stable",
			Entrypoint:   []string{"anvil", "--host", "0.0.0.0", "--chain-id", "4337", "-b", "0.5", "--mixed-mining"},
			ExposedPorts: []string{"8545/tcp"},
			HostConfigModifier: func(hc *container.HostConfig) {
				hc.PortBindings = network.PortMap{
					network.MustParsePort("8545/tcp"): []network.PortBinding{{HostPort: "8548"}},
				}
			},
			WaitingFor: wait.ForListeningPort("8545/tcp"),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = container.Terminate(context.Background()) })
}

// ExecuteTelemetryDomainEmittersTest proves the node side of the new telemetry
// manager (INFOPLAT-19706) end to end, in a mixed fleet: the workflow DON runs
// with TelemetryIngress.BeholderEnabled=true, the capabilities DON and the
// bootstrap/gateway node stay on the default WSRPC manager (a staged rollout).
//
// The workflow DON's EVM head reporters emit on every new head (anvil mines
// every 0.5s on both chains). Chains 1337 and 2337 resolve in chain-selectors,
// so their head reports must arrive at the sink via PublishBatchNoAck with the
// ccip domain header, the ccip source, and exactly the OTI-parity extensions.
// The node-only chain 4337 uses a separate Anvil but has no chain-selectors
// entry, so its head reports are dropped and counted in the manager's Beholder
// (OTel) unsupported metric. Unflagged nodes must produce no domain-emitter
// traffic, asserted via OTel resource attributes.
//
// Deliberately not asserted here (covered elsewhere): OTI parity on Kafka thin
// topics, NOP identity headers, schema-registry wire format, chip-ingress's
// metric surface (atlas chip-e2e, INFOPLAT-19512), ALB header routing
// (INFOPLAT-19697), and the head-report→ccip domain decision itself
// (TODO INFOPLAT-19709 — if that changes, this test changes with it).
func ExecuteTelemetryDomainEmittersTest(t *testing.T, testEnv *ttypes.TestEnvironment) {
	_, err := chainselectors.GetChainDetailsByChainIDAndFamily("4337", chainselectors.FamilyEVM)
	require.Error(t, err, "the unsupported test chain must not have a chain selector")

	workflowNodes := testEnv.Dons.MustWorkflowDON().Nodes
	workflowCSAKeys := make(map[string]struct{}, len(workflowNodes))
	for _, node := range workflowNodes {
		require.NotNil(t, node.Keys)
		require.NotNil(t, node.Keys.CSAKey, "workflow node %s has no CSA key", node.Name)
		workflowCSAKeys[strings.TrimPrefix(node.Keys.CSAKey.Key, "csa_")] = struct{}{}
	}
	require.Len(t, workflowCSAKeys, len(workflowNodes), "workflow nodes must have distinct CSA keys")

	otlpSink := t_helpers.StartOTLPMetricsSink(t, "0.0.0.0:4317")

	var mu sync.Mutex
	var noAckEvents []noAckEvent
	var ackSources []string
	sink := t_helpers.StartChipTestSinkWithNoAck(t,
		func(_ context.Context, event *pb.CloudEvent) (*chippb.PublishResponse, error) {
			mu.Lock()
			ackSources = append(ackSources, event.GetSource())
			mu.Unlock()
			return &chippb.PublishResponse{}, nil
		},
		func(_ context.Context, md metadata.MD, event *pb.CloudEvent) error {
			mu.Lock()
			defer mu.Unlock()
			noAckEvents = append(noAckEvents, noAckEvent{
				domain:  firstString(md.Get("chainlink-domain")),
				nopInfo: md.Get("x-include-nop-info"),
				event:   event,
			})
			return nil
		},
	)
	t.Cleanup(func() { sink.Shutdown(context.Background()) })

	// Every workflow-DON node must publish, and both registered chains must be observed.
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		seenKeys := make(map[string]struct{}, len(workflowCSAKeys))
		seen1337 := false
		seen2337 := false
		for _, e := range noAckEvents {
			key := ceAttr(e.event, "csapublickey")
			if _, expected := workflowCSAKeys[key]; expected {
				seenKeys[key] = struct{}{}
			}
			switch ceAttr(e.event, "chainselector") {
			case "3379446385462418246":
				seen1337 = true
			case "12922642891491394802":
				seen2337 = true
			}
		}
		return len(seenKeys) == len(workflowCSAKeys) && seen1337 && seen2337
	}, 3*time.Minute, 5*time.Second,
		"no head-report telemetry via PublishBatchNoAck — is the chip-router image no-ack capable (see the env config's chip_router note)?")

	mu.Lock()
	events := append([]noAckEvent(nil), noAckEvents...)
	sources := append([]string(nil), ackSources...)
	mu.Unlock()

	// The per-event contract (INFOPLAT-19715 acceptance criteria).
	wantExtensions := []string{
		"datacontenttype", "seqnum", "time", "legacytelemetry", "telemetrytype",
		"chainselector", "networkname", "contractid", "csapublickey", "partitionkey",
		"sentat", "recordedtime",
	}
	for _, e := range events {
		assert.Equal(t, "ccip", e.domain, "chainlink-domain header must match the job's domain")
		assert.NotEmpty(t, e.nopInfo, "the publish must carry x-include-nop-info")
		assert.Equal(t, "ccip.telemetry.head-report", e.event.GetSource(), "the CloudEvent source is in the ccip domain")
		assert.Equal(t, "telem.HeadReportRequest", e.event.GetType())
		assert.Equal(t, "head-report", ceAttr(e.event, "telemetrytype"))
		assert.Equal(t, "true", ceAttr(e.event, "legacytelemetry"))
		assert.Contains(t, []string{"3379446385462418246", "12922642891491394802"}, ceAttr(e.event, "chainselector"),
			"only registered chains 1337 and 2337 may publish")
		assert.Equal(t, "evm", ceAttr(e.event, "networkname"))
		assert.Empty(t, ceAttr(e.event, "contractid"), "head reports have no contract")
		pubKey := ceAttr(e.event, "csapublickey")
		assert.Contains(t, workflowCSAKeys, pubKey, "only workflow-DON CSA keys may publish domain telemetry")
		assert.Equal(t, "-"+pubKey, ceAttr(e.event, "partitionkey"), "OTI's head-report key: no contract, so '-<pubkey>'")
		assert.Regexp(t, `^\d{10,}$`, ceAttr(e.event, "sentat"), "sent-at is unix-nanos digits")
		assert.NotNil(t, e.event.GetAttributes()["recordedtime"].GetCeTimestamp())

		var keys []string
		for k := range e.event.GetAttributes() {
			keys = append(keys, k)
		}
		assert.ElementsMatch(t, wantExtensions, keys,
			"exactly the OTI-parity extensions — chip-ingress, not the node, adds nodeoperatorname/nodename/receivedat")
	}
	for _, src := range sources {
		assert.NotContains(t, src, ".telemetry.", "no telemetry-manager events via Publish/PublishBatch (the ack path)")
	}

	// The manager's own Beholder (OTel) metrics: sent only from the flagged DON,
	// and the unresolvable chain's drops counted.
	require.Eventually(t, func() bool {
		return otlpSink.Counter("telemetry_messages_sent_total",
			map[string]string{"domain": "ccip"}, map[string]string{"node.don": "workflow"}) > 0 &&
			otlpSink.Counter("telemetry_messages_unsupported_total",
				map[string]string{"reason": "chain", "telemetry_type": "head-report"}, map[string]string{"node.don": "workflow"}) > 0
	}, 3*time.Minute, 5*time.Second,
		"expected sent metrics from the workflow DON and chain-4337 drop metrics")

	assert.Zero(t, otlpSink.Counter("telemetry_messages_sent_total", nil, map[string]string{"node.don": "capabilities"}),
		"flag-off capabilities DON must not emit domain-emitter telemetry")
	assert.Zero(t, otlpSink.Counter("telemetry_messages_sent_total", nil, map[string]string{"node.don": "bootstrap-gateway"}),
		"flag-off bootstrap/gateway node must not emit domain-emitter telemetry")
}

func firstString(vals []string) string {
	if len(vals) > 0 {
		return vals[0]
	}
	return ""
}

func ceAttr(event *pb.CloudEvent, key string) string {
	if a, ok := event.GetAttributes()[key]; ok {
		return a.GetCeString()
	}
	return ""
}
