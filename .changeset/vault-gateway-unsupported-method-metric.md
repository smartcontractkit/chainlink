---
"chainlink": patch
---

#bugfix Gateway user message metrics record any method the service's handler does not list in `Methods()` as `<service>.unsupported` (e.g. `vault.unsupported`) instead of the caller-chosen method name, so callers cannot create unbounded metric series; the original method name is logged with the request ID
