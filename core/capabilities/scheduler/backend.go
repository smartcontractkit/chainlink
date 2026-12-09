package scheduler

import (
	"context"

	"github.com/smartcontractkit/chainlink/v2/core/capabilities/scheduler/state"
)

// Backend stores schedules and decides when they fire. The capability starts
// it on Start and closes it on Close.
type Backend interface {
	Start(ctx context.Context) error
	Close() error
	// Submit returns once the request is committed, or with ctx's error. Submitting an ID twice is safe.
	Submit(ctx context.Context, req state.Request) (state.Result, error)
	// Firings delivers each committed firing once on this node.
	Firings() <-chan state.Firing
}
