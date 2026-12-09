//go:build wasip1

package main

import (
	"fmt"
	"log/slog"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gopkg.in/yaml.v3"

	"github.com/smartcontractkit/cre-sdk-go/capabilities/scheduler/cron"
	"github.com/smartcontractkit/cre-sdk-go/capabilities/scheduler/workflow"
	"github.com/smartcontractkit/cre-sdk-go/cre"
	"github.com/smartcontractkit/cre-sdk-go/cre/wasm"

	"github.com/smartcontractkit/chainlink/system-tests/tests/smoke/cre/scheduler/config"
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
			workflow.OnSchedule(&workflow.Config{Target: "tick"}),
			onSchedule,
		),
	}, nil
}

// onCron schedules the tick handler every 30 s. It uses runtime.Now(), never
// time.Now(), so every node sends the same start_time.
func onCron(wfCfg config.Config, runtime cre.Runtime, _ *cron.Payload) (any, error) {
	logger := runtime.Logger()

	resp, err := (&workflow.Scheduler{}).Schedule(runtime, &workflow.ScheduleRequest{
		Target:    "tick",
		StartTime: timestamppb.New(runtime.Now().Add(30 * time.Second)),
		Interval:  durationpb.New(30 * time.Second),
		Payload:   []byte(wfCfg.Mode),
	}).Await()
	if err != nil {
		return nil, fmt.Errorf("schedule failed: %w", err)
	}
	logger.Info("scheduled", "scheduleID", resp.ScheduleId)
	return resp.ScheduleId, nil
}

// onSchedule runs on each firing. At StopAfter it stops the schedule with
// Complete or Cancel per the mode.
func onSchedule(wfCfg config.Config, runtime cre.Runtime, payload *workflow.Payload) (any, error) {
	logger := runtime.Logger()
	logger.Info("scheduled run",
		"scheduleID", payload.ScheduleId,
		"fire", payload.FireNumber,
		"parent", payload.ParentExecutionId)

	if payload.FireNumber != wfCfg.StopAfter {
		return nil, nil
	}

	client := &workflow.Scheduler{}
	switch wfCfg.Mode {
	case "complete":
		resp, err := client.Complete(runtime, &workflow.CompleteRequest{ScheduleId: payload.ScheduleId}).Await()
		if err != nil {
			return nil, fmt.Errorf("complete failed: %w", err)
		}
		logger.Info("stopped", "scheduleID", payload.ScheduleId, "via", "complete", "found", resp.Found)
	case "cancel":
		resp, err := client.Cancel(runtime, &workflow.CancelRequest{ScheduleId: payload.ScheduleId}).Await()
		if err != nil {
			return nil, fmt.Errorf("cancel failed: %w", err)
		}
		logger.Info("stopped", "scheduleID", payload.ScheduleId, "via", "cancel", "found", resp.Found)
	default:
		return nil, fmt.Errorf("unknown mode %q", wfCfg.Mode)
	}
	return nil, nil
}
