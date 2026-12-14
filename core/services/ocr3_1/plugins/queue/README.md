# Consensus Queue Reporting Plugin

An OCR3.1 reporting plugin that makes a DON agree on which trigger events to execute, so that each event runs once,
however many nodes saw it. See the package documentation in `queue.go` for the design; this file is the map.

## Round

Every node keeps a local queue of the coordinated trigger events it has seen (`triggers.Queue`). Each OCR round:

```mermaid
sequenceDiagram
    participant trigger@{ "type" : "boundary" } as Trigger
    participant local@{ "type" : "queue" } as Local<br>queue

    actor Observation as Observation()

    actor StateTransition as StateTransition()

    box KV state
        participant observed@{ "type" : "collections" } as Observed<br>events
        participant queued@{ "type" : "queue" } as Queued<br>events
        participant consensus@{ "type" : "collections" } as Consensus<br>events
    end

    box Blob store
        participant blobs@{ "type" : "database" } as Event<br>blobs
    end

    actor Committed as Committed()

    participant coord@{ "type" : "entity" } as Trigger<br>coordinator

    alt
        trigger->>local: Cron
    else
        trigger->>local: HTTP
    else
        trigger->>local: Log
    end

    rect
        Note over Observation: Observation(), on every node

        par TryStartExecute (idempotent)
            consensus->>Observation: Read()
        and
            queued->>Observation: Read()
        and
            blobs->>Observation: FetchBlob()
        end
        Observation->>coord: StartExecution()
        Observation->>local: Remove(consensus + queued)

        alt KV drain mode (this node's setting)
            Observation->>local: Sorted() + Remove(): discard, not observed
            Note over Observation: no events, no blobs, kvDrainActive
        else
            local->>Observation: Sorted(): by deadline, skipping events already voted for
            alt together no bigger than a blob handle
                Note over Observation: events inline, in the observation: no blob
            else
                Observation->>blobs: BroadcastBlob(): up to 10, concurrently
            end
        end
        Note over Observation: events, blob handles, capacities,<br>expiration, kvDrainActive
    end

    rect
        Note over StateTransition: StateTransition(), from 2F+1 observations: the same on every node

        Observation-->>StateTransition: ValidateObservation(), then the observations
        par
            Note over StateTransition: aggregate: median expiration,<br>F+1th lowest capacities, F+1 drain votes
        and
            observed->>StateTransition: Read()
            queued->>StateTransition: Read()
        end
        Note over StateTransition: drop expired votes

        alt more than F nodes report KV drain
            Note over StateTransition: nothing new is added
            StateTransition->>consensus: Write(): every queued event, whatever the capacity
        else
            alt >=2F+1 votes for an event
                StateTransition->>queued: Write(): by deadline, then hash
            else >=F+1 votes
                StateTransition->>observed: Write(): the vote and its blob
            end
            StateTransition->>consensus: Write(): capacity limited batch (overall and per workflow)
        end
        Note over StateTransition: expired events are dropped,<br>then pruned to fit the KV limits
    end

    rect
        Note over Committed: Committed(), on every node

        par TryStartExecute (idempotent)
            consensus->>Committed: Read()
        and
            blobs->>Committed: FetchBlob(): the first voter's blob that works, unless the event is inline
        end
        Committed->>coord: StartExecution(), without waiting for the execution
        Committed->>local: Remove(consensus + queued)
    end
```

`Observation` also runs the start-and-remove step because `Committed` is not guaranteed to run (a restarted node may have
missed it). It is safe to repeat: starting is deduplicated by the workflow engine on the execution ID, and removing is
idempotent.

## An event's life

```mermaid
stateDiagram-v2
    [*] --> Local: trigger fires
    Local --> Observed: a node votes for it (observation + blob)
    Observed --> Queued: F+1 votes, so at least one honest
    Observed --> [*]: votes expire, or pruned to fit
    Queued --> Consensus: 2F+1, up to capacity (overall and for its workflow)
    Queued --> [*]: deadline + grace passes, or pruned to fit
    Consensus --> Started: Committed() / next Observation()
    Started --> [*]: removed from every local queue
```

Nothing retries a failed start: once an event is in consensus it leaves the queue whether or not starting it worked.

## KV state

| Key | Holds |
| --- | --- |
| `observed_events::index` | events with fewer than F+1 votes: who voted, and each voter's blob |
| `queued_events::index` | events with 2F+1 consensus, waiting for capacity, in priority order |
| `consensus_events::index` | events chosen to run this round |
| `blob_handles::index` | the blob handles that queued and consensus events refer to |

Everything is bounded by the limits in the job's `PluginConfig`, which `Validate` checks (and the calibration tests in
`config_test.go` size). A voter has one blob per event, so repeated votes never grow the state.

## Inline events

An event travels in a blob, which every node must broadcast, fetch to validate each observation, and fetch again to start
the event. A blob also costs a handle for every voter, in the state. But if the events of an observation are no bigger
together than the one handle of the blob that would hold them (`blobHandleMarshalledBytesUpperBound`, which is
`145 + 240·F` bytes), the observation carries them itself, in `timelessEvent`, and skips all of that. It is all or nothing:
an event too big to inline needs a blob anyway, and the handle is paid for (so inlining more of its events would only add
bytes).

The budget is also capped (`maxInlineBytes`, 792 bytes), because inline bytes are stored in the KV state, where each value
is rewritten whole every round and limited to 2MiB. The handle grows with F, and the queue's depth should not shrink with
it: with the cap, the queue still holds two full rounds of events (2000) if every one carries the most inline bytes.
Nothing larger than the budget is ever stored inline, as validation rejects it.

`timelessEvent` is the bytes that the blob would have held for the event, without timestamps, so its hash is the same as
the event's: `sha256(timelessEvent) == timelessHash`, which is what validation checks, with no fetch. It is bytes, not an
`Any` (which adds a type URL of about 55 bytes to each) or a message (which would have to be marshaled again to be hashed,
and could differ between versions), and it is stored once with the event, where blobs are stored once per voter.

| | N=4, F=1 | N=7, F=2 | N=16, F=5 | N=31, F=10 |
| --- | --- | --- | --- | --- |
| blob handle (bytes) | 385 | 625 | 1345 | 2545 |
| inline budget (bytes) | 385 | 625 | 792 | 792 |

A cron-sized event is 100–250 bytes, so 1–3 of them inline at F=1, and 3–7 at F=5 and above.

## Fault tolerance (N = 3F+1)

- Capacity is the F+1th lowest of what nodes report, with nodes that don't report a workflow counting as zero, so F
  faulty nodes can neither raise it nor starve a workflow. Expiration is the median.
- An event needs F+1 votes, so a faulty node can't make one up. Its blob, or its inline bytes, are checked against the
  hash when the observation is validated. Inline bytes are limited per observation to the budget above.
- Observations are bounded (events, blob handles, sizes) and an oversize blob is rejected when it is read, so a faulty
  node can't make the others spend unbounded CPU or storage.

## KV drain recovery mode

`FeatureConsensusQueueKVDrainActivePeriod` is a global setting for emptying the plugin's state without consensus on new
events. Each node reads it every round (never cached) and reports the result as `kvDrainActive`. With more than F nodes
reporting it, the round is a drain round:

- `Observation` reports no events and no blobs (`ValidateObservation` rejects anything else), and discards the front of
  the local queue so it doesn't fill up.
- `StateTransition` adds nothing from observations, takes every queued event whatever the capacity, and drops expired ones.
- `Committed` starts the consensus events as usual.

## Shadow mode

The plugin doesn't know about shadow mode. During `FeatureShadowTriggerModeActivePeriod` the coordinator's
`StartExecution` logs and counts the event (`platform_engine_trigger_event_shadow_skipped_total`) instead of starting it;
the workflow runs it from its own queue.

## Metrics

All carry `configDigest`. Prefix `platform_consensus_queue_`; the beholder wrapper adds the usual method duration, size,
KV and blob metrics, and `platform_ocr3_1_reporting_plugin_committed_seq_nr`.

| Metric | Meaning |
| --- | --- |
| `observed_events_total`, `observation_events` | events in this node's observations |
| `admitted_events_total` | events that reached consensus and joined the queue |
| `consensus_events_total` | events chosen to run |
| `dropped_events_total{reason}` | events removed without running: `expired`, `expired_observed`, `pruned_observed`, `pruned_queued` |
| `discarded_events_total` | events removed from the local queue by drain mode |
| `inlined_events_total` | events carried in this node's observations in place of a blob |
| `queue_depth{orgID}` | queued events by org (`unknown` for workflows not registered on this node) |
| `observed_depth` | events waiting for F+1 votes |
| `state_bytes{key}` | size of each KV value written by the last transition |
