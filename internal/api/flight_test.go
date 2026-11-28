package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"llm-gateway/internal/config"
	"llm-gateway/internal/provider"
	"llm-gateway/internal/usage"
)

type stubProvider struct{ name string }

func (s stubProvider) Name() string { return s.name }
func (s stubProvider) Chat(context.Context, provider.ChatRequest) (provider.ChatResponse, error) {
	return provider.ChatResponse{}, errors.New("not used")
}
func (s stubProvider) ChatStream(context.Context, provider.ChatRequest) (<-chan provider.StreamChunk, error) {
	return nil, errors.New("not used")
}

type flightResult struct {
	resp   provider.ChatResponse
	shared bool
	err    error
}

func waitWaiters(t *testing.T, g *flightGroup, key string, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		g.mu.Lock()
		got := 0
		if call := g.calls[key]; call != nil {
			got = call.waiters
		}
		g.mu.Unlock()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d waiters, got %d", want, got)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestFlightGroupCoalescesConcurrentCalls(t *testing.T) {
	g := newFlightGroup()
	release := make(chan struct{})
	started := make(chan struct{})
	var calls int32
	fn := func() (provider.ChatResponse, error) {
		atomic.AddInt32(&calls, 1)
		close(started)
		<-release
		return provider.ChatResponse{Content: "shared"}, nil
	}

	leader := make(chan flightResult, 1)
	go func() {
		resp, shared, err := g.Do(context.Background(), "k", fn)
		leader <- flightResult{resp: resp, shared: shared, err: err}
	}()
	<-started

	const followers = 4
	followersOut := make(chan flightResult, followers)
	for i := 0; i < followers; i++ {
		go func() {
			resp, shared, err := g.Do(context.Background(), "k", fn)
			followersOut <- flightResult{resp: resp, shared: shared, err: err}
		}()
	}
	waitWaiters(t, g, "k", followers)
	close(release)

	got := <-leader
	if got.err != nil || got.shared {
		t.Fatalf("leader: shared=%v err=%v", got.shared, got.err)
	}
	for i := 0; i < followers; i++ {
		r := <-followersOut
		if r.err != nil {
			t.Fatalf("follower %d: %v", i, r.err)
		}
		if !r.shared {
			t.Fatalf("follower %d must report a shared result", i)
		}
		if r.resp.Content != "shared" {
			t.Fatalf("follower %d got %q", i, r.resp.Content)
		}
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("upstream function ran %d times, want 1", n)
	}
}

func TestFlightGroupRetriesWhenLeaderClientDisconnects(t *testing.T) {
	g := newFlightGroup()
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	defer cancelLeader()
	started := make(chan struct{})
	release := make(chan struct{})
	var calls int32
	fn := func() (provider.ChatResponse, error) {
		if atomic.AddInt32(&calls, 1) == 1 {
			close(started)
			<-release
			return provider.ChatResponse{}, leaderCtx.Err()
		}
		return provider.ChatResponse{Content: "second"}, nil
	}

	go func() { _, _, _ = g.Do(leaderCtx, "k", fn) }()
	<-started

	done := make(chan flightResult, 1)
	go func() {
		resp, shared, err := g.Do(context.Background(), "k", fn)
		done <- flightResult{resp: resp, shared: shared, err: err}
	}()
	waitWaiters(t, g, "k", 1)

	cancelLeader()
	close(release)

	r := <-done
	if r.err != nil {
		t.Fatalf("follower should retry after leader cancellation, got %v", r.err)
	}
	if r.resp.Content != "second" || r.shared {
		t.Fatalf("want follower to become leader of a fresh call, got %+v", r)
	}
	if n := atomic.LoadInt32(&calls); n != 2 {
		t.Fatalf("want two upstream calls (one canceled, one retried), got %d", n)
	}
}

func TestFlightGroupWaiterHonorsItsOwnContext(t *testing.T) {
	g := newFlightGroup()
	started := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	fn := func() (provider.ChatResponse, error) {
		close(started)
		<-release
		return provider.ChatResponse{}, nil
	}
	go func() { _, _, _ = g.Do(context.Background(), "k", fn) }()
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, _, err := g.Do(ctx, "k", fn); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiter must return its own deadline, got %v", err)
	}
}

// TestChatCoalescesConcurrentCacheMisses exercises the wiring end to end: while
// the leader is blocked inside the upstream call, a second identical request
// must wait for that answer instead of opening a second upstream request.
func TestChatCoalescesConcurrentCacheMisses(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var upstreamCalls int32
	entered := make(chan struct{})
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&upstreamCalls, 1) == 1 {
			close(entered)
			<-release
		}
		_, _ = io.WriteString(w, `{"model":"deepseek-chat","choices":[{"message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":7,"completion_tokens":5,"total_tokens":12}}`)
	}))
	defer upstream.Close()

	db := fmt.Sprintf("file:flight_coalesce_%d?mode=memory&cache=shared", time.Now().UnixNano())
	s := config.Settings{
		GatewayToken: "tok", DBPath: db, BudgetMonthlyLimit: 100,
		Providers: []config.ProviderConfig{{Name: "up", BaseURL: upstream.URL, APIKey: "k", Model: "deepseek-chat"}},
	}
	gw := httptest.NewServer(NewRouter(s))
	defer gw.Close()

	type result struct {
		status int
		body   string
		err    error
	}
	send := func() result {
		req, err := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"deepseek-chat","messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			return result{err: err}
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer tok")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return result{err: err}
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		return result{status: resp.StatusCode, body: string(body), err: err}
	}

	first := make(chan result, 1)
	go func() { first <- send() }()
	<-entered

	second := make(chan result, 1)
	go func() { second <- send() }()

	select {
	case r := <-second:
		t.Fatalf("second request returned before the leader finished upstream: %+v (upstream calls=%d)", r, atomic.LoadInt32(&upstreamCalls))
	case <-time.After(300 * time.Millisecond):
	}
	if n := atomic.LoadInt32(&upstreamCalls); n != 1 {
		t.Fatalf("upstream called %d times while leader is blocked, want 1", n)
	}

	close(release)
	r1, r2 := <-first, <-second
	for i, r := range []result{r1, r2} {
		if r.err != nil || r.status != http.StatusOK {
			t.Fatalf("request %d: status=%d err=%v body=%q", i, r.status, r.err, r.body)
		}
	}
	if r1.body != r2.body {
		t.Fatalf("coalesced responses differ:\nfirst:  %s\nsecond: %s", r1.body, r2.body)
	}
	if n := atomic.LoadInt32(&upstreamCalls); n != 1 {
		t.Fatalf("upstream called %d times for two identical requests, want 1", n)
	}

	var payload map[string]any
	if err := json.Unmarshal([]byte(r2.body), &payload); err != nil {
		t.Fatalf("invalid JSON body: %v", err)
	}

	repo, err := usage.NewSQLite(db)
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}
	defer repo.Close()
	recs, err := repo.List(context.Background(), 10)
	if err != nil {
		t.Fatalf("list usage: %v", err)
	}
	var paid, hits int
	for _, rec := range recs {
		if rec.CacheHit {
			hits++
		} else {
			paid++
		}
	}
	if paid != 1 || hits != 1 {
		t.Fatalf("want one paid and one cache-hit record, got paid=%d hits=%d: %+v", paid, hits, recs)
	}
	out := scrapeMetrics(gw.Config.Handler)
	if !strings.Contains(out, `gateway_cache_hits_total{layer="coalesced"} 1`) {
		t.Fatalf("missing coalesced cache metric in %s", out)
	}
}
