package cre

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func shardedGatewayTestTopology() *Topology {
	return &Topology{
		DonsMetadata: &DonsMetadata{
			dons: []*DonMetadata{
				{Name: "workflow-1-zone-a-shard-1", ShardIndex: 1, Flags: []string{WorkflowDON, ShardDON}},
				{Name: "workflow-1-zone-a", ShardIndex: 0, Flags: []string{WorkflowDON, ShardDON}},
				{Name: "chain-capabilities-zone-a", Flags: []string{CapabilitiesDON, VaultCapability}},
			},
		},
	}
}

func TestTopology_WithShardedDONs(t *testing.T) {
	t.Parallel()

	topology := shardedGatewayTestTopology()
	services := []GatewayServiceConfig{
		{ServiceName: "workflows", DONs: []string{"workflow-1-zone-a", "workflow-1-zone-a-shard-1"}},
		// Only shard 0 has the feature, but the whole shard group is registered.
		{ServiceName: "confidential", DONs: []string{"workflow-1-zone-a"}},
		{ServiceName: "vault", DONs: []string{"chain-capabilities-zone-a"}},
	}

	got := topology.WithShardedDONs(services)

	group := []string{"workflow-1-zone-a", "workflow-1-zone-a-shard-1"}
	require.Empty(t, got[0].DONs)
	require.Equal(t, [][]string{group}, got[0].ShardedDONs)
	require.Empty(t, got[1].DONs)
	require.Equal(t, [][]string{group}, got[1].ShardedDONs)
	require.Equal(t, []string{"chain-capabilities-zone-a"}, got[2].DONs)
	require.Empty(t, got[2].ShardedDONs)
	require.Equal(t, []string{"workflow-1-zone-a", "workflow-1-zone-a-shard-1"}, services[0].DONs, "input must not be modified")
}

func TestTopology_WithShardedDONs_noSharding(t *testing.T) {
	t.Parallel()

	topology := &Topology{DonsMetadata: &DonsMetadata{dons: []*DonMetadata{{Name: "workflow", Flags: []string{WorkflowDON}}}}}
	services := []GatewayServiceConfig{{ServiceName: "workflows", DONs: []string{"workflow"}}}

	require.Equal(t, services, topology.WithShardedDONs(services))
}

func TestTopology_GatewayConnectorDonID(t *testing.T) {
	t.Parallel()

	topology := shardedGatewayTestTopology()

	require.Equal(t, "workflow-1-zone-a", topology.GatewayConnectorDonID(topology.donByName("workflow-1-zone-a")))
	require.Equal(t, "workflow-1-zone-a_shard-1", topology.GatewayConnectorDonID(topology.donByName("workflow-1-zone-a-shard-1")))
	require.Equal(t, "chain-capabilities-zone-a", topology.GatewayConnectorDonID(topology.donByName("chain-capabilities-zone-a")))
}
