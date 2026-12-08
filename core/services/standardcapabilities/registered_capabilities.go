package standardcapabilities

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc/connectivity"

	"github.com/smartcontractkit/chainlink-common/pkg/capabilities"
	"github.com/smartcontractkit/chainlink-common/pkg/logger"
	"github.com/smartcontractkit/chainlink-common/pkg/types/core"
)

const defaultRegistryRemoveTimeout = 30 * time.Second

// registeredCapabilities is the capabilities registry as one plugin sees it. It records
// what the plugin adds, so that the host can remove it from the registry before it stops
// the plugin.
//
// A registry entry that outlives its plugin makes the calls into it wait for a reconnect
// that cannot succeed, and those calls block the registration of a replacement, for
// example when the job is proposed again on a running node.
type registeredCapabilities struct {
	core.CapabilitiesRegistry

	mu  sync.Mutex
	ids map[string]struct{}
	// probes has, for each ID, the read that probe started and that has not returned.
	probes map[string]chan struct{}
}

func trackRegisteredCapabilities(registry core.CapabilitiesRegistry) *registeredCapabilities {
	return &registeredCapabilities{CapabilitiesRegistry: registry, ids: map[string]struct{}{}}
}

func (r *registeredCapabilities) Add(ctx context.Context, c capabilities.BaseCapability) error {
	info, err := c.Info(ctx)
	if err != nil {
		return err
	}
	if err := r.CapabilitiesRegistry.Add(ctx, c); err != nil {
		return err
	}
	r.mu.Lock()
	r.ids[info.ID] = struct{}{}
	r.mu.Unlock()
	return nil
}

func (r *registeredCapabilities) Remove(ctx context.Context, id string) error {
	if err := r.CapabilitiesRegistry.Remove(ctx, id); err != nil {
		return err
	}
	r.mu.Lock()
	delete(r.ids, id)
	r.mu.Unlock()
	return nil
}

// removeAll removes from the registry what the plugin added and did not remove itself.
// It must be called while the plugin is still running: the calls in flight can then
// finish, so the removal is not held up by them. A capability that does not answer within
// the timeout is not removed. The timeout is for all capabilities together. Nothing more is
// removed when stop is closed.
func (r *registeredCapabilities) removeAll(lggr logger.Logger, timeout time.Duration, stop <-chan struct{}) {
	if r == nil {
		return
	}
	r.mu.Lock()
	ids := slices.Sorted(maps.Keys(r.ids))
	r.mu.Unlock()
	if len(ids) == 0 {
		return
	}
	if timeout == 0 {
		timeout = defaultRegistryRemoveTimeout
	}
	deadline, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// All reads start now, so that a capability that does not answer does not use up the
	// time of the others.
	probes := make([]<-chan struct{}, len(ids))
	for i, id := range ids {
		probes[i] = r.probe(id)
	}
	for i, id := range ids {
		if !returned(probes[i], deadline.Done(), stop) {
			select {
			case <-stop:
				return
			default:
			}
			lggr.Errorw("Capability not removed from registry: it did not answer", "capabilityID", id, "timeout", timeout)
			continue
		}
		ctx, cancelRemove := context.WithTimeout(context.Background(), timeout)
		err := r.Remove(ctx, id)
		cancelRemove()
		if err != nil {
			lggr.Warnw("Failed to remove capability from registry", "capabilityID", id, "err", err)
		}
	}
}

// probe starts a read of the capability and returns a channel that is closed when the
// read has returned.
//
// The registry does not observe a context while it waits for its locks, so a Remove
// cannot be abandoned: it waits for the lock of the registry, and then, with that lock
// held, for the lock of the capability. A call that hangs in the capability holds the
// second lock without end. A Remove then locks the registry for the whole node. The read
// waits for both locks and changes nothing when it completes late, so the read is the
// call that is allowed to time out. A read that waits is used again by the next call, so
// at most one goroutine for each capability waits.
//
// A call can still take the lock of the capability between the read and the Remove.
func (r *registeredCapabilities) probe(id string) <-chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if waiting := r.probes[id]; waiting != nil {
		return waiting
	}
	done := make(chan struct{})
	if r.probes == nil {
		r.probes = map[string]chan struct{}{}
	}
	r.probes[id] = done
	go func() {
		// Only the return matters, not the result. Get waits for the lock of the
		// registry, GetState for the lock of the capability.
		if c, _ := r.Get(context.Background(), id); c != nil {
			if entry, ok := c.(interface{ GetState() connectivity.State }); ok {
				entry.GetState()
			}
		}
		r.mu.Lock()
		delete(r.probes, id)
		r.mu.Unlock()
		close(done)
	}()
	return done
}

// returned reports whether probe is closed before deadline and stop. A probe that is
// closed already counts, also after the deadline.
func returned(probe, deadline, stop <-chan struct{}) bool {
	select {
	case <-probe:
		return true
	default:
	}
	select {
	case <-probe:
		return true
	case <-stop:
		return false
	case <-deadline:
		return false
	}
}
