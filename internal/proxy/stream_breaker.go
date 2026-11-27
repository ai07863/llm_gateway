package proxy

import (
	"sort"
	"strings"
	"sync"
	"time"
)

type breakerResult uint8

const (
	breakerNeutral breakerResult = iota
	breakerSuccess
	breakerFailure
)

type breakerPermit struct {
	state      *streamBreakerState
	generation uint64
}

type streamBreakerState struct {
	failures   int
	nextProbe  time.Time
	probing    bool
	generation uint64
}

type streamBreaker struct {
	threshold int
	cooldown  time.Duration
	mu        sync.Mutex
	states    map[string]*streamBreakerState
}

func newStreamBreaker(threshold int, cooldown time.Duration) *streamBreaker {
	return &streamBreaker{
		threshold: max(1, threshold),
		cooldown:  cooldown,
		states:    make(map[string]*streamBreakerState),
	}
}

func (b *streamBreaker) acquire(key string, now time.Time) (breakerPermit, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	state := b.states[key]
	if state == nil {
		state = &streamBreakerState{}
		b.states[key] = state
	}
	if state.failures == b.threshold {
		if state.probing || now.Before(state.nextProbe) {
			return breakerPermit{}, false
		}
		state.probing = true
	}
	return breakerPermit{state: state, generation: state.generation}, true
}

func (b *streamBreaker) finish(p breakerPermit, result breakerResult, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()

	state := p.state
	// Requests admitted before a trip must not change the recovering circuit.
	if state == nil || state.generation != p.generation {
		return
	}
	if state.probing {
		state.probing = false
		state.generation++
		switch result {
		case breakerSuccess:
			state.failures = 0
		case breakerFailure:
			state.nextProbe = now.Add(b.cooldown)
		}
		return
	}

	switch result {
	case breakerSuccess:
		state.failures = 0
	case breakerFailure:
		state.failures++
		if state.failures == b.threshold {
			state.generation++
			state.nextProbe = now.Add(b.cooldown)
		}
	}
}

// BreakerStatus is a point-in-time view of one protocol/provider circuit.
// Open means the circuit is rejecting new attempts until a probe succeeds.
type BreakerStatus struct {
	Protocol  string
	Provider  string
	Failures  int
	Threshold int
	Open      bool
	RetryAt   time.Time
}

// BreakerSnapshot reports every circuit the router has seen so far, ordered by
// protocol and provider so scraped gauges stay stable between scrapes.
func (r *StreamRouter) BreakerSnapshot() []BreakerStatus {
	r.breaker.mu.Lock()
	defer r.breaker.mu.Unlock()

	out := make([]BreakerStatus, 0, len(r.breaker.states))
	for key, state := range r.breaker.states {
		protocol, provider, _ := strings.Cut(key, ":")
		out = append(out, BreakerStatus{
			Protocol:  protocol,
			Provider:  provider,
			Failures:  state.failures,
			Threshold: r.breaker.threshold,
			Open:      state.failures >= r.breaker.threshold,
			RetryAt:   state.nextProbe,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Protocol != out[j].Protocol {
			return out[i].Protocol < out[j].Protocol
		}
		return out[i].Provider < out[j].Provider
	})
	return out
}
