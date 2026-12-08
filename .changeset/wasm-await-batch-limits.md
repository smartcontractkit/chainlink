---
"chainlink": patch
---

#changed WASM workflow `await_capabilities` and `await_secrets` calls are limited to a batch of IDs per call, controlled by the CRE settings `PerWorkflow.CapabilityAwaitBatchLimit` and `PerWorkflow.SecretsAwaitBatchLimit` (default 100). Oversized requests are rejected before the host reads them.
