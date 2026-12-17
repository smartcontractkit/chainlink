package oidcauth

import (
	"context"
	"sync"

	"github.com/smartcontractkit/chainlink-common/pkg/services"
)

// backgroundGroup runs goroutines that must not outlive their owner. close
// cancels their context and waits for them to return. The zero value is
// ready to use.
type backgroundGroup struct {
	mu      sync.Mutex
	stopCh  services.StopChan
	stopped bool
	wg      sync.WaitGroup
}

// goCtx runs fn on a new goroutine with a context that close cancels. It
// returns false, without running fn, once close has been called.
func (g *backgroundGroup) goCtx(fn func(ctx context.Context)) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopped {
		return false
	}
	if g.stopCh == nil {
		g.stopCh = make(services.StopChan)
	}
	ctx, cancel := g.stopCh.NewCtx()
	g.wg.Go(func() {
		defer cancel()
		fn(ctx)
	})
	return true
}

// close cancels every running goroutine and waits for them. It is safe to
// call more than once.
func (g *backgroundGroup) close() {
	g.mu.Lock()
	if !g.stopped {
		g.stopped = true
		if g.stopCh != nil {
			close(g.stopCh)
		}
	}
	g.mu.Unlock()
	g.wg.Wait()
}
