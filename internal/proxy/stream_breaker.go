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
	Protocol       string    `json:"protocol"`
	Provider       string    `json:"provider"`
	Failures       int       `json:"failures"`
	Threshold      int       `json:"threshold"`
	Open           bool      `json:"open"`
	Probing        bool      `json:"probing"`
	RetryAt        time.Time `json:"retry_at"`
	RetryInSeconds int       `json:"retry_in_seconds"`
}

// BreakerSnapshot reports every circuit the router has seen so far, ordered by
// protocol and provider so scraped gauges stay stable between scrapes.
func (r *StreamRouter) BreakerSnapshot() []BreakerStatus {
	r.breaker.mu.Lock()
	defer r.breaker.mu.Unlock()

	now := time.Now()
	out := make([]BreakerStatus, 0, len(r.breaker.states))
	for key, state := range r.breaker.states {
		protocol, provider, _ := strings.Cut(key, ":")
		open := state.failures >= r.breaker.threshold
		retryIn := 0
		if open && now.Before(state.nextProbe) {
			retryIn = int((state.nextProbe.Sub(now) + time.Second - 1) / time.Second)
		}
		out = append(out, BreakerStatus{
			Protocol:       protocol,
			Provider:       provider,
			Failures:       state.failures,
			Threshold:      r.breaker.threshold,
			Open:           open,
			Probing:        state.probing,
			RetryAt:        state.nextProbe,
			RetryInSeconds: retryIn,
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

// ResetBreakers clears matching circuits and invalidates in-flight permits so a
// late finish cannot re-open a circuit the operator just reset. Empty protocol
// or provider matches every value, letting an operator reset one circuit, one
// provider across protocols, or everything.
func (r *StreamRouter) ResetBreakers(protocol, provider string) int {
	r.breaker.mu.Lock()
	defer r.breaker.mu.Unlock()

	reset := 0
	for key, state := range r.breaker.states {
		keyProtocol, keyProvider, _ := strings.Cut(key, ":")
		if protocol != "" && keyProtocol != protocol {
			continue
		}
		if provider != "" && keyProvider != provider {
			continue
		}
		state.failures = 0
		state.nextProbe = time.Time{}
		state.probing = false
		state.generation++
		reset++
	}
	return reset
}
