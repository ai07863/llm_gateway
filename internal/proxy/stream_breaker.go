package proxy

import (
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
