package monitoring

// Path values for the path attribute of platform_engine_trigger_event_dispatch_seconds and
// platform_engine_trigger_event_dispatched_total. A path is how a trigger event reached the point where it is handed
// to a workflow engine to run.
const (
	// TriggerDispatchPathLegacyEngine is the legacy engine's own trigger queue.
	TriggerDispatchPathLegacyEngine = "legacy_engine"
	// TriggerDispatchPathCoordinator is the trigger coordinator's per-workflow queue.
	TriggerDispatchPathCoordinator = "coordinator"
	// TriggerDispatchPathConsensus is the consensus queue: the plugin chose the event and called StartExecution. In
	// shadow mode the event is counted here even though it is not started.
	TriggerDispatchPathConsensus = "consensus"
)
