package pkg

import (
	"testing"

	"github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGateway_Validate_DONCentric(t *testing.T) {
	t.Parallel()

	g := GatewayJob{}
	require.ErrorContains(t, g.Validate(), "must provide job name")

	g.JobName = "AGatewayJob"
	require.ErrorContains(t, g.Validate(), "must provide at least one target DON")
}

func TestGateway_Validate_ServiceCentric(t *testing.T) {
	t.Parallel()

	g := GatewayJob{ServiceCentricFormatEnabled: true}
	require.ErrorContains(t, g.Validate(), "must provide job name")

	g.JobName = "AGatewayJob"
	require.ErrorContains(t, g.Validate(), "must provide at least one DON")

	g.DONs = []TargetDON{{ID: "don1"}}
	require.ErrorContains(t, g.Validate(), "must provide at least one service")
}

func newPongTimeoutTestJob(pongTimeoutSec int) GatewayJob {
	return GatewayJob{
		ServiceCentricFormatEnabled: true,
		JobName:                     "Gateway1",
		RequestTimeoutSec:           15,
		PongTimeoutSec:              pongTimeoutSec,
		DONs: []TargetDON{{
			ID:      "workflow_1",
			Members: []TargetDONMember{{Address: "0xabc", Name: "Node 1"}},
		}},
		Services: []GatewayServiceConfig{{
			ServiceName: ServiceNameWorkflows,
			Handlers:    []string{GatewayHandlerTypeWebAPICapabilities},
			DONs:        []string{"workflow_1"},
		}},
	}
}

func TestGateway_Validate_PongTimeout(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		pong    int
		wantErr string
	}{
		{name: "unset disables the deadline", pong: 0},
		{name: "above heartbeat", pong: heartbeatIntervalSec + 1},
		{name: "equal to heartbeat", pong: heartbeatIntervalSec, wantErr: "pong timeout must be 0 or greater"},
		{name: "below heartbeat", pong: 5, wantErr: "pong timeout must be 0 or greater"},
		{name: "negative", pong: -1, wantErr: "pong timeout must be 0 or greater"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := newPongTimeoutTestJob(tc.pong).Validate()
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestGateway_Resolve_PongTimeout(t *testing.T) {
	t.Parallel()

	unset, err := newPongTimeoutTestJob(0).Resolve(0)
	require.NoError(t, err)
	assert.NotContains(t, unset, "PongTimeoutSec")

	set, err := newPongTimeoutTestJob(60).Resolve(0)
	require.NoError(t, err)
	assert.Contains(t, set, "HeartbeatIntervalSec = 20\nPongTimeoutSec = 60\n")
}

func TestNewDefaultConfidentialRelayHandler(t *testing.T) {
	t.Parallel()

	got := newDefaultConfidentialRelayHandler(14)

	assert.Equal(t, GatewayHandlerTypeConfidentialRelay, got.Name)
	assert.Equal(t, ServiceNameConfidential, got.ServiceName)
	assert.Equal(t, confidentialRelayHandlerConfig{RequestTimeoutSec: 14}, got.Config)
}

func TestGateway_authGatewayIDForNode(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name string
		job  GatewayJob
		idx  int
		want string
	}{
		{
			name: "default prefix",
			job:  GatewayJob{},
			idx:  0,
			want: "gateway-node-0",
		},
		{
			name: "custom prefix",
			job:  GatewayJob{AuthGatewayIDPrefix: "griddle-node-"},
			idx:  1,
			want: "griddle-node-1",
		},
		{
			name: "full ID override",
			job: GatewayJob{
				AuthGatewayID:       "legacy-node-0",
				AuthGatewayIDPrefix: "griddle-node-",
			},
			idx:  1,
			want: "legacy-node-0",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, tc.job.authGatewayIDForNode(tc.idx))
		})
	}
}

const (
	expected = `type = 'gateway'
schemaVersion = 1
name = 'Gateway1'
externalJobID = '4657f08a-e8cd-526f-9c13-66bbef7e4e03'
forwardingAllowed = false

[gatewayConfig]
[gatewayConfig.ConnectionManagerConfig]
AuthChallengeLen = 10
AuthGatewayId = 'gateway-node-1'
AuthTimestampToleranceSec = 5
HeartbeatIntervalSec = 20

[[gatewayConfig.ShardedDONs]]
DonName = 'workflow_1'
F = 1

[[gatewayConfig.ShardedDONs.Shards]]
[[gatewayConfig.ShardedDONs.Shards.Nodes]]
Address = '0xabc'
Name = 'Node 1'

[[gatewayConfig.ShardedDONs.Shards.Nodes]]
Address = '0xdef'
Name = 'Node 2'

[[gatewayConfig.ShardedDONs.Shards.Nodes]]
Address = '0xghi'
Name = 'Node 3'

[[gatewayConfig.ShardedDONs.Shards.Nodes]]
Address = '0xjkl'
Name = 'Node 4'

[[gatewayConfig.ShardedDONs]]
DonName = 'workflow_2'
F = 0

[[gatewayConfig.ShardedDONs.Shards]]
[[gatewayConfig.ShardedDONs.Shards.Nodes]]
Address = '0x2abc'
Name = 'Node 1'

[[gatewayConfig.ShardedDONs.Shards.Nodes]]
Address = '0x2def'
Name = 'Node 2'

[[gatewayConfig.ShardedDONs.Shards.Nodes]]
Address = '0x2ghi'
Name = 'Node 3'

[[gatewayConfig.ShardedDONs.Shards.Nodes]]
Address = '0x2jkl'
Name = 'Node 4'

[[gatewayConfig.Services]]
ServiceName = 'workflows'
DONs = ['workflow_1', 'workflow_2']

[[gatewayConfig.Services.Handlers]]
Name = 'web-api-capabilities'

[gatewayConfig.Services.Handlers.Config]
maxAllowedMessageAgeSec = 1000

[gatewayConfig.Services.Handlers.Config.NodeRateLimiter]
globalBurst = 10
globalRPS = 50
perSenderBurst = 10
perSenderRPS = 10

[gatewayConfig.HTTPClientConfig]
MaxResponseBytes = 50000000
AllowedPorts = [443]
AllowedSchemes = ['https']
AllowedIPsCIDR = []

[gatewayConfig.NodeServerConfig]
HandshakeTimeoutMillis = 1000
MaxRequestBytes = 100000
Path = '/'
Port = 5003
ReadTimeoutMillis = 1000
RequestTimeoutMillis = 15000
WriteTimeoutMillis = 1000

[gatewayConfig.UserServerConfig]
ContentTypeHeader = 'application/jsonrpc'
MaxRequestBytes = 100000
Path = '/'
Port = 5002
ReadTimeoutMillis = 15000
RequestTimeoutMillis = 15000
WriteTimeoutMillis = 16000
`

	expectedWithVault = `type = 'gateway'
schemaVersion = 1
name = 'Gateway1'
externalJobID = '4657f08a-e8cd-526f-9c13-66bbef7e4e03'
forwardingAllowed = false

[gatewayConfig]
[gatewayConfig.ConnectionManagerConfig]
AuthChallengeLen = 10
AuthGatewayId = 'gateway-node-1'
AuthTimestampToleranceSec = 5
HeartbeatIntervalSec = 20

[[gatewayConfig.ShardedDONs]]
DonName = 'workflow_1'
F = 1

[[gatewayConfig.ShardedDONs.Shards]]
[[gatewayConfig.ShardedDONs.Shards.Nodes]]
Address = '0xabc'
Name = 'Node 1'

[[gatewayConfig.ShardedDONs.Shards.Nodes]]
Address = '0xdef'
Name = 'Node 2'

[[gatewayConfig.ShardedDONs.Shards.Nodes]]
Address = '0xghi'
Name = 'Node 3'

[[gatewayConfig.ShardedDONs.Shards.Nodes]]
Address = '0xjkl'
Name = 'Node 4'

[[gatewayConfig.ShardedDONs]]
DonName = 'workflow_2'
F = 0

[[gatewayConfig.ShardedDONs.Shards]]
[[gatewayConfig.ShardedDONs.Shards.Nodes]]
Address = '0x2abc'
Name = 'Node 1'

[[gatewayConfig.ShardedDONs.Shards.Nodes]]
Address = '0x2def'
Name = 'Node 2'

[[gatewayConfig.ShardedDONs.Shards.Nodes]]
Address = '0x2ghi'
Name = 'Node 3'

[[gatewayConfig.ShardedDONs.Shards.Nodes]]
Address = '0x2jkl'
Name = 'Node 4'

[[gatewayConfig.Services]]
ServiceName = 'workflows'
DONs = ['workflow_1', 'workflow_2']

[[gatewayConfig.Services.Handlers]]
Name = 'web-api-capabilities'

[gatewayConfig.Services.Handlers.Config]
maxAllowedMessageAgeSec = 1000

[gatewayConfig.Services.Handlers.Config.NodeRateLimiter]
globalBurst = 10
globalRPS = 50
perSenderBurst = 10
perSenderRPS = 10

[[gatewayConfig.Services]]
ServiceName = 'vault'
DONs = ['workflow_1']

[[gatewayConfig.Services.Handlers]]
Name = 'vault'
ServiceName = 'vault'

[gatewayConfig.Services.Handlers.Config]
requestTimeoutSec = 14

[gatewayConfig.Services.Handlers.Config.NodeRateLimiter]
globalBurst = 10
globalRPS = 50
perSenderBurst = 10
perSenderRPS = 10

[gatewayConfig.HTTPClientConfig]
MaxResponseBytes = 50000000
AllowedPorts = [443]
AllowedSchemes = ['https']
AllowedIPsCIDR = []

[gatewayConfig.NodeServerConfig]
HandshakeTimeoutMillis = 1000
MaxRequestBytes = 100000
Path = '/'
Port = 5003
ReadTimeoutMillis = 1000
RequestTimeoutMillis = 15000
WriteTimeoutMillis = 1000

[gatewayConfig.UserServerConfig]
ContentTypeHeader = 'application/jsonrpc'
MaxRequestBytes = 100000
Path = '/'
Port = 5002
ReadTimeoutMillis = 15000
RequestTimeoutMillis = 15000
WriteTimeoutMillis = 16000
`

	expectedWithHTTPCapabilities = `type = 'gateway'
schemaVersion = 1
name = 'Gateway1'
externalJobID = '4657f08a-e8cd-526f-9c13-66bbef7e4e03'
forwardingAllowed = false

[gatewayConfig]
[gatewayConfig.ConnectionManagerConfig]
AuthChallengeLen = 10
AuthGatewayId = 'gateway-node-1'
AuthTimestampToleranceSec = 5
HeartbeatIntervalSec = 20

[[gatewayConfig.ShardedDONs]]
DonName = 'workflow_1'
F = 3

[[gatewayConfig.ShardedDONs.Shards]]
[[gatewayConfig.ShardedDONs.Shards.Nodes]]
Address = '0xabc'
Name = 'Node 1'

[[gatewayConfig.ShardedDONs.Shards.Nodes]]
Address = '0xdef'
Name = 'Node 2'

[[gatewayConfig.ShardedDONs]]
DonName = 'workflow_2'
F = 0

[[gatewayConfig.ShardedDONs.Shards]]
[[gatewayConfig.ShardedDONs.Shards.Nodes]]
Address = '0xghi'
Name = 'Node 3'

[[gatewayConfig.ShardedDONs.Shards.Nodes]]
Address = '0xjkl'
Name = 'Node 4'

[[gatewayConfig.Services]]
ServiceName = 'workflows'
DONs = ['workflow_1']

[[gatewayConfig.Services.Handlers]]
Name = 'http-capabilities'
ServiceName = 'workflows'

[gatewayConfig.Services.Handlers.Config]
CleanUpPeriodMs = 600000

[gatewayConfig.Services.Handlers.Config.NodeRateLimiter]
globalBurst = 100
globalRPS = 500
perSenderBurst = 100
perSenderRPS = 100

[[gatewayConfig.Services]]
ServiceName = 'vault'
DONs = ['workflow_2']

[[gatewayConfig.Services.Handlers]]
Name = 'vault'
ServiceName = 'vault'

[gatewayConfig.Services.Handlers.Config]
requestTimeoutSec = 14

[gatewayConfig.Services.Handlers.Config.NodeRateLimiter]
globalBurst = 10
globalRPS = 50
perSenderBurst = 10
perSenderRPS = 10

[gatewayConfig.HTTPClientConfig]
MaxResponseBytes = 50000000
AllowedPorts = [443]
AllowedSchemes = ['https']
AllowedIPsCIDR = []

[gatewayConfig.NodeServerConfig]
HandshakeTimeoutMillis = 1000
MaxRequestBytes = 100000
Path = '/'
Port = 5003
ReadTimeoutMillis = 1000
RequestTimeoutMillis = 15000
WriteTimeoutMillis = 1000

[gatewayConfig.UserServerConfig]
ContentTypeHeader = 'application/jsonrpc'
MaxRequestBytes = 100000
Path = '/'
Port = 5002
ReadTimeoutMillis = 15000
RequestTimeoutMillis = 15000
WriteTimeoutMillis = 16000
`
)

func TestGateway_Resolve_ServiceCentric(t *testing.T) {
	t.Parallel()

	g := GatewayJob{
		ServiceCentricFormatEnabled: true,
		JobName:                     "Gateway1",
		RequestTimeoutSec:           15,
		DONs: []TargetDON{
			{
				ID: "workflow_1",
				F:  1,
				Members: []TargetDONMember{
					{Address: "0xabc", Name: "Node 1"},
					{Address: "0xdef", Name: "Node 2"},
					{Address: "0xghi", Name: "Node 3"},
					{Address: "0xjkl", Name: "Node 4"},
				},
			},
			{
				ID: "workflow_2",
				Members: []TargetDONMember{
					{Address: "0x2abc", Name: "Node 1"},
					{Address: "0x2def", Name: "Node 2"},
					{Address: "0x2ghi", Name: "Node 3"},
					{Address: "0x2jkl", Name: "Node 4"},
				},
			},
		},
		Services: []GatewayServiceConfig{
			{
				ServiceName: ServiceNameWorkflows,
				Handlers:    []string{GatewayHandlerTypeWebAPICapabilities},
				DONs:        []string{"workflow_1", "workflow_2"},
			},
		},
	}

	spec, err := g.Resolve(1)
	require.NoError(t, err)
	assert.Equal(t, expected, spec)
}

func TestGateway_Resolve_WithVaultHandler_ServiceCentric(t *testing.T) {
	t.Parallel()

	g := GatewayJob{
		ServiceCentricFormatEnabled: true,
		JobName:                     "Gateway1",
		RequestTimeoutSec:           15,
		DONs: []TargetDON{
			{
				ID: "workflow_1",
				F:  1,
				Members: []TargetDONMember{
					{Address: "0xabc", Name: "Node 1"},
					{Address: "0xdef", Name: "Node 2"},
					{Address: "0xghi", Name: "Node 3"},
					{Address: "0xjkl", Name: "Node 4"},
				},
			},
			{
				ID: "workflow_2",
				Members: []TargetDONMember{
					{Address: "0x2abc", Name: "Node 1"},
					{Address: "0x2def", Name: "Node 2"},
					{Address: "0x2ghi", Name: "Node 3"},
					{Address: "0x2jkl", Name: "Node 4"},
				},
			},
		},
		Services: []GatewayServiceConfig{
			{
				ServiceName: ServiceNameWorkflows,
				Handlers:    []string{GatewayHandlerTypeWebAPICapabilities},
				DONs:        []string{"workflow_1", "workflow_2"},
			},
			{
				ServiceName: ServiceNameVault,
				Handlers:    []string{GatewayHandlerTypeVault},
				DONs:        []string{"workflow_1"},
			},
		},
	}

	spec, err := g.Resolve(1)
	require.NoError(t, err)
	assert.Equal(t, expectedWithVault, spec)
}

func TestGateway_Resolve_WithHTTPCapabilitiesHandler_ServiceCentric(t *testing.T) {
	t.Parallel()

	g := GatewayJob{
		ServiceCentricFormatEnabled: true,
		JobName:                     "Gateway1",
		RequestTimeoutSec:           15,
		DONs: []TargetDON{
			{
				ID: "workflow_1",
				F:  3,
				Members: []TargetDONMember{
					{Address: "0xabc", Name: "Node 1"},
					{Address: "0xdef", Name: "Node 2"},
				},
			},
			{
				ID: "workflow_2",
				Members: []TargetDONMember{
					{Address: "0xghi", Name: "Node 3"},
					{Address: "0xjkl", Name: "Node 4"},
				},
			},
		},
		Services: []GatewayServiceConfig{
			{
				ServiceName: ServiceNameWorkflows,
				Handlers:    []string{GatewayHandlerTypeHTTPCapabilities},
				DONs:        []string{"workflow_1"},
			},
			{
				ServiceName: ServiceNameVault,
				Handlers:    []string{GatewayHandlerTypeVault},
				DONs:        []string{"workflow_2"},
			},
		},
	}

	spec, err := g.Resolve(1)
	require.NoError(t, err)
	assert.Equal(t, expectedWithHTTPCapabilities, spec)
}

const (
	expectedDONCentric = `type = 'gateway'
schemaVersion = 1
name = 'Gateway1'
externalJobID = '4657f08a-e8cd-526f-9c13-66bbef7e4e03'
forwardingAllowed = false

[gatewayConfig]
[gatewayConfig.ConnectionManagerConfig]
AuthChallengeLen = 10
AuthGatewayId = 'gateway-node-1'
AuthTimestampToleranceSec = 5
HeartbeatIntervalSec = 20

[[gatewayConfig.Dons]]
DonId = 'workflow_1'
F = 1

[[gatewayConfig.Dons.Handlers]]
Name = 'web-api-capabilities'

[gatewayConfig.Dons.Handlers.Config]
maxAllowedMessageAgeSec = 1000

[gatewayConfig.Dons.Handlers.Config.NodeRateLimiter]
globalBurst = 10
globalRPS = 50
perSenderBurst = 10
perSenderRPS = 10

[[gatewayConfig.Dons.Members]]
Address = '0xabc'
Name = 'Node 1'

[[gatewayConfig.Dons.Members]]
Address = '0xdef'
Name = 'Node 2'

[[gatewayConfig.Dons.Members]]
Address = '0xghi'
Name = 'Node 3'

[[gatewayConfig.Dons.Members]]
Address = '0xjkl'
Name = 'Node 4'

[[gatewayConfig.Dons]]
DonId = 'workflow_2'
F = 0

[[gatewayConfig.Dons.Handlers]]
Name = 'web-api-capabilities'

[gatewayConfig.Dons.Handlers.Config]
maxAllowedMessageAgeSec = 1000

[gatewayConfig.Dons.Handlers.Config.NodeRateLimiter]
globalBurst = 10
globalRPS = 50
perSenderBurst = 10
perSenderRPS = 10

[[gatewayConfig.Dons.Members]]
Address = '0x2abc'
Name = 'Node 1'

[[gatewayConfig.Dons.Members]]
Address = '0x2def'
Name = 'Node 2'

[[gatewayConfig.Dons.Members]]
Address = '0x2ghi'
Name = 'Node 3'

[[gatewayConfig.Dons.Members]]
Address = '0x2jkl'
Name = 'Node 4'

[gatewayConfig.HTTPClientConfig]
MaxResponseBytes = 50000000
AllowedPorts = [443]
AllowedSchemes = ['https']
AllowedIPsCIDR = []

[gatewayConfig.NodeServerConfig]
HandshakeTimeoutMillis = 1000
MaxRequestBytes = 100000
Path = '/'
Port = 5003
ReadTimeoutMillis = 1000
RequestTimeoutMillis = 15000
WriteTimeoutMillis = 1000

[gatewayConfig.UserServerConfig]
ContentTypeHeader = 'application/jsonrpc'
MaxRequestBytes = 100000
Path = '/'
Port = 5002
ReadTimeoutMillis = 15000
RequestTimeoutMillis = 15000
WriteTimeoutMillis = 16000
`
)

func TestGateway_Resolve_DONCentric(t *testing.T) {
	t.Parallel()

	g := GatewayJob{
		JobName:           "Gateway1",
		RequestTimeoutSec: 15,
		TargetDONs: []TargetDON{
			{
				ID:       "workflow_1",
				F:        1,
				Handlers: []string{GatewayHandlerTypeWebAPICapabilities},
				Members: []TargetDONMember{
					{Address: "0xabc", Name: "Node 1"},
					{Address: "0xdef", Name: "Node 2"},
					{Address: "0xghi", Name: "Node 3"},
					{Address: "0xjkl", Name: "Node 4"},
				},
			},
			{
				ID:       "workflow_2",
				Handlers: []string{GatewayHandlerTypeWebAPICapabilities},
				Members: []TargetDONMember{
					{Address: "0x2abc", Name: "Node 1"},
					{Address: "0x2def", Name: "Node 2"},
					{Address: "0x2ghi", Name: "Node 3"},
					{Address: "0x2jkl", Name: "Node 4"},
				},
			},
		},
	}

	spec, err := g.Resolve(1)
	require.NoError(t, err)
	assert.Equal(t, expectedDONCentric, spec)
}

func TestGateway_Resolve_VaultHandlerAuth0TenantIDIsNumeric(t *testing.T) {
	t.Parallel()

	g := GatewayJob{
		ServiceCentricFormatEnabled: true,
		JobName:                     "GatewayAuth0",
		RequestTimeoutSec:           15,
		DONs: []TargetDON{
			{
				ID: "workflow_1",
				F:  1,
				Members: []TargetDONMember{
					{Address: "0xabc", Name: "Node 1"},
				},
			},
		},
		Services: []GatewayServiceConfig{
			{
				ServiceName: ServiceNameVault,
				Handlers:    []string{GatewayHandlerTypeVault},
				DONs:        []string{"workflow_1"},
				Auth0: &Auth0Config{
					IssuerURL: "https://example.auth0.com/",
					Audience:  "https://vault.example.com",
					TenantID:  3,
				},
			},
		},
	}

	spec, err := g.Resolve(1)
	require.NoError(t, err)
	assert.Contains(t, spec, "tenantID = 3")
	assert.NotContains(t, spec, "tenantID = '3'")

	var decoded struct {
		GatewayConfig struct {
			Services []struct {
				Handlers []struct {
					Config struct {
						Auth0 struct {
							IssuerURL string `toml:"issuerURL"`
							Audience  string `toml:"audience"`
							TenantID  uint64 `toml:"tenantID"`
						} `toml:"auth0"`
					} `toml:"Config"`
				} `toml:"Handlers"`
			} `toml:"Services"`
		} `toml:"gatewayConfig"`
	}
	require.NoError(t, toml.Unmarshal([]byte(spec), &decoded))
	require.Len(t, decoded.GatewayConfig.Services, 1)
	require.Len(t, decoded.GatewayConfig.Services[0].Handlers, 1)
	assert.Equal(t, uint64(3), decoded.GatewayConfig.Services[0].Handlers[0].Config.Auth0.TenantID)
}

func TestGateway_buildServicesAndShardedDONs_Shards(t *testing.T) {
	t.Parallel()

	g := GatewayJob{
		ServiceCentricFormatEnabled: true,
		DONs: []TargetDON{
			{
				ID: "workflow",
				F:  1,
				Shards: [][]TargetDONMember{
					{{Address: "0x01", Name: "n1"}},
					{{Address: "0x02", Name: "n2"}},
				},
			},
			{
				ID:      "vault",
				F:       0,
				Members: []TargetDONMember{{Address: "0x03", Name: "n3"}},
			},
		},
	}

	dons, _, err := g.buildServicesAndShardedDONs()
	require.NoError(t, err)
	assert.Equal(t, []shardedDON{
		{
			DonName: "workflow",
			F:       1,
			Shards: []shard{
				{Nodes: []member{{Address: "0x01", Name: "n1"}}},
				{Nodes: []member{{Address: "0x02", Name: "n2"}}},
			},
		},
		{
			DonName: "vault",
			F:       0,
			Shards:  []shard{{Nodes: []member{{Address: "0x03", Name: "n3"}}}},
		},
	}, dons)
}

func TestGateway_HTTPCapabilitiesNodeRateLimiter(t *testing.T) {
	t.Parallel()

	newJob := func(limiter *NodeRateLimiter) GatewayJob {
		g := newPongTimeoutTestJob(0)
		g.Services[0].Handlers = []string{GatewayHandlerTypeHTTPCapabilities}
		g.Services[0].HTTPCapabilitiesNodeRateLimiter = limiter
		return g
	}

	t.Run("default", func(t *testing.T) {
		t.Parallel()
		spec, err := newJob(nil).Resolve(0)
		require.NoError(t, err)
		assert.Contains(t, spec, "globalBurst = 100\nglobalRPS = 500\nperSenderBurst = 100\nperSenderRPS = 100\n")
	})

	t.Run("override", func(t *testing.T) {
		t.Parallel()
		g := newJob(&NodeRateLimiter{GlobalRPS: 5000, GlobalBurst: 1000, PerSenderRPS: 1000, PerSenderBurst: 500})
		require.NoError(t, g.Validate())
		spec, err := g.Resolve(0)
		require.NoError(t, err)
		assert.Contains(t, spec, "globalBurst = 1000\nglobalRPS = 5000\nperSenderBurst = 500\nperSenderRPS = 1000\n")
		assert.NotContains(t, spec, "globalRPS = 500\n")
	})

	t.Run("invalid values", func(t *testing.T) {
		t.Parallel()
		g := newJob(&NodeRateLimiter{GlobalRPS: 5000, GlobalBurst: 1000, PerSenderRPS: 0, PerSenderBurst: 500})
		require.ErrorContains(t, g.Validate(), "node rate limiter values must be greater than 0")
	})

	t.Run("without http-capabilities handler", func(t *testing.T) {
		t.Parallel()
		g := newJob(&NodeRateLimiter{GlobalRPS: 1, GlobalBurst: 1, PerSenderRPS: 1, PerSenderBurst: 1})
		g.Services[0].Handlers = []string{GatewayHandlerTypeWebAPICapabilities}
		require.ErrorContains(t, g.Validate(), "set without the http-capabilities handler")
	})
}
