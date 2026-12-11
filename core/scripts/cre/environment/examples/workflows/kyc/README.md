# KYC scheduler example

One workflow, many applicants. Each HTTP request submits one applicant.
`onSubmit` schedules `checkKyc` to poll the KYC provider for that applicant
every minute, until they are approved or rejected, or until a 6-minute
deadline passes. Each applicant gets its own schedule, with its own deadline
counted from its own submission. `mockprovider` plays the provider on port 3001.

| Applicant | What you do | What happens |
| --- | --- | --- |
| alice | `curl -X POST localhost:3001/kyc/alice/approve` | Next poll sees approved, `MarkSuccess()`, polls stop |
| bob | `curl -X POST localhost:3001/kyc/bob/reject` | Next poll sees rejected, `Cancel()`, polls stop |
| carol | nothing | Polls until the deadline, then one run with `CONDITION_NEVER_MET` |
| alice again | submit her a second time | Same schedule ID, no second poller. The applicant ID is the idempotency key |

## Run it

From `core/scripts/cre/environment`:

```bash
# 1. Local CRE with the scheduler. Port 3001 lets the HTTP action reach the mock.
CTF_CONFIGS=configs/workflow-gateway-capabilities-don-scheduler.toml \
  go run . env start --extra-allowed-gateway-ports 3001

# 2. In another terminal, the mock provider. Every result shows up here.
(cd examples/workflows/kyc && go run ./mockprovider)

# 3. Deploy the workflow once.
go run . env workflow deploy -x -n kyc_check_demo \
  -w ./examples/workflows/kyc/main.go \
  -c ./examples/workflows/kyc/config.json

# 4. Submit applicants, a minute or so apart. Retry if the gateway says the
#    workflow is not found yet. It takes a few seconds to load after deploy.
go run . env workflow http-trigger -n kyc_check_demo -i '{"applicantID":"alice"}'
go run . env workflow http-trigger -n kyc_check_demo -i '{"applicantID":"bob"}'
go run . env workflow http-trigger -n kyc_check_demo -i '{"applicantID":"carol"}'

# 5. After two polls each
curl -X POST localhost:3001/kyc/alice/approve
curl -X POST localhost:3001/kyc/bob/reject

# 6. Clean up
go run . env workflow delete -n kyc_check_demo
go run . env stop
```

`http-trigger` signs with the default anvil key, whose address is the
`authorizedKey` in `config.json`. Each node sends every provider request, and
the mock prints each one once. Schedules are kept in memory, so restarting the
environment loses them.
