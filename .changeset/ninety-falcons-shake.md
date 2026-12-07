---
"chainlink": patch
---

#bugfix Consensus queue: a node that sat out rounds while catching up through state sync kept the trigger events decided in those rounds, and observed them again every round until they expired, so its local queue could grow without bound.
