---
"chainlink": patch
---

#added `[Capabilities.WorkflowRegistry.WasmtimeCache]` to set the dir and size limit of the wasmtime compile cache. The node also removes the cleanup lock left by the previous run on startup, so the limit applies after a container restart.
