//go:build wasip1

// Package main is a KYC example for the workflow scheduler. Each HTTP request
// submits one applicant. onSubmit schedules checkKyc to poll a KYC provider
// for that applicant until they are approved or rejected, or until the
// deadline passes. One deployed workflow serves any number of applicants.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	nethttp "net/http"
	"regexp"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gopkg.in/yaml.v3"

	"github.com/smartcontractkit/cre-sdk-go/capabilities/networking/http"
	"github.com/smartcontractkit/cre-sdk-go/capabilities/scheduler/workflowscheduled"
	"github.com/smartcontractkit/cre-sdk-go/capabilities/scheduler/workflowscheduler"
	"github.com/smartcontractkit/cre-sdk-go/cre"
	"github.com/smartcontractkit/cre-sdk-go/cre/wasm"
)

const callback = "checkKyc"

// applicantIDPattern keeps applicant IDs safe to put in a URL path.
var applicantIDPattern = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)

type Config struct {
	// AuthorizedKey is the EVM address allowed to submit applicants over the
	// HTTP trigger.
	AuthorizedKey string `yaml:"authorizedKey"`
	// ProviderURL is the base URL of the KYC provider.
	ProviderURL string `yaml:"providerURL"`
	// PollEvery is how often checkKyc runs.
	PollEvery time.Duration `yaml:"pollEvery"`
	// Deadline is how long after submission the schedule gives up.
	Deadline time.Duration `yaml:"deadline"`
}

// Submission is the HTTP trigger's input.
type Submission struct {
	ApplicantID string `json:"applicantID"`
}

func main() {
	wasm.NewRunner(func(b []byte) (Config, error) {
		cfg := Config{}
		if err := yaml.Unmarshal(b, &cfg); err != nil {
			return Config{}, fmt.Errorf("error unmarshalling config: %w", err)
		}
		return cfg, nil
	}).Run(RunKYCWorkflow)
}

func RunKYCWorkflow(cfg Config, _ *slog.Logger, _ cre.SecretsProvider) (cre.Workflow[Config], error) {
	return cre.Workflow[Config]{
		cre.Handler(
			http.Trigger(&http.Config{AuthorizedKeys: []*http.AuthorizedKey{{
				Type:      http.KeyType_KEY_TYPE_ECDSA_EVM,
				PublicKey: cfg.AuthorizedKey,
			}}}),
			onSubmit,
		),
		cre.Handler(workflowscheduled.Trigger(&workflowscheduled.TriggerConfig{Callback: callback}), checkKyc),
	}, nil
}

// onSubmit schedules checkKyc for one applicant every PollEvery until
// Deadline. The applicant ID is the idempotency key, so submitting the same
// applicant again returns the same schedule instead of starting a second one.
func onSubmit(cfg Config, runtime cre.Runtime, trigger *http.Payload) (any, error) {
	var sub Submission
	if err := json.Unmarshal(trigger.Input, &sub); err != nil {
		return nil, fmt.Errorf("invalid submission: %w", err)
	}
	if !applicantIDPattern.MatchString(sub.ApplicantID) {
		return nil, errors.New("applicantID must be 1 to 32 lowercase letters, digits or dashes")
	}

	resp, err := (&workflowscheduler.Scheduler{}).Schedule(runtime, &workflowscheduler.ScheduleRequest{
		Callback: &workflowscheduler.Callback{Callback: callback},
		Trigger: &workflowscheduler.ScheduleRequest_Cron{Cron: &workflowscheduler.CronTriggerConfig{
			Interval:           durationpb.New(cfg.PollEvery),
			EndDatetime:        timestamppb.New(runtime.Now().Add(cfg.Deadline)),
			TerminateOnSuccess: true,
		}},
		Params:         []byte(sub.ApplicantID),
		IdempotencyKey: sub.ApplicantID,
	}).Await()
	if err != nil {
		return nil, fmt.Errorf("schedule failed: %w", err)
	}
	runtime.Logger().Info("kyc submitted", "applicant", sub.ApplicantID, "scheduleID", resp.ScheduleId)
	if _, err := call(cfg, runtime, nethttp.MethodPost, fmt.Sprintf("/kyc/%s/events/submitted?schedule=%s&at=%d", sub.ApplicantID, resp.ScheduleId, runtime.Now().UnixNano())); err != nil {
		return nil, err
	}
	return resp.ScheduleId, nil
}

// checkKyc runs on each firing. It asks the provider for the applicant's
// status, then marks the schedule successful on approved and cancels it on
// rejected. The last firing after the deadline carries CONDITION_NEVER_MET
// and runs the expiry path.
func checkKyc(cfg Config, runtime cre.Runtime, ev *workflowscheduled.ScheduledExecutionContext) (any, error) {
	id := string(ev.Params)
	logger := runtime.Logger()

	if ev.Status == workflowscheduled.ScheduledFireStatus_SCHEDULED_FIRE_STATUS_CONDITION_NEVER_MET {
		logger.Info("kyc expired", "applicant", id, "fire", ev.FireNumber)
		_, err := call(cfg, runtime, nethttp.MethodPost, fmt.Sprintf("/kyc/%s/events/expired?fire=%d", id, ev.FireNumber))
		return nil, err
	}

	status, err := call(cfg, runtime, nethttp.MethodGet, fmt.Sprintf("/kyc/%s?fire=%d", id, ev.FireNumber))
	if err != nil {
		return nil, err
	}

	scheduler := &workflowscheduler.Scheduler{}
	switch status {
	case "approved":
		if _, err := scheduler.MarkSuccess(runtime, &workflowscheduler.MarkSuccessRequest{ScheduleId: ev.ScheduleId}).Await(); err != nil {
			return nil, fmt.Errorf("mark success failed: %w", err)
		}
		logger.Info("kyc approved", "applicant", id, "fire", ev.FireNumber)
	case "rejected":
		if _, err := scheduler.Cancel(runtime, &workflowscheduler.CancelRequest{ScheduleId: ev.ScheduleId}).Await(); err != nil {
			return nil, fmt.Errorf("cancel failed: %w", err)
		}
		logger.Info("kyc rejected", "applicant", id, "fire", ev.FireNumber)
	default:
		logger.Info("kyc pending", "applicant", id, "fire", ev.FireNumber)
	}
	return status, nil
}

// call sends one request to the provider from every node and agrees on the
// response body.
func call(cfg Config, runtime cre.Runtime, method, path string) (string, error) {
	return http.SendRequest(cfg, runtime, &http.Client{}, func(cfg Config, _ *slog.Logger, sr *http.SendRequester) (string, error) {
		resp, err := sr.SendRequest(&http.Request{Url: cfg.ProviderURL + path, Method: method}).Await()
		if err != nil {
			return "", fmt.Errorf("%s %s failed: %w", method, path, err)
		}
		if resp.StatusCode != nethttp.StatusOK {
			return "", fmt.Errorf("%s %s returned %d", method, path, resp.StatusCode)
		}
		return string(resp.Body), nil
	}, cre.ConsensusIdenticalAggregation[string]()).Await()
}
