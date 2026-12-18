package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"llm-gateway/internal/config"
	"llm-gateway/internal/usage"
)

// paidAndCatchAll wires a paid provider first and an AnyModel subscription
// provider second: the order that used to make the catch-all swallow every slug.
func paidAndCatchAll(db, paidURL, subURL string) config.Settings {
	return config.Settings{
		GatewayToken: "tok", DBPath: db, BudgetMonthlyLimit: 100,
		Providers: []config.ProviderConfig{
			{Name: "deepseek", BaseURL: paidURL, APIKey: "k", Model: "deepseek-chat"},
			{Name: "chatgpt", Kind: "chatgpt", Subscription: true, AnyModel: true,
				BaseURL: subURL, APIKey: "tok-oauth", Model: "gpt-5-codex"},
		},
	}
}

// A subscription provider accepts any slug, but that must not claim a model a
// paid provider explicitly owns: /v1/chat/completions for a paid model has to
// reach the paid provider untouched.
func TestChatCompletionsPrefersExplicitPaidOwnerOverAnyModelSubscription(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var paidModel string
	var paidCalls int
	paid := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paidCalls++
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		paidModel, _ = req["model"].(string)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"deepseek-chat","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer paid.Close()

	var subCalls int
	sub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		subCalls++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer sub.Close()

	r := NewRouter(paidAndCatchAll("file:route_owner?mode=memory&cache=shared", paid.URL, sub.URL))
	w := postJSON(t, r, "/v1/chat/completions", `{"model":"deepseek-chat","messages":[{"role":"user","content":"hi"}]}`)

	if w.Code != http.StatusOK {
		t.Fatalf("paid model must be served by its owner, got %d; body=%q", w.Code, w.Body.String())
	}
	if paidCalls != 1 || paidModel != "deepseek-chat" {
		t.Fatalf("paid upstream not used correctly: calls=%d model=%q", paidCalls, paidModel)
	}
	if subCalls != 0 {
		t.Fatalf("subscription provider must not serve a paid model, sub calls = %d", subCalls)
	}
}

// The spend guard still applies to paid models when a subscription catch-all
// exists, and it still never applies to slugs only the subscription can serve.
func TestBudgetGuardSeparatesPaidOwnersFromSubscriptionCatchAll(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var subCalls int
	sub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		subCalls++
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sseFrames(`{"type":"response.completed","response":{"id":"resp_s","model":"gpt-6.2-sol","usage":{"input_tokens":3,"output_tokens":4,"total_tokens":7}}}`))
	}))
	defer sub.Close()

	db := "file:route_budget?mode=memory&cache=shared"
	r := NewRouter(paidAndCatchAll(db, "http://127.0.0.1:9", sub.URL))

	repo, err := usage.NewSQLite(db)
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}
	defer repo.Close()
	if err := repo.Record(context.Background(), usage.Record{ID: "seed", Model: "m", Cost: 500}); err != nil {
		t.Fatalf("seed usage: %v", err)
	}

	// Over budget: the paid model must be rejected by the guard...
	w := postJSON(t, r, "/v1/chat/completions", `{"model":"deepseek-chat","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("paid model must still hit the budget guard, got %d; body=%q", w.Code, w.Body.String())
	}
	// ...while a subscription-only slug stays free and bypasses it.
	w = postJSON(t, r, "/v1/responses", `{"model":"gpt-6.2-sol","input":"hi"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("subscription slug must bypass the guard, got %d; body=%q", w.Code, w.Body.String())
	}
	if subCalls != 1 {
		t.Fatalf("subscription upstream calls = %d, want 1", subCalls)
	}
}

// An unknown slug belongs to the subscription catch-all even when a paid
// provider is configured first (the legacy no-owner fallback picked providers[0]).
func TestUnknownModelPrefersSubscriptionCatchAllOverFirstProvider(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var paidCalls, subCalls int
	paid := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paidCalls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"deepseek-chat","choices":[]}`)
	}))
	defer paid.Close()

	sub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		subCalls++
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sseFrames(`{"type":"response.completed","response":{"id":"resp_u","model":"gpt-9-unknown","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`))
	}))
	defer sub.Close()

	r := NewRouter(paidAndCatchAll("file:route_unknown?mode=memory&cache=shared", paid.URL, sub.URL))
	w := postJSON(t, r, "/v1/responses", `{"model":"gpt-9-unknown","input":"hi"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("unknown slug should stream from the subscription provider, got %d; body=%q", w.Code, w.Body.String())
	}
	if subCalls != 1 || paidCalls != 0 {
		t.Fatalf("unknown slug routed wrong: sub=%d paid=%d", subCalls, paidCalls)
	}
}

func TestSubscriptionModelNeverFallsBackToPaidProvider(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var paidCalls, subCalls int
	paid := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paidCalls++
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sseFrames(`{"type":"response.completed","response":{"id":"resp_p","model":"deepseek-v4-pro","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`))
	}))
	defer paid.Close()

	sub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		subCalls++
		http.Error(w, "upstream down", http.StatusBadGateway)
	}))
	defer sub.Close()

	r := NewRouter(config.Settings{
		GatewayToken: "tok",
		DBPath:       "file:route_no_fallback?mode=memory&cache=shared",
		Providers: []config.ProviderConfig{
			{Name: "openai", BaseURL: paid.URL, APIKey: "k", Model: "deepseek-v4-pro", Models: []string{"deepseek-v4-pro"}},
			{Name: "cockpit", BaseURL: sub.URL, APIKey: "agt", Model: "gpt-6.3-astra", Models: []string{"gpt-6.3-astra"},
				Subscription: true, AnyModel: true, SkipBreaker: true},
		},
	})
	w := postJSON(t, r, "/v1/responses", `{"model":"gpt-6.3-astra","input":"hi","stream":true}`)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("want 502 when subscription fails, got %d; body=%q", w.Code, w.Body.String())
	}
	if subCalls == 0 || paidCalls != 0 {
		t.Fatalf("subscription model must never fall back to paid provider: sub=%d paid=%d", subCalls, paidCalls)
	}
}
