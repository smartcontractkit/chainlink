---
"chainlink": patch
---

#changed Gateway HTTP action response cache is bounded by entry count, per-entry size and total size, evicting the oldest entries first, and the response size read per HTTP action is capped. The limits are CRE settings: `GatewayHTTPActionResponseSizeLimit` (default 5mb), `GatewayHTTPActionCacheSizeLimit` (256mb), `GatewayHTTPActionCacheEntrySizeLimit` (7mb) and `GatewayHTTPActionCacheEntryLimit` (100000). The gateway HTTP client also caps response headers with `MaxResponseHeaderBytes` (default 1 MB, previously net/http's 10 MiB).
