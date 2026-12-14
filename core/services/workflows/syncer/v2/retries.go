package v2

import (
	"math"
	"sync"
	"time"

	"github.com/jonboulle/clockwork"

	eventsv2 "github.com/smartcontractkit/chainlink-protos/workflows/go/v2"
)

func activationRetriesExhausted(retryCount, maxActivationRetries int) bool {
	return maxActivationRetries > 0 && retryCount >= maxActivationRetries
}

func retryBackoff(retries int, interval, maxInterval time.Duration) time.Duration {
	d := math.Pow(2, float64(retries)) * float64(interval)
	return time.Duration(math.Min(float64(maxInterval), d))
}

type attempt struct {
	key     attemptKey
	retries int
	nextAt  time.Time
	// cause is the cause of the first attempt; a retried activation or pause keeps it
	// even though the registry state it was derived from has since moved on.
	cause EventCause
	// abandoned activations are skipped until the plan stops asking for them or the node restarts.
	abandoned bool
}

type abandoned struct {
	action  *action
	retries int
}

type admission struct {
	Run       []*action
	Backoff   []*action
	Exhausted []abandoned
}

type outcome struct {
	Retries   int
	NextAt    time.Time
	Policy    ActivationRetryPolicy
	Abandoned bool
	Reason    eventsv2.ActivationAbandonReason
}

// retryTracker owns every piece of per-workflow retry, backoff and abandon state.
// plan is stateless, so this is the only thing carried between ticks.
type retryTracker struct {
	mu                   sync.Mutex
	clock                clockwork.Clock
	interval             time.Duration
	maxInterval          time.Duration
	maxActivationRetries int
	attempts             map[string]map[string]*attempt // source -> workflow ID -> attempt
}

func newRetryTracker(clock clockwork.Clock, interval, maxInterval time.Duration, maxActivationRetries int) *retryTracker {
	return &retryTracker{
		clock:                clock,
		interval:             interval,
		maxInterval:          maxInterval,
		maxActivationRetries: maxActivationRetries,
		attempts:             make(map[string]map[string]*attempt),
	}
}

// Sweep forgets attempts for workflows the plan no longer asks for.
func (t *retryTracker) Sweep(source string, actions []*action) {
	t.mu.Lock()
	defer t.mu.Unlock()
	wanted := make(map[string]struct{}, len(actions))
	for _, a := range actions {
		wanted[a.key.id] = struct{}{}
	}
	for id := range t.attempts[source] {
		if _, ok := wanted[id]; !ok {
			delete(t.attempts[source], id)
		}
	}
}

// Admit decides which of the planned actions may be dispatched now.
func (t *retryTracker) Admit(source string, actions []*action) admission {
	t.mu.Lock()
	defer t.mu.Unlock()
	var adm admission
	for _, a := range actions {
		att := t.attempts[source][a.key.id]
		if att != nil && att.key != a.key {
			delete(t.attempts[source], a.key.id)
			att = nil
		}
		if att == nil {
			adm.Run = append(adm.Run, a)
			continue
		}
		if att.abandoned {
			continue
		}
		if a.key.kind != actionDelete {
			a.event.Cause = att.cause
		}
		switch {
		case a.key.kind == actionActivate && activationRetriesExhausted(att.retries, t.maxActivationRetries):
			att.abandoned = true
			adm.Exhausted = append(adm.Exhausted, abandoned{action: a, retries: att.retries})
		case att.retries > 0 && !t.clock.Now().After(att.nextAt):
			adm.Backoff = append(adm.Backoff, a)
		default:
			adm.Run = append(adm.Run, a)
		}
	}
	return adm
}

// Record updates the attempt for a handled action and reports whether it was abandoned.
func (t *retryTracker) Record(source string, a *action, err error) outcome {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err == nil {
		delete(t.attempts[source], a.key.id)
		return outcome{}
	}

	att := t.attempts[source][a.key.id]
	if att == nil {
		att = &attempt{key: a.key, cause: a.event.Cause}
		if t.attempts[source] == nil {
			t.attempts[source] = make(map[string]*attempt)
		}
		t.attempts[source][a.key.id] = att
	}

	policy := activationRetryPolicyForEvent(a.event.Name, err)
	if a.key.kind == actionActivate && policy == ActivationNonRetryable {
		att.abandoned = true
		return outcome{
			Retries:   att.retries,
			Policy:    policy,
			Abandoned: true,
			Reason:    eventsv2.ActivationAbandonReason_ACTIVATION_ABANDON_REASON_NON_RETRYABLE,
		}
	}

	att.retries++
	att.nextAt = t.clock.Now().Add(retryBackoff(att.retries, t.interval, t.maxInterval))
	out := outcome{Retries: att.retries, NextAt: att.nextAt, Policy: policy}
	if a.key.kind == actionActivate && activationRetriesExhausted(att.retries, t.maxActivationRetries) {
		att.abandoned = true
		out.Abandoned = true
		out.Reason = eventsv2.ActivationAbandonReason_ACTIVATION_ABANDON_REASON_RETRY_LIMIT_EXCEEDED
	}
	return out
}
