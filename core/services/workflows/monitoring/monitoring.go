package monitoring

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"

	"github.com/smartcontractkit/chainlink-common/pkg/beholder"
	"github.com/smartcontractkit/chainlink-common/pkg/metrics"
	"github.com/smartcontractkit/chainlink/v2/core/platform"
)

// em AKA "engine metrics" is to locally scope these instruments to avoid
// data races in testing
type EngineMetrics struct {
	registerTriggerFailureCounter            metric.Int64Counter
	triggerWorkflowStarterErrorCounter       metric.Int64Counter
	workflowsRunningGauge                    metric.Int64Gauge
	capabilityInvocationCounter              metric.Int64Counter
	capabilityFailureCounter                 metric.Int64Counter
	capabilityUserErrorCounter               metric.Int64Counter
	workflowRegisteredCounter                metric.Int64Counter
	workflowUnregisteredCounter              metric.Int64Counter
	workflowExecutionRateLimitGlobalCounter  metric.Int64Counter
	workflowExecutionRateLimitPerUserCounter metric.Int64Counter
	workflowLimitGlobalCounter               metric.Int64Counter
	workflowLimitPerOwnerCounter             metric.Int64Counter
	workflowExecutionLatencyGauge            metric.Int64Gauge // ms
	workflowStepErrorCounter                 metric.Int64Counter
	workflowInitializationCounter            metric.Int64Counter
	workflowInitializationFailureCounter     metric.Int64Counter
	triggerSubscriptionSourceCounter         metric.Int64Counter
	workflowTriggerEventErrorCounter         metric.Int64Counter
	workflowTriggerEventQueueFullCounter     metric.Int64Counter

	// Deprecated: use the gauge instead
	engineHeartbeatCounter metric.Int64Counter
	engineHeartbeatGauge   metric.Int64Gauge

	workflowCompletedDurationSeconds   metric.Float64Histogram
	workflowErrorDurationSeconds       metric.Float64Histogram
	workflowTimeoutDurationSeconds     metric.Float64Histogram
	workflowStepDurationSeconds        metric.Float64Histogram
	capabilityExecutionDurationSeconds metric.Float64Histogram
	workflowMissingMeteringReport      metric.Int64Counter
	workflowMeteringMode               metric.Int64Gauge

	workflowExecutionFailedCounter    metric.Int64Counter
	workflowExecutionStartedCounter   metric.Int64Counter
	workflowExecutionSucceededCounter metric.Int64Counter
	// workflowExecutionFinishedCounter counts every terminal execution outcome
	// (completed, error, timeout). Use with a status attribute so a single series
	// family can serve as both numerator and denominator without vector(0) joins.
	workflowExecutionFinishedCounter metric.Int64Counter

	getSecretsDuration  metric.Int64Histogram
	getSecretsSkewRetry metric.Int64Counter

	executionTimestampAssignedCounter metric.Int64Counter
	executionTimestampFallbackCounter metric.Int64Counter
	executionIDFullCounter            metric.Int64Counter
	executionIDLegacyCounter          metric.Int64Counter

	shardExecutionDeniedNotOwnerCounter     metric.Int64Counter
	shardExecutionDeniedOrchestratorCounter metric.Int64Counter

	triggerEventReceivedCounter         metric.Int64Counter
	triggerEventAckSuccessCounter       metric.Int64Counter
	triggerEventAckFailureCounter       metric.Int64Counter
	triggerEventEnqueuedCounter         metric.Int64Counter
	triggerEventShadowedCounter         metric.Int64Counter
	triggerEventShadowFailedCounter     metric.Int64Counter
	triggerEventShadowSkippedCounter    metric.Int64Counter
	triggerEventConsensusRoutedCounter  metric.Int64Counter
	triggerEventStartedLegacyCounter    metric.Int64Counter
	triggerEventEnqueueDroppedCounter   metric.Int64Counter
	triggerEventDequeueDroppedCounter   metric.Int64Counter
	triggerEventDroppedTotal            metric.Int64Counter
	triggerEventExpiredCounter          metric.Int64Counter
	triggerExecutionDeduplicatedCounter metric.Int64Counter
	triggerEventQueueWaitSeconds        metric.Float64Histogram
	triggerQueueToExecutionStartSeconds metric.Float64Histogram
	triggerEventDispatchSeconds         metric.Float64Histogram
	triggerEventDispatchedTotal         metric.Int64Counter
	triggerPayloadBytes                 metric.Int64Histogram
	executionSemaphoreWaitSeconds       metric.Float64Histogram

	donTimeCallsCounter           metric.Int64Counter
	donTimeTimeoutsCounter        metric.Int64Counter
	donTimeErrorsCounter          metric.Int64Counter
	donTimeRequestDurationSeconds metric.Float64Histogram

	orgIDMissingCounter metric.Int64Counter

	limitReadFallbackTotal    metric.Int64Counter
	limitCheckUnenforcedTotal metric.Int64Counter

	// Trigger coordinator instruments. The gauges are observed at collection time through
	// RegisterTriggerCoordinatorGauges, so meter is kept to register their callback.
	meter                                metric.Meter
	triggerCoordinatorWorkflowsGauge     metric.Int64ObservableGauge
	triggerCoordinatorReadersGauge       metric.Int64ObservableGauge
	triggerCoordinatorUnregisterFailures metric.Int64Counter

	// activeExecutionsGauge tracks in-flight workflow executions, by workflowID.
	activeExecutionsGauge metric.Int64Gauge

	// triggerConsensusModeUnavailableGauge is 1 for a workflow whose consensus window is open or scheduled while
	// the node cannot start its events through the consensus queue plugin.
	triggerConsensusModeUnavailableGauge metric.Int64Gauge
}

// InitMonitoringResources returns engine metrics registered on the global
// beholder meter. Prefer InitMonitoringResourcesWithMeter with an explicitly
// injected meter; this reads the global meter at call time, as before.
func InitMonitoringResources() (*EngineMetrics, error) {
	return InitMonitoringResourcesWithMeter(beholder.GetMeter())
}

// InitMonitoringResourcesWithMeter registers all engine metrics on meter.
// A nil meter is not supported; pass beholder.GetMeter() explicitly instead.
func InitMonitoringResourcesWithMeter(meter metric.Meter) (em *EngineMetrics, err error) {
	em = &EngineMetrics{meter: meter}

	em.workflowExecutionRateLimitGlobalCounter, err = meter.Int64Counter("platform_engine_execution_ratelimit_global")
	if err != nil {
		return nil, fmt.Errorf("failed to register execution rate limit global counter: %w", err)
	}

	em.workflowExecutionRateLimitPerUserCounter, err = meter.Int64Counter("platform_engine_execution_ratelimit_peruser")
	if err != nil {
		return nil, fmt.Errorf("failed to register execution rate limit per user counter: %w", err)
	}

	em.workflowLimitGlobalCounter, err = meter.Int64Counter("platform_engine_limit_global")
	if err != nil {
		return nil, fmt.Errorf("failed to register execution limit global counter: %w", err)
	}

	em.workflowLimitPerOwnerCounter, err = meter.Int64Counter("platform_engine_limit_perowner")
	if err != nil {
		return nil, fmt.Errorf("failed to register execution limit per owner counter: %w", err)
	}

	em.registerTriggerFailureCounter, err = meter.Int64Counter("platform_engine_registertrigger_failures")
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger failure counter: %w", err)
	}

	em.triggerWorkflowStarterErrorCounter, err = meter.Int64Counter("platform_engine_triggerworkflow_starter_errors")
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger workflow starter error counter: %w", err)
	}

	em.workflowsRunningGauge, err = meter.Int64Gauge("platform_engine_workflow_count")
	if err != nil {
		return nil, fmt.Errorf("failed to register workflows running gauge: %w", err)
	}

	em.capabilityInvocationCounter, err = meter.Int64Counter("platform_engine_capabilities_count")
	if err != nil {
		return nil, fmt.Errorf("failed to register capability invocation counter: %w", err)
	}

	em.capabilityFailureCounter, err = meter.Int64Counter("platform_engine_capabilities_failures")
	if err != nil {
		return nil, fmt.Errorf("failed to register capability failure counter: %w", err)
	}

	em.capabilityUserErrorCounter, err = meter.Int64Counter("platform_engine_capabilities_user_errors")
	if err != nil {
		return nil, fmt.Errorf("failed to register capability user errors counter: %w", err)
	}

	em.workflowRegisteredCounter, err = meter.Int64Counter("platform_engine_workflow_registered_count")
	if err != nil {
		return nil, fmt.Errorf("failed to register workflow registered counter: %w", err)
	}

	em.workflowUnregisteredCounter, err = meter.Int64Counter("platform_engine_workflow_unregistered_count")
	if err != nil {
		return nil, fmt.Errorf("failed to register workflow unregistered counter: %w", err)
	}

	em.workflowExecutionLatencyGauge, err = meter.Int64Gauge(
		"platform_engine_workflow_time",
		metric.WithUnit("ms"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register workflow execution latency gauge: %w", err)
	}

	em.workflowInitializationCounter, err = meter.Int64Counter("platform_engine_workflow_initializations")
	if err != nil {
		return nil, fmt.Errorf("failed to register workflow initialization counter: %w", err)
	}

	em.workflowInitializationFailureCounter, err = meter.Int64Counter(
		"platform_engine_workflow_initialization_failures_total",
		metric.WithDescription("Count of failed engine initializations by failure reason"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register workflow initialization failure counter: %w", err)
	}

	em.triggerSubscriptionSourceCounter, err = meter.Int64Counter(
		"platform_engine_trigger_subscription_source_total",
		metric.WithDescription("Count of engine starts by trigger subscription source: cache or wasm"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger subscription source counter: %w", err)
	}

	em.workflowStepErrorCounter, err = meter.Int64Counter("platform_engine_workflow_errors")
	if err != nil {
		return nil, fmt.Errorf("failed to register workflow step error counter: %w", err)
	}

	em.workflowTriggerEventErrorCounter, err = meter.Int64Counter("platform_engine_workflow_trigger_event_errors")
	if err != nil {
		return nil, fmt.Errorf("failed to register workflow trigger event error counter: %w", err)
	}

	em.workflowTriggerEventQueueFullCounter, err = meter.Int64Counter("platform_engine_workflow_trigger_event_queue_full")
	if err != nil {
		return nil, fmt.Errorf("failed to register workflow trigger event queue full counter: %w", err)
	}

	em.workflowExecutionStartedCounter, err = meter.Int64Counter("platform_engine_workflow_execution_started_count")
	if err != nil {
		return nil, fmt.Errorf("failed to register workflow execution started counter: %w", err)
	}

	em.workflowExecutionFailedCounter, err = meter.Int64Counter("platform_engine_workflow_execution_failed_count")
	if err != nil {
		return nil, fmt.Errorf("failed to register workflow execution failed counter: %w", err)
	}

	em.workflowExecutionSucceededCounter, err = meter.Int64Counter("platform_engine_workflow_execution_succeeded_count")
	if err != nil {
		return nil, fmt.Errorf("failed to register workflow execution succeeded counter: %w", err)
	}

	em.workflowExecutionFinishedCounter, err = meter.Int64Counter(
		"platform_engine_workflow_execution_finished_count",
		metric.WithDescription("Count of workflow executions that reached a terminal status (completed, error, or timeout)"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register workflow execution finished counter: %w", err)
	}

	// Deprecated: use the gauge below
	em.engineHeartbeatCounter, err = meter.Int64Counter("platform_engine_heartbeat")
	if err != nil {
		return nil, fmt.Errorf("failed to register engine heartbeat counter: %w", err)
	}

	em.engineHeartbeatGauge, err = meter.Int64Gauge("platform_engine_workflow_heartbeat")
	if err != nil {
		return nil, fmt.Errorf("failed to register engine heartbeat gauge: %w", err)
	}

	em.workflowCompletedDurationSeconds, err = meter.Float64Histogram(
		"platform_engine_workflow_completed_time_seconds",
		metric.WithDescription("Distribution of completed execution latencies"),
		metric.WithUnit("seconds"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register completed duration histogram: %w", err)
	}

	em.workflowErrorDurationSeconds, err = meter.Float64Histogram(
		"platform_engine_workflow_error_time_seconds",
		metric.WithDescription("Distribution of error execution latencies"),
		metric.WithUnit("seconds"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register error duration histogram: %w", err)
	}

	em.workflowTimeoutDurationSeconds, err = meter.Float64Histogram(
		"platform_engine_workflow_timeout_time_seconds",
		metric.WithDescription("Distribution of timeout execution latencies"),
		metric.WithUnit("seconds"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register timeout duration histogram: %w", err)
	}

	em.workflowStepDurationSeconds, err = meter.Float64Histogram(
		"platform_engine_workflow_step_time_seconds",
		metric.WithDescription("Distribution of step execution times"),
		metric.WithUnit("seconds"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register step execution time histogram: %w", err)
	}

	em.capabilityExecutionDurationSeconds, err = meter.Float64Histogram(
		"platform_engine_capability_execution_time_seconds",
		metric.WithDescription("Distribution of capability execution times"),
		metric.WithUnit("seconds"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register capability execution time histogram: %w", err)
	}

	em.workflowMissingMeteringReport, err = meter.Int64Counter("platform_engine_workflow_missing_metering_report")
	if err != nil {
		return nil, fmt.Errorf("failed to register workflow metering missing counter: %w", err)
	}

	em.workflowMeteringMode, err = meter.Int64Gauge(
		"platform_engine_workflow_metering_mode",
		metric.WithUnit("active"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register workflow metering mode gauge: %w", err)
	}

	em.getSecretsDuration, err = meter.Int64Histogram(
		"platform_engine_get_secrets_duration_ms",
		metric.WithDescription("Duration of GetSecrets calls in ms"),
		metric.WithUnit("ms"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create platform_engine_get_secrets_duration_ms metric: %w", err)
	}

	em.getSecretsSkewRetry, err = meter.Int64Counter(
		"platform_engine_get_secrets_version_skew_retry_total",
		metric.WithDescription("Direct GetSecrets requests retried because Vault nodes disagreed on a secret's version, by retry outcome"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create platform_engine_get_secrets_version_skew_retry_total metric: %w", err)
	}

	em.executionTimestampAssignedCounter, err = meter.Int64Counter("platform_engine_execution_timestamp_assigned")
	if err != nil {
		return nil, fmt.Errorf("failed to register execution timestamp assigned counter: %w", err)
	}

	em.executionTimestampFallbackCounter, err = meter.Int64Counter("platform_engine_execution_timestamp_fallback")
	if err != nil {
		return nil, fmt.Errorf("failed to register execution timestamp fallback counter: %w", err)
	}

	em.executionIDFullCounter, err = meter.Int64Counter("platform_engine_execution_id_full")
	if err != nil {
		return nil, fmt.Errorf("failed to register execution id full counter: %w", err)
	}

	em.executionIDLegacyCounter, err = meter.Int64Counter("platform_engine_execution_id_legacy")
	if err != nil {
		return nil, fmt.Errorf("failed to register execution id legacy counter: %w", err)
	}

	em.shardExecutionDeniedNotOwnerCounter, err = meter.Int64Counter("platform_engine_shard_execution_denied_not_owner")
	if err != nil {
		return nil, fmt.Errorf("failed to register shard execution denied not owner counter: %w", err)
	}

	em.shardExecutionDeniedOrchestratorCounter, err = meter.Int64Counter("platform_engine_shard_execution_denied_orchestrator_error")
	if err != nil {
		return nil, fmt.Errorf("failed to register shard execution denied orchestrator error counter: %w", err)
	}

	em.triggerEventReceivedCounter, err = meter.Int64Counter(
		"platform_engine_trigger_event_received_total",
		metric.WithDescription("Trigger events read from the capability trigger channel (one per receive)"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger event received counter: %w", err)
	}

	em.triggerEventAckSuccessCounter, err = meter.Int64Counter(
		"platform_engine_trigger_event_ack_success_total",
		metric.WithDescription("Trigger events successfully acknowledged to the trigger capability"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger event ack success counter: %w", err)
	}

	em.triggerEventAckFailureCounter, err = meter.Int64Counter(
		"platform_engine_trigger_event_ack_failure_total",
		metric.WithDescription("Trigger event ACK attempts that failed (registration missing or capability AckEvent error)"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger event ack failure counter: %w", err)
	}

	em.triggerEventEnqueuedCounter, err = meter.Int64Counter(
		"platform_engine_trigger_event_enqueued_total",
		metric.WithDescription("Trigger events accepted into the engine ingress queue"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger event enqueued counter: %w", err)
	}

	em.triggerEventShadowedCounter, err = meter.Int64Counter(
		"platform_engine_trigger_event_shadowed_total",
		metric.WithDescription("Trigger events copied to the central trigger queue in shadow mode"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger event shadowed counter: %w", err)
	}

	em.triggerEventShadowFailedCounter, err = meter.Int64Counter(
		"platform_engine_trigger_event_shadow_failed_total",
		metric.WithDescription("Trigger events that should have been copied to the central trigger queue in shadow mode but were not, by dropReason"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger event shadow failed counter: %w", err)
	}

	em.triggerEventShadowSkippedCounter, err = meter.Int64Counter(
		"platform_engine_trigger_event_shadow_skipped_total",
		metric.WithDescription("Coordinated trigger events chosen by consensus that were not started because shadow mode was on for them"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger event shadow skipped counter: %w", err)
	}

	em.triggerEventConsensusRoutedCounter, err = meter.Int64Counter(
		"platform_engine_trigger_event_consensus_routed_total",
		metric.WithDescription("Trigger events put only on the central trigger queue because consensus mode was on for them"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger event consensus routed counter: %w", err)
	}

	em.triggerEventStartedLegacyCounter, err = meter.Int64Counter(
		"platform_engine_trigger_event_started_legacy_total",
		metric.WithDescription("Coordinated trigger events chosen by consensus and started although neither the shadow nor the consensus window contained them"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger event started legacy counter: %w", err)
	}

	em.triggerEventEnqueueDroppedCounter, err = meter.Int64Counter(
		"platform_engine_trigger_event_enqueue_dropped_total",
		metric.WithDescription("Trigger events dropped because enqueue to the engine's ingress queue failed"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger event enqueue dropped counter: %w", err)
	}

	em.triggerEventDequeueDroppedCounter, err = meter.Int64Counter(
		"platform_engine_trigger_event_dequeue_dropped_total",
		metric.WithDescription("Trigger events dropped after dequeue before execution (e.g. engine draining)"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger event dequeue dropped counter: %w", err)
	}

	em.triggerEventDroppedTotal, err = meter.Int64Counter(
		"platform_engine_trigger_event_dropped_total",
		metric.WithDescription("Trigger events that never reached Module.Execute, by drop_reason"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger event dropped total counter: %w", err)
	}

	em.triggerEventExpiredCounter, err = meter.Int64Counter(
		"platform_engine_trigger_event_expired_total",
		metric.WithDescription("Trigger events dropped for exceeding max queue wait time"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger event expired counter: %w", err)
	}

	em.triggerExecutionDeduplicatedCounter, err = meter.Int64Counter(
		"platform_engine_trigger_execution_deduplicated_total",
		metric.WithDescription("Trigger events skipped because execution ID already exists"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger execution deduplicated counter: %w", err)
	}

	em.triggerEventQueueWaitSeconds, err = meter.Float64Histogram(
		"platform_engine_trigger_event_queue_wait_seconds",
		metric.WithDescription("Time from enqueue timestamp until dequeue from the trigger event queue"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger event queue wait histogram: %w", err)
	}

	em.triggerQueueToExecutionStartSeconds, err = meter.Float64Histogram(
		"platform_engine_trigger_queue_to_execution_start_seconds",
		metric.WithDescription("Time from trigger enqueue until the workflow module is ready to run WASM (includes cache load); attribute source: loaded | weak_ref | disk | direct"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger queue to execution start histogram: %w", err)
	}

	em.triggerEventDispatchSeconds, err = meter.Float64Histogram(
		"platform_engine_trigger_event_dispatch_seconds",
		metric.WithDescription("Time from a trigger event being observed until a path hands it to the engine to run, before the execution slot wait; attribute path: legacy_engine | coordinator | consensus"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger event dispatch histogram: %w", err)
	}

	em.triggerEventDispatchedTotal, err = meter.Int64Counter(
		"platform_engine_trigger_event_dispatched_total",
		metric.WithDescription("Trigger events handed to the engine to run, once per event and path; attribute path: legacy_engine | coordinator | consensus"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger event dispatched counter: %w", err)
	}

	em.triggerPayloadBytes, err = meter.Int64Histogram(
		"platform_engine_trigger_payload_bytes",
		metric.WithDescription("Byte length of trigger payloads passed to module execution"),
		metric.WithUnit("By"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger payload bytes histogram: %w", err)
	}

	em.executionSemaphoreWaitSeconds, err = meter.Float64Histogram(
		"platform_engine_execution_semaphore_wait_seconds",
		metric.WithDescription("Time spent waiting for an execution slot from the executions semaphore"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register execution semaphore wait histogram: %w", err)
	}

	em.donTimeCallsCounter, err = meter.Int64Counter(
		"platform_engine_dontime_calls_total",
		metric.WithDescription("Total GetDONTime calls made by the workflow engine"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register don time calls counter: %w", err)
	}

	em.donTimeTimeoutsCounter, err = meter.Int64Counter(
		"platform_engine_dontime_timeouts_total",
		metric.WithDescription("GetDONTime calls that timed out waiting for a response"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register don time timeouts counter: %w", err)
	}

	em.donTimeErrorsCounter, err = meter.Int64Counter(
		"platform_engine_dontime_errors_total",
		metric.WithDescription("GetDONTime calls that failed without DON consensus recovery"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register don time errors counter: %w", err)
	}

	em.donTimeRequestDurationSeconds, err = meter.Float64Histogram(
		"platform_engine_dontime_request_duration_seconds",
		metric.WithDescription("Time a workflow waits for DON Time, from request to response or timeout; attribute result: cached | response | recovered | fallback"),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register don time request duration histogram: %w", err)
	}

	em.orgIDMissingCounter, err = meter.Int64Counter(
		"platform_engine_org_id_missing_total",
		metric.WithDescription("Count of beholder events emitted by the engine without a resolved organization ID"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register org id missing counter: %w", err)
	}

	em.limitReadFallbackTotal, err = meter.Int64Counter(
		"platform_engine_limit_read_fallback_total",
		metric.WithDescription("Limit reads that failed and fell back to the static default, by limitKey"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register limit read fallback counter: %w", err)
	}

	em.limitCheckUnenforcedTotal, err = meter.Int64Counter(
		"platform_engine_limit_check_unenforced_total",
		metric.WithDescription("Limit checks that could not be evaluated, so the limit went unenforced (failed open), by limitKey"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register limit check unenforced counter: %w", err)
	}

	em.triggerCoordinatorWorkflowsGauge, err = meter.Int64ObservableGauge(
		"platform_trigger_coordinator_workflows",
		metric.WithDescription("Number of workflows currently registered with the trigger coordinator"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger coordinator workflows gauge: %w", err)
	}

	em.triggerCoordinatorReadersGauge, err = meter.Int64ObservableGauge(
		"platform_trigger_coordinator_readers",
		metric.WithDescription("Number of trigger reader goroutines running across all coordinated workflows"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger coordinator readers gauge: %w", err)
	}

	em.triggerCoordinatorUnregisterFailures, err = meter.Int64Counter(
		"platform_trigger_coordinator_unregister_failures_total",
		metric.WithDescription("Trigger unregistration failures in the coordinator, by workflowID"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger coordinator unregister failures counter: %w", err)
	}

	em.activeExecutionsGauge, err = meter.Int64Gauge(
		"platform_engine_active_executions",
		metric.WithDescription("In-flight workflow executions, by workflowID"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register active executions gauge: %w", err)
	}

	em.triggerConsensusModeUnavailableGauge, err = meter.Int64Gauge(
		"platform_engine_trigger_consensus_mode_unavailable",
		metric.WithDescription("1 while a workflow's consensus trigger window is open or scheduled and the node has no consensus queue plugin, by workflowID"),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to register trigger consensus mode unavailable gauge: %w", err)
	}

	return em, nil
}

// Note: due to the OTEL specification, all histogram buckets
// Must be defined when the beholder client is created
func MetricViews() []sdkmetric.View {
	return []sdkmetric.View{
		sdkmetric.NewView(
			sdkmetric.Instrument{Name: "platform_engine_central_trigger_queue_event_age_seconds"},
			sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{
				Boundaries: []float64{0.01, 0.1, 0.5, 1, 2, 5, 10, 30, 60, 300, 600},
			}},
		),
		sdkmetric.NewView(
			sdkmetric.Instrument{Name: "platform_engine_workflow_completed_time_seconds"},
			sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{
				Boundaries: []float64{0.25, 0.5, 1, 2, 5, 10, 20, 60, 120, 300, 600},
			}},
		),
		sdkmetric.NewView(
			sdkmetric.Instrument{Name: "platform_engine_workflow_error_time_seconds"},
			sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{
				Boundaries: []float64{0, 30, 60, 120, 600},
			}},
		),
		sdkmetric.NewView(
			sdkmetric.Instrument{Name: "platform_engine_workflow_step_time_seconds"},
			sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{
				Boundaries: []float64{0, 20, 60, 120, 240},
			}},
		),
		sdkmetric.NewView(
			sdkmetric.Instrument{Name: "platform_engine_capability_execution_time_seconds"},
			sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{
				Boundaries: []float64{0.25, 0.5, 1, 5, 10, 30, 45, 60, 90, 120, 600},
			}},
		),
		sdkmetric.NewView(
			sdkmetric.Instrument{Name: "platform_engine_trigger_event_queue_wait_seconds"},
			sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{
				Boundaries: []float64{0.001, 0.01, 0.1, 1, 10, 60, 600},
			}},
		),
		sdkmetric.NewView(
			sdkmetric.Instrument{Name: "platform_engine_trigger_queue_to_execution_start_seconds"},
			sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{
				Boundaries: []float64{0.5, 1, 2, 5, 10, 60, 600},
			}},
		),
		sdkmetric.NewView(
			sdkmetric.Instrument{Name: "platform_engine_trigger_event_dispatch_seconds"},
			sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{
				Boundaries: []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 30, 60},
			}},
		),
		sdkmetric.NewView(
			sdkmetric.Instrument{Name: "platform_engine_trigger_payload_bytes"},
			sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{
				Boundaries: []float64{256, 512, 1024, 4096, 16384, 131072, 1048576},
			}},
		),
		sdkmetric.NewView(
			sdkmetric.Instrument{Name: "platform_engine_execution_semaphore_wait_seconds"},
			sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{
				Boundaries: []float64{0.001, 0.01, 0.1, 1, 10, 60, 600},
			}},
		),
		sdkmetric.NewView(
			sdkmetric.Instrument{Name: "platform_engine_trigger_drainer_hook_duration_seconds"},
			sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{
				Boundaries: []float64{0, 0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 5, 30},
			}},
		),
	}
}

// WorkflowsMetricLabeler wraps monitoring.MetricsLabeler to provide workflow specific utilities
// for monitoring resources
type WorkflowsMetricLabeler struct {
	metrics.Labeler
	em *EngineMetrics
}

func NewWorkflowsMetricLabeler(labeler metrics.Labeler, em *EngineMetrics) *WorkflowsMetricLabeler {
	return &WorkflowsMetricLabeler{labeler, em}
}

func (c WorkflowsMetricLabeler) With(keyValues ...string) *WorkflowsMetricLabeler {
	return &WorkflowsMetricLabeler{c.Labeler.With(keyValues...), c.em}
}

func (c WorkflowsMetricLabeler) IncrementWorkflowExecutionRateLimitGlobalCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.workflowExecutionRateLimitGlobalCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementWorkflowExecutionRateLimitPerUserCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.workflowExecutionRateLimitPerUserCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementWorkflowLimitGlobalCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.workflowLimitGlobalCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementWorkflowLimitPerOwnerCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.workflowLimitPerOwnerCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementRegisterTriggerFailureCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.registerTriggerFailureCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementTriggerWorkflowStarterErrorCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.triggerWorkflowStarterErrorCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementCapabilityInvocationCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.capabilityInvocationCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) UpdateWorkflowExecutionLatencyGauge(ctx context.Context, val int64) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.workflowExecutionLatencyGauge.Record(ctx, val, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementTotalWorkflowStepErrorsCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.workflowStepErrorCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) UpdateTotalWorkflowsGauge(ctx context.Context, val int64) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.workflowsRunningGauge.Record(ctx, val, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementEngineHeartbeatCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.engineHeartbeatCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) EngineHeartbeatGauge(ctx context.Context, val int64) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.engineHeartbeatGauge.Record(ctx, val, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementCapabilityFailureCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.capabilityFailureCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementCapabilityUserErrorCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.capabilityUserErrorCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementWorkflowRegisteredCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.workflowRegisteredCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementWorkflowUnregisteredCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.workflowUnregisteredCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementWorkflowInitializationCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.workflowInitializationCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

// IncrementWorkflowInitializationFailureCounter records one failed engine
// initialization. reason must be a low-cardinality value identifying the
// failing phase; see the initFailure* constants in the engine package.
func (c WorkflowsMetricLabeler) IncrementWorkflowInitializationFailureCounter(ctx context.Context, reason string) {
	if reason == "" {
		reason = "unknown"
	}
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	otelLabels = append(otelLabels, attribute.String("reason", reason))
	c.em.workflowInitializationFailureCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementTriggerSubscriptionSourceCounter(ctx context.Context, source string) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	otelLabels = append(otelLabels, attribute.String("source", source))
	c.em.triggerSubscriptionSourceCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementWorkflowTriggerEventErrorCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.workflowTriggerEventErrorCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementWorkflowTriggerEventQueueFullCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.workflowTriggerEventQueueFullCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) UpdateWorkflowCompletedDurationHistogram(ctx context.Context, duration float64) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.workflowCompletedDurationSeconds.Record(ctx, duration, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) UpdateWorkflowErrorDurationHistogram(ctx context.Context, duration float64) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.workflowErrorDurationSeconds.Record(ctx, duration, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) UpdateWorkflowTimeoutDurationHistogram(ctx context.Context, duration float64) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.workflowTimeoutDurationSeconds.Record(ctx, duration, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) UpdateWorkflowStepDurationHistogram(ctx context.Context, duration float64) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.workflowStepDurationSeconds.Record(ctx, duration, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) UpdateCapabilityExecutionDurationHistogram(ctx context.Context, duration float64) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.capabilityExecutionDurationSeconds.Record(ctx, duration, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementWorkflowMissingMeteringReport(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.workflowMissingMeteringReport.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) UpdateWorkflowMeteringModeGauge(ctx context.Context, on bool) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()

	var val int64
	if on {
		val = 1
	}

	c.em.workflowMeteringMode.Record(ctx, val, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) RecordGetSecretsDuration(ctx context.Context, duration int64) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.getSecretsDuration.Record(ctx, duration, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementGetSecretsSkewRetryCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.getSecretsSkewRetry.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementWorkflowExecutionFailedCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.workflowExecutionFailedCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementWorkflowExecutionSucceededCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.workflowExecutionSucceededCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

// Execution origins label why an execution ran, on the per-workflow
// started/finished counters only.
const (
	// ExecutionOriginTrigger is an assignment-driven execution: the default for
	// every path that is not a failover replay.
	ExecutionOriginTrigger = "trigger"
	// ExecutionOriginFailoverReplay is a trigger event replayed by the shard
	// failover manager after the primary shard failed.
	ExecutionOriginFailoverReplay = "failover_replay"
)

type executionOriginContextKey struct{}

// ContextWithExecutionOrigin stamps ctx with the execution origin the
// started/finished counters label. The shard failover manager sets it on replay
// contexts; every other execution path keeps the default.
func ContextWithExecutionOrigin(ctx context.Context, origin string) context.Context {
	return context.WithValue(ctx, executionOriginContextKey{}, origin)
}

// ExecutionOriginFromContext returns the origin stamped on ctx, defaulting to
// ExecutionOriginTrigger when unset.
func ExecutionOriginFromContext(ctx context.Context) string {
	if origin, _ := ctx.Value(executionOriginContextKey{}).(string); origin != "" {
		return origin
	}
	return ExecutionOriginTrigger
}

func (c WorkflowsMetricLabeler) IncrementWorkflowExecutionStartedCounter(ctx context.Context, origin string) {
	// origin is an explicit attribute, never a labeler With(): the shared
	// labeler also feeds the per-execution histograms (completed/step/
	// capability time), where an origin label would multiply every series.
	otelLabels := append(beholder.OtelAttributes(c.Labels).AsStringAttributes(), attribute.String("origin", origin))
	c.em.workflowExecutionStartedCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

// IncrementWorkflowExecutionFinishedCounter increments the terminal-outcome counter.
// status should be one of store.StatusCompleted, store.StatusErrored, or store.StatusTimeout.
// origin is an explicit attribute for the same cardinality reason as in
// IncrementWorkflowExecutionStartedCounter: never a labeler With().
func (c WorkflowsMetricLabeler) IncrementWorkflowExecutionFinishedCounter(ctx context.Context, status, origin string) {
	otelLabels := append(beholder.OtelAttributes(c.Labels).AsStringAttributes(),
		attribute.String("status", status), attribute.String("origin", origin))
	c.em.workflowExecutionFinishedCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementExecutionTimestampAssignedCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.executionTimestampAssignedCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementExecutionTimestampFallbackCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.executionTimestampFallbackCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementExecutionIDFullCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.executionIDFullCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementExecutionIDLegacyCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.executionIDLegacyCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementShardExecutionDeniedNotOwnerCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.shardExecutionDeniedNotOwnerCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementShardExecutionDeniedOrchestratorErrorCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.shardExecutionDeniedOrchestratorCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementTriggerEventReceivedCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.triggerEventReceivedCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementTriggerEventAckSuccessCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.triggerEventAckSuccessCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementTriggerEventAckFailureCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.triggerEventAckFailureCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementTriggerEventEnqueuedCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.triggerEventEnqueuedCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

// IncrementTriggerEventShadowedCounter counts one event accepted by the central trigger queue in shadow mode.
// It carries the workflow labels, so per-workflow load on the node-wide queue can be graphed.
func (c WorkflowsMetricLabeler) IncrementTriggerEventShadowedCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.triggerEventShadowedCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

// IncrementTriggerEventShadowFailedCounter counts one event that was not copied to the central trigger queue in
// shadow mode. The event itself still executes. Use the ShadowFailReason* constants.
func (c WorkflowsMetricLabeler) IncrementTriggerEventShadowFailedCounter(ctx context.Context, reason string) {
	lc := c.With(platform.KeyTriggerDropReason, reason)
	otelLabels := beholder.OtelAttributes(lc.Labels).AsStringAttributes()
	lc.em.triggerEventShadowFailedCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

// IncrementTriggerEventShadowSkippedCounter counts one event chosen by consensus that was not started, because shadow
// mode was on for it. The event still executes from its workflow's own queue.
func (c WorkflowsMetricLabeler) IncrementTriggerEventShadowSkippedCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.triggerEventShadowSkippedCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

// IncrementTriggerEventConsensusRoutedCounter counts one event put only on the central trigger queue, because consensus
// mode was on for it. Only the consensus queue plugin starts such an event.
func (c WorkflowsMetricLabeler) IncrementTriggerEventConsensusRoutedCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.triggerEventConsensusRoutedCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

// IncrementTriggerEventStartedLegacyCounter counts one event chosen by consensus and started although neither window
// contained it. The workflow also runs it from its own queue, and the engine ignores the repeat. A rising count means
// events reach the central queue outside any window, which routing should not allow.
func (c WorkflowsMetricLabeler) IncrementTriggerEventStartedLegacyCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.triggerEventStartedLegacyCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

// UpdateTriggerConsensusModeUnavailableGauge records whether the workflow's consensus window is open or scheduled
// while the node cannot start its events through the consensus queue plugin.
func (c WorkflowsMetricLabeler) UpdateTriggerConsensusModeUnavailableGauge(ctx context.Context, unavailable bool) {
	var val int64
	if unavailable {
		val = 1
	}
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.triggerConsensusModeUnavailableGauge.Record(ctx, val, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementTriggerEventEnqueueDroppedCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.triggerEventEnqueueDroppedCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

// IncrementTriggerEventDroppedTotal records one dropped trigger event before Module.Execute.
// dropReason must be a low-cardinality value; use TriggerDropReason* constants.
func (c WorkflowsMetricLabeler) IncrementTriggerEventDroppedTotal(ctx context.Context, dropReason string) {
	if dropReason == "" {
		dropReason = TriggerDropReasonUnknown
	}
	lc := c.With(platform.KeyTriggerDropReason, dropReason)
	otelLabels := beholder.OtelAttributes(lc.Labels).AsStringAttributes()
	lc.em.triggerEventDroppedTotal.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementTriggerEventDequeueDroppedCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.triggerEventDequeueDroppedCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementTriggerEventExpiredCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.triggerEventExpiredCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementTriggerExecutionDeduplicatedCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.triggerExecutionDeduplicatedCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) RecordTriggerEventQueueWaitSeconds(ctx context.Context, waitSeconds float64) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.triggerEventQueueWaitSeconds.Record(ctx, waitSeconds, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) RecordTriggerQueueToExecutionStartSeconds(ctx context.Context, seconds float64, source string) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	otelLabels = append(otelLabels, attribute.String("source", source))
	c.em.triggerQueueToExecutionStartSeconds.Record(ctx, seconds, metric.WithAttributes(otelLabels...))
}

// RecordTriggerEventDispatched records that path handed a trigger event to the engine to run, waitSeconds after it was
// observed. Call it once per event and path.
func (c WorkflowsMetricLabeler) RecordTriggerEventDispatched(ctx context.Context, path string, waitSeconds float64) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	otelLabels = append(otelLabels, attribute.String("path", path))
	c.em.triggerEventDispatchSeconds.Record(ctx, waitSeconds, metric.WithAttributes(otelLabels...))
	c.em.triggerEventDispatchedTotal.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) RecordTriggerPayloadBytes(ctx context.Context, n int64) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.triggerPayloadBytes.Record(ctx, n, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) RecordExecutionSemaphoreWaitSeconds(ctx context.Context, waitSeconds float64) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.executionSemaphoreWaitSeconds.Record(ctx, waitSeconds, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementDonTimeCallsCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.donTimeCallsCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementDonTimeTimeoutsCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.donTimeTimeoutsCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

func (c WorkflowsMetricLabeler) IncrementDonTimeErrorsCounter(ctx context.Context) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.donTimeErrorsCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

// RecordDonTimeRequestDurationSeconds records how long a GetDONTime call waited for its answer.
// result is one of cached (answered from a stored timestamp), response (answered by an OCR round),
// recovered (request timed out but consensus still produced the time) or fallback (local node time used).
func (c WorkflowsMetricLabeler) RecordDonTimeRequestDurationSeconds(ctx context.Context, seconds float64, result string) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	otelLabels = append(otelLabels, attribute.String("result", result))
	c.em.donTimeRequestDurationSeconds.Record(ctx, seconds, metric.WithAttributes(otelLabels...))
}

// IncrementOrgIDMissingCounter increments the org_id_missing counter when the
// engine emits beholder events without a resolved organization ID. The reason
// attribute identifies why the org ID is missing (resolver_nil, resolver_error,
// or empty_response).
func (c WorkflowsMetricLabeler) IncrementOrgIDMissingCounter(ctx context.Context, reason string) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	otelLabels = append(otelLabels, attribute.String("reason", reason))
	c.em.orgIDMissingCounter.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

// IncrementLimitReadFallbackCounter records one limit read that failed and fell back
// to a default instead of dropping the execution/event. limitKey should be the
// canonical settings.Setting.Key for the limit that failed.
func (c WorkflowsMetricLabeler) IncrementLimitReadFallbackCounter(ctx context.Context, limitKey string) {
	lc := c.With(platform.KeyLimitKey, limitKey)
	otelLabels := beholder.OtelAttributes(lc.Labels).AsStringAttributes()
	lc.em.limitReadFallbackTotal.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

// IncrementLimitCheckUnenforcedCounter records one limit Check that could not be
// evaluated (a settings read failure rather than the bound being exceeded), so the
// limit was skipped and the operation allowed through. Distinct from
// IncrementLimitReadFallbackCounter: there is no default to substitute here, the limit
// simply went unenforced, so a non-zero rate means a limit is not being applied.
// limitKey should be the canonical settings.Setting.Key for the limit that failed.
func (c WorkflowsMetricLabeler) IncrementLimitCheckUnenforcedCounter(ctx context.Context, limitKey string) {
	lc := c.With(platform.KeyLimitKey, limitKey)
	otelLabels := beholder.OtelAttributes(lc.Labels).AsStringAttributes()
	lc.em.limitCheckUnenforcedTotal.Add(ctx, 1, metric.WithAttributes(otelLabels...))
}

// RegisterTriggerCoordinatorGauges reports workflows() and readers() as the trigger coordinator's
// workflows and readers gauges, with c's labels, each time metrics are collected. Observing at
// collection time, rather than recording on every change, means concurrent changes can never leave
// a stale value behind. The caller must unregister the returned registration when it stops.
func (c WorkflowsMetricLabeler) RegisterTriggerCoordinatorGauges(workflows, readers func() int64) (metric.Registration, error) {
	attrs := metric.WithAttributes(beholder.OtelAttributes(c.Labels).AsStringAttributes()...)
	return c.em.meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		o.ObserveInt64(c.em.triggerCoordinatorWorkflowsGauge, workflows(), attrs)
		o.ObserveInt64(c.em.triggerCoordinatorReadersGauge, readers(), attrs)
		return nil
	}, c.em.triggerCoordinatorWorkflowsGauge, c.em.triggerCoordinatorReadersGauge)
}

// IncrementTriggerCoordinatorUnregisterFailuresCounter records trigger
// unregistration failures in the coordinator. count is the number of triggers
// that failed to unregister in one call.
func (c WorkflowsMetricLabeler) IncrementTriggerCoordinatorUnregisterFailuresCounter(ctx context.Context, count int64) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.triggerCoordinatorUnregisterFailures.Add(ctx, count, metric.WithAttributes(otelLabels...))
}

// UpdateActiveExecutionsGauge records the current number of in-flight workflow
// executions. Labeled by workflowID via the labeler.
func (c WorkflowsMetricLabeler) UpdateActiveExecutionsGauge(ctx context.Context, val int64) {
	otelLabels := beholder.OtelAttributes(c.Labels).AsStringAttributes()
	c.em.activeExecutionsGauge.Record(ctx, val, metric.WithAttributes(otelLabels...))
}
