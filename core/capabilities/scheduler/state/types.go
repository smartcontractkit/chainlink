package state

import (
	"time"
)

// Schedule is one stored schedule, kept under sch/<id>.
type Schedule struct {
	ID                string
	Owner, Name       string // WorkflowOwner and WorkflowName of the creator
	Target            string
	Start             time.Time
	Interval          time.Duration // zero means one-off
	End               time.Time     // zero means no end
	Payload           []byte
	ParentWorkflowID  string
	ParentExecutionID string
	NextFire          uint64 // fire number of the next due time, starting at 1
}

type RequestKind int

const (
	Create RequestKind = iota
	Cancel
	Complete
)

func (k RequestKind) String() string {
	switch k {
	case Create:
		return "create"
	case Cancel:
		return "cancel"
	case Complete:
		return "complete"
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
	// for Cancel and Complete. A schedule is only stopped by its own workflow.
	Owner, Name string
}

type Result struct {
	RequestID string
	Accepted  bool   // Create: stored. Cancel and Complete: the schedule existed
	Reason    string // set when not accepted
}

// Firing is one due run of a schedule.
type Firing struct {
	Schedule   Schedule // as it was when it fired
	FireNumber uint64
	Due        time.Time
}

// Outcome is what one round of Transition produced.
type Outcome struct {
	Results []Result
	Firings []Firing
}
