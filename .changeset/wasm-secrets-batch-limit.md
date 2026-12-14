---
"chainlink": patch
---

#changed WASM workflow `get_secrets` requests are limited to the Vault request batch size (`VaultRequestBatchSizeLimit`) and sized from the Vault identifier key, namespace and owner limits. Oversized requests are rejected before the host reads them.
