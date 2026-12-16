package solana

import (
	"fmt"

	"github.com/smartcontractkit/chainlink-deployments-framework/datastore"
	cldf "github.com/smartcontractkit/chainlink-deployments-framework/deployment"
	mcmscontracts "github.com/smartcontractkit/chainlink-deployments-framework/engine/cld/contracts/mcms"
)

// mcmsProgramTypes are the program accounts that every MCMS stack on a chain can share. Each
// stack is a separate set of instances (multisig and timelock seeds, access controller accounts)
// created inside these programs.
var mcmsProgramTypes = map[datastore.ContractType]bool{
	datastore.ContractType(mcmscontracts.ManyChainMultisigProgram): true,
	datastore.ContractType(mcmscontracts.RBACTimelockProgram):      true,
	datastore.ContractType(mcmscontracts.AccessControllerProgram):  true,
}

// stackEnv returns a copy of env that sees a single Solana MCMS stack on each of the given chains.
//
// The MCMS state loaders read every MCMS address on a chain and do not look at qualifiers. When a
// chain holds two stacks, for example one per MCMS profile, a deploy would find the first stack's
// seeds and skip creating the second, and a transfer or configure would act on a mix of both. The
// returned environment keeps, for each chain, the shared program addresses under any qualifier and
// every other address only under that chain's qualifier. It drops the legacy address book, so the
// loaders read this filtered datastore.
func stackEnv(env cldf.Environment, qualifiers map[uint64]string) (cldf.Environment, error) {
	if env.DataStore == nil {
		return env, nil
	}

	filtered := datastore.NewMemoryDataStore()
	for chainSelector, qualifier := range qualifiers {
		refs := env.DataStore.Addresses().Filter(datastore.AddressRefByChainSelector(chainSelector))
		for _, ref := range refs {
			if ref.Qualifier != qualifier && !mcmsProgramTypes[ref.Type] {
				continue
			}
			if err := filtered.Addresses().Upsert(ref); err != nil {
				return cldf.Environment{}, fmt.Errorf("failed to copy address %s for chain %d: %w", ref.Address, chainSelector, err)
			}
		}
	}

	scoped := env
	scoped.DataStore = filtered.Seal()
	scoped.ExistingAddresses = cldf.NewMemoryAddressBook()

	return scoped, nil
}

// copyProgramRefs records the shared program addresses that a deploy reused under qualifier, so
// that every stack lists the programs it runs on. A deploy writes only the programs it deployed.
func copyProgramRefs(scoped cldf.Environment, out datastore.MutableDataStore, chainSelector uint64, qualifier string) error {
	if scoped.DataStore == nil {
		return nil
	}

	written, err := out.Addresses().Fetch()
	if err != nil {
		return fmt.Errorf("failed to fetch deployed MCMS addresses: %w", err)
	}
	have := map[datastore.ContractType]bool{}
	for _, ref := range written {
		if ref.ChainSelector == chainSelector && mcmsProgramTypes[ref.Type] {
			have[ref.Type] = true
		}
	}

	refs := scoped.DataStore.Addresses().Filter(datastore.AddressRefByChainSelector(chainSelector))
	for _, ref := range refs {
		if !mcmsProgramTypes[ref.Type] || have[ref.Type] {
			continue
		}
		ref.Qualifier = qualifier
		ref.Labels = datastore.NewLabelSet()
		if err := out.Addresses().Upsert(ref); err != nil {
			return fmt.Errorf("failed to record reused program %s: %w", ref.Address, err)
		}
		have[ref.Type] = true
	}

	return nil
}

// stackQualifiers returns the datastore qualifier of the stack deployed with configID and
// descriptor on each chain.
func stackQualifiers(chainSelectors []uint64, configID string, descriptor *string) map[uint64]string {
	qualifiers := make(map[uint64]string, len(chainSelectors))
	for _, chainSelector := range chainSelectors {
		qualifiers[chainSelector] = DeploySolanaMCMSConfig{
			ChainSelector: chainSelector,
			ConfigID:      configID,
			Descriptor:    descriptor,
		}.Qualifier()
	}
	return qualifiers
}
