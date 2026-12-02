---
"chainlink": patch
---

#changed Workflow spec metering: pausing an active workflow emits a workflow-count -1 and reactivating it emits a +1, and snapshots report paused workflows with count 0. Storage stays metered until deletion.
