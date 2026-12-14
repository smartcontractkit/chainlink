package metering

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/shopspring/decimal"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	protoEvents "github.com/smartcontractkit/chainlink-protos/workflows/go/events"
	"github.com/smartcontractkit/chainlink/v2/core/platform"
	wfEvents "github.com/smartcontractkit/chainlink/v2/core/services/workflows/events"
	"github.com/smartcontractkit/chainlink/v2/core/services/workflows/monitoring"
)

const (
	// the default decimal precision is a fixed number defined in the billing service. if this gets changed
	// in the billing service project, the value here needs to change.
	defaultDecimalPrecision = 10 // one thousandth of a dollar

	EngineVersionV1 = "v1"
	EngineVersionV2 = "v2"
)

var (
	ErrMissingLabels    = errors.New("missing required labels: owner, workflowID, workflowExecutionID")
	ErrNoReserve        = errors.New("must call Reserve first")
	ErrStepDeductExists = errors.New("step deduct already exists")
	ErrNoDeduct         = errors.New("must call Deduct first")
	ErrStepSpendExists  = errors.New("step spend already exists")
	ErrReportNotFound   = errors.New("report not found")
	ErrReportExists     = errors.New("report already exists")
	// ErrNoRateCard is the metering mode reason recorded on every report: no rate
	// card is available, so credit conversion and local balance accounting never run.
	ErrNoRateCard = errors.New("empty rate card")
)

type SpendTuple struct {
	Unit  string
	Value decimal.Decimal
}

type ProtoDetail struct {
	Schema string
	Domain string
	Entity string
}

type ReportStep struct {
	// The ID of the capability being used in this step
	CapabilityID string
	// CapdonN is the total number of nodes in a capability DON.
	CapdonN uint32
	// The maximum amount of universal credits that should be used in this step
	Deduction decimal.Decimal
	// The actual resource spend that each node used for this step
	Spends           map[string][]ReportStepDetail
	AggregatedSpends map[string]AggregatedStepDetail
}

type ReportStepDetail struct {
	Peer2PeerID          string
	SpendValue           string
	SpendValueInGasUnits string
	CRESpendValue        decimal.Decimal
}

type AggregatedStepDetail struct {
	SpendUnit     string
	SpendValue    decimal.Decimal
	CRESpendValue decimal.Decimal
}

type Report struct {
	// descriptive properties
	labels        map[string]string
	engineVersion string

	// dependencies
	lggr         logger.SugaredLogger
	metrics      *monitoring.WorkflowsMetricLabeler
	eventEmitter *wfEvents.Emitter

	// internal state
	mu       sync.RWMutex
	reserved bool

	// meteringMode turns off double spend checks.
	// In meteringMode, no accounting wrt universal credits is required;
	// only gathering resource types and spends from capabilities.
	// note: meteringMode == true allows negative balances.
	meteringMode    bool
	meteringModeErr error
	steps           map[string]ReportStep

	// workflowRegistryAddress is the address of the workflow registry contract used for billing.
	// This value is used for ALL workflows regardless of source (contract, GRPC, or file).
	// TODO: CRE-1716, CRE-1717 - This is a temporary approach until we finalize multi-env billing plans.
	workflowRegistryAddress string
	// workflowRegistryChainSelector is the chain selector for the workflow registry used for billing.
	// This value is used for ALL workflows regardless of source (contract, GRPC, or file).
	// TODO: CRE-1716, CRE-1717 - This is a temporary approach until we finalize multi-env billing plans.
	workflowRegistryChainSelector uint64
}

// Option configures metering report construction.
type Option func(*options)

type options struct {
	eventEmitter *wfEvents.Emitter
}

// WithEventEmitter sets the metering report emitter. Nil keeps the default.
func WithEventEmitter(e *wfEvents.Emitter) Option {
	return func(o *options) {
		if e != nil {
			o.eventEmitter = e
		}
	}
}

func newOptions() *options {
	return &options{
		eventEmitter: wfEvents.DefaultEmitter(),
	}
}

func NewReport(
	ctx context.Context,
	labels map[string]string,
	lggr logger.Logger,
	metrics *monitoring.WorkflowsMetricLabeler,
	workflowRegistryAddress, workflowRegistryChainSelector, engineVersion string,
	opts ...Option,
) (*Report, error) {
	requiredLabels := []string{platform.KeyWorkflowOwner, platform.KeyWorkflowID, platform.KeyWorkflowExecutionID}
	for _, label := range requiredLabels {
		_, ok := labels[label]
		if !ok {
			return nil, ErrMissingLabels
		}
	}

	o := newOptions()
	for _, opt := range opts {
		opt(o)
	}

	report := &Report{
		labels:                  labels,
		lggr:                    logger.Sugared(lggr).Named("Metering").With(platform.KeyWorkflowExecutionID, labels[platform.KeyWorkflowExecutionID]),
		metrics:                 metrics,
		eventEmitter:            o.eventEmitter,
		workflowRegistryAddress: workflowRegistryAddress,
		engineVersion:           engineVersion,

		reserved: false,
		steps:    make(map[string]ReportStep),
	}

	chainSelector, err := strconv.ParseUint(workflowRegistryChainSelector, 10, 64)
	if err != nil {
		report.switchToMeteringMode(fmt.Errorf("failed to parse registry chain selector: %w", err))
	}

	report.workflowRegistryChainSelector = chainSelector

	// No rate card is available, so reports always run in metering mode: credit
	// conversion and local balance accounting never run, only spend recording.
	report.switchToMeteringMode(ErrNoRateCard)

	return report, nil
}

// Reserve marks the execution as started for metering. Billing is settled
// asynchronously from the emitted metering reports; there is no execution-time
// billing call.
func (r *Report) Reserve() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.reserved = true
}

// Deduct records a step for a capability invocation. Spend limits are not derived at
// execution time, so the returned slice is always empty. We expect to only set this
// value once - an error is returned if a step would be overwritten.
func (r *Report) Deduct(ref, capabilityID string) ([]capabilities.SpendLimit, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.reserved {
		return nil, ErrNoReserve
	}

	if _, ok := r.steps[ref]; ok {
		return nil, ErrStepDeductExists
	}

	r.steps[ref] = ReportStep{
		CapabilityID:     capabilityID,
		Deduction:        decimal.Zero,
		AggregatedSpends: make(map[string]AggregatedStepDetail),
	}

	return []capabilities.SpendLimit{}, nil
}

// Settle adds the actual spends that each node used for a given capability invocation
// to the metering report. The Deduct method must be called before Settle.
// We expect to only set this value once - an error is returned if a step would be overwritten.
func (r *Report) Settle(ref string, metadata capabilities.ResponseMetadata) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if !r.reserved {
		return ErrNoReserve
	}

	step, ok := r.steps[ref]
	if !ok {
		return ErrNoDeduct
	}

	if step.Spends != nil {
		return ErrStepSpendExists
	}

	resourceSpends := make(map[string][]ReportStepDetail)

	// Group by resource dimension
	for _, nodeDetail := range metadata.Metering {
		resourceSpends[nodeDetail.SpendUnit] = append(resourceSpends[nodeDetail.SpendUnit], ReportStepDetail{
			Peer2PeerID:          nodeDetail.Peer2PeerID,
			SpendValue:           nodeDetail.SpendValue,
			SpendValueInGasUnits: nodeDetail.SpendValueInGasUnits,
			CRESpendValue:        decimal.Zero,
		})
	}

	// Aggregate node responses to a single number
	for unit, spendDetails := range resourceSpends {
		aggregated := AggregatedStepDetail{
			SpendUnit:  unit,
			SpendValue: decimal.Zero,
		}

		deciVals := []decimal.Decimal{}
		for _, detail := range spendDetails {
			value, err := r.parseSpendValue(unit, detail)
			if err != nil {
				// throw out invalid values; they will still be included in metering report.
				continue
			}

			deciVals = append(deciVals, value)

			if isGasSpendType(unit) && len(deciVals) > 1 {
				r.switchToMeteringMode(fmt.Errorf("multiple executions for single execution unit [%s]: %w", unit, err))
			}
		}

		// TODO: explicitly ignore RPC_EVM spend types for now - the capability is returning
		// a spend type that isn't gas or compute
		// This should be removed when we have proper support for non-gas/compute spend types
		if unit == "RPC_EVM" {
			continue
		}

		aggregated.SpendValue = medianSpend(deciVals)
		value := aggregated.SpendValue

		// if N is not set, assume 1
		if metadata.CapDON_N == 0 {
			metadata.CapDON_N = 1
		}

		// TODO: indicate in the registry config that a capability is single execution or not
		// https://smartcontract-it.atlassian.net/browse/CRE-1037
		if !isGasSpendType(unit) {
			value = value.Mul(decimal.NewFromUint64(uint64(metadata.CapDON_N)))
		}

		step.AggregatedSpends[unit] = aggregated
	}

	step.Spends = resourceSpends
	step.CapdonN = metadata.CapDON_N
	r.steps[ref] = step

	return nil
}

func labelToInt32(label string) int32 {
	if value, err := strconv.ParseInt(label, 10, 32); err == nil {
		return int32(value)
	}

	return -1
}

func (r *Report) FormatReport() *protoEvents.MeteringReport {
	r.mu.RLock()
	defer r.mu.RUnlock()

	protoReport := &protoEvents.MeteringReport{
		Steps: map[string]*protoEvents.MeteringReportStep{},
		Metadata: &protoEvents.WorkflowMetadata{
			WorkflowOwner:           r.labels[platform.KeyWorkflowOwner],
			WorkflowName:            r.labels[platform.KeyWorkflowName],
			Version:                 r.labels[platform.KeyWorkflowVersion],
			WorkflowID:              r.labels[platform.KeyWorkflowID],
			WorkflowExecutionID:     r.labels[platform.KeyWorkflowExecutionID],
			DonID:                   labelToInt32(r.labels[platform.KeyDonID]),
			DonF:                    labelToInt32(r.labels[platform.KeyDonF]),
			DonN:                    labelToInt32(r.labels[platform.KeyDonN]),
			P2PID:                   r.labels[platform.KeyP2PID],
			WorkflowRegistryAddress: r.workflowRegistryAddress,
			WorkflowRegistryVersion: "", // TODO: r.workflowRegistryVersion,
			WorkflowRegistryChain:   strconv.FormatUint(r.workflowRegistryChainSelector, 10),
			EngineVersion:           r.engineVersion,
			DonVersion:              "", // TODO: r.donVersion,
			Trigger: &protoEvents.TriggerDetail{
				TriggerID: r.labels[platform.KeyTriggerID],
			},
			OrgID: r.labels[platform.KeyOrganizationID],
		},
		MeteringMode: r.meteringMode,
	}

	if r.meteringModeErr != nil {
		protoReport.Message = r.meteringModeErr.Error()
	}

	for ref, step := range r.steps {
		stepDetails := &protoEvents.MeteringReportStep{}
		nodeDetails := []*protoEvents.MeteringReportNodeDetail{}

		// since map key order is non-deterministic, order the keys to help make tests deterministic
		orderedUnits := make([]string, 0, len(step.Spends))
		for unit := range step.Spends {
			orderedUnits = append(orderedUnits, unit)
		}

		sort.Slice(orderedUnits, func(i, j int) bool {
			return orderedUnits[i] > orderedUnits[j]
		})

		for _, unit := range orderedUnits {
			details := step.Spends[unit]

			for _, detail := range details {
				// For gas spend types with a native fixed-point value available, collapse
				// SpendValueInGasUnits into SpendValue for billing consumers.
				spendValue := detail.SpendValue
				if isGasSpendType(unit) && detail.SpendValueInGasUnits != "" {
					if _, err := parseNativeGasUnits(detail.SpendValueInGasUnits); err == nil {
						spendValue = detail.SpendValueInGasUnits
					}
				}
				nodeDetails = append(nodeDetails, &protoEvents.MeteringReportNodeDetail{
					Peer_2PeerId:         detail.Peer2PeerID,
					SpendUnit:            unit,
					SpendValue:           spendValue,
					SpendValueCre:        detail.CRESpendValue.StringFixed(defaultDecimalPrecision),
					SpendValueInGasUnits: detail.SpendValueInGasUnits,
				})
			}

			if aggregated, ok := step.AggregatedSpends[unit]; ok {
				// TODO: remove the inaccurate aggregated fields in favor of the repeated field
				stepDetails.AggSpendUnit = aggregated.SpendUnit
				stepDetails.AggSpendValue = aggregated.SpendValue.StringFixed(defaultDecimalPrecision)
				stepDetails.AggSpendValueCre = aggregated.CRESpendValue.StringFixed(defaultDecimalPrecision)

				stepDetails.AggSpend = append(stepDetails.AggSpend, &protoEvents.AggregatedSpendDetail{
					SpendUnit:     aggregated.SpendUnit,
					SpendValue:    aggregated.SpendValue.StringFixed(defaultDecimalPrecision),
					SpendValueCre: aggregated.CRESpendValue.StringFixed(defaultDecimalPrecision),
				})
			}
		}

		stepDetails.Nodes = nodeDetails
		stepDetails.CapdonN = step.CapdonN
		protoReport.Steps[ref] = stepDetails
	}

	return protoReport
}

func (r *Report) isMeteringMode() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.meteringMode
}

func (r *Report) EmitReceipt(ctx context.Context) error {
	if !r.reserved {
		return ErrNoReserve
	}

	r.metrics.UpdateWorkflowMeteringModeGauge(ctx, r.isMeteringMode())

	rpt := r.FormatReport()

	var stepRefs []string
	for ref := range rpt.Steps {
		stepRefs = append(stepRefs, ref)
	}

	r.lggr.Debug("Emitting metering report")
	r.lggr.Tracew("Metering report", "report", rpt, "stepRefs", strings.Join(stepRefs, ","))

	return r.eventEmitter.EmitMeteringReport(ctx, r.labels, rpt)
}

// parseNativeGasUnits validates and parses a SpendValueInGasUnits string, which by
// contract is a base-10, non-negative integer in the chain's smallest native unit
// (wei, lamports, octas, ...). decimal.NewFromString alone is too permissive: it
// accepts fractional decimals ("0.001158"), scientific notation ("1e18"),
// and negatives ("-5")
func parseNativeGasUnits(s string) (decimal.Decimal, error) {
	if strings.ContainsAny(s, "eE") {
		return decimal.Zero, fmt.Errorf("spend value in gas units %q is not a non-negative integer", s)
	}
	value, err := decimal.NewFromString(s)
	if err != nil {
		return decimal.Zero, err
	}
	if value.Sign() < 0 || !value.Equal(value.Truncate(0)) {
		return decimal.Zero, fmt.Errorf("spend value in gas units %q is not a non-negative integer", s)
	}
	return value, nil
}

// parseSpendValue extracts the decimal spend value from a node detail report.
// If SpendValueInGasUnits is populated for a gas spend type, it is used directly
// (native fixed-point integer, no shift needed). Otherwise, SpendValue is parsed
// and Shift(18) is applied for gas spend types (legacy path).
// Returns an error if the value could not be parsed or fails validation; the
// caller should skip it. Invalid SpendValueInGasUnits values are dropped rather
// than falling back to the legacy path.
func (r *Report) parseSpendValue(unit string, detail ReportStepDetail) (decimal.Decimal, error) {
	if isGasSpendType(unit) && detail.SpendValueInGasUnits != "" {
		value, err := parseNativeGasUnits(detail.SpendValueInGasUnits)
		if err != nil {
			r.lggr.Warnw("invalid spend value in gas units; dropping from settlement",
				"spendValueInGasUnits", detail.SpendValueInGasUnits, "peer", detail.Peer2PeerID, "err", err)
			return decimal.Zero, err
		}
		return value, nil
	}

	value, err := decimal.NewFromString(detail.SpendValue)
	if err != nil {
		r.lggr.Info(fmt.Sprintf("failed to get spend value from %s: %s", detail.SpendValue, err))
		return decimal.Zero, err
	}

	if isGasSpendType(unit) {
		value = value.Shift(18)
	}

	return value, nil
}

func isGasSpendType(spendType string) bool {
	return strings.HasPrefix(spendType, "GAS.")
}

func (r *Report) switchToMeteringMode(err error) {
	// add to the reported errors to indicate all errors encountered during metering
	r.meteringModeErr = errors.Join(r.meteringModeErr, err)

	if r.meteringMode {
		return
	}

	// only log a single metering mode switch error. this error should indicate the first metering related error
	// encountered
	r.lggr.Debugw("switching to metering mode", "err", err)

	r.meteringMode = true
}

func medianSpend(spends []decimal.Decimal) decimal.Decimal {
	if len(spends) == 0 {
		return decimal.Zero
	}
	slices.SortFunc(spends, decimal.Decimal.Compare)

	if len(spends)%2 > 0 {
		return spends[len(spends)/2]
	}

	return spends[len(spends)/2-1].Add(spends[len(spends)/2]).Div(decimal.NewFromInt(2))
}

// Reports is a concurrency-safe wrapper around map[string]*Report.
type Reports struct {
	mu           sync.RWMutex
	reports      map[string]*Report
	lggr         logger.Logger
	metrics      *monitoring.WorkflowsMetricLabeler
	eventEmitter *wfEvents.Emitter

	// descriptive properties
	owner      string
	workflowID string
	labelMap   map[string]string

	// WorkflowRegistryAddress is the address of the workflow registry contract
	workflowRegistryAddress string
	// WorkflowRegistryChainSelector is the chain selector for the workflow registry
	workflowRegistryChainSelector string
	engineVersion                 string
}

// NewReports initializes and returns a new Reports.
func NewReports(
	owner, workflowID string,
	lggr logger.Logger,
	labels map[string]string,
	metrics *monitoring.WorkflowsMetricLabeler,
	workflowRegistryAddress,
	workflowRegistryChainSelector, engineVersion string,
	opts ...Option,
) *Reports {
	o := newOptions()
	for _, opt := range opts {
		opt(o)
	}

	return &Reports{
		reports:      make(map[string]*Report),
		lggr:         lggr,
		metrics:      metrics,
		eventEmitter: o.eventEmitter,

		owner:      owner,
		workflowID: workflowID,
		labelMap:   labels,

		workflowRegistryAddress:       workflowRegistryAddress,
		workflowRegistryChainSelector: workflowRegistryChainSelector,
		engineVersion:                 engineVersion,
	}
}

// Get retrieves a Report for a given workflowExecutionID (if it exists).
func (s *Reports) Get(workflowExecutionID string) (*Report, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	val, ok := s.reports[workflowExecutionID]
	return val, ok
}

// Start creates a new report and inserts it under the specified workflowExecutionID.
//
// NewReport parses labels and builds the balance store, so it is intentionally
// invoked WITHOUT holding s.mu. The lock is
// only held for the in-memory map check and insert.
func (s *Reports) Start(ctx context.Context, workflowExecutionID string) (*Report, error) {
	// Fast pre-check to avoid unnecessary work when a report already exists.
	s.mu.RLock()
	_, ok := s.reports[workflowExecutionID]
	s.mu.RUnlock()
	if ok {
		return nil, ErrReportExists
	}

	labels := map[string]string{}
	maps.Copy(labels, s.labelMap)
	labels[platform.KeyWorkflowExecutionID] = workflowExecutionID

	report, err := NewReport(ctx, labels, s.lggr, s.metrics, s.workflowRegistryAddress, s.workflowRegistryChainSelector, s.engineVersion, WithEventEmitter(s.eventEmitter))
	if err != nil {
		return nil, err
	}

	// Insert under lock, re-checking the key in case a concurrent Start for the
	// same executionID won the race while we were building the report.
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.reports[workflowExecutionID]; ok {
		return nil, ErrReportExists
	}
	s.reports[workflowExecutionID] = report

	return report, nil
}

// End removes the Report with the specified workflowExecutionID.
func (s *Reports) End(ctx context.Context, workflowExecutionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	report, ok := s.reports[workflowExecutionID]
	if !ok {
		return ErrReportNotFound
	}

	var multiErr error

	emitErr := report.EmitReceipt(ctx)
	if emitErr != nil {
		s.metrics.IncrementWorkflowMissingMeteringReport(ctx)
		multiErr = errors.Join(multiErr, emitErr)
	}

	delete(s.reports, workflowExecutionID)

	if multiErr != nil {
		return multiErr
	}

	return nil
}

func (s *Reports) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()

	return len(s.reports)
}
