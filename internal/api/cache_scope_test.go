package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"

	"llm-gateway/internal/config"
)

// embeddingUpstream serves a constant embedding so any two semantic lookups
// would match each other. That makes the test detect scope leaks: if history or
// generation parameters were left out of the scope, the second distinct request
// would be served from cache instead of reaching the chat endpoint.
func embeddingUpstream(t *testing.T) (*httptest.Server, func() int) {
	t.Helper()
	var mu sync.Mutex
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/embeddings"):
			_, _ = io.WriteString(w, `{"data":[{"embedding":[1,0]}]}`)
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			fmt.Fprintf(w, `{"model":"deepseek-chat","choices":[{"message":{"role":"assistant","content":"answer-%d"}}],"usage":{"prompt_tokens":7,"completion_tokens":5,"total_tokens":12}}`, n)
		default:
			http.NotFound(w, r)
		}
	}))
	return server, func() int {
		mu.Lock()
		defer mu.Unlock()
		return calls
	}
}

func sendChat(t *testing.T, r http.Handler, body string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer tok")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d body=%q", w.Code, w.Body.String())
	}
	var payload struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil || len(payload.Choices) == 0 {
		t.Fatalf("invalid response: %v; body=%q", err, w.Body.String())
	}
	return payload.Choices[0].Message.Content
}

func TestSemanticCacheDoesNotCrossConversationHistory(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream, chatCalls := embeddingUpstream(t)
	defer upstream.Close()

	s := config.Settings{
		GatewayToken: "tok", DBPath: "file:semantic_history?mode=memory&cache=shared", BudgetMonthlyLimit: 100,
		Providers: []config.ProviderConfig{{Name: "up", BaseURL: upstream.URL, APIKey: "k", Model: "deepseek-chat", EmbedModel: "embed"}},
	}
	r := NewRouter(s)

	first := sendChat(t, r, `{"model":"deepseek-chat","messages":[{"role":"user","content":"project A"},{"role":"assistant","content":"ok"},{"role":"user","content":"summarize it"}]}`)
	second := sendChat(t, r, `{"model":"deepseek-chat","messages":[{"role":"user","content":"project B"},{"role":"assistant","content":"ok"},{"role":"user","content":"summarize it"}]}`)

	if got := chatCalls(); got != 2 {
		t.Fatalf("different histories must not share a cache entry, chat calls = %d", got)
	}
	if first == second {
		t.Fatalf("different histories returned the same cached answer %q", first)
	}
}

func TestCacheSeparatesGenerationParameters(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream, chatCalls := embeddingUpstream(t)
	defer upstream.Close()

	s := config.Settings{
		GatewayToken: "tok", DBPath: "file:semantic_params?mode=memory&cache=shared", BudgetMonthlyLimit: 100,
		Providers: []config.ProviderConfig{{Name: "up", BaseURL: upstream.URL, APIKey: "k", Model: "deepseek-chat", EmbedModel: "embed"}},
	}
	r := NewRouter(s)

	sendChat(t, r, `{"model":"deepseek-chat","messages":[{"role":"user","content":"write a haiku"}],"max_tokens":16}`)
	sendChat(t, r, `{"model":"deepseek-chat","messages":[{"role":"user","content":"write a haiku"}],"max_tokens":256}`)

	if got := chatCalls(); got != 2 {
		t.Fatalf("requests with different max_tokens must not share a cache entry, chat calls = %d", got)
	}
}

func TestCacheReusesIdenticalRequestWithinSameHistory(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream, chatCalls := embeddingUpstream(t)
	defer upstream.Close()

	s := config.Settings{
		GatewayToken: "tok", DBPath: "file:semantic_reuse?mode=memory&cache=shared", BudgetMonthlyLimit: 100,
		Providers: []config.ProviderConfig{{Name: "up", BaseURL: upstream.URL, APIKey: "k", Model: "deepseek-chat", EmbedModel: "embed"}},
	}
	r := NewRouter(s)

	body := `{"model":"deepseek-chat","messages":[{"role":"user","content":"project A"},{"role":"user","content":"summarize it"}]}`
	first := sendChat(t, r, body)
	second := sendChat(t, r, body)

	if got := chatCalls(); got != 1 {
		t.Fatalf("identical request should be cached, chat calls = %d", got)
	}
	if first != second {
		t.Fatalf("cache hit must return the same answer, got %q then %q", first, second)
	}
}

func TestCacheBypassesMultiChoiceAndLogprobs(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream, chatCalls := embeddingUpstream(t)
	defer upstream.Close()

	s := config.Settings{
		GatewayToken: "tok", DBPath: "file:cache_shape?mode=memory&cache=shared", BudgetMonthlyLimit: 100,
		Providers: []config.ProviderConfig{{Name: "up", BaseURL: upstream.URL, APIKey: "k", Model: "deepseek-chat", EmbedModel: "embed"}},
	}
	r := NewRouter(s)

	multi := `{"model":"deepseek-chat","messages":[{"role":"user","content":"two options"}],"n":2}`
	sendChat(t, r, multi)
	sendChat(t, r, multi)
	if got := chatCalls(); got != 2 {
		t.Fatalf("n>1 requests must bypass cache, chat calls = %d", got)
	}

	logprobs := `{"model":"deepseek-chat","messages":[{"role":"user","content":"score this"}],"logprobs":true}`
	sendChat(t, r, logprobs)
	sendChat(t, r, logprobs)
	if got := chatCalls(); got != 4 {
		t.Fatalf("logprobs requests must bypass cache, chat calls = %d", got)
	}
}
