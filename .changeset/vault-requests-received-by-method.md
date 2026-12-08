---
"chainlink": patch
---

#bugfix `platform_vault_capability_requests_received_total` now also counts GetSecrets requests served by the direct read path (without OCR), and carries `method` (e.g. `vault.secrets.get`) and `path` (`ocr` or `direct`) attributes so the request rate can be grouped by method
