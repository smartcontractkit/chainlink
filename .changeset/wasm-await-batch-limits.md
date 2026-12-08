---
"chainlink": patch
---

#changed WASM workflow `await_capabilities` and `await_secrets` calls are limited to a batch of IDs per call, controlled by the CRE settings `PerWorkflow.CapabilityAwaitBatchLimit` (default 100) and `PerWorkflow.SecretsAwaitBatchLimit` (default 10). Oversized requests are rejected before the host reads them.
