package sharding

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	commoncap "github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	ringpb "github.com/smartcontractkit/chainlink-protos/ring/go"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/remote"
	p2ptypes "github.com/smartcontractkit/chainlink/v2/core/capabilities/remote/p2p/types"
	remotetypes "github.com/smartcontractkit/chainlink/v2/core/capabilities/remote/types"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/monitoring"
)

// ShardExecutionStatusUpdateCapabilityID is the capability ID used for routing
// ExecutionStatusUpdate messages between shards via the d2d dispatcher.
const ShardExecutionStatusUpdateCapabilityID = "shard-execution-status-update"

// shardFailoverMetrics returns the process-global failover instruments, or nil
// when they failed to register (all methods are nil-receiver safe).
func shardFailoverMetrics() *monitoring.ShardFailoverMetrics {
	m, _ := monitoring.GlobalShardFailoverMetrics()
	return m
}

// statusUpdateStatusLabel maps a protobuf execution status to the bounded
// status label of platform_shard_failover_status_update_received.
func statusUpdateStatusLabel(s ringpb.ExecutionStatus) string {
	switch s {
	case ringpb.ExecutionStatus_EXECUTION_STATUS_SUCCESS:
		return monitoring.ShardFailoverStatusUpdateSuccess
	case ringpb.ExecutionStatus_EXECUTION_STATUS_USER_ERROR:
		return monitoring.ShardFailoverStatusUpdateUserError
	case ringpb.ExecutionStatus_EXECUTION_STATUS_SYSTEM_ERROR:
		return monitoring.ShardFailoverStatusUpdateSystemError
	default:
		return monitoring.ShardFailoverStatusUpdateUnspecified
	}
}

// ExecutionStatusUpdateHandler is called when a quorum of
// ExecutionStatusUpdate messages has been collected for a workflow.
type ExecutionStatusUpdateHandler func(msg *ringpb.ExecutionStatusUpdate)

// workflowHandler bundles a per-workflow handler with the primary DON
// used for quorum validation on incoming messages.
type workflowHandler struct {
	handler    ExecutionStatusUpdateHandler
	primaryDon commoncap.DON
}

// ShardFailoverCommunicator handles d2d communication for shard failover
// across all workflows on a node. It registers a single receiver with the
// dispatcher and routes incoming messages to the appropriate workflow handler
// based on the workflow ID in the message payload. A single instance avoids
// dispatcher conflicts when multiple workflows are deployed.
//
// Primary/secondary DON info is registered per-workflow by each workflow's
// ShardFailoverManager. The communicator itself is role-agnostic — it
// always registers a receiver and can send to any target DON. The manager
// decides at runtime whether to send (primary) or receive (secondary) by
// checking ownership on each event.
type ShardFailoverCommunicator struct {
	services.StateMachine
	stopCh     services.StopChan
	dispatcher remotetypes.Dispatcher
	localDonID uint32
	lggr       logger.SugaredLogger

	mu       sync.RWMutex
	handlers map[string]*workflowHandler

	quorumMu       sync.Mutex
	pending        map[[32]byte]*pendingReport
	delivered      map[[32]byte]time.Time
	expiryDuration time.Duration
	wg             sync.WaitGroup
}

// pendingReport tracks the peers that sent an identical ExecutionStatusUpdate.
type pendingReport struct {
	peers     map[p2ptypes.PeerID]bool
	firstSeen time.Time
}

// NewShardFailoverCommunicator creates a communicator that handles
// ExecutionStatusUpdate messages for all workflows on this node.
// The local DON ID is used for receiver registration with the dispatcher.
func NewShardFailoverCommunicator(dispatcher remotetypes.Dispatcher, localDonID uint32, lggr logger.Logger) *ShardFailoverCommunicator {
	return &ShardFailoverCommunicator{
		stopCh:         make(services.StopChan),
		dispatcher:     dispatcher,
		localDonID:     localDonID,
		lggr:           logger.Sugared(logger.With(lggr, "component", "ShardFailoverCommunicator")),
		handlers:       make(map[string]*workflowHandler),
		pending:        make(map[[32]byte]*pendingReport),
		delivered:      make(map[[32]byte]time.Time),
		expiryDuration: 10 * time.Minute,
	}
}

// RegisterHandler registers a handler for incoming ExecutionStatusUpdate
// messages for the given workflow ID, along with the primary DON used for
// quorum validation (i.e. the DON whose members are allowed to send).
// Called by each workflow's ShardFailoverManager. Multiple workflows can
// register handlers concurrently; the communicator routes by workflow ID
// and validates quorum against the per-workflow primary DON.
func (c *ShardFailoverCommunicator) RegisterHandler(workflowID string, primaryDon commoncap.DON, handler ExecutionStatusUpdateHandler) {
	c.mu.Lock()
	c.handlers[workflowID] = &workflowHandler{handler: handler, primaryDon: primaryDon}
	c.mu.Unlock()
}

// SetPrimaryDon replaces the primary DON of a registered workflow, keeping its
// handler. It does nothing for a workflow without a handler.
func (c *ShardFailoverCommunicator) SetPrimaryDon(workflowID string, primaryDon commoncap.DON) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if wh, ok := c.handlers[workflowID]; ok {
		c.handlers[workflowID] = &workflowHandler{handler: wh.handler, primaryDon: primaryDon}
	}
}

// UnregisterHandler removes the handler for the given workflow ID.
func (c *ShardFailoverCommunicator) UnregisterHandler(workflowID string) {
	c.mu.Lock()
	delete(c.handlers, workflowID)
	c.mu.Unlock()
}

func (c *ShardFailoverCommunicator) Start(ctx context.Context) error {
	// Idempotent: if already started (or starting), return nil. The
	// communicator is shared across all workflows — the first manager
	// starts it, subsequent managers just register handlers.
	st := c.State()
	if st == "Started" || st == "Starting" {
		return nil
	}
	return c.StartOnce(c.Name(), func() error {
		if err := c.dispatcher.SetReceiverForMethod(
			ShardExecutionStatusUpdateCapabilityID, c.localDonID,
			remotetypes.MethodExecutionStatusUpdate, c,
		); err != nil {
			return fmt.Errorf("failed to register receiver: %w", err)
		}
		c.wg.Add(1)
		go c.pruneLoop()
		return nil
	})
}

func (c *ShardFailoverCommunicator) Close() error {
	return c.StopOnce(c.Name(), func() error {
		c.dispatcher.RemoveReceiverForMethod(
			ShardExecutionStatusUpdateCapabilityID, c.localDonID,
			remotetypes.MethodExecutionStatusUpdate,
		)
		close(c.stopCh)
		c.wg.Wait()
		return nil
	})
}

// Send sends an ExecutionStatusUpdate to all members of the given target DON.
// The caller (ShardFailoverManager) is responsible for resolving which DON
// to send to — this is a per-workflow decision based on shard ownership.
//
// TODO: Currently the manager resolves the secondary DON per-event in
// forwardExecutionStatus. If shard topology grows beyond two shards, this
// needs to fan out to all secondary DONs for the workflow, not just one.
func (c *ShardFailoverCommunicator) Send(ctx context.Context, msg *ringpb.ExecutionStatusUpdate, targetDon commoncap.DON) {
	if len(targetDon.Members) == 0 {
		c.lggr.Warnw("ShardFailoverCommunicator: target DON has no members, cannot send",
			"workflowID", msg.WorkflowId)
		shardFailoverMetrics().RecordStatusUpdateSent(ctx, monitoring.ShardFailoverStatusUpdateNoSecondary)
		return
	}

	payload, err := proto.Marshal(msg)
	if err != nil {
		c.lggr.Errorw("failed to marshal ExecutionStatusUpdate", "err", err)
		shardFailoverMetrics().RecordStatusUpdateSent(ctx, monitoring.ShardFailoverStatusUpdateSendError)
		return
	}

	// The fan-out stays best-effort (one unreachable member must not stop the
	// others); the update counts as send_error if any member send failed, so
	// every forwarded update lands in exactly one outcome bucket.
	outcome := monitoring.ShardFailoverStatusUpdateSent
	messageID := fmt.Sprintf("%s:%s:%d", msg.WorkflowId, msg.TriggerEventId, msg.TriggerIndex)
	for _, peerID := range targetDon.Members {
		body := &remotetypes.MessageBody{
			CapabilityId:     ShardExecutionStatusUpdateCapabilityID,
			Method:           remotetypes.MethodExecutionStatusUpdate,
			CapabilityMethod: remotetypes.MethodExecutionStatusUpdate,
			Payload:          payload,
			CallerDonId:      c.localDonID,
			CapabilityDonId:  targetDon.ID,
			MessageId:        []byte(messageID),
		}
		if err := c.dispatcher.Send(peerID, body); err != nil {
			outcome = monitoring.ShardFailoverStatusUpdateSendError
			c.lggr.Errorw("failed to send ExecutionStatusUpdate",
				"peerID", peerID, "err", err)
		}
	}
	shardFailoverMetrics().RecordStatusUpdateSent(ctx, outcome)
}

// Receive implements remotetypes.Receiver. It unmarshals the payload to
// extract the workflow ID and execution ID, validates the sender against the
// per-workflow primary DON, and collects 2F+1 identical reports before
// routing to the registered handler.
//
// Reports are keyed by the hash of the full payload, so 2F+1 peers must
// agree on every field (workflow ID, execution ID, trigger event ID,
// trigger index, status). This ensures F faulty nodes cannot force a wrong
// outcome or alter fields of the delivered update, such as the trigger event
// ID the handler acts on. Reports with different statuses land in separate
// buckets. On a delivered SYSTEM_ERROR the handler triggers failover replay;
// on SUCCESS or USER_ERROR the cached event is drained.
func (c *ShardFailoverCommunicator) Receive(ctx context.Context, msg *remotetypes.MessageBody) {
	fm := shardFailoverMetrics()
	var execUpdate ringpb.ExecutionStatusUpdate
	if err := proto.Unmarshal(msg.Payload, &execUpdate); err != nil {
		c.lggr.Errorw("failed to unmarshal ExecutionStatusUpdate", "err", err)
		fm.RecordStatusUpdateRejected(ctx, monitoring.ShardFailoverStatusUpdateRejectedUnmarshal)
		return
	}

	c.mu.RLock()
	wh, ok := c.handlers[execUpdate.WorkflowId]
	c.mu.RUnlock()
	if !ok {
		c.lggr.Debugw("no handler registered for workflow, dropping",
			"workflowID", execUpdate.WorkflowId)
		fm.RecordStatusUpdateRejected(ctx, monitoring.ShardFailoverStatusUpdateRejectedNoHandler)
		return
	}

	primary := wh.primaryDon
	if len(primary.Members) == 0 {
		c.lggr.Warnw("ShardFailoverCommunicator: primary DON not set for workflow, dropping message",
			"workflowID", execUpdate.WorkflowId)
		fm.RecordStatusUpdateRejected(ctx, monitoring.ShardFailoverStatusUpdateRejectedNoPrimaryDON)
		return
	}

	// msg.Sender is the verified peer ID set by the dispatcher after
	// cryptographic validation of the incoming p2p message. It can be
	// trusted as the authentic origin of this ExecutionStatusUpdate.
	sender, err := remote.ToPeerID(msg.Sender)
	if err != nil {
		c.lggr.Errorw("failed to parse sender peer ID", "err", err)
		// An unparseable sender is a malformed message, counted with the
		// unmarshal rejections to keep the reason enum bounded.
		fm.RecordStatusUpdateRejected(ctx, monitoring.ShardFailoverStatusUpdateRejectedUnmarshal)
		return
	}

	if !slices.Contains(primary.Members, sender) {
		c.lggr.Warnw("ExecutionStatusUpdate from peer not in primary shard DON",
			"peerID", sender, "workflowID", execUpdate.WorkflowId)
		fm.RecordStatusUpdateRejected(ctx, monitoring.ShardFailoverStatusUpdateRejectedPeerNotInPrimary)
		return
	}

	fm.RecordStatusUpdateReceived(ctx, statusUpdateStatusLabel(execUpdate.Status))

	dedupKey := sha256.Sum256(msg.Payload)
	quorum := 2*int(primary.F) + 1

	c.quorumMu.Lock()
	if _, alreadyDelivered := c.delivered[dedupKey]; alreadyDelivered {
		c.quorumMu.Unlock()
		return
	}

	report, ok := c.pending[dedupKey]
	if !ok {
		report = &pendingReport{peers: make(map[p2ptypes.PeerID]bool), firstSeen: time.Now()}
		c.pending[dedupKey] = report
	}
	if report.peers[sender] {
		c.quorumMu.Unlock()
		return
	}
	report.peers[sender] = true

	// The key covers the full payload (including status), so every vote in
	// this bucket is for the same update and the peer count is the vote count.
	nPeers := len(report.peers)
	reached := nPeers >= quorum
	if reached {
		c.delivered[dedupKey] = time.Now()
		delete(c.pending, dedupKey)
	}
	c.quorumMu.Unlock()

	if !reached {
		c.lggr.Debugw("ExecutionStatusUpdate quorum not yet reached",
			"dedupKey", hex.EncodeToString(dedupKey[:]), "status", execUpdate.Status, "peers", nPeers, "required", quorum)
		return
	}

	c.lggr.Debugw("ExecutionStatusUpdate quorum reached, routing to handler",
		"workflowID", execUpdate.WorkflowId,
		"triggerEventID", execUpdate.TriggerEventId,
		"executionID", execUpdate.ExecutionId,
		"status", execUpdate.Status,
		"peers", nPeers)

	fm.RecordQuorum(ctx, monitoring.ShardFailoverQuorumDelivered, 1)
	wh.handler(&execUpdate)
}

func (c *ShardFailoverCommunicator) pruneLoop() {
	defer c.wg.Done()
	ticker := time.NewTicker(c.expiryDuration / 2)
	defer ticker.Stop()

	ctx, cancel := c.stopCh.NewCtx()
	defer cancel()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.quorumMu.Lock()
			now := time.Now()
			for key, deliveredAt := range c.delivered {
				if now.Sub(deliveredAt) >= c.expiryDuration {
					delete(c.delivered, key)
				}
			}
			expired := 0
			for key, report := range c.pending {
				if now.Sub(report.firstSeen) >= c.expiryDuration {
					delete(c.pending, key)
					expired++
				}
			}
			c.quorumMu.Unlock()
			if expired > 0 {
				// Pruned pending reports never reached 2F+1 matching votes,
				// so the update they describe is lost for this node.
				shardFailoverMetrics().RecordQuorum(ctx, monitoring.ShardFailoverQuorumExpired, int64(expired))
			}
		}
	}
}

func (c *ShardFailoverCommunicator) Name() string {
	return fmt.Sprintf("ShardFailoverCommunicator-don-%d", c.localDonID)
}

func (c *ShardFailoverCommunicator) HealthReport() map[string]error {
	return map[string]error{c.Name(): c.Healthy()}
}
