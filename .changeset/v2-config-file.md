---
"chainlink": patch
---

#changed Standard capability v2 processes get their job config as a config file, passed with `--config`, instead of one `CL_<APP>_<KEY>` env var per key, so the config reaches them as written, nested values included. The files are in `psb_configs` under the node's `RootDir`, which the node empties when it starts, and each is removed when its process stops.
