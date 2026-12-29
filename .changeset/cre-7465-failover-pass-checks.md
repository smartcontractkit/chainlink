---
"chainlink": patch
---

#internal Harden the timeout-based shard failover cache and replay path:
- The secondary's failover cache is capped per workflow by `PerWorkflow.TriggerEventQueueLimit`; when full, the oldest event is evicted and counted in `platform_shard_failover_cache_exit{outcome="evicted"}`.
- A SYSTEM_ERROR replay waits for an execution concurrency slot, like every other execution.
- The timeout-based failover pass checks its gate and shard ownership once per pass instead of once per due event. Due events held by a closed gate or a failed ownership lookup show in `platform_shard_failover_deferred_events` (`outcome="gate_closed"`, `outcome="orchestrator_error"`) instead of 0.
- The failover manager warns when it has no execution concurrency limiter.
- Removed `failover_auto_execution_total` (high-cardinality labels); use `platform_shard_failover_cache_exit{outcome="replayed"}`.
