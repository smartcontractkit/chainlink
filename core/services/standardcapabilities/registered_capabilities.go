package standardcapabilities

import (
	"context"
	"maps"
	"slices"
	"sync"
	"time"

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
	// probe is closed when the read of the registry that answers started has returned.
	// Nil when no read is waiting.
	probe chan struct{}
}

// registryProbeID is the ID that answers reads. No capability has it.
const registryProbeID = "registry-probe@1.0.0"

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
// finish, so the removal is not held up by them. It does nothing when the registry does
// not answer within the timeout, or when stop is closed first.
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
	if !r.answers(timeout, stop) {
		lggr.Errorw("Capabilities not removed from registry: the registry did not answer", "capabilityIDs", ids, "timeout", timeout)
		return
	}
	for _, id := range ids {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		err := r.Remove(ctx, id)
		cancel()
		if err != nil {
			lggr.Warnw("Failed to remove capability from registry", "capabilityID", id, "err", err)
		}
	}
}

// answers reports whether a read of the registry returns within the timeout. It returns
// false at once when stop is closed.
//
// A registry that does not observe a context while it waits for its locks cannot abandon a
// Remove, and one that completes after the plugin's replacement was added would remove the
// replacement. A read that completes late changes nothing, so the read is the call that
// is allowed to time out. A read that waits is used again by the next call, so at most one
// goroutine waits for the registry.
func (r *registeredCapabilities) answers(timeout time.Duration, stop <-chan struct{}) bool {
	if r == nil {
		return true
	}
	if timeout == 0 {
		timeout = defaultRegistryRemoveTimeout
	}
	r.mu.Lock()
	probe := r.probe
	if probe == nil {
		probe = make(chan struct{})
		r.probe = probe
		go func() {
			// Only the return matters, not the result.
			_, _ = r.Get(context.Background(), registryProbeID)
			r.mu.Lock()
			r.probe = nil
			r.mu.Unlock()
			close(probe)
		}()
	}
	r.mu.Unlock()

	select {
	case <-probe:
		return true
	case <-stop:
		return false
	case <-time.After(timeout):
		return false
	}
}
