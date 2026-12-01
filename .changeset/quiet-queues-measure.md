---
"chainlink": patch
---

#added Trigger dispatch metrics to compare the consensus queue with the local trigger path: `platform_engine_trigger_event_dispatch_seconds{path}` and `platform_engine_trigger_event_dispatched_total{path}`, once per event on each path. `Coordinator.StartExecution` no longer records `platform_engine_trigger_event_queue_wait_seconds`, so that histogram stops counting consensus starts.
