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
// Whatever wins the race, the in-flight event gets exactly one fate.
func TestDomainManager_SendRacingCloseHasExactlyOneFate(t *testing.T) {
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

		sent := counterValue(t, reader, metricMessagesSent)
		dropped := counterValue(t, reader, metricMessagesDropped)
		assert.Equal(t, int64(1), sent+dropped,
			"the in-flight send must be counted exactly once (sent=%d dropped=%d)", sent, dropped)
	})
}

// Mirrors the model's noVanish/fateCompleteAtClose invariants under concurrency:
// sends racing a manager close, with async fate callbacks. Once everything
// settles, every offered event has exactly one fate — none lost, none counted twice.
func TestDomainManager_OfferedEventsAllGetFates(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		src := newFakeEmitterSource()
		for _, em := range src {
			em.async = true // fates reported from other goroutines, like the real emitter
		}
		m, reader := newTestDomainManager(t, src)
		require.NoError(t, m.Start(t.Context()))
		ep := m.GenMonitoringEndpoint("EVM", ethMainnetChainID, "0xabc", synchronization.OCR2Median)

		const workers, perWorker = 4, 25
		var wg sync.WaitGroup
		for range workers {
			wg.Go(func() {
				for range perWorker {
					ep.SendLog([]byte("p"))
				}
			})
		}
		wg.Wait()
		require.NoError(t, m.Close())
		synctest.Wait() // all async fate callbacks have run

		const total = workers * perWorker
		sent := counterValue(t, reader, metricMessagesSent)
		dropped := counterValue(t, reader, metricMessagesDropped)
		assert.Equal(t, int64(total), sent+dropped, "every offered event is counted exactly once")
		assert.Equal(t, sent, int64(len(src[beholder.DomainDataFeeds].sent())),
			"the sent counter matches what the emitter actually accepted")
	})
}
