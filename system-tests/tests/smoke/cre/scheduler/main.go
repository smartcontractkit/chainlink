//go:build wasip1

package main

import (
	"fmt"
	"log/slog"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"gopkg.in/yaml.v3"

	"github.com/smartcontractkit/cre-sdk-go/capabilities/scheduler/cron"
	"github.com/smartcontractkit/cre-sdk-go/capabilities/scheduler/workflowscheduled"
	"github.com/smartcontractkit/cre-sdk-go/capabilities/scheduler/workflowscheduler"
	"github.com/smartcontractkit/cre-sdk-go/cre"
	"github.com/smartcontractkit/cre-sdk-go/cre/wasm"

	"github.com/smartcontractkit/chainlink/system-tests/tests/smoke/cre/scheduler/config"
)

const (
	callback = "tick"
	// unregisteredCallback has no handler, so scheduling it is rejected.
	unregisteredCallback = "nope"
)

func main() {
	wasm.NewRunner(func(b []byte) (config.Config, error) {
		wfCfg := config.Config{}
		if err := yaml.Unmarshal(b, &wfCfg); err != nil {
			return config.Config{}, fmt.Errorf("error unmarshalling config: %w", err)
		}
		return wfCfg, nil
	}).Run(RunSchedulerWorkflow)
}

func RunSchedulerWorkflow(wfCfg config.Config, _ *slog.Logger, _ cre.SecretsProvider) (cre.Workflow[config.Config], error) {
	return cre.Workflow[config.Config]{
		cre.Handler(
			cron.Trigger(&cron.Config{Schedule: wfCfg.CronSchedule}),
			onCron,
		),
		cre.Handler(
			workflowscheduled.Trigger(&workflowscheduled.TriggerConfig{Callback: callback}),
			onScheduled,
		),
	}, nil
}

func scheduleRequest(cb string, mode string) *workflowscheduler.ScheduleRequest {
	return &workflowscheduler.ScheduleRequest{
		Callback: &workflowscheduler.Callback{Callback: cb},
		Trigger: &workflowscheduler.ScheduleRequest_Cron{Cron: &workflowscheduler.CronTriggerConfig{
			Interval:           durationpb.New(time.Minute),
			TerminateOnSuccess: true,
		}},
		Params: []byte(mode),
	}
}

// onCron schedules the tick callback every minute. It sets no start time, so
// the capability starts the schedule at this execution's DON time, the same on
// every node. It then schedules a callback with no handler and logs the
// rejection.
func onCron(wfCfg config.Config, runtime cre.Runtime, _ *cron.Payload) (any, error) {
	logger := runtime.Logger()
	client := &workflowscheduler.Scheduler{}

	resp, err := client.Schedule(runtime, scheduleRequest(callback, wfCfg.Mode)).Await()
	if err != nil {
		return nil, fmt.Errorf("schedule failed: %w", err)
	}
	logger.Info("scheduled", "scheduleID", resp.ScheduleId)

	_, err = client.Schedule(runtime, scheduleRequest(unregisteredCallback, wfCfg.Mode)).Await()
	logger.Info("rejected", "callback", unregisteredCallback, "kind", rejectionKind(err), "err", errString(err))
	return resp.ScheduleId, nil
}

// onScheduled runs on each firing. At StopAfter it stops the schedule with
// MarkSuccess or Cancel per the mode, then repeats the call to check it is
// rejected.
func onScheduled(wfCfg config.Config, runtime cre.Runtime, payload *workflowscheduled.ScheduledExecutionContext) (any, error) {
	logger := runtime.Logger()
	logger.Info("scheduled run",
		"scheduleID", payload.ScheduleId,
		"fire", payload.FireNumber,
		"status", payload.Status.String(),
		"triggerType", payload.TriggerType.String(),
		"parent", payload.ParentExecutionId,
		"params", string(payload.Params))

	if payload.FireNumber != wfCfg.StopAfter {
		return nil, nil
	}

	stop, err := stopFunc(wfCfg.Mode)
	if err != nil {
		return nil, err
	}
	if err := stop(runtime, payload.ScheduleId); err != nil {
		return nil, fmt.Errorf("%s failed: %w", wfCfg.Mode, err)
	}
	logger.Info("stopped", "scheduleID", payload.ScheduleId, "via", wfCfg.Mode)

	err = stop(runtime, payload.ScheduleId)
	logger.Info("second stop", "scheduleID", payload.ScheduleId, "via", wfCfg.Mode, "kind", rejectionKind(err), "err", errString(err))
	return nil, nil
}

func stopFunc(mode string) (func(cre.Runtime, string) error, error) {
	client := &workflowscheduler.Scheduler{}
	switch mode {
	case "mark_success":
		return func(runtime cre.Runtime, id string) error {
			_, err := client.MarkSuccess(runtime, &workflowscheduler.MarkSuccessRequest{ScheduleId: id}).Await()
			return err
		}, nil
	case "cancel":
		return func(runtime cre.Runtime, id string) error {
			_, err := client.Cancel(runtime, &workflowscheduler.CancelRequest{ScheduleId: id}).Await()
			return err
		}, nil
	default:
		return nil, fmt.Errorf("unknown mode %q", mode)
	}
}

// rejectionKind is the scheduler rejection kind of err, NONE when err is nil
// and UNKNOWN when err is not a scheduler rejection.
func rejectionKind(err error) string {
	if err == nil {
		return "NONE"
	}
	rejection, ok := workflowscheduler.AsRejection(err)
	if !ok {
		return workflowscheduler.KindUnknown.String()
	}
	return rejection.Kind().String()
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
