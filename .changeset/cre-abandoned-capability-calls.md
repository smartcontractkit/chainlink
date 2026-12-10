---
"chainlink": patch
---

#bugfix Do not count capability calls cancelled because the workflow execution already ended as capability failures. They were reported as `Unavailable` system errors in `platform_engine_capabilities_failures_total`, paging on the per-workflow capability failure alerts.
