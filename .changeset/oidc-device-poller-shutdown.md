---
"chainlink": patch
---

#bugfix OIDC CLI device login: node shutdown now stops in-flight device-flow pollers and waits for them, and a device login started during shutdown is refused with 503.
