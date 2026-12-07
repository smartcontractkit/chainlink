---
"chainlink": patch
---

#bugfix Gateway user message metrics record any vault method the gateway does not support as `vault.UnSupported` instead of the caller-chosen method name, so callers cannot create unbounded metric series; the original method name is logged with the request ID
