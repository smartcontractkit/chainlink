package types

// PinnedWorkflowDonConfigVersion is the workflow DON config version put in every report and
// capability request instead of the CapabilitiesRegistry one, so config updates on the registry
// don't force forwarder contract updates. What the forwarder validates is the DON ID and the set
// of signer public keys. The remote WriteReport signature aggregator checks reports against it.
const PinnedWorkflowDonConfigVersion uint32 = 1
