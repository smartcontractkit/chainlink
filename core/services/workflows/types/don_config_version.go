package types

// PinnedWorkflowDonConfigVersion is the DON config version every workflow engine stamps into
// report metadata, regardless of the workflow DON's on-chain configCount.
//
// The forwarder is configured with version 1 only (forwarder_set_config rejects any other
// version), so the value is pinned to avoid updating forwarder contracts on every config update.
// Report DON ID and the signer public keys are what matter for onchain validation.
const PinnedWorkflowDonConfigVersion uint32 = 1
