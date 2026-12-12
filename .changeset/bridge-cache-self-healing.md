---
"chainlink": patch
---

#internal The bridge response cache flush is now self-healing: when the bulk upsert fails, entries are retried individually and only responses whose pipeline spec no longer exists are evicted, so a single orphaned row can no longer block the whole cache. Adds `bridge_cache_evictions_total` and `bridge_cache_bulk_upsert_failures_total` metrics.
