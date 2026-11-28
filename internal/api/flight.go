package api

import (
	"context"
	"fmt"
	"sync"

	"llm-gateway/internal/provider"
)

// flightGroup coalesces identical in-flight requests so a burst of cache
// misses for the same prompt reaches the upstream once instead of once per
// caller. It is the request-level counterpart to the response cache: the cache
// deduplicates across time, the flight group deduplicates within one miss.
type flightGroup struct {
	mu    sync.Mutex
	calls map[string]*flightCall
}

type flightCall struct {
	done      chan struct{}
	leaderCtx context.Context
	waiters   int
	resp      provider.ChatResponse
	err       error
}

func newFlightGroup() *flightGroup {
	return &flightGroup{calls: make(map[string]*flightCall)}
}

// Do runs fn once for all concurrent callers sharing key. Followers wait for
// the leader's result and never invoke fn themselves. shared reports whether
// the caller reused another request's upstream call.
//
// A follower whose own context is still live retries once after the leader's
// client disconnects, so one aborted caller cannot fail everyone waiting
// behind it. A follower's own deadline is returned immediately.
func (g *flightGroup) Do(
	ctx context.Context,
	key string,
	fn func() (provider.ChatResponse, error),
) (provider.ChatResponse, bool, error) {
	retried := false
	for {
		g.mu.Lock()
		if call, ok := g.calls[key]; ok {
			call.waiters++
			g.mu.Unlock()
			select {
			case <-call.done:
				if call.err != nil && call.leaderCtx.Err() != nil && ctx.Err() == nil && !retried {
					retried = true
					continue
				}
				return call.resp, true, call.err
			case <-ctx.Done():
				return provider.ChatResponse{}, false, ctx.Err()
			}
		}
		call := &flightCall{done: make(chan struct{}), leaderCtx: ctx}
		g.calls[key] = call
		g.mu.Unlock()

		g.run(key, call, fn)
		return call.resp, false, call.err
	}
}

func (g *flightGroup) run(key string, call *flightCall, fn func() (provider.ChatResponse, error)) {
	defer func() {
		if p := recover(); p != nil {
			call.err = fmt.Errorf("request panicked: %v", p)
			g.close(key, call)
			panic(p)
		}
		g.close(key, call)
	}()
	call.resp, call.err = fn()
}

// close removes the key before releasing followers so a retry never joins a
// finished call.
func (g *flightGroup) close(key string, call *flightCall) {
	g.mu.Lock()
	if g.calls[key] == call {
		delete(g.calls, key)
	}
	g.mu.Unlock()
	close(call.done)
}
