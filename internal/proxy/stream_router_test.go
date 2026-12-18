package proxy

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"llm-gateway/internal/provider"
)

type chatStreamFixture struct {
	fakeProvider
	open func(context.Context) (<-chan provider.StreamChunk, error)
}

func (p chatStreamFixture) ChatStream(ctx context.Context, req provider.ChatRequest) (<-chan provider.StreamChunk, error) {
	return p.open(ctx)
}

func chatChunks(chunks ...provider.StreamChunk) <-chan provider.StreamChunk {
	ch := make(chan provider.StreamChunk, len(chunks))
	for _, c := range chunks {
		ch <- c
	}
	close(ch)
	return ch
}

func TestChatFallsBackOnEOFBeforeFirstEvent(t *testing.T) {
	primary := chatStreamFixture{fakeProvider{name: "primary"}, func(context.Context) (<-chan provider.StreamChunk, error) {
		return chatChunks(provider.StreamChunk{Done: true, Err: io.ErrUnexpectedEOF}), nil
	}}
	backup := chatStreamFixture{fakeProvider{name: "backup"}, func(context.Context) (<-chan provider.StreamChunk, error) {
		return chatChunks(provider.StreamChunk{Content: "backup text"}, provider.StreamChunk{Done: true}), nil
	}}
	ch, used, err := StreamWithFailover(t.Context(), []Target{{primary, "p"}, {backup, "b"}}, provider.ChatRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var text string
	for c := range ch {
		if c.Err != nil {
			t.Fatalf("pre-frame error leaked to client: %v", c.Err)
		}
		text += c.Content
	}
	if used.Name() != "backup" || text != "backup text" {
		t.Fatalf("got %s/%q", used.Name(), text)
	}
}

func TestCommittedChatDoesNotReplayAfterToolMetadata(t *testing.T) {
	first := provider.StreamChunk{Raw: `{"choices":[{"delta":{"tool_calls":[{"index":0}]}}]}`}
	primary := chatStreamFixture{fakeProvider{name: "primary"}, func(context.Context) (<-chan provider.StreamChunk, error) {
		return chatChunks(first, provider.StreamChunk{Done: true, Err: io.ErrUnexpectedEOF}), nil
	}}
	backup := chatStreamFixture{fakeProvider{name: "backup"}, func(context.Context) (<-chan provider.StreamChunk, error) {
		t.Fatal("replayed a committed request")
		return nil, nil
	}}
	ch, _, err := StreamWithFailover(t.Context(), []Target{{primary, "p"}, {backup, "b"}}, provider.ChatRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got := <-ch; got != first {
		t.Fatalf("tool frame changed: %+v", got)
	}
	if got := <-ch; !errors.Is(got.Err, io.ErrUnexpectedEOF) {
		t.Fatalf("lost stream error: %+v", got)
	}
	for range ch {
	}
}

type responsesStreamFixture struct {
	fakeProvider
	open func(context.Context) (<-chan provider.ResponsesChunk, error)
}

func (p responsesStreamFixture) Responses(context.Context, provider.ResponsesRequest) (provider.ResponsesResult, error) {
	return provider.ResponsesResult{}, errors.New("not implemented")
}

func (p responsesStreamFixture) ResponsesStream(ctx context.Context, req provider.ResponsesRequest) (<-chan provider.ResponsesChunk, error) {
	return p.open(ctx)
}

func responsesChunks(chunks ...provider.ResponsesChunk) <-chan provider.ResponsesChunk {
	ch := make(chan provider.ResponsesChunk, len(chunks))
	for _, c := range chunks {
		ch <- c
	}
	close(ch)
	return ch
}

// silentChatStream accepts the request and then never sends a frame until the
// upstream context is canceled, mimicking a provider that hangs after headers.
func silentChatStream(name string, canceled chan<- struct{}) chatStreamFixture {
	return chatStreamFixture{fakeProvider{name: name}, func(ctx context.Context) (<-chan provider.StreamChunk, error) {
		ch := make(chan provider.StreamChunk)
		go func() {
			<-ctx.Done()
			close(canceled)
			close(ch)
		}()
		return ch, nil
	}}
}

func silentResponsesStream(name string, canceled chan<- struct{}) responsesStreamFixture {
	return responsesStreamFixture{fakeProvider{name: name}, func(ctx context.Context) (<-chan provider.ResponsesChunk, error) {
		ch := make(chan provider.ResponsesChunk)
		go func() {
			<-ctx.Done()
			close(canceled)
			close(ch)
		}()
		return ch, nil
	}}
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("%s did not happen", what)
	}
}

func TestChatFailsOverAfterSilentFirstFrameTimeout(t *testing.T) {
	fastRetry(t)
	canceled := make(chan struct{})
	router := NewStreamRouterWithFirstFrameTimeout(20 * time.Millisecond)
	primary := silentChatStream("timeout-chat-primary", canceled)
	backup := chatStreamFixture{fakeProvider{name: "timeout-chat-backup"}, func(context.Context) (<-chan provider.StreamChunk, error) {
		return chatChunks(provider.StreamChunk{Content: "backup text"}, provider.StreamChunk{Done: true}), nil
	}}

	result, err := router.ChatStream(context.Background(), []Target{{primary, "p"}, {backup, "b"}}, provider.ChatRequest{})
	if err != nil {
		t.Fatalf("silent primary should fail over: %v", err)
	}
	var text string
	for chunk := range result.Chunks {
		text += chunk.Content
	}
	if text != "backup text" || result.Target.Provider.Name() != "timeout-chat-backup" {
		t.Fatalf("unexpected stream: target=%s text=%q", result.Target.Provider.Name(), text)
	}
	if len(result.Attempts) != 2 || !errors.Is(result.Attempts[0].Err, ErrStreamFirstFrameTimeout) {
		t.Fatalf("first attempt must record the timeout: %+v", result.Attempts)
	}
	waitClosed(t, canceled, "timed-out upstream cancellation")

	key := streamBreakerKey("chat", Target{Provider: primary, Model: "p"})
	router.breaker.mu.Lock()
	failures := router.breaker.states[key].failures
	router.breaker.mu.Unlock()
	if failures != 1 {
		t.Fatalf("timeout must count as one breaker failure, got %d", failures)
	}
}

func TestResponsesFailsOverAfterSilentFirstFrameTimeout(t *testing.T) {
	fastRetry(t)
	canceled := make(chan struct{})
	router := NewStreamRouterWithFirstFrameTimeout(20 * time.Millisecond)
	primary := silentResponsesStream("timeout-responses-primary", canceled)
	backup := responsesStreamFixture{fakeProvider{name: "timeout-responses-backup"}, func(context.Context) (<-chan provider.ResponsesChunk, error) {
		return responsesChunks(provider.ResponsesChunk{Raw: "data: ok\n\n"}, provider.ResponsesChunk{Done: true, TotalTokens: 3}), nil
	}}

	result, err := router.ResponsesStream(context.Background(), []Target{{primary, "p"}, {backup, "b"}}, provider.ResponsesRequest{Stream: true})
	if err != nil {
		t.Fatalf("silent primary should fail over: %v", err)
	}
	var raw string
	var done provider.ResponsesChunk
	for chunk := range result.Chunks {
		if chunk.Done {
			done = chunk
			continue
		}
		raw += chunk.Raw
	}
	if raw != "data: ok\n\n" || done.TotalTokens != 3 || result.Target.Provider.Name() != "timeout-responses-backup" {
		t.Fatalf("unexpected stream: target=%s raw=%q done=%+v", result.Target.Provider.Name(), raw, done)
	}
	if len(result.Attempts) != 2 || !errors.Is(result.Attempts[0].Err, ErrStreamFirstFrameTimeout) {
		t.Fatalf("first attempt must record the timeout: %+v", result.Attempts)
	}
	waitClosed(t, canceled, "timed-out upstream cancellation")
}

func TestAllSilentChatTargetsReturnFirstFrameTimeout(t *testing.T) {
	fastRetry(t)
	old := MaxAttempts
	MaxAttempts = 1
	t.Cleanup(func() { MaxAttempts = old })

	canceled := make(chan struct{})
	router := NewStreamRouterWithFirstFrameTimeout(20 * time.Millisecond)
	silent := silentChatStream("timeout-chat-only", canceled)
	_, err := router.ChatStream(context.Background(), []Target{{silent, "m"}}, provider.ChatRequest{})
	if !errors.Is(err, ErrStreamFirstFrameTimeout) {
		t.Fatalf("want ErrStreamFirstFrameTimeout, got %v", err)
	}
	waitClosed(t, canceled, "timed-out upstream cancellation")
}

// A provider that emits its first frame immediately must not be cut off by the
// first-frame deadline, even if later frames arrive much more slowly.
func TestChatStreamPastFirstFrameOutlivesFirstFrameTimeout(t *testing.T) {
	router := NewStreamRouterWithFirstFrameTimeout(20 * time.Millisecond)
	slowTail := chatStreamFixture{fakeProvider{name: "slow-tail"}, func(ctx context.Context) (<-chan provider.StreamChunk, error) {
		ch := make(chan provider.StreamChunk)
		go func() {
			defer close(ch)
			send := func(c provider.StreamChunk) bool {
				select {
				case ch <- c:
					return true
				case <-ctx.Done():
					return false
				}
			}
			if !send(provider.StreamChunk{Content: "first"}) {
				return
			}
			select {
			case <-time.After(80 * time.Millisecond):
			case <-ctx.Done():
				return
			}
			if !send(provider.StreamChunk{Content: " second"}) {
				return
			}
			send(provider.StreamChunk{Done: true})
		}()
		return ch, nil
	}}

	result, err := router.ChatStream(context.Background(), []Target{{slowTail, "m"}}, provider.ChatRequest{})
	if err != nil {
		t.Fatalf("slow tail must keep streaming: %v", err)
	}
	var text string
	for chunk := range result.Chunks {
		text += chunk.Content
	}
	if text != "first second" {
		t.Fatalf("stream was cut off, got %q", text)
	}
}

func TestStreamRouterNonPositiveTimeoutFallsBackToDefault(t *testing.T) {
	for _, timeout := range []time.Duration{0, -time.Second} {
		router := NewStreamRouterWithFirstFrameTimeout(timeout)
		if router.firstFrameTimeout != defaultStreamFirstFrameTimeout {
			t.Fatalf("timeout %v should fall back to %v, got %v", timeout, defaultStreamFirstFrameTimeout, router.firstFrameTimeout)
		}
		if defaultStreamFirstFrameTimeout != 30*time.Second {
			t.Fatalf("production default must stay 30s, got %v", defaultStreamFirstFrameTimeout)
		}
	}
}

func breakerFailuresFor(r *StreamRouter, protocol string, tgt Target) int {
	key := streamBreakerKey(protocol, tgt)
	r.breaker.mu.Lock()
	defer r.breaker.mu.Unlock()
	if state := r.breaker.states[key]; state != nil {
		return state.failures
	}
	return 0
}

func drainChat(ch <-chan provider.StreamChunk) []provider.StreamChunk {
	var chunks []provider.StreamChunk
	for chunk := range ch {
		chunks = append(chunks, chunk)
	}
	return chunks
}

func drainResponses(ch <-chan provider.ResponsesChunk) []provider.ResponsesChunk {
	var chunks []provider.ResponsesChunk
	for chunk := range ch {
		chunks = append(chunks, chunk)
	}
	return chunks
}

// Opening the upstream stream itself can block on response headers. The
// first-frame budget must cover that phase too.
func TestChatFailsOverWhenOpeningStreamBlocksPastDeadline(t *testing.T) {
	fastRetry(t)
	canceled := make(chan struct{})
	router := NewStreamRouterWithFirstFrameTimeout(20 * time.Millisecond)
	primary := chatStreamFixture{fakeProvider{name: "blocked-open"}, func(ctx context.Context) (<-chan provider.StreamChunk, error) {
		<-ctx.Done()
		close(canceled)
		return nil, ctx.Err()
	}}
	backup := chatStreamFixture{fakeProvider{name: "blocked-open-backup"}, func(context.Context) (<-chan provider.StreamChunk, error) {
		return chatChunks(provider.StreamChunk{Content: "backup text"}, provider.StreamChunk{Done: true}), nil
	}}

	result, err := router.ChatStream(context.Background(), []Target{{primary, "p"}, {backup, "b"}}, provider.ChatRequest{})
	if err != nil {
		t.Fatalf("blocked open should fail over: %v", err)
	}
	var text string
	for chunk := range result.Chunks {
		text += chunk.Content
	}
	if text != "backup text" || result.Target.Provider.Name() != "blocked-open-backup" {
		t.Fatalf("unexpected stream: target=%s text=%q", result.Target.Provider.Name(), text)
	}
	if len(result.Attempts) != 2 || !errors.Is(result.Attempts[0].Err, ErrStreamFirstFrameTimeout) {
		t.Fatalf("blocked open must record the timeout: %+v", result.Attempts)
	}
	waitClosed(t, canceled, "blocked open cancellation")
}

// Opening the stream and waiting for the first frame share one deadline.
func TestChatFirstFrameDeadlineIncludesOpenTime(t *testing.T) {
	fastRetry(t)
	router := NewStreamRouterWithFirstFrameTimeout(25 * time.Millisecond)
	primary := chatStreamFixture{fakeProvider{name: "slow-open-and-frame"}, func(ctx context.Context) (<-chan provider.StreamChunk, error) {
		select {
		case <-time.After(15 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		ch := make(chan provider.StreamChunk)
		go func() {
			defer close(ch)
			select {
			case <-time.After(60 * time.Millisecond):
			case <-ctx.Done():
				return
			}
			select {
			case ch <- provider.StreamChunk{Content: "too late"}:
			case <-ctx.Done():
			}
		}()
		return ch, nil
	}}
	backup := chatStreamFixture{fakeProvider{name: "shared-deadline-backup"}, func(context.Context) (<-chan provider.StreamChunk, error) {
		return chatChunks(provider.StreamChunk{Content: "backup"}, provider.StreamChunk{Done: true}), nil
	}}

	result, err := router.ChatStream(context.Background(), []Target{{primary, "p"}, {backup, "b"}}, provider.ChatRequest{})
	if err != nil {
		t.Fatalf("slow open and frame should fail over: %v", err)
	}
	if got := drainChat(result.Chunks); len(got) != 2 || got[0].Content != "backup" {
		t.Fatalf("unexpected fallback stream: %+v", got)
	}
	if len(result.Attempts) != 2 || !errors.Is(result.Attempts[0].Err, ErrStreamFirstFrameTimeout) {
		t.Fatalf("shared deadline must time out the first attempt: %+v", result.Attempts)
	}
}

func TestChatUnexpectedEOFAfterFirstFrameProducesErrorAndBreakerFailure(t *testing.T) {
	router := newStreamRouter(3, time.Minute)
	primary := chatStreamFixture{fakeProvider{name: "midstream-eof"}, func(context.Context) (<-chan provider.StreamChunk, error) {
		return chatChunks(provider.StreamChunk{Content: "partial"}), nil
	}}
	tgt := Target{Provider: primary, Model: "m"}

	result, err := router.ChatStream(context.Background(), []Target{tgt}, provider.ChatRequest{})
	if err != nil {
		t.Fatal(err)
	}
	chunks := drainChat(result.Chunks)
	if len(chunks) != 2 || chunks[0].Content != "partial" {
		t.Fatalf("unexpected chunks: %+v", chunks)
	}
	if !chunks[1].Done || !errors.Is(chunks[1].Err, io.ErrUnexpectedEOF) {
		t.Fatalf("terminal chunk must report unexpected EOF: %+v", chunks[1])
	}
	if got := breakerFailuresFor(router, "chat", tgt); got != 1 {
		t.Fatalf("mid-stream EOF must count as a breaker failure, got %d", got)
	}
}

func TestChatCleanDoneClearsBreakerFailures(t *testing.T) {
	router := newStreamRouter(3, time.Minute)
	primary := chatStreamFixture{fakeProvider{name: "recovered-chat"}, func(context.Context) (<-chan provider.StreamChunk, error) {
		return chatChunks(provider.StreamChunk{Content: "ok"}, provider.StreamChunk{Done: true}), nil
	}}
	tgt := Target{Provider: primary, Model: "m"}
	key := streamBreakerKey("chat", tgt)
	for i := 0; i < 2; i++ {
		router.breaker.finish(mustAcquireBreaker(t, router.breaker, key, time.Now()), breakerFailure, time.Now())
	}
	if got := breakerFailuresFor(router, "chat", tgt); got != 2 {
		t.Fatalf("setup failures = %d, want 2", got)
	}

	result, err := router.ChatStream(context.Background(), []Target{tgt}, provider.ChatRequest{})
	if err != nil {
		t.Fatal(err)
	}
	drainChat(result.Chunks)
	if got := breakerFailuresFor(router, "chat", tgt); got != 0 {
		t.Fatalf("clean Done must reset failures, got %d", got)
	}
}

func TestChatClientCancelSettlesBreakerNeutral(t *testing.T) {
	router := newStreamRouter(3, time.Minute)
	started := make(chan struct{})
	primary := chatStreamFixture{fakeProvider{name: "cancel-chat"}, func(ctx context.Context) (<-chan provider.StreamChunk, error) {
		ch := make(chan provider.StreamChunk)
		go func() {
			defer close(ch)
			select {
			case ch <- provider.StreamChunk{Content: "first"}:
			case <-ctx.Done():
				return
			}
			close(started)
			<-ctx.Done()
		}()
		return ch, nil
	}}
	tgt := Target{Provider: primary, Model: "m"}
	key := streamBreakerKey("chat", tgt)
	router.breaker.finish(mustAcquireBreaker(t, router.breaker, key, time.Now()), breakerFailure, time.Now())

	ctx, cancel := context.WithCancel(context.Background())
	result, err := router.ChatStream(ctx, []Target{tgt}, provider.ChatRequest{})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not start")
	}
	cancel()
	drainChat(result.Chunks)
	if got := breakerFailuresFor(router, "chat", tgt); got != 1 {
		t.Fatalf("client cancel must not change breaker state, got %d", got)
	}
}

func TestChatEmptyTerminalFrameFallsBackInsteadOfCommitting(t *testing.T) {
	fastRetry(t)
	router := NewStreamRouterWithFirstFrameTimeout(time.Second)
	primary := chatStreamFixture{fakeProvider{name: "empty-terminal"}, func(context.Context) (<-chan provider.StreamChunk, error) {
		return chatChunks(provider.StreamChunk{Done: true}), nil
	}}
	backup := chatStreamFixture{fakeProvider{name: "empty-terminal-backup"}, func(context.Context) (<-chan provider.StreamChunk, error) {
		return chatChunks(provider.StreamChunk{Content: "real answer"}, provider.StreamChunk{Done: true}), nil
	}}

	result, err := router.ChatStream(context.Background(), []Target{{primary, "p"}, {backup, "b"}}, provider.ChatRequest{})
	if err != nil {
		t.Fatal(err)
	}
	var text string
	for chunk := range result.Chunks {
		text += chunk.Content
	}
	if text != "real answer" || result.Target.Provider.Name() != "empty-terminal-backup" {
		t.Fatalf("empty terminal must fall back: target=%s text=%q", result.Target.Provider.Name(), text)
	}
	if len(result.Attempts) != 2 || !errors.Is(result.Attempts[0].Err, io.ErrUnexpectedEOF) {
		t.Fatalf("empty terminal must be retryable: %+v", result.Attempts)
	}
}

func TestResponsesEmptyTerminalFrameFallsBackInsteadOfCommitting(t *testing.T) {
	fastRetry(t)
	router := NewStreamRouterWithFirstFrameTimeout(time.Second)
	primary := responsesStreamFixture{fakeProvider{name: "empty-responses-terminal"}, func(context.Context) (<-chan provider.ResponsesChunk, error) {
		return responsesChunks(provider.ResponsesChunk{Done: true}), nil
	}}
	backup := responsesStreamFixture{fakeProvider{name: "empty-responses-backup"}, func(context.Context) (<-chan provider.ResponsesChunk, error) {
		return responsesChunks(provider.ResponsesChunk{Raw: "data: ok\n\n"}, provider.ResponsesChunk{Done: true, TotalTokens: 2}), nil
	}}

	result, err := router.ResponsesStream(context.Background(), []Target{{primary, "p"}, {backup, "b"}}, provider.ResponsesRequest{Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	chunks := drainResponses(result.Chunks)
	if len(chunks) != 2 || chunks[0].Raw != "data: ok\n\n" || result.Target.Provider.Name() != "empty-responses-backup" {
		t.Fatalf("empty responses terminal must fall back: target=%s chunks=%+v", result.Target.Provider.Name(), chunks)
	}
	if len(result.Attempts) != 2 || !errors.Is(result.Attempts[0].Err, io.ErrUnexpectedEOF) {
		t.Fatalf("empty responses terminal must be retryable: %+v", result.Attempts)
	}
}

func TestResponsesUnexpectedEOFAfterFirstFrameProducesErrorAndBreakerFailure(t *testing.T) {
	router := newStreamRouter(3, time.Minute)
	primary := responsesStreamFixture{fakeProvider{name: "responses-midstream-eof"}, func(context.Context) (<-chan provider.ResponsesChunk, error) {
		return responsesChunks(provider.ResponsesChunk{Raw: "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n"}), nil
	}}
	tgt := Target{Provider: primary, Model: "m"}

	result, err := router.ResponsesStream(context.Background(), []Target{tgt}, provider.ResponsesRequest{Stream: true})
	if err != nil {
		t.Fatal(err)
	}
	chunks := drainResponses(result.Chunks)
	if len(chunks) != 2 || chunks[0].Raw == "" {
		t.Fatalf("unexpected chunks: %+v", chunks)
	}
	if !chunks[1].Done || !errors.Is(chunks[1].Err, io.ErrUnexpectedEOF) {
		t.Fatalf("terminal chunk must report unexpected EOF: %+v", chunks[1])
	}
	if got := breakerFailuresFor(router, "responses", tgt); got != 1 {
		t.Fatalf("responses mid-stream EOF must count as a breaker failure, got %d", got)
	}
}

// A non-retryable client error must be returned as-is without consuming the
// circuit breaker, and without being retried against another provider.
func TestChatClientErrorDoesNotTripBreaker(t *testing.T) {
	fastRetry(t)
	router := newStreamRouter(1, time.Minute)
	primary := chatStreamFixture{fakeProvider{name: "chat-400"}, func(context.Context) (<-chan provider.StreamChunk, error) {
		return nil, provider.NewStatusError("chat-400", 400, "bad request")
	}}
	tgt := Target{Provider: primary, Model: "m"}

	result, err := router.ChatStream(context.Background(), []Target{tgt}, provider.ChatRequest{})
	var pe *provider.Error
	if !errors.As(err, &pe) || pe.StatusCode != 400 {
		t.Fatalf("want 400 provider error, got %v", err)
	}
	if len(result.Attempts) != 1 {
		t.Fatalf("client errors must not be retried: %+v", result.Attempts)
	}
	if got := breakerFailuresFor(router, "chat", tgt); got != 0 {
		t.Fatalf("client error must not count as a breaker failure, got %d", got)
	}
	if _, ok := router.breaker.acquire(streamBreakerKey("chat", tgt), time.Now()); !ok {
		t.Fatal("client error must not open the circuit")
	}
}

func TestResponsesClientErrorDoesNotTripBreaker(t *testing.T) {
	fastRetry(t)
	router := newStreamRouter(1, time.Minute)
	primary := responsesStreamFixture{fakeProvider{name: "responses-400"}, func(context.Context) (<-chan provider.ResponsesChunk, error) {
		return nil, provider.NewStatusError("responses-400", 400, "bad request")
	}}
	tgt := Target{Provider: primary, Model: "m"}

	result, err := router.ResponsesStream(context.Background(), []Target{tgt}, provider.ResponsesRequest{Stream: true})
	var pe *provider.Error
	if !errors.As(err, &pe) || pe.StatusCode != 400 {
		t.Fatalf("want 400 provider error, got %v", err)
	}
	if len(result.Attempts) != 1 {
		t.Fatalf("client errors must not be retried: %+v", result.Attempts)
	}
	if got := breakerFailuresFor(router, "responses", tgt); got != 0 {
		t.Fatalf("client error must not count as a breaker failure, got %d", got)
	}
	if _, ok := router.breaker.acquire(streamBreakerKey("responses", tgt), time.Now()); !ok {
		t.Fatal("client error must not open the circuit")
	}
}

// A circuit tripped by one model must not block other models served by the
// same provider. When a request is skipped because its own circuit is open,
// the error must say so instead of claiming no provider supports the protocol.
func TestResponsesBreakerIsScopedPerModel(t *testing.T) {
	fastRetry(t)
	router := newStreamRouter(1, time.Minute)
	fail := true
	primary := responsesStreamFixture{fakeProvider{name: "primary"}, func(context.Context) (<-chan provider.ResponsesChunk, error) {
		if fail {
			return nil, provider.NewStatusError("primary", 503, "boom")
		}
		return responsesChunks(provider.ResponsesChunk{Raw: "data: ok\n\n"}, provider.ResponsesChunk{Done: true}), nil
	}}

	first := Target{Provider: primary, Model: "m1"}
	if _, err := router.ResponsesStream(context.Background(), []Target{first}, provider.ResponsesRequest{Stream: true}); err == nil {
		t.Fatal("m1 should fail and open its circuit")
	}
	if _, err := router.ResponsesStream(context.Background(), []Target{first}, provider.ResponsesRequest{Stream: true}); err == nil || !strings.Contains(err.Error(), "circuit open") {
		t.Fatalf("want circuit-open error for m1, got %v", err)
	}

	fail = false
	second := Target{Provider: primary, Model: "m2"}
	result, err := router.ResponsesStream(context.Background(), []Target{second}, provider.ResponsesRequest{Stream: true})
	if err != nil {
		t.Fatalf("m2 must not be blocked by m1's circuit: %v", err)
	}
	for range result.Chunks {
	}
}

type skipBreakerResponsesFixture struct {
	responsesStreamFixture
}

func (skipBreakerResponsesFixture) SkipCircuitBreaker() bool { return true }

func TestResponsesSkipBreakerDoesNotOpenCircuit(t *testing.T) {
	fastRetry(t)
	router := newStreamRouter(1, time.Minute)
	var hits int
	upstream := skipBreakerResponsesFixture{responsesStreamFixture{fakeProvider{name: "cockpit"}, func(context.Context) (<-chan provider.ResponsesChunk, error) {
		hits++
		if hits <= 2 {
			return nil, provider.NewStatusError("cockpit", 502, "transient")
		}
		return responsesChunks(provider.ResponsesChunk{Raw: "data: ok\n\n"}, provider.ResponsesChunk{Done: true}), nil
	}}}

	res, err := router.ResponsesStream(context.Background(), []Target{{upstream, "gpt-6.3-astra"}}, provider.ResponsesRequest{Stream: true})
	if err != nil {
		t.Fatalf("SkipBreaker target must recover within retries instead of opening circuit: %v", err)
	}
	drainResponses(res.Chunks)
	if hits != 3 {
		t.Fatalf("want 3 attempts reaching upstream, got %d", hits)
	}
	if len(router.BreakerSnapshot()) != 0 {
		t.Fatalf("SkipBreaker target must not populate breaker state, got %+v", router.BreakerSnapshot())
	}
}

func TestResponsesRetriesInSingleRequestCountOnceAgainstBreaker(t *testing.T) {
	fastRetry(t)
	router := newStreamRouter(2, time.Minute)
	primary := responsesStreamFixture{fakeProvider{name: "single-count"}, func(context.Context) (<-chan provider.ResponsesChunk, error) {
		return nil, provider.NewStatusError("single-count", 503, "down")
	}}
	tgt := Target{Provider: primary, Model: "m"}

	if _, err := router.ResponsesStream(context.Background(), []Target{tgt}, provider.ResponsesRequest{Stream: true}); err == nil {
		t.Fatal("expected error")
	}
	if got := breakerFailuresFor(router, "responses", tgt); got != 1 {
		t.Fatalf("multiple retries in one request must count once against breaker, got %d", got)
	}
}
