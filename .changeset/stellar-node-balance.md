---
"chainlink": patch
---

#added The Stellar plugin exposes each Stellar key's balance in XLM as the `node_balance{account, chainID, chainFamily="stellar"}` Prometheus gauge on `/plugins/stellar.<chainID>/metrics`, as the Solana and Aptos plugins do, so node operators can alert on low Stellar balances.
