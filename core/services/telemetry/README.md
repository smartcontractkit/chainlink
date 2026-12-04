# Telemetry lifecycle verification with Quint

This package uses three complementary checks for the Beholder telemetry `DomainManager`:

1. **Quint model checking** proves the abstract lifecycle protocol within a bounded state space.
2. **Model-based testing (MBT)** replays Quint-generated actions against the real Go `DomainManager` and compares state after every action.
3. **Runtime trace validation** records real Beholder executions and checks them against the same lifecycle rules.

The production manager is not replaced by the model. The model is a small, reviewable description of its shutdown and delivery contract.

## Files

| File | Purpose |
|---|---|
| `telemetry_manager.qnt` | Source of truth for the lifecycle states, actions, guards, and five invariants |
| `domain_manager_mbt_test.go` | ITF trace parser, Go replay driver, controllable emitter, and double-fate negative control |
| `run_quint_mbt.sh` | Generates fresh traces and runs MBT plus its negative control |
| `domain_manager_trace_validation_test.go` | Real Beholder tracer and the Go runtime model checker |
| `domain_manager_synctest_test.go` | Deterministic in-memory close races using `testing/synctest` |
| `domain_manager_goleak_test.go` | Checks that manager close leaves no goroutines |
| `domain_manager_beholder_test.go` | Real Beholder client, real gRPC, buffer and drain integration tests |
| `testdata/telemetry_manager/` | Committed ITF traces so ordinary Go tests do not require Node or Quint |

## Current state machine

The model instance has **three messages** (`1`, `2`, and `3`) and **queue capacity 2**. `Running` means both manager and client are open. `ManagerClosed` means the manager is closed but the client can still publish and drain. `Terminated` means both are closed.

```mermaid
stateDiagram-v2
  [*] --> Running: init
  Running --> Running: sendAny(m)
  Running --> Running: publish
  Running --> ManagerClosed: managerClose
  ManagerClosed --> ManagerClosed: refuseAny(m)
  ManagerClosed --> ManagerClosed: publish
  ManagerClosed --> Terminated: clientClose
  Terminated --> Terminated: refuseAny(m)
  Terminated --> Terminated: terminated
```

Self-transitions update the data state without changing the lifecycle state. For example, `sendAny(m)` may append to the queue or increment `dropped` when the queue is full. `clientClose` moves every queued message to `sent` and empties the queue.

### State variables

| Variable | Meaning |
|---|---|
| `managerOpen` | The `DomainManager` context is active and new sends are accepted |
| `clientOpen` | The Beholder client can still publish and drain events |
| `queue` | Accepted messages awaiting publication, in FIFO order |
| `offered` | Every message ever handed to the manager |
| `sent` | Messages published successfully |
| `dropped` | Messages that received a drop fate, including buffer-full and post-close refusal |

`offered` is test bookkeeping rather than a production struct field. Production fate is represented by callbacks and the `telemetry_messages_sent_total` / `telemetry_messages_dropped_total` counters.

### Actions and guards

An action is enabled only when its guard is true. Quint's `step` chooses one enabled action per transition.

| Action | Guard and state update |
|---|---|
| `sendAny(m)` | Requires `managerOpen` and a new message. Appends to `queue` when there is room; otherwise adds the message to `dropped` |
| `refuseAny(m)` | Requires a closed manager and a new message. Adds the message to `dropped` |
| `publish` | Requires `clientOpen` and a non-empty queue. Moves the oldest queued message to `sent` |
| `managerClose` | Requires `managerOpen`. Sets it to false without changing the queue |
| `clientClose` | Requires `clientOpen` and `not(managerOpen)`. Drains all queued messages to `sent`, empties the queue, and closes the client |
| `terminated` | Requires both sides closed. Stutters so the intended terminal state is not reported as a deadlock |

The production shutdown order is `app.Stop()` → `DomainManager.Close()` → `BeholderClient.Close()`. The manager stops new input before the client drains the emitter.

## Safety invariants

Quint checks `safety` in the initial state and after every action:

| Invariant | Meaning |
|---|---|
| `fateDisjoint` | No message is both sent and dropped |
| `queueBounded` | Queue length never exceeds capacity |
| `emptyAfterClientClose` | No queued message remains after client close |
| `noVanish` | Every offered message is sent, dropped, or still queued |
| `fateCompleteAtClose` | Once both sides are closed, every offered message has a fate |

## How the two Go-side checks work

### MBT: model → Go

`run_quint_mbt.sh` generates ITF traces. `domain_manager_mbt_test.go` maps actions to real manager calls:

- `sendAny` / `refuseAny` → `endpoint.SendLog`
- `publish` → release one event from the controllable emitter
- `managerClose` → `DomainManager.Close`
- `clientClose` → close the controllable emitter
- `terminated` → no-op

After every action it compares `offered`, `sent`, `dropped`, queue order, manager/client state, and real OTel counters. The emitter is deliberately fake so publication timing is deterministic; event construction, `SendLog`, close cancellation, and fate accounting are production code.

Run:

```bash
core/services/telemetry/run_quint_mbt.sh
```

Ordinary committed-trace replay needs no Node or Quint installation:

```bash
go test ./core/services/telemetry -run ModelBasedTraces -count=1 -v
```

### Runtime trace validation: real code → model rules

`domain_manager_trace_validation_test.go` wraps the real Beholder emitter with a test-only tracer. It assigns small integer IDs to real CloudEvents, records send results and close calls, and records publication when the real chip server receives the RPC. A small Go checker mirrors the Quint transitions and invariants.

The valid real execution is:

```text
send(1)[accepted] → send(2)[accepted] → managerClose
→ send(3)[refused] → publish(1) → publish(2) → clientClose
```

The injected illegal ordering is:

```text
send(1)[accepted] → publish(1) → clientClose → managerClose
```

It fails with:

```text
step 3 (clientClose): clientClose before managerClose
```

Run:

```bash
go test ./core/services/telemetry -run RuntimeTraceValidation -count=1 -v
```

Quint does not consume these runtime traces directly. The Go checker mirrors `telemetry_manager.qnt`, so both that checker and this document must be updated when the model changes.

## Model checking

Random simulation and invariant checking:

```bash
npx -y @informalsystems/quint run core/services/telemetry/telemetry_manager.qnt \
  --invariant=safety --max-samples=10000 --max-steps=15
```

Exhaustive bounded verification:

```bash
npx -y @informalsystems/quint verify core/services/telemetry/telemetry_manager.qnt \
  --invariant=safety --max-steps=15
```

`run` samples random action sequences. `verify` explores every execution up to the bound. Message IDs are abstract integers, not real telemetry payloads; payload and routing contracts are covered by Go unit tests and the CRE e2e.

## Current verified state

- Fresh MBT: **1,000 traces / 15,000 transitions passed**, including buffer-full, close-with-queued, and client-drain cases.
- Double-fate negative control: caught as `sent counter = 2, model sent = [1]`.
- Runtime trace validation: valid real execution accepted; client-close-first execution rejected.
- Exhaustive `quint verify --max-steps=15`: no violation.
- Full local `Test_CRE_TelemetryManagerDomainEmitters`: passed in **16.67s** against nine Chainlink nodes and `local-cre-chip-router:v1.0.6`.
- CI includes a `Telemetry Quint & MBT` job for telemetry changes.

## Keeping this document, the diagram, and the model in sync

`telemetry_manager.qnt` is the source of truth. Change it first, then update this README and `runtimeModel` in `domain_manager_trace_validation_test.go` in the same PR. Review guard changes in the action table and run the model checker plus MBT whenever the FSM changes. If the model grows beyond this small lifecycle, generating the Mermaid transitions from the model will be safer than maintaining them by hand.

## Current boundaries

The current model intentionally covers one emitter, capacity 2, successful no-ack publication, buffer-full and post-close drops, and manager/client shutdown. It does not yet model concurrent in-flight batches, transport-failure recovery, DurableEmitter persistence/retry/crash recovery, or sends that start before manager close but are refused afterward. Runtime transport failures are rejected as outside the current model rather than silently accepted.
