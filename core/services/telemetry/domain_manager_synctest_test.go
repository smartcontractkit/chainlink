package telemetry

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/smartcontractkit/chainlink-common/pkg/beholder"
	"github.com/smartcontractkit/chainlink-common/pkg/chipingress"
	"github.com/smartcontractkit/chainlink/v2/core/services/synchronization"
)

// gatedEmitter blocks EmitEvent until hold is closed (or the event's context is
// done), so a test can park a send inside the emitter and close the manager
// while the send is in flight. In-memory only, so it works in a synctest bubble.
type gatedEmitter struct {
	fakeDomainEmitter
	hold chan struct{}
}

func (e *gatedEmitter) EmitEvent(ctx context.Context, event chipingress.CloudEvent, callback func(error)) error {
	select {
	case <-e.hold:
	case <-ctx.Done():
		return ctx.Err()
	}
	return e.fakeDomainEmitter.EmitEvent(ctx, event, callback)
}

type gatedSource struct{ em *gatedEmitter }

func (s gatedSource) ForDomain(beholder.Domain) (beholder.DomainEmitter, error) { return s.em, nil }

// Mirrors the model's fateDisjoint/noVanish invariants for the trickiest
// interleaving: a send parked inside the emitter while the manager closes.
// Close cancels the send context before the emitter is released, so the parked
// send is deterministically refused and must get exactly one dropped fate.
func TestDomainManager_SendRacingCloseHasExactlyOneFate(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		em := &gatedEmitter{hold: make(chan struct{})}
		m, reader := newTestDomainManager(t, gatedSource{em})
		require.NoError(t, m.Start(t.Context()))
		ep := m.GenMonitoringEndpoint("EVM", ethMainnetChainID, "0xabc", synchronization.OCR2Median)

		go ep.SendLog([]byte("p"))
		synctest.Wait() // the send is now parked inside the gated emitter

		require.NoError(t, m.Close()) // close while the send is in flight
		close(em.hold)                // let the in-flight send resolve
		synctest.Wait()               // let the fate callback run

		assert.Zero(t, counterValue(t, reader, metricMessagesSent),
			"the send parked before close must not be accepted")
		assert.Equal(t, int64(1), counterValue(t, reader, metricMessagesDropped),
			"the send parked before close must be dropped exactly once")
	})
}

// Mirrors the model's noVanish/fateCompleteAtClose invariants under concurrency:
// many sends are parked inside the emitter while the manager closes. Every
// offered event must still get exactly one fate — none lost or counted twice.
func TestDomainManager_OfferedEventsAllGetFates(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		em := &gatedEmitter{hold: make(chan struct{})}
		m, reader := newTestDomainManager(t, gatedSource{em})
		require.NoError(t, m.Start(t.Context()))
		ep := m.GenMonitoringEndpoint("EVM", ethMainnetChainID, "0xabc", synchronization.OCR2Median)

		const workers, perWorker = 4, 25
		var wg sync.WaitGroup
		for range workers * perWorker {
			wg.Go(func() {
				ep.SendLog([]byte("p"))
			})
		}
		synctest.Wait() // all 100 sends are now parked inside the emitter

		require.NoError(t, m.Close()) // close while every sender is in flight
		close(em.hold)
		wg.Wait()
		synctest.Wait()

		const total = workers * perWorker
		assert.Zero(t, counterValue(t, reader, metricMessagesSent))
		assert.Equal(t, int64(total), counterValue(t, reader, metricMessagesDropped),
			"every in-flight send is refused exactly once after close")
		assert.Empty(t, em.sent(), "no event was accepted by the emitter")
	})
}
