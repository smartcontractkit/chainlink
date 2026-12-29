package solana

import (
	"testing"

	"github.com/Masterminds/semver/v3"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-deployments-framework/datastore"
	cldf "github.com/smartcontractkit/chainlink-deployments-framework/deployment"
	mcmscontracts "github.com/smartcontractkit/chainlink-deployments-framework/engine/cld/contracts/mcms"
)

const (
	testChain      uint64 = 16423721717087811551
	otherTestChain uint64 = 124615329519749607
)

func testRef(chainSelector uint64, contractType cldf.ContractType, address, qualifier string) datastore.AddressRef {
	return datastore.AddressRef{
		ChainSelector: chainSelector,
		Type:          datastore.ContractType(contractType),
		Version:       semver.MustParse("1.0.0"),
		Address:       address,
		Qualifier:     qualifier,
	}
}

func TestStackEnvKeepsSharedProgramsAndOneStack(t *testing.T) {
	t.Parallel()

	first := stackQualifiers([]uint64{testChain}, "prod", nil)[testChain]
	second := stackQualifiers([]uint64{testChain}, "data-feeds-cre-prod", nil)[testChain]
	require.NotEqual(t, first, second)

	ds := datastore.NewMemoryDataStore()
	for _, ref := range []datastore.AddressRef{
		testRef(testChain, mcmscontracts.ManyChainMultisigProgram, "mcm-program", first),
		testRef(testChain, mcmscontracts.RBACTimelockProgram, "timelock-program", first),
		testRef(testChain, mcmscontracts.AccessControllerProgram, "access-controller-program", first),
		testRef(testChain, mcmscontracts.ProposerManyChainMultisig, "first-proposer", first),
		testRef(testChain, mcmscontracts.ProposerManyChainMultisig, "second-proposer", second),
		testRef(testChain, mcmscontracts.RBACTimelock, "first-timelock", first),
		testRef(otherTestChain, mcmscontracts.ProposerManyChainMultisig, "other-chain-proposer", second),
	} {
		require.NoError(t, ds.Addresses().Add(ref))
	}
	env := cldf.Environment{DataStore: ds.Seal(), ExistingAddresses: cldf.NewMemoryAddressBook()}

	scoped, err := stackEnv(env, map[uint64]string{testChain: second})
	require.NoError(t, err)

	refs, err := scoped.DataStore.Addresses().Fetch()
	require.NoError(t, err)
	var addresses []string
	for _, ref := range refs {
		addresses = append(addresses, ref.Address)
	}
	require.ElementsMatch(t, []string{
		"mcm-program", "timelock-program", "access-controller-program", "second-proposer",
	}, addresses)
}

func TestStackEnvWithoutDataStoreIsUnchanged(t *testing.T) {
	t.Parallel()

	env := cldf.Environment{}
	scoped, err := stackEnv(env, map[uint64]string{testChain: "q"})
	require.NoError(t, err)
	require.Nil(t, scoped.DataStore)
}

func TestCopyProgramRefsRecordsReusedPrograms(t *testing.T) {
	t.Parallel()

	first := stackQualifiers([]uint64{testChain}, "prod", nil)[testChain]
	second := stackQualifiers([]uint64{testChain}, "data-feeds-cre-prod", nil)[testChain]

	ds := datastore.NewMemoryDataStore()
	require.NoError(t, ds.Addresses().Add(testRef(testChain, mcmscontracts.ManyChainMultisigProgram, "mcm-program", first)))
	require.NoError(t, ds.Addresses().Add(testRef(testChain, mcmscontracts.RBACTimelockProgram, "timelock-program", first)))
	require.NoError(t, ds.Addresses().Add(testRef(testChain, mcmscontracts.AccessControllerProgram, "access-controller-program", first)))
	scoped := cldf.Environment{DataStore: ds.Seal()}

	out := datastore.NewMemoryDataStore()
	require.NoError(t, out.Addresses().Add(testRef(testChain, mcmscontracts.ProposerManyChainMultisig, "second-proposer", second)))

	require.NoError(t, copyProgramRefs(scoped, out, testChain, second))

	refs, err := out.Addresses().Fetch()
	require.NoError(t, err)
	byAddress := map[string]datastore.AddressRef{}
	for _, ref := range refs {
		byAddress[ref.Address] = ref
	}
	require.Len(t, byAddress, 4)
	for _, program := range []string{"mcm-program", "timelock-program", "access-controller-program"} {
		require.Equal(t, second, byAddress[program].Qualifier, program)
	}
}
