// Abstract model of the chainlink DomainManager + one Beholder domain emitter lifecycle.
//
// Run (from the repo root, requires Node for the simulator, Java for the model checker):
//   npm ci --prefix core/services/telemetry --ignore-scripts --no-audit --no-fund
//   core/services/telemetry/node_modules/.bin/quint run core/services/telemetry/telemetry_manager.qnt --invariant=safety --max-samples=10000 --max-steps=15
//   core/services/telemetry/install_apalache.sh
//   core/services/telemetry/node_modules/.bin/quint verify core/services/telemetry/telemetry_manager.qnt --invariant=safety --max-steps=15
// Model-based replay against the real DomainManager (1,000 traces + a bug-injection control):
//   core/services/telemetry/run_quint_mbt.sh
// The simulator samples random traces; verify explores ALL executions up to the step
// bound (3 messages, capacity 2 — every distinct behavior of this protocol).
//
// What this models (and what it deliberately leaves out):
//   - jobs calling SendLog (send / refuse), the emitter's bounded queue, the background
//     publisher (publish), manager Close (managerClose: ctx cancel, later sends refused
//     and counted), and Beholder client Close (clientClose: queued events drain, then the
//     connection closes).
//   - It does NOT model gRPC, Kafka, the chip router, or multiple domains: those are
//     covered by chip-e2e and chainlink-common's own tests. The value here is the
//     close/drain/buffer-full interleavings that Go unit tests cannot enumerate.
//   - In MBT, DomainManager and fate accounting are production code, but queue,
//     buffer-full, drain, and callback timing come from the deterministic test fake.
//     These invariants do not prove the real Beholder emitter; its buffer/drain
//     behavior is covered by DomainManager integration tests instead.
//
// Code mapping (keep in sync when either side changes):
//   send        -> domainAgent.SendLog -> telemetryRoute.send -> EmitEvent (queue non-blocking)
//   refuse      -> DomainManager closed: send refused, counted as dropped{emit_rejected}
//   publish     -> emitter background publisher -> PublishBatchNoAck -> per-message callback
//   managerClose-> DomainManager.Close (core/services/telemetry/domain_manager.go)
//   clientClose -> Shell.afterNode closing the Beholder client, AFTER app.Stop()
//   queue       -> the emitter's bounded event buffer (chainlink-common pkg/beholder)
//   sent/dropped-> telemetry_messages_sent_total / telemetry_messages_dropped_total
module telemetryManager {
  val capacity = 2
  val msgs = Set(1, 2, 3)

  var managerOpen: bool
  var clientOpen: bool
  var queue: List[int]
  var sent: Set[int]
  var dropped: Set[int]
  var offered: Set[int]   // every message ever handed to the manager

  def handled = sent.union(dropped)

  def queued = queue.foldl(Set(), (acc, m) => acc.union(Set(m)))

  action init = all {
    managerOpen' = true,
    clientOpen' = true,
    queue' = [],
    sent' = Set(),
    dropped' = Set(),
    offered' = Set(),
  }

  // A live manager accepts the message: queued if there is room, dropped (counted) if full.
  action send(m) = all {
    managerOpen,
    not(m.in(offered)),
    offered' = offered.union(Set(m)),
    if (queue.length() < capacity)
      all { queue' = queue.append(m), sent' = sent, dropped' = dropped }
    else
      all { queue' = queue, sent' = sent, dropped' = dropped.union(Set(m)) },
    managerOpen' = managerOpen,
    clientOpen' = clientOpen,
  }

  // After manager Close, sends are refused and counted as dropped — never silently lost.
  action refuse(m) = all {
    not(managerOpen),
    not(m.in(offered)),
    offered' = offered.union(Set(m)),
    dropped' = dropped.union(Set(m)),
    managerOpen' = managerOpen,
    clientOpen' = clientOpen,
    queue' = queue,
    sent' = sent,
  }

  // The publisher delivers the oldest queued message. Never after the client closed.
  action publish = all {
    clientOpen,
    queue.length() > 0,
    sent' = sent.union(Set(queue.head())),
    queue' = queue.tail(),
    managerOpen' = managerOpen,
    clientOpen' = clientOpen,
    dropped' = dropped,
    offered' = offered,
  }

  action managerClose = all {
    managerOpen,
    managerOpen' = false,
    clientOpen' = clientOpen,
    queue' = queue,
    sent' = sent,
    dropped' = dropped,
    offered' = offered,
  }

  // Client Close drains everything still queued, then closes. Queued events are not lost.
  // Requires the manager to be closed first: the shell runs app.Stop() (manager Close)
  // before afterNode (client Close). Reversed ordering is outside the intended
  // choreography; later sends are refused by the shutdown client and counted as dropped.
  action clientClose = all {
    clientOpen,
    not(managerOpen),
    clientOpen' = false,
    sent' = sent.union(queued),
    queue' = [],
    managerOpen' = managerOpen,
    dropped' = dropped,
    offered' = offered,
  }

  action sendAny = {
    nondet m = msgs.oneOf()
    send(m)
  }

  action refuseAny = {
    nondet m = msgs.oneOf()
    refuse(m)
  }

  // Terminal state: both closed. Stuttering here is intended (the protocol is done),
  // so the model checker does not report the intended end state as a deadlock.
  action terminated = all {
    not(managerOpen),
    not(clientOpen),
    managerOpen' = managerOpen,
    clientOpen' = clientOpen,
    queue' = queue,
    sent' = sent,
    dropped' = dropped,
    offered' = offered,
  }

  action step = any {
    sendAny,
    refuseAny,
    publish,
    managerClose,
    clientClose,
    terminated,
  }

  // ---- Invariants ----

  // I1: no message is ever both sent and dropped (exactly-once fate accounting).
  def fateDisjoint = sent.intersect(dropped) == Set()

  // I2: the queue never exceeds its capacity.
  def queueBounded = queue.length() <= capacity

  // I3: nothing is published after the client closed (drain leaves the queue empty).
  def emptyAfterClientClose = not(clientOpen) implies queue == []

  // I4: no message vanishes — everything offered is fated or still queued, at all times.
  def noVanish = offered.intersect(handled.union(queued)) == offered

  // I5: once both are closed, every offered message has a fate (drain completeness).
  def fateCompleteAtClose = (not(managerOpen) and not(clientOpen)) implies offered.intersect(handled) == offered

  def safety = all { fateDisjoint, queueBounded, emptyAfterClientClose, noVanish, fateCompleteAtClose }
}
