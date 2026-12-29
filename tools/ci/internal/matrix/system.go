package matrix

import (
	"context"
	"fmt"
)

// CRES smoke & regression topology structure.
type TopologyConfig struct {
	Topology string `json:"topology,omitempty"`
	Configs  string `json:"configs"`
}

// CRES smoke options.
type CRESmokeOptions struct {
	Dir        string
	RunID      string
	RunAttempt string
	SpotFlag   string
}

// CRES smoke matrix entry.
type CRESmokeEntry struct {
	TestName string `json:"test_name"`
	Topology string `json:"topology"`
	Configs  string `json:"configs"`
	TestID   int    `json:"test_id"`
	RunsOn   string `json:"runs_on"`
}

// CRERegression options.
type CRERegressionOptions struct {
	Dir        string
	RunID      string
	RunAttempt string
	SpotFlag   string
}

// CRERegression matrix entry.
type CRERegressionEntry struct {
	TestName string `json:"test_name"`
	TestID   int    `json:"test_id"`
	Configs  string `json:"configs"`
	RunsOn   string `json:"runs_on"`
}

var defaultCRESmokePerTestTopologies = map[string][]TopologyConfig{
	"Test_CRE_TelemetryManagerDomainEmitters": {
		{Topology: "workflow-gateway-capabilities", Configs: "configs/workflow-gateway-capabilities-don-telemetry-domains.toml"},
	},
	"Test_CRE_V2_Suite_Bucket_B": {
		{Topology: "workflow-gateway-capabilities", Configs: "configs/workflow-gateway-capabilities-don.toml"},
		{Topology: "workflow-gateway-capabilities-vault-stall-purge", Configs: "configs/workflow-gateway-capabilities-don-vault-stall-purge.toml"},
	},
	"Test_CRE_V2_Aptos_Suite": {
		{Topology: "workflow-gateway-aptos", Configs: "configs/workflow-gateway-don-aptos.toml"},
	},
	"Test_CRE_V2_Stellar_Suite": {
		{Topology: "workflow-gateway-stellar", Configs: "configs/workflow-gateway-don-stellar.toml"},
	},
	"Test_CRE_V2_Solana_Write": {
		{Topology: "workflow", Configs: "configs/workflow-don-solana.toml"},
	},
	"Test_CRE_V2_Solana_OffchainRegistry": {
		{Topology: "workflow", Configs: "configs/workflow-don-solana-offchain-registry.toml"},
	},
	"Test_CRE_V2_Solana_LogTrigger": {
		{Topology: "workflow", Configs: "configs/workflow-don-solana.toml"},
	},
	"Test_CRE_V2_Solana_Read_Accounts": {
		{Topology: "workflow", Configs: "configs/workflow-don-solana.toml"},
	},
	"Test_CRE_V2_Solana_Read_Block": {
		{Topology: "workflow", Configs: "configs/workflow-don-solana.toml"},
	},
	"Test_CRE_V2_Solana_Read_Tx": {
		{Topology: "workflow", Configs: "configs/workflow-don-solana.toml"},
	},
	"Test_CRE_V2_Sharding": {
		{Topology: "workflow-gateway-sharded", Configs: "configs/workflow-gateway-sharded-don.toml"},
	},
	"Test_CRE_V2_ShardingWithHttpTrigger": {
		{Topology: "workflow-gateway-sharded", Configs: "configs/workflow-gateway-sharded-don.toml"},
	},
	"Test_CRE_V2_ShardManualAssignment": {
		{Topology: "workflow-gateway-sharded-manual", Configs: "configs/workflow-gateway-sharded-manual.toml"},
	},
	"Test_CRE_V2_ShardManualAssignmentBothSpecs": {
		{Topology: "workflow-gateway-sharded-manual", Configs: "configs/workflow-gateway-sharded-manual.toml"},
	},
	"Test_CRE_V2_ShardManualAssignmentCoordinated": {
		{Topology: "workflow-gateway-sharded-manual", Configs: "configs/workflow-gateway-sharded-manual.toml"},
	},
	"Test_CRE_V2_ShardedCapabilitiesManualEVMLogTrigger": {
		{Topology: "workflow-sharded-capabilities", Configs: "configs/workflow-sharded-capabilities-don.toml"},
	},
	"Test_CRE_V2_ShardedCapabilitiesCallIsolation": {
		{Topology: "workflow-sharded-capabilities", Configs: "configs/workflow-sharded-capabilities-don.toml"},
	},
	"Test_CRE_V2_ShardedCapabilitiesDon2DonDiscoveryRouting": {
		{Topology: "workflow-sharded-capabilities", Configs: "configs/workflow-sharded-capabilities-don.toml"},
	},
	"Test_CRE_V2_ShardFailoverLogTriggerRedelivery": {
		{Topology: "workflow-sharded-capabilities", Configs: "configs/workflow-sharded-capabilities-don.toml"},
	},
	"Test_CRE_V2_ShardRingOCROverrides": {
		{Topology: "workflow-gateway-sharded-ringocr-overrides", Configs: "configs/workflow-gateway-sharded-ringocr-overrides.toml"},
	},
	"Test_CRE_V2_ShardManualAssignmentSharedVault": {
		{Topology: "workflow-gateway-sharded-shared-vault-manual", Configs: "configs/workflow-gateway-sharded-shared-vault-manual.toml"},
	},
	"Test_CRE_V2_ShardFailoverSharedVault": {
		{Topology: "workflow-gateway-sharded-shared-vault-failover", Configs: "configs/workflow-gateway-sharded-shared-vault-failover.toml"},
	},
	"Test_CRE_V2_ShardFailoverAutoOnPrimaryDeath": {
		{Topology: "workflow-gateway-sharded-shared-vault-failover", Configs: "configs/workflow-gateway-sharded-shared-vault-failover.toml"},
	},
	"Test_CRE_V2_ShardFailoverEVMLogTrigger": {
		{Topology: "workflow-sharded-capabilities-failover-broken-cap", Configs: "configs/workflow-sharded-capabilities-failover-broken-cap.toml"},
	},
	"Test_CRE_V2_ShardFailoverPrimaryRecovery": {
		{Topology: "workflow-gateway-sharded-shared-vault-failover", Configs: "configs/workflow-gateway-sharded-shared-vault-failover.toml"},
	},
	"Test_CRE_V2_ShardFailoverCentralizedEventRouting": {
		{Topology: "workflow-gateway-sharded-shared-vault-failover", Configs: "configs/workflow-gateway-sharded-shared-vault-failover.toml"},
	},
	"Test_CRE_V2_FailoverManualSwap": {
		{Topology: "workflow-gateway-failover", Configs: "configs/workflow-gateway-failover-don.toml"},
	},
	"Test_CRE_V2_FailoverManualSwapCoordinated": {
		{Topology: "workflow-gateway-failover-coordinated", Configs: "configs/workflow-gateway-failover-coordinated-don.toml"},
	},
	"Test_CRE_V2_WorkflowLifecycle": {
		{Topology: "workflow-gateway-sharded-manual", Configs: "configs/workflow-gateway-sharded-manual.toml"},
	},
	"Test_CRE_V2_WorkflowLifecycleFailover": {
		{Topology: "workflow-gateway-failover", Configs: "configs/workflow-gateway-failover-don.toml"},
	},
	"Test_CRE_V2_WorkflowLifecycleRingOCR": {
		{Topology: "workflow-gateway-sharded", Configs: "configs/workflow-gateway-sharded-don.toml"},
	},
	"Test_CRE_V2_WorkflowLifecycleRingOCROverrides": {
		{Topology: "workflow-gateway-sharded-ringocr-overrides", Configs: "configs/workflow-gateway-sharded-ringocr-overrides.toml"},
	},
	"Test_CRE_V2_Module_Cache": {
		{Topology: "workflow-gateway-cache-test", Configs: "configs/workflow-gateway-don-cache-test.toml"},
	},
	"Test_CRE_V2_HTTP_Action_Multi_Gateway": {
		{Topology: "workflow-gateway-capabilities-multi-gateway", Configs: "configs/workflow-gateway-capabilities-multi-gateway-don.toml"},
	},
	"Test_CRE_V2_ConfidentialWorkflows_Relay": {
		{Topology: "workflow-gateway-capabilities-confidential-workflows", Configs: "configs/workflow-gateway-capabilities-don-confidential-workflows.toml"},
	},
	"Test_CRE_V2_ShardManualAssignmentConfidentialWorkflows": {
		{Topology: "workflow-gateway-sharded-confidential-workflows-manual", Configs: "configs/workflow-gateway-sharded-confidential-workflows-manual.toml"},
	},
	"Test_CRE_V2_ShardFailoverConfidentialWorkflows": {
		{Topology: "workflow-gateway-sharded-confidential-workflows-failover", Configs: "configs/workflow-gateway-sharded-confidential-workflows-failover.toml"},
	},
	"Test_CRE_V2_OffchainCapabilitiesRegistry": {
		{Topology: "workflow-gateway-capabilities-offchain-registry", Configs: "configs/workflow-gateway-capabilities-don-offchain-registry.toml"},
	},
	"Test_CRE_V2_ConfidentialWorkflows_Relay_OffchainRegistry": {
		{Topology: "workflow-gateway-capabilities-confidential-workflows-offchain-registry", Configs: "configs/workflow-gateway-capabilities-don-confidential-workflows-offchain-registry.toml"},
	},
	"Test_CRE_V2_OffchainCapabilitiesRegistry_ChainCapabilities": {
		{Topology: "workflow-gateway-capabilities-offchain-registry-evm", Configs: "configs/workflow-gateway-capabilities-don-offchain-registry-evm.toml"},
	},
}

var defaultCRERegressionPerTestConfigs = map[string]string{
	"Test_CRE_V2_Stellar_Regression":           "configs/workflow-gateway-don-stellar.toml",
	"Test_CRE_V2_Solana_Regression":            "configs/workflow-don-solana.toml",
	"Test_CRE_V2_Solana_LogTrigger_Regression": "configs/workflow-don-solana.toml",
}

// BuildCRESmokeMatrix discovers tests in dir and constructs CRE smoke test matrix.
func BuildCRESmokeMatrix(ctx context.Context, opts CRESmokeOptions) ([]CRESmokeEntry, error) {
	testNames, err := DiscoverGoTestNames(opts.Dir, DiscoverOptions{
		// Only Test_CRE_* tests are real E2E tests. Plain unit tests that live in
		// the same package do not need a runner or a CRE environment.
		IncludedPatterns: []string{"^Test_CRE_"},
	})
	if err != nil {
		return nil, fmt.Errorf("failed discovering tests in %s: %w", opts.Dir, err)
	}

	params, err := resolveRunsOnParams(opts.RunID, opts.RunAttempt, opts.SpotFlag)
	if err != nil {
		return nil, err
	}

	entries := make([]CRESmokeEntry, 0, len(testNames))
	testID := 0

	for _, name := range testNames {
		topologies, hasOverride := defaultCRESmokePerTestTopologies[name]
		if !hasOverride {
			topologies = []TopologyConfig{
				{Topology: "workflow-gateway-capabilities", Configs: "configs/workflow-gateway-capabilities-don.toml"},
			}
		}

		for _, top := range topologies {
			runsOn := fmt.Sprintf("runs-on=%s-%d-%s/cpu=16/ram=64/family=m7i+m8i/%s/image=ubuntu24-full-x64/extras=s3-cache+tmpfs",
				params.RunID, testID, params.RunAttempt, params.SpotFlag)
			entries = append(entries, CRESmokeEntry{
				TestName: name,
				Topology: top.Topology,
				Configs:  top.Configs,
				TestID:   testID,
				RunsOn:   runsOn,
			})
			testID++
		}
	}

	return entries, nil
}

// BuildCRERegressionMatrix discovers tests in dir and constructs CRE regression test matrix.
func BuildCRERegressionMatrix(ctx context.Context, opts CRERegressionOptions) ([]CRERegressionEntry, error) {
	testNames, err := DiscoverGoTestNames(opts.Dir, DiscoverOptions{
		IgnoredPatterns: []string{"^TestMain$"},
	})
	if err != nil {
		return nil, fmt.Errorf("failed discovering tests in %s: %w", opts.Dir, err)
	}

	params, err := resolveRunsOnParams(opts.RunID, opts.RunAttempt, opts.SpotFlag)
	if err != nil {
		return nil, err
	}

	entries := make([]CRERegressionEntry, 0, len(testNames))
	for i, name := range testNames {
		configs, ok := defaultCRERegressionPerTestConfigs[name]
		if !ok {
			configs = "configs/workflow-gateway-capabilities-don.toml"
		}

		runsOn := fmt.Sprintf("runs-on=%s-%d-%s/cpu=16/ram=64/family=m7i+m8i/%s/image=ubuntu24-full-x64/extras=s3-cache+tmpfs",
			params.RunID, i, params.RunAttempt, params.SpotFlag)

		entries = append(entries, CRERegressionEntry{
			TestName: name,
			TestID:   i,
			Configs:  configs,
			RunsOn:   runsOn,
		})
	}

	return entries, nil
}
