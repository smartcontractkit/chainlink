package cre

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-testing-framework/framework/components/clnode"
)

func TestUserConfigEnablesOffchainRegistry(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		config string
		want   bool
	}{
		{name: "empty", config: "", want: false},
		{name: "gate on", config: "[Capabilities.Local]\nUseOffchainRegistry = true\n", want: true},
		{name: "gate off", config: "[Capabilities.Local]\nUseOffchainRegistry = false\n", want: false},
		{name: "gate unset", config: "[Capabilities.Local]\nRegistryBasedLaunchAllowlist = ['^evm:']\n", want: false},
		{name: "gate on with other settings", config: "[P2P]\nEnableExperimentalRageP2P = true\n\n[Capabilities.Local]\nUseOffchainRegistry = true\n\n[CRE]\nEnableDKGRecipient = true\n", want: true},
		{name: "invalid toml", config: "[[[", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, userConfigEnablesOffchainRegistry(tt.config))
		})
	}
}

func TestNodeSet_UsesOffchainRegistry(t *testing.T) {
	t.Parallel()

	spec := func(userConfig string) *NodeSpecWithRole {
		return &NodeSpecWithRole{Input: &clnode.Input{Node: &clnode.NodeInput{UserConfigOverrides: userConfig}}}
	}
	gateOn := "[Capabilities.Local]\nUseOffchainRegistry = true\n"

	t.Run("no node specs", func(t *testing.T) {
		t.Parallel()
		require.False(t, (&NodeSet{}).UsesOffchainRegistry())
	})
	t.Run("every node has the gate on", func(t *testing.T) {
		t.Parallel()
		require.True(t, (&NodeSet{NodeSpecs: []*NodeSpecWithRole{spec(gateOn), spec(gateOn)}}).UsesOffchainRegistry())
	})
	t.Run("one node without the gate", func(t *testing.T) {
		t.Parallel()
		require.False(t, (&NodeSet{NodeSpecs: []*NodeSpecWithRole{spec(gateOn), spec("")}}).UsesOffchainRegistry())
	})
	t.Run("nil spec parts", func(t *testing.T) {
		t.Parallel()
		require.False(t, (&NodeSet{NodeSpecs: []*NodeSpecWithRole{nil}}).UsesOffchainRegistry())
		require.False(t, (&NodeSet{NodeSpecs: []*NodeSpecWithRole{{}}}).UsesOffchainRegistry())
		require.False(t, (&NodeSet{NodeSpecs: []*NodeSpecWithRole{{Input: &clnode.Input{}}}}).UsesOffchainRegistry())
	})
}
