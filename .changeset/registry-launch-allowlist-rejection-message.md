---
"chainlink": patch
---

#changed Clarify the error returned when a job spec is rejected because its capability is in `[Capabilities.Local] RegistryBasedLaunchAllowlist`: it now names the actual launch source (on-chain or offchain registry, depending on `UseOffchainRegistry`) and states the rejection is expected.
