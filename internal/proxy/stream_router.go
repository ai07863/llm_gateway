package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"llm-gateway/internal/provider"
)

// defaultStreamFirstFrameTimeout bounds the combined time spent opening an
// upstream stream and waiting for its first usable frame. It applies only
// before any frame is committed; an established stream has no total-duration
// limit.
const defaultStreamFirstFrameTimeout = 30 * time.Second

// ErrStreamFirstFrameTimeout reports that an upstream accepted the request but
// did not produce a usable first frame before the configured deadline.
var ErrStreamFirstFrameTimeout = errors.New("upstream stream first frame timed out")

// StreamAttempt describes one upstream streaming call. Attempts are recorded
// even when every call fails so HTTP handlers can report per-provider metrics.
type StreamAttempt struct {
	Provider string
	Model    string
	Err      error
}

type ChatStreamResult struct {
	Chunks   <-chan provider.StreamChunk
	Target   Target
	Attempts []StreamAttempt
}

type ResponsesStreamResult struct {
	Chunks   <-chan provider.ResponsesChunk
	Target   Target
	Attempts []StreamAttempt
}

// StreamRouter owns streaming failover state. Each router has its own circuit
// breaker so independent gateways (and tests) do not share failure state.
type StreamRouter struct {
	breaker           *streamBreaker
	firstFrameTimeout time.Duration
}

func NewStreamRouter() *StreamRouter {
	return NewStreamRouterWithFirstFrameTimeout(defaultStreamFirstFrameTimeout)
}

// NewStreamRouterWithFirstFrameTimeout builds a router with a custom silent
// upstream budget. Non-positive values keep the production default.
func NewStreamRouterWithFirstFrameTimeout(timeout time.Duration) *StreamRouter {
	if timeout <= 0 {
		timeout = defaultStreamFirstFrameTimeout
	}
	return &StreamRouter{
		breaker:           newStreamBreaker(3, 30*time.Second),
		firstFrameTimeout: timeout,
	}
}

func newStreamRouter(threshold int, cooldown time.Duration) *StreamRouter {
	return &StreamRouter{
		breaker:           newStreamBreaker(threshold, cooldown),
		firstFrameTimeout: defaultStreamFirstFrameTimeout,
	}
}

var defaultStreamRouter = NewStreamRouter()

func (r *StreamRouter) ChatStream(ctx context.Context, targets []Target, req provider.ChatRequest) (ChatStreamResult, error) {
	if len(targets) == 0 {
		return ChatStreamResult{}, errors.New("no providers available")
	}
	result := ChatStreamResult{}
	lastErr := error(nil)
	breakerOpen := error(nil)
	failures := make(map[string]int)
	reportedFailure := make(map[string]bool)

	for round := 0; round < maxAttempts(); round++ {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		for _, tgt := range targets {
			if len(result.Attempts) >= maxAttempts() {
				break
			}
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			key := streamBreakerKey("chat", tgt)
			skipBreaker := tgt.skipBreaker()
			var permit breakerPermit
			if !skipBreaker {
				var ok bool
				permit, ok = r.breaker.acquire(key, time.Now())
				if !ok {
					if breakerOpen == nil {
						breakerOpen = fmt.Errorf("provider %s circuit open for chat (model %s); retry shortly", tgt.Provider.Name(), tgt.Model)
					}
					continue
				}
			}
			if failures[key] > 0 {
				if err := waitRetry(ctx, failures[key]-1); err != nil {
					r.breaker.finish(permit, breakerNeutral, time.Now())
					return result, err
				}
			}

			attemptCtx, cancel := context.WithCancel(ctx)
			attemptReq := req
			attemptReq.Model = tgt.Model
			// The provider opens its HTTP stream synchronously, so this call can
			// block on response headers. Run it in a goroutine and apply the same
			// deadline to both opening the stream and receiving its first frame.
			ch, first, ok, err := r.firstChatFrame(attemptCtx, func(openCtx context.Context) (<-chan provider.StreamChunk, error) {
				return tgt.Provider.ChatStream(openCtx, attemptReq)
			})
			finishFailure := func() {
				if !reportedFailure[key] {
					reportedFailure[key] = true
					r.breaker.finish(permit, breakerFailure, time.Now())
				} else {
					r.breaker.finish(permit, breakerNeutral, time.Now())
				}
			}
			if err != nil {
				cancel()
				result.Attempts = append(result.Attempts, StreamAttempt{Provider: tgt.Provider.Name(), Model: tgt.Model, Err: err})
				if ctx.Err() != nil {
					r.breaker.finish(permit, breakerNeutral, time.Now())
					return result, ctx.Err()
				}
				if errors.Is(err, provider.ErrUnsupported) {
					r.breaker.finish(permit, breakerNeutral, time.Now())
					continue
				}
				if !provider.IsRetryable(err) {
					r.breaker.finish(permit, breakerNeutral, time.Now())
					return result, err
				}
				failures[key]++
				finishFailure()
				lastErr = err
				continue
			}

			if !ok || !chatChunkStarted(first) {
				cancel()
				err := io.ErrUnexpectedEOF
				result.Attempts = append(result.Attempts, StreamAttempt{Provider: tgt.Provider.Name(), Model: tgt.Model, Err: err})
				failures[key]++
				finishFailure()
				lastErr = err
				continue
			}

			result.Attempts = append(result.Attempts, StreamAttempt{Provider: tgt.Provider.Name(), Model: tgt.Model})
			result.Target = tgt
			result.Chunks = relayChat(ctx, cancel, r.breaker, permit, first, ch)
			return result, nil
		}
	}

	if lastErr == nil {
		if breakerOpen != nil {
			lastErr = breakerOpen
		} else {
			lastErr = errors.New("all streaming providers are temporarily unavailable")
		}
	}
	return result, lastErr
}

func (r *StreamRouter) ResponsesStream(ctx context.Context, targets []Target, req provider.ResponsesRequest) (ResponsesStreamResult, error) {
	if len(targets) == 0 {
		return ResponsesStreamResult{}, errors.New("no providers available")
	}
	result := ResponsesStreamResult{}
	lastErr := error(nil)
	breakerOpen := error(nil)
	failures := make(map[string]int)
	reportedFailure := make(map[string]bool)

	for round := 0; round < maxAttempts(); round++ {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		for _, tgt := range targets {
			if len(result.Attempts) >= maxAttempts() {
				break
			}
			if ctx.Err() != nil {
				return result, ctx.Err()
			}
			rp, ok := tgt.Provider.(provider.ResponsesProvider)
			if !ok {
				continue
			}
			key := streamBreakerKey("responses", tgt)
			skipBreaker := tgt.skipBreaker()
			var permit breakerPermit
			if !skipBreaker {
				var ok bool
				permit, ok = r.breaker.acquire(key, time.Now())
				if !ok {
					if breakerOpen == nil {
						breakerOpen = fmt.Errorf("provider %s circuit open for responses (model %s); retry shortly", tgt.Provider.Name(), tgt.Model)
					}
					continue
				}
			}
			if failures[key] > 0 {
				if err := waitRetry(ctx, failures[key]-1); err != nil {
					r.breaker.finish(permit, breakerNeutral, time.Now())
					return result, err
				}
			}

			attemptCtx, cancel := context.WithCancel(ctx)
			attemptReq := req
			attemptReq.Model = tgt.Model
			ch, first, ok, err := r.firstResponsesFrame(attemptCtx, func(openCtx context.Context) (<-chan provider.ResponsesChunk, error) {
				return rp.ResponsesStream(openCtx, attemptReq)
			})
			finishFailure := func() {
				if !reportedFailure[key] {
					reportedFailure[key] = true
					r.breaker.finish(permit, breakerFailure, time.Now())
				} else {
					r.breaker.finish(permit, breakerNeutral, time.Now())
				}
			}
			if err != nil {
				cancel()
				result.Attempts = append(result.Attempts, StreamAttempt{Provider: tgt.Provider.Name(), Model: tgt.Model, Err: err})
				if ctx.Err() != nil {
					r.breaker.finish(permit, breakerNeutral, time.Now())
					return result, ctx.Err()
				}
				if errors.Is(err, provider.ErrUnsupported) {
					r.breaker.finish(permit, breakerNeutral, time.Now())
					continue
				}
				if !provider.IsRetryable(err) {
					r.breaker.finish(permit, breakerNeutral, time.Now())
					return result, err
				}
				failures[key]++
				finishFailure()
				lastErr = err
				continue
			}

			if !ok || !responsesChunkStarted(first) {
				cancel()
				err := io.ErrUnexpectedEOF
				result.Attempts = append(result.Attempts, StreamAttempt{Provider: tgt.Provider.Name(), Model: tgt.Model, Err: err})
				failures[key]++
				finishFailure()
				lastErr = err
				continue
			}

			result.Attempts = append(result.Attempts, StreamAttempt{Provider: tgt.Provider.Name(), Model: tgt.Model})
			result.Target = tgt
			result.Chunks = relayResponses(ctx, cancel, r.breaker, permit, first, ch)
			return result, nil
		}
	}

	if lastErr == nil {
		if breakerOpen != nil {
			lastErr = breakerOpen
		} else {
			lastErr = errors.New("no streaming provider supports the responses API")
		}
	}
	return result, lastErr
}

// streamBreakerKey scopes a circuit to one provider AND one model. A single
// model failing (quota, model-specific upstream error) must not open the
// circuit for every other model served by the same provider.
func streamBreakerKey(protocol string, tgt Target) string {
	if tgt.Model == "" {
		return protocol + ":" + tgt.Provider.Name()
	}
	return protocol + ":" + tgt.Provider.Name() + ":" + tgt.Model
}

func (t Target) skipBreaker() bool {
	if p, ok := t.Provider.(interface{ SkipCircuitBreaker() bool }); ok {
		return p.SkipCircuitBreaker()
	}
	return false
}

func maxAttempts() int {
	if MaxAttempts < 1 {
		return 1
	}
	return MaxAttempts
}

func waitRetry(ctx context.Context, exponent int) error {
	if exponent < 0 {
		exponent = 0
	}
	if exponent > 10 {
		exponent = 10
	}
	delay := RetryBackoff << exponent
	if delay <= 0 {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
		return nil
	}
}

type chatOpenResult struct {
	ch  <-chan provider.StreamChunk
	err error
}

type responsesOpenResult struct {
	ch  <-chan provider.ResponsesChunk
	err error
}

// firstChatFrame opens the upstream stream and reads its first frame under one
// deadline. It returns as soon as a frame arrives; the caller then owns the
// attempt context and may keep the stream running indefinitely.
func (r *StreamRouter) firstChatFrame(ctx context.Context, open func(context.Context) (<-chan provider.StreamChunk, error)) (<-chan provider.StreamChunk, provider.StreamChunk, bool, error) {
	waitCtx, cancelWait := r.firstFrameContext(ctx)
	defer cancelWait()

	opened := make(chan chatOpenResult, 1)
	go func() {
		ch, err := open(ctx)
		opened <- chatOpenResult{ch: ch, err: err}
	}()

	var ch <-chan provider.StreamChunk
	select {
	case res := <-opened:
		if res.err != nil {
			return nil, provider.StreamChunk{}, false, res.err
		}
		ch = res.ch
	case <-waitCtx.Done():
		if ctx.Err() != nil {
			return nil, provider.StreamChunk{}, false, ctx.Err()
		}
		return nil, provider.StreamChunk{}, false, ErrStreamFirstFrameTimeout
	}
	if ch == nil {
		return nil, provider.StreamChunk{}, false, errors.New("provider returned a nil stream")
	}

	chunk, ok, err := readChat(waitCtx, ch)
	if ctx.Err() != nil {
		return ch, chunk, ok, ctx.Err()
	}
	if waitCtx.Err() == context.DeadlineExceeded && (err != nil || !chatChunkStarted(chunk)) {
		return ch, chunk, ok, ErrStreamFirstFrameTimeout
	}
	return ch, chunk, ok, err
}

// firstResponsesFrame mirrors firstChatFrame for the Responses API.
func (r *StreamRouter) firstResponsesFrame(ctx context.Context, open func(context.Context) (<-chan provider.ResponsesChunk, error)) (<-chan provider.ResponsesChunk, provider.ResponsesChunk, bool, error) {
	waitCtx, cancelWait := r.firstFrameContext(ctx)
	defer cancelWait()

	opened := make(chan responsesOpenResult, 1)
	go func() {
		ch, err := open(ctx)
		opened <- responsesOpenResult{ch: ch, err: err}
	}()

	var ch <-chan provider.ResponsesChunk
	select {
	case res := <-opened:
		if res.err != nil {
			return nil, provider.ResponsesChunk{}, false, res.err
		}
		ch = res.ch
	case <-waitCtx.Done():
		if ctx.Err() != nil {
			return nil, provider.ResponsesChunk{}, false, ctx.Err()
		}
		return nil, provider.ResponsesChunk{}, false, ErrStreamFirstFrameTimeout
	}
	if ch == nil {
		return nil, provider.ResponsesChunk{}, false, errors.New("provider returned a nil stream")
	}

	chunk, ok, err := readResponses(waitCtx, ch)
	if ctx.Err() != nil {
		return ch, chunk, ok, ctx.Err()
	}
	if waitCtx.Err() == context.DeadlineExceeded && (err != nil || !responsesChunkStarted(chunk)) {
		return ch, chunk, ok, ErrStreamFirstFrameTimeout
	}
	return ch, chunk, ok, err
}

func (r *StreamRouter) firstFrameContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if r.firstFrameTimeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, r.firstFrameTimeout)
}

func readChat(ctx context.Context, ch <-chan provider.StreamChunk) (provider.StreamChunk, bool, error) {
	select {
	case <-ctx.Done():
		return provider.StreamChunk{}, false, ctx.Err()
	case chunk, ok := <-ch:
		if !ok {
			return provider.StreamChunk{}, false, io.ErrUnexpectedEOF
		}
		return chunk, true, chunk.Err
	}
}

func readResponses(ctx context.Context, ch <-chan provider.ResponsesChunk) (provider.ResponsesChunk, bool, error) {
	select {
	case <-ctx.Done():
		return provider.ResponsesChunk{}, false, ctx.Err()
	case chunk, ok := <-ch:
		if !ok {
			return provider.ResponsesChunk{}, false, io.ErrUnexpectedEOF
		}
		return chunk, true, chunk.Err
	}
}

func chatChunkStarted(chunk provider.StreamChunk) bool {
	return chunk.Raw != "" || chunk.Content != "" || (chunk.Err == nil && !chunk.Done)
}

func responsesChunkStarted(chunk provider.ResponsesChunk) bool {
	return chunk.Raw != "" || len(chunk.Final) > 0 || (chunk.Err == nil && !chunk.Done)
}

// relayChat forwards a committed stream to the client and settles the breaker
// when the stream actually ends. A clean Done is a success; an error, a missing
// terminal frame, or an EOF without a terminal frame is a failure. Client
// cancellation is neutral because it says nothing about upstream health.
func relayChat(ctx context.Context, cancel context.CancelFunc, breaker *streamBreaker, permit breakerPermit, first provider.StreamChunk, rest <-chan provider.StreamChunk) <-chan provider.StreamChunk {
	out := make(chan provider.StreamChunk)
	go func() {
		defer close(out)
		defer cancel()
		outcome := breakerNeutral
		defer func() { breaker.finish(permit, outcome, time.Now()) }()

		forward := func(chunk provider.StreamChunk) bool {
			if !sendChat(ctx, out, chunk) {
				return false
			}
			if chunk.Done {
				if chunk.Err != nil {
					outcome = breakerFailure
				} else {
					outcome = breakerSuccess
				}
				return false
			}
			if chunk.Err != nil {
				outcome = breakerFailure
				return false
			}
			return true
		}

		if !forward(first) {
			return
		}
		for {
			select {
			case <-ctx.Done():
				return
			case chunk, ok := <-rest:
				if !ok {
					if sendChat(ctx, out, provider.StreamChunk{Done: true, Err: io.ErrUnexpectedEOF}) {
						outcome = breakerFailure
					}
					return
				}
				if !forward(chunk) {
					return
				}
			}
		}
	}()
	return out
}

func sendChat(ctx context.Context, out chan<- provider.StreamChunk, chunk provider.StreamChunk) bool {
	select {
	case out <- chunk:
		return true
	case <-ctx.Done():
		return false
	}
}

// relayResponses mirrors relayChat for the Responses API.
func relayResponses(ctx context.Context, cancel context.CancelFunc, breaker *streamBreaker, permit breakerPermit, first provider.ResponsesChunk, rest <-chan provider.ResponsesChunk) <-chan provider.ResponsesChunk {
	out := make(chan provider.ResponsesChunk)
	go func() {
		defer close(out)
		defer cancel()
		outcome := breakerNeutral
		defer func() { breaker.finish(permit, outcome, time.Now()) }()

		forward := func(chunk provider.ResponsesChunk) bool {
			if !sendResponses(ctx, out, chunk) {
				return false
			}
			if chunk.Done {
				if chunk.Err != nil {
					outcome = breakerFailure
				} else {
					outcome = breakerSuccess
				}
				return false
			}
			if chunk.Err != nil {
				outcome = breakerFailure
				return false
			}
			return true
		}

		if !forward(first) {
			return
		}
		for {
			select {
			case <-ctx.Done():
				return
			case chunk, ok := <-rest:
				if !ok {
					if sendResponses(ctx, out, provider.ResponsesChunk{Done: true, Err: io.ErrUnexpectedEOF}) {
						outcome = breakerFailure
					}
					return
				}
				if !forward(chunk) {
					return
				}
			}
		}
	}()
	return out
}

func sendResponses(ctx context.Context, out chan<- provider.ResponsesChunk, chunk provider.ResponsesChunk) bool {
	select {
	case out <- chunk:
		return true
	case <-ctx.Done():
		return false
	}
}
