---
"chainlink": patch
---

#bugfix Bridge response caching no longer writes responses for synthetic (in-memory) pipelines such as `juelsPerFeeCoinSource` and `gasPriceSubunitsSource`. These pipelines have no `pipeline_specs` row, so their bridge cache writes violated `bridge_last_value_spec_id_fkey` and aborted the entire bridge cache flush every tick.
