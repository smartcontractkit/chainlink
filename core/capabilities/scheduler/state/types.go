package state

import (
	"time"
)

// TriggerKind says how a schedule fires.
type TriggerKind int

const (
	// OneTime fires once at Start.
	OneTime TriggerKind = iota
	// Interval fires at Start and then every Interval, strictly before End when End is set.
	Interval
)

func (k TriggerKind) String() string {
	switch k {
	case OneTime:
		return "ONE_TIME"
	case Interval:
		return "CRON"
	default:
		return "UNKNOWN"
	}
}

// Status is where a schedule is in its life.
type Status int

const (
	// Pending is a schedule that has not fired yet.
	Pending Status = iota
	// Active is an interval schedule that has fired at least once.
	Active
	// Fired is a one-time schedule after its firing, or an interval schedule
	// without TerminateOnSuccess that reached End.
	Fired
	// Success is an interval schedule stopped by MarkSuccess.
	Success
	// ConditionNeverMet is an interval schedule with TerminateOnSuccess that
	// reached End without a MarkSuccess.
	ConditionNeverMet
	// Cancelled is a schedule stopped by Cancel.
	Cancelled
	// Failed is not produced yet.
	Failed
	// TimedOut is not produced yet.
	TimedOut
)

func (s Status) String() string {
	switch s {
	case Pending:
		return "PENDING"
	case Active:
		return "ACTIVE"
	case Fired:
		return "FIRED"
	case Success:
		return "SUCCESS"
	case ConditionNeverMet:
		return "CONDITION_NEVER_MET"
	case Cancelled:
		return "CANCELLED"
	case Failed:
		return "FAILED"
	case TimedOut:
		return "TIMED_OUT"
	default:
		return "UNKNOWN"
	}
}

// Terminal reports whether the schedule has ended. A terminal schedule never
// fires again and never changes status again.
func (s Status) Terminal() bool {
	return s != Pending && s != Active
}

// FireStatus is the status a firing carries to the workflow.
type FireStatus int

const (
	// FireFired is a regular due time.
	FireFired FireStatus = iota
	// FireConditionNeverMet is the last firing of an interval schedule with
	// TerminateOnSuccess that reached End.
	FireConditionNeverMet
)

func (s FireStatus) String() string {
	switch s {
	case FireFired:
		return "FIRED"
	case FireConditionNeverMet:
		return "CONDITION_NEVER_MET"
	default:
		return "UNKNOWN"
	}
}

// Schedule is one stored schedule, kept under sch/<id>. It stays stored after
// it ends, with its terminal status.
type Schedule struct {
	ID                 string
	Owner, Name        string // WorkflowOwner and WorkflowName of the creator
	Org                string // OrgID of the creator, or Owner when empty
	Callback           string
	Kind               TriggerKind
	Start              time.Time
	Interval           time.Duration // zero for OneTime
	End                time.Time     // zero means no end
	TerminateOnSuccess bool
	Params             []byte
	ParentWorkflowID   string
	ParentWorkflowName string
	ParentExecutionID  string
	NextFire           uint64 // fire number of the next regular due time, starting at 1
	Status             Status
	EndedAt            time.Time // set when Status becomes terminal
}

type RequestKind int

const (
	Create RequestKind = iota
	Cancel
	MarkSuccess
)

func (k RequestKind) String() string {
	switch k {
	case Create:
		return "create"
	case Cancel:
		return "cancel"
	case MarkSuccess:
		return "mark_success"
	default:
		return "unknown"
	}
}

// Request is one committed request. ID is the schedule ID, which is also the
// request's idempotency key.
type Request struct {
	ID       string
	Kind     RequestKind
	Schedule *Schedule // set for Create

	// Owner and Name are the WorkflowOwner and WorkflowName of the caller, set
	// for Cancel and MarkSuccess. A schedule is only stopped by its own workflow.
	Owner, Name string
}

// ResultCode is the answer to one request.
type ResultCode int

const (
	Accepted ResultCode = iota
	NotFound
	InvalidState
	LimitReached
	InvalidRequest
)

func (c ResultCode) String() string {
	switch c {
	case Accepted:
		return "accepted"
	case NotFound:
		return "not_found"
	case InvalidState:
		return "invalid_state"
	case LimitReached:
		return "limit_reached"
	case InvalidRequest:
		return "invalid_request"
	default:
		return "unknown"
	}
}

type Result struct {
	RequestID string
	Code      ResultCode
	// Detail explains a code other than Accepted. For LimitReached it is
	// "limit=<n> active=<n>".
	Detail string
}

// Firing is one run of a schedule.
type Firing struct {
	Schedule   Schedule // as it was when it fired
	FireNumber uint64
	Due        time.Time
	Status     FireStatus
}

// Outcome is what one round of Transition produced.
type Outcome struct {
	Results []Result
	Firings []Firing
}

// Config holds the limits Transition applies.
type Config struct {
	// MaxActivePerOrg caps the non-terminal schedules of one org. Zero means no limit.
	MaxActivePerOrg int
}
