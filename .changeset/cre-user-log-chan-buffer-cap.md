---
"chainlink": patch
---

#bugfix Cap the workflow engine's user-log channel buffer at 10,000 entries. It was sized directly from LogEventLimit, so an effectively unbounded limit (e.g. MaxInt32 under `cre workflow simulate --limits none`) preallocated a ~16 GiB buffer per trigger subscription and per execution. The limit is still enforced per log line.
