---
"chainlink": patch
---

#internal Set the wasmtime compile cache limit to 12Gi in the node images and remove the cleanup lock left by the previous run on startup, so the limit also applies after a container restart.
