---
"chainlink": patch
---

#bugfix VRF: the subscription balance pre-check now reserves the worst-case request cost (full callback gas limit plus overhead at the gas lane maximum price, including the premium). #db_update Adds an optional `premiumPercentage` VRF job spec field (`vrf_specs.premium_percentage` column, nullable) to override the reserved premium per job.
