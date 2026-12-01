package standardcapabilities

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	ocrtypes "github.com/smartcontractkit/libocr/offchainreporting2plus/types"
	p2ptypes "github.com/smartcontractkit/libocr/ragep2p/types"

	"github.com/smartcontractkit/chainlink-common/keystore/corekeys"
	"github.com/smartcontractkit/chainlink-common/keystore/corekeys/ocr2key"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/loop"
	"github.com/smartcontractkit/chainlink-common/pkg/types"
	"github.com/smartcontractkit/chainlink-common/pkg/types/core"
	"github.com/smartcontractkit/chainlink/v2/core/services/job"
	keystoremocks "github.com/smartcontractkit/chainlink/v2/core/services/keystore/mocks"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocr2/plugins/generic"
	"github.com/smartcontractkit/chainlink/v2/core/services/ocrcommon"
)

func Test_ValidatedStandardCapabilitiesSpec(t *testing.T) {
	type testCase struct {
		name          string
		tomlString    string
		expectedError string
		expectedSpec  *job.StandardCapabilitiesSpec
	}

	testCases := []testCase{
		{
			name:          "invalid TOML string",
			tomlString:    `[[]`,
			expectedError: "toml error on load standard capabilities",
		},
		{
			name: "incorrect job type",
			tomlString: `
			type="nonstandardcapabilities"
			`,
			expectedError: "standard capabilities unsupported job type",
		},
		{
			name: "command unset",
			tomlString: `
			type="standardcapabilities"
			`,
			expectedError: "standard capabilities command must be set",
		},
		{
			name: "invalid oracle config: malformed peer",
			tomlString: `
			type="standardcapabilities"
			command="path/to/binary"

			[oracle_factory]
			enabled=true
			bootstrap_peers = [
				"invalid_p2p_id@invalid_ip:1111"
			]
			`,
			expectedError: "failed to parse bootstrap peers",
		},
		{
			name: "valid minimal oracle config: bootstrap peers resolved at runtime",
			tomlString: `
			type="standardcapabilities"
			command="consensus"

			[oracle_factory]
			enabled=true
			`,
		},
		{
			name: "valid spec",
			tomlString: `
			type="standardcapabilities"
			command="path/to/binary"
			`,
		},
		{
			name: "valid spec with oracle config",
			tomlString: `
			type = "standardcapabilities"
			schemaVersion = 1
			name = "consensus-capabilities"
			externalJobID = "aea7103f-6e87-5c01-b644-a0b4aeaed3eb"
			forwardingAllowed = false
			command = "path/to/binary"
			config = """"""

			[oracle_factory]
			enabled = true
			bootstrap_peers = ["12D3KooWBAzThfs9pD4WcsFKCi68EUz2fZgZskDBT6JcJRndPss5@cl-keystone-two-bt-0:5001"]
			ocr_contract_address = "0x2C84cff4cd5fA5a0c17dbc710fcCb8FC6A03dEEd"
			ocr_key_bundle_id = "5fbb7d5dc1e592142a979b7014552e07a78cb89b1a8626c6412f12f2adfcb240"
			chain_id = "11155111"
			transmitter_id = "0x60042fBB756f736744C334c463BeBE1A72Add04F"
			[oracle_factory.onchainSigningStrategy]
			strategyName = "multi-chain"
			[oracle_factory.onchainSigningStrategy.config]
			aptos = "7c2df2e806306383f9aa2bc7a3198cf0e1c626f873799992b2841240c6931733"
			evm = "5fbb7d5dc1e592142a979b7014552e07a78cb89b1a8626c6412f12f2adfcb240"
			`,
			expectedSpec: &job.StandardCapabilitiesSpec{
				Command: "path/to/binary",
				OracleFactory: job.OracleFactoryConfig{
					Enabled: true,
					BootstrapPeers: []string{
						"12D3KooWBAzThfs9pD4WcsFKCi68EUz2fZgZskDBT6JcJRndPss5@cl-keystone-two-bt-0:5001",
					},
					OCRContractAddress: "0x2C84cff4cd5fA5a0c17dbc710fcCb8FC6A03dEEd",
					OCRKeyBundleID:     "5fbb7d5dc1e592142a979b7014552e07a78cb89b1a8626c6412f12f2adfcb240",
					ChainID:            "11155111",
					TransmitterID:      "0x60042fBB756f736744C334c463BeBE1A72Add04F",
					OnchainSigning: job.OnchainSigningStrategy{
						StrategyName: "multi-chain",
						Config: map[string]string{
							"aptos": "7c2df2e806306383f9aa2bc7a3198cf0e1c626f873799992b2841240c6931733",
							"evm":   "5fbb7d5dc1e592142a979b7014552e07a78cb89b1a8626c6412f12f2adfcb240",
						},
					},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			jobSpec, err := ValidatedStandardCapabilitiesSpec(tc.tomlString)

			if tc.expectedError != "" {
				require.ErrorContains(t, err, tc.expectedError)
			} else {
				require.NoError(t, err)
			}

			if tc.expectedSpec != nil {
				assert.Equal(t, tc.expectedSpec, jobSpec.StandardCapabilitiesSpec)
			}
		})
	}
}

func Test_ServicesForSpec_AllowlistEnforcement(t *testing.T) {
	t.Run("allowlisted consensus capability is rejected", func(t *testing.T) {
		d := &Delegate{
			localCfg: &stubLocalCapabilities{allowlisted: map[string]bool{"consensus@1.0.0-alpha": true}},
		}
		spec := job.Job{
			ExternalJobID:            uuid.New(),
			StandardCapabilitiesSpec: &job.StandardCapabilitiesSpec{Command: "consensus"},
		}
		_, err := d.ServicesForSpec(context.Background(), spec)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "RegistryBasedLaunchAllowlist")
		assert.Contains(t, err.Error(), "LocalCapabilityManager")
		assert.Contains(t, err.Error(), "consensus@1.0.0-alpha")
	})

	t.Run("allowlisted cron trigger is rejected", func(t *testing.T) {
		d := &Delegate{
			localCfg: &stubLocalCapabilities{allowlisted: map[string]bool{"cron-trigger@1.0.0": true}},
		}
		spec := job.Job{
			ExternalJobID:            uuid.New(),
			StandardCapabilitiesSpec: &job.StandardCapabilitiesSpec{Command: "cron"},
		}
		_, err := d.ServicesForSpec(context.Background(), spec)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "RegistryBasedLaunchAllowlist")
		assert.Contains(t, err.Error(), "cron-trigger@1.0.0")
	})

	t.Run("allowlisted http trigger is rejected", func(t *testing.T) {
		d := &Delegate{
			localCfg: &stubLocalCapabilities{allowlisted: map[string]bool{"http-trigger@1.0.0-alpha": true}},
		}
		spec := job.Job{
			ExternalJobID:            uuid.New(),
			StandardCapabilitiesSpec: &job.StandardCapabilitiesSpec{Command: "http_trigger"},
		}
		_, err := d.ServicesForSpec(context.Background(), spec)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "RegistryBasedLaunchAllowlist")
	})

	t.Run("non-allowlisted capability passes through", func(t *testing.T) {
		d := &Delegate{
			localCfg: &stubLocalCapabilities{allowlisted: map[string]bool{}},
		}
		spec := job.Job{
			ExternalJobID:            uuid.New(),
			StandardCapabilitiesSpec: &job.StandardCapabilitiesSpec{Command: "consensus"},
		}
		// The allowlist check should pass; the call will panic deeper in NewServices due to
		// nil dependencies. A panic (not an allowlist error) proves the check passed.
		assert.Panics(t, func() {
			_, _ = d.ServicesForSpec(context.Background(), spec)
		})
	})

	t.Run("nil localCfg allows all capabilities", func(t *testing.T) {
		d := &Delegate{}
		spec := job.Job{
			ExternalJobID:            uuid.New(),
			StandardCapabilitiesSpec: &job.StandardCapabilitiesSpec{Command: "consensus"},
		}
		assert.Panics(t, func() {
			_, _ = d.ServicesForSpec(context.Background(), spec)
		})
	})

	t.Run("unknown command bypasses allowlist check", func(t *testing.T) {
		d := &Delegate{
			localCfg: &stubLocalCapabilities{allowlisted: map[string]bool{"consensus@1.0.0-alpha": true}},
		}
		spec := job.Job{
			ExternalJobID:            uuid.New(),
			StandardCapabilitiesSpec: &job.StandardCapabilitiesSpec{Command: "unknown-binary"},
		}
		// Unknown commands have no capability ID mapping, so the allowlist check is skipped.
		assert.Panics(t, func() {
			_, _ = d.ServicesForSpec(context.Background(), spec)
		})
	})
}

func TestNewServices_MultiFamilyOCRSigner(t *testing.T) {
	t.Parallel()

	evmOther, err := ocr2key.New(corekeys.EVM)
	require.NoError(t, err)
	evm, err := ocr2key.New(corekeys.EVM)
	require.NoError(t, err)
	sol, err := ocr2key.New(corekeys.Solana)
	require.NoError(t, err)
	aptos, err := ocr2key.New(corekeys.Aptos)
	require.NoError(t, err)
	foreign, err := ocr2key.New(corekeys.EVM)
	require.NoError(t, err)

	nodeBundles := map[string]ocr2key.KeyBundle{"evm": evm, "solana": sol, "aptos": aptos}
	signer, err := ocrcommon.MarshalMultichainKeyBundle(nodeBundles)
	require.NoError(t, err)
	otherSigner, err := ocrcommon.MarshalMultichainKeyBundle(map[string]ocr2key.KeyBundle{"evm": foreign})
	require.NoError(t, err)
	cc := &ocrtypes.ContractConfig{
		Signers:      []ocrtypes.OnchainPublicKey{otherSigner, signer},
		Transmitters: []ocrtypes.Account{"0x0000000000000000000000000000000000000001", "0x0000000000000000000000000000000000000002"},
	}

	ocr2KS := keystoremocks.NewOCR2(t)
	ocr2KS.EXPECT().GetAll().Return([]ocr2key.KeyBundle{evmOther, evm, sol, aptos}, nil)
	ks := keystoremocks.NewMaster(t)
	ks.EXPECT().Workflow().Return(nil)
	ks.EXPECT().P2P().Return(nil).Maybe()
	ks.EXPECT().OCR2().Return(ocr2KS)
	ks.EXPECT().Eth().Return(nil)

	var got generic.OracleFactoryParams
	d := &Delegate{
		logger:   logger.Test(t),
		ks:       ks,
		relayers: stubRelayGetter{},
		newOracleFactoryFn: func(p generic.OracleFactoryParams) (core.OracleFactory, error) {
			got = p
			return nil, nil
		},
	}

	_, err = d.NewServices(t.Context(), "unknown-binary", "", 1, "job", uuid.New(),
		&job.OracleFactoryConfig{Enabled: true}, 0, cc)
	require.NoError(t, err)

	assert.Equal(t, evm.ID(), got.KB.ID())
	assert.Equal(t, "0x0000000000000000000000000000000000000002", got.Config.TransmitterID)
	assert.Equal(t, "multi-chain", got.OnchainSigningStrategy.StrategyName)
	assert.Equal(t, map[string]string{"evm": evm.ID(), "solana": sol.ID(), "aptos": aptos.ID()}, got.OnchainSigningStrategy.Config)
}

func TestNewServices_NoMatchingOCRSigner(t *testing.T) {
	t.Parallel()

	evm, err := ocr2key.New(corekeys.EVM)
	require.NoError(t, err)
	foreign, err := ocr2key.New(corekeys.EVM)
	require.NoError(t, err)
	otherSigner, err := ocrcommon.MarshalMultichainKeyBundle(map[string]ocr2key.KeyBundle{"evm": foreign})
	require.NoError(t, err)
	cc := &ocrtypes.ContractConfig{
		Signers:      []ocrtypes.OnchainPublicKey{otherSigner},
		Transmitters: []ocrtypes.Account{"0x0000000000000000000000000000000000000001"},
	}

	ocr2KS := keystoremocks.NewOCR2(t)
	ocr2KS.EXPECT().GetAll().Return([]ocr2key.KeyBundle{evm}, nil)
	ks := keystoremocks.NewMaster(t)
	ks.EXPECT().Workflow().Return(nil).Maybe()
	ks.EXPECT().P2P().Return(nil).Maybe()
	ks.EXPECT().OCR2().Return(ocr2KS)
	ks.EXPECT().Eth().Return(nil).Maybe()

	d := &Delegate{
		logger:   logger.Test(t),
		ks:       ks,
		relayers: stubRelayGetter{},
		newOracleFactoryFn: func(p generic.OracleFactoryParams) (core.OracleFactory, error) {
			t.Fatal("oracle factory must not be created when no OCR key bundle matches")
			return nil, nil
		},
	}

	_, err = d.NewServices(t.Context(), "unknown-binary", "", 1, "job", uuid.New(),
		&job.OracleFactoryConfig{Enabled: true}, 0, cc)
	require.ErrorContains(t, err, "none of the node's 1 OCR key bundles match the signers in the on-chain OCR config")
}

type stubRelayGetter struct{}

func (stubRelayGetter) Get(types.RelayID) (loop.Relayer, error) { return nil, errors.New("not found") }

func (stubRelayGetter) GetIDToRelayerMap() map[types.RelayID]loop.Relayer { return nil }

func testPeerID(seed byte) p2ptypes.PeerID {
	var id p2ptypes.PeerID
	id[0] = seed
	return id
}

// stubLocalCapabilities is a minimal test implementation of config.LocalCapabilities.
type stubLocalCapabilities struct {
	allowlisted map[string]bool
}

func (s *stubLocalCapabilities) UseOffchainRegistry() bool { return false }

func (s *stubLocalCapabilities) RegistryBasedLaunchAllowlist() []string { return nil }

func (s *stubLocalCapabilities) IsAllowlisted(capabilityID string) bool {
	return s.allowlisted[capabilityID]
}

func TestWithEVMNodeAddress(t *testing.T) {
	t.Parallel()
	const evmID = "evm:ChainSelector:1@1.0.0"

	t.Run("fills nodeAddress when absent and keeps other keys", func(t *testing.T) {
		t.Parallel()
		out, err := withEVMNodeAddress(`{"chainId":1337,"network":"evm"}`, evmID, "0xabc")
		require.NoError(t, err)
		assert.JSONEq(t, `{"chainId":1337,"network":"evm","nodeAddress":"0xabc"}`, out)
	})
	t.Run("fills nodeAddress when empty", func(t *testing.T) {
		t.Parallel()
		out, err := withEVMNodeAddress(`{"nodeAddress":""}`, evmID, "0xabc")
		require.NoError(t, err)
		assert.JSONEq(t, `{"nodeAddress":"0xabc"}`, out)
	})
	t.Run("keeps configured nodeAddress", func(t *testing.T) {
		t.Parallel()
		in := `{"nodeAddress":"0xconfigured"}`
		out, err := withEVMNodeAddress(in, evmID, "0xabc")
		require.NoError(t, err)
		assert.Equal(t, in, out)
	})
	t.Run("empty config becomes an object", func(t *testing.T) {
		t.Parallel()
		out, err := withEVMNodeAddress("", evmID, "0xabc")
		require.NoError(t, err)
		assert.JSONEq(t, `{"nodeAddress":"0xabc"}`, out)
	})
	t.Run("no-op for non-EVM capabilities and empty transmitter", func(t *testing.T) {
		t.Parallel()
		out, err := withEVMNodeAddress(`{"a":1}`, "aptos:ChainSelector:1@1.0.0", "0xabc")
		require.NoError(t, err)
		assert.Equal(t, `{"a":1}`, out)
		out, err = withEVMNodeAddress(`{"a":1}`, evmID, "")
		require.NoError(t, err)
		assert.Equal(t, `{"a":1}`, out)
	})
	t.Run("rejects non-object config", func(t *testing.T) {
		t.Parallel()
		_, err := withEVMNodeAddress(`[1]`, evmID, "0xabc")
		require.Error(t, err)
	})
}

func TestLaunchConfigWithNodeAddress(t *testing.T) {
	t.Parallel()
	const (
		evmID       = "evm:ChainSelector:3379446385462418246@1.0.0"
		aptosID     = "aptos:ChainSelector:4457093679053095497@1.0.0"
		lower0      = "0x5b38da6a701c568545dcfcb03fcb875f56beddc4"
		lower1      = "0xab8483f64d9c6d1ecf9b849ae677dd3315835cb2"
		checksummed = "0x5B38Da6a701c568545dCfcB03FcB875f56beddC4"
	)
	ocr := &ocrtypes.ContractConfig{
		Transmitters: []ocrtypes.Account{ocrtypes.Account(lower0), ocrtypes.Account(lower1)},
	}

	t.Run("EVM gets this node's checksummed transmitter", func(t *testing.T) {
		t.Parallel()
		out, err := launchConfigWithNodeAddress(`{"chainId":1337}`, evmID, ocr, 0)
		require.NoError(t, err)
		assert.JSONEq(t, `{"chainId":1337,"nodeAddress":"`+checksummed+`"}`, out)
	})
	t.Run("each node gets the transmitter at its own signer index", func(t *testing.T) {
		t.Parallel()
		out, err := launchConfigWithNodeAddress(`{}`, evmID, ocr, 1)
		require.NoError(t, err)
		assert.JSONEq(t, `{"nodeAddress":"0xAb8483F64d9C6d1EcF9b849Ae677dD3315835cb2"}`, out)
	})
	t.Run("an authored nodeAddress wins", func(t *testing.T) {
		t.Parallel()
		out, err := launchConfigWithNodeAddress(`{"nodeAddress":"0xauthored"}`, evmID, ocr, 0)
		require.NoError(t, err)
		assert.JSONEq(t, `{"nodeAddress":"0xauthored"}`, out)
	})
	t.Run("non-EVM capability is unchanged", func(t *testing.T) {
		t.Parallel()
		const in = `{"chainId":"4"}`
		out, err := launchConfigWithNodeAddress(in, aptosID, ocr, 0)
		require.NoError(t, err)
		assert.JSONEq(t, in, out)
	})
	t.Run("no OCR config, unknown signer or out-of-range index leaves config unchanged", func(t *testing.T) {
		t.Parallel()
		const in = `{"chainId":1337}`
		for _, c := range []struct {
			name string
			ocr  *ocrtypes.ContractConfig
			idx  int
		}{{"nil config", nil, 0}, {"unknown signer", ocr, -1}, {"out of range", ocr, 5}} {
			out, err := launchConfigWithNodeAddress(in, evmID, c.ocr, c.idx)
			require.NoError(t, err, c.name)
			assert.JSONEq(t, in, out, c.name)
		}
	})
}

func TestWithSolanaTransmitter(t *testing.T) {
	t.Parallel()
	const (
		solID = "solana:ChainSelector:124615329519749607@1.0.0"
		evmID = "evm:ChainSelector:3379446385462418246@1.0.0"
		key   = "4Nd1mBQtrMJVYVfKf2PJy9NZUZdTAsp7D4xWLs4gDB4T"
	)

	t.Run("the node's only Solana key becomes the transmitter", func(t *testing.T) {
		t.Parallel()
		out, err := withSolanaTransmitter(`{"chainId":"1"}`, solID, []string{key})
		require.NoError(t, err)
		assert.JSONEq(t, `{"chainId":"1","transmitter":"`+key+`"}`, out)
	})
	t.Run("an authored transmitter wins, even with no key", func(t *testing.T) {
		t.Parallel()
		const in = `{"transmitter":"authored"}`
		out, err := withSolanaTransmitter(in, solID, nil)
		require.NoError(t, err)
		assert.JSONEq(t, in, out)
	})
	t.Run("an empty config gets the key", func(t *testing.T) {
		t.Parallel()
		out, err := withSolanaTransmitter("", solID, []string{key})
		require.NoError(t, err)
		assert.JSONEq(t, `{"transmitter":"`+key+`"}`, out)
	})
	t.Run("zero or several keys fail the launch", func(t *testing.T) {
		t.Parallel()
		_, err := withSolanaTransmitter(`{}`, solID, nil)
		require.ErrorContains(t, err, "found 0")
		_, err = withSolanaTransmitter(`{}`, solID, []string{key, "other"})
		require.ErrorContains(t, err, "found 2")
	})
	t.Run("other capabilities are unchanged", func(t *testing.T) {
		t.Parallel()
		const in = `{"chainId":1}`
		out, err := withSolanaTransmitter(in, evmID, nil)
		require.NoError(t, err)
		assert.JSONEq(t, in, out)
	})
}
