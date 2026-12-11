package scheduler

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jonboulle/clockwork"

	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/services"
	"github.com/smartcontractkit/chainlink/v2/core/capabilities/scheduler/state"
)

// localBackend runs the scheduling rounds on a single node. Submit queues the
// request and returns once the next round has applied it. Each round runs
// state.Transition over an in-memory KV, so requests and firings only take
// effect through Transition, and a request can take up to one round to apply.
type localBackend struct {
	services.StateMachine

	lggr          logger.Logger
	clock         clockwork.Clock
	roundInterval time.Duration
	cfg           state.Config

	kv      *state.MemoryKV
	firings chan state.Firing

	mu      sync.Mutex
	pending []pendingRequest

	stopCh chan struct{}
	doneCh chan struct{}
}

var errBackendClosed = errors.New("scheduler backend closed")

type pendingRequest struct {
	req    state.Request
	result chan submitResult
}

type submitResult struct {
	res state.Result
	err error
}

func NewLocalBackend(lggr logger.Logger, clock clockwork.Clock, roundInterval time.Duration, cfg state.Config) Backend {
	return &localBackend{
		lggr:          logger.Named(lggr, "SchedulerLocalBackend"),
		clock:         clock,
		roundInterval: roundInterval,
		cfg:           cfg,
		kv:            state.NewMemoryKV(),
		firings:       make(chan state.Firing, 64),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
	}
}

func (b *localBackend) Submit(ctx context.Context, req state.Request) (state.Result, error) {
	p := pendingRequest{req: req, result: make(chan submitResult, 1)}
	b.mu.Lock()
	select {
	case <-b.stopCh:
		b.mu.Unlock()
		return state.Result{}, errBackendClosed
	default:
	}
	b.pending = append(b.pending, p)
	b.mu.Unlock()

	select {
	case r := <-p.result:
		return r.res, r.err
	case <-ctx.Done():
		return state.Result{}, ctx.Err()
	}
}

func (b *localBackend) Firings() <-chan state.Firing {
	return b.firings
}

// Start runs one round every roundInterval until Close.
func (b *localBackend) Start(context.Context) error {
	return b.StartOnce("SchedulerLocalBackend", func() error {
		go b.run()
		return nil
	})
}

// Close stops the rounds. Submit calls still waiting return an error.
func (b *localBackend) Close() error {
	return b.StopOnce("SchedulerLocalBackend", func() error {
		b.mu.Lock()
		close(b.stopCh)
		pending := b.pending
		b.pending = nil
		b.mu.Unlock()
		<-b.doneCh
		for _, p := range pending {
			p.result <- submitResult{err: errBackendClosed}
		}
		return nil
	})
}

func (b *localBackend) run() {
	defer close(b.doneCh)
	ticker := b.clock.NewTicker(b.roundInterval)
	defer ticker.Stop()
	for {
		select {
		case <-b.stopCh:
			return
		case <-ticker.Chan():
			b.round()
		}
	}
}

func (b *localBackend) round() {
	b.mu.Lock()
	pending := b.pending
	b.pending = nil
	b.mu.Unlock()

	outcome, err := state.Transition(b.kv, b.cfg, requestsOf(pending), b.clock.Now())
	if err != nil {
		b.lggr.Errorw("scheduler round failed", "err", err)
		for _, p := range pending {
			p.result <- submitResult{err: err}
		}
		return
	}
	for i, p := range pending {
		p.result <- submitResult{res: outcome.Results[i]}
	}
	for _, f := range outcome.Firings {
		select {
		case b.firings <- f:
		default:
			b.lggr.Warnw("dropping firing, firings channel full", "scheduleID", f.Schedule.ID, "fireNumber", f.FireNumber)
		}
	}
}

func requestsOf(pending []pendingRequest) []state.Request {
	reqs := make([]state.Request, len(pending))
	for i, p := range pending {
		reqs[i] = p.req
	}
	return reqs
}
