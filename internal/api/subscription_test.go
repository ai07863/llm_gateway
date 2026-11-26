package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"llm-gateway/internal/config"
	"llm-gateway/internal/usage"
)

// subscriptionSettings wires a single plan-billed ChatGPT provider at up.
func subscriptionSettings(db, up string) config.Settings {
	return config.Settings{
		GatewayToken: "tok", DBPath: db, BudgetMonthlyLimit: 100,
		Providers: []config.ProviderConfig{{
			Name: "chatgpt", Kind: "chatgpt", Subscription: true,
			BaseURL: up, APIKey: "tok-oauth", Model: "gpt-5-codex", AccountID: "acct-123",
		}},
	}
}

func postJSON(t *testing.T, r http.Handler, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer tok")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestSubscriptionQuotaFromResponses(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 2 {
			w.Header().Set("x-codex-primary-used-percent", "100")
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"code":"usage_limit_reached"}}`)
			return
		}
		w.Header().Set("x-codex-primary-used-percent", "12.5")
		w.Header().Set("x-codex-primary-window-minutes", "300")
		w.Header().Set("x-codex-primary-reset-at", "1800000000")
		w.Header().Set("x-codex-secondary-used-percent", "NaN")
		io.WriteString(w, sseFrames(
			`{"type":"codex.rate_limits","rate_limits":{"secondary":{"used_percent":0,"window_minutes":10080,"reset_at":1800500000}}}`,
			`{"type":"codex.rate_limits","metered_limit_name":"other","rate_limits":{"primary":{"used_percent":70}}}`,
			`{"type":"response.completed","response":{"id":"quota","model":"gpt-5-codex"}}`,
		))
	}))
	defer up.Close()
	router := NewRouter(subscriptionSettings("file:sub_quota?mode=memory&cache=shared", up.URL))
	type window struct {
		Remaining *float64  `json:"remaining_percent"`
		Minutes   int       `json:"window_minutes"`
		Reset     int64     `json:"reset_at"`
		Updated   time.Time `json:"updated_at"`
	}
	type snapshot struct{ Primary, Secondary *window }
	read := func() snapshot {
		t.Helper()
		req := httptest.NewRequest("GET", "/v1/admin/summary", nil)
		req.Header.Set("Authorization", "Bearer tok")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		var body struct {
			Quotas map[string]snapshot `json:"codex_quota"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		q, ok := body.Quotas["chatgpt"]
		if !ok {
			t.Fatal("configured subscription missing from summary")
		}
		return q
	}
	if q := read(); q.Primary != nil || q.Secondary != nil || calls.Load() != 0 {
		t.Fatal("expected empty passive snapshot")
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5-codex","input":"first","stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer tok")
	w := newCloseNotifierRecorder()
	router.ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "codex.rate_limits") {
		t.Fatal(w.Body.String())
	}
	q := read()
	if p := q.Primary; p == nil || p.Remaining == nil || *p.Remaining != 87.5 || p.Minutes != 300 || p.Reset != 1800000000 || p.Updated.IsZero() {
		t.Fatalf("bad primary: %+v", p)
	}
	if s := q.Secondary; s == nil || s.Remaining == nil || *s.Remaining != 100 || s.Minutes != 10080 || s.Reset != 1800500000 || s.Updated.IsZero() {
		t.Fatalf("bad secondary: %+v", s)
	}
	if w := postJSON(t, router, "/v1/responses", `{"model":"gpt-5-codex","input":"second"}`); w.Code != 429 {
		t.Fatalf("want 429, got %d", w.Code)
	}
	latest := read()
	if latest.Primary == nil || latest.Primary.Remaining == nil || *latest.Primary.Remaining != 0 || latest.Secondary == nil || latest.Secondary.Updated != q.Secondary.Updated || calls.Load() != 2 {
		t.Fatalf("unexpected snapshot after 429: %+v, calls=%d", latest, calls.Load())
	}
}

// sseFrames renders data frames the way the ChatGPT backend sends them.
func sseFrames(payloads ...string) string {
	var b strings.Builder
	for _, p := range payloads {
		b.WriteString("data: ")
		b.WriteString(p)
		b.WriteString("\n\n")
	}
	return b.String()
}

func TestChatEndpointRejectsSubscriptionModel(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var paidCalls int
	paid := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paidCalls++
		_, _ = io.WriteString(w, `{"model":"gpt-4o-mini","choices":[]}`)
	}))
	defer paid.Close()

	s := subscriptionSettings("file:sub_chat_unsupported?mode=memory&cache=shared", "http://127.0.0.1:9")
	// A paid provider is also configured: the chat call must not spill onto it.
	s.Providers = append(s.Providers, config.ProviderConfig{Name: "paid", BaseURL: paid.URL, APIKey: "k", Model: "gpt-4o-mini"})
	r := NewRouter(s)

	w := postJSON(t, r, "/v1/chat/completions", `{"model":"gpt-5-codex","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400 for a responses-only model, got %d; body=%q", w.Code, w.Body.String())
	}
	var payload struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("body is not a single JSON document: %v; body=%q", err, w.Body.String())
	}
	if payload.Error.Type != "unsupported_endpoint" {
		t.Fatalf("want error.type unsupported_endpoint, got %q", payload.Error.Type)
	}
	if !strings.Contains(payload.Error.Message, "responses") {
		t.Fatalf("error message should point at /v1/responses, got %q", payload.Error.Message)
	}
	if paidCalls != 0 {
		t.Fatalf("a plan-billed model must not fall back to a paid provider for chat, paid calls = %d", paidCalls)
	}
}

func TestSubscriptionResponsesSkipsBudgetAndRecordsZeroCost(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var gotHeader http.Header
	var gotBody map[string]any
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			t.Errorf("unexpected upstream path %s", r.URL.Path)
		}
		gotHeader = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, sseFrames(
			`{"type":"response.created"}`,
			`{"type":"response.completed","response":{"id":"resp_9","model":"gpt-5-codex","usage":{"input_tokens":12,"output_tokens":34,"total_tokens":46}}}`,
		))
	}))
	defer up.Close()

	db := "file:sub_responses?mode=memory&cache=shared"
	r := NewRouter(subscriptionSettings(db, up.URL))

	repo, err := usage.NewSQLite(db)
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}
	defer repo.Close()
	// Spend already far past the limit: a pay-as-you-go model would be rejected.
	if err := repo.Record(context.Background(), usage.Record{ID: "seed", Model: "paid-model", Cost: 500}); err != nil {
		t.Fatalf("seed usage: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5-codex","input":"hi"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("session_id", "sess-7")
	req.Header.Set("conversation_id", "conv-7")
	req.Header.Set("User-Agent", "codex_cli_rs/0.44.0 (Windows 11; x86_64)")
	req.Header.Set("x-codex-beta-features", "alpha,beta")
	req.Header.Set("X-Not-Allowlisted", "secret")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("subscription model must bypass the spend guard, got %d; body=%q", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"id":"resp_9"`) {
		t.Fatalf("aggregated response not returned: %q", w.Body.String())
	}

	if got := gotHeader.Get("Authorization"); got != "Bearer tok-oauth" {
		t.Fatalf("oauth token not forwarded, got %q", got)
	}
	if got := gotHeader.Get("chatgpt-account-id"); got != "acct-123" {
		t.Fatalf("account header missing, got %q", got)
	}
	if got := gotHeader.Get("originator"); got != "codex_cli_rs" {
		t.Fatalf("default originator not applied, got %q", got)
	}
	if got := gotHeader.Get("OpenAI-Beta"); got != "responses=experimental" {
		t.Fatalf("default beta header not applied, got %q", got)
	}
	if got := gotHeader.Get("session_id"); got != "sess-7" {
		t.Fatalf("session id not forwarded, got %q", got)
	}
	if got := gotHeader.Get("conversation_id"); got != "conv-7" {
		t.Fatalf("conversation id not forwarded, got %q", got)
	}
	if got := gotHeader.Get("User-Agent"); got != "codex_cli_rs/0.44.0 (Windows 11; x86_64)" {
		t.Fatalf("client user agent not forwarded, got %q", got)
	}
	if got := gotHeader.Get("x-codex-beta-features"); got != "alpha,beta" {
		t.Fatalf("allowlisted codex header not forwarded, got %q", got)
	}
	if got := gotHeader.Get("X-Not-Allowlisted"); got != "" {
		t.Fatalf("non-allowlisted header must stay local, got %q", got)
	}
	if gotBody["stream"] != true {
		t.Fatalf("upstream request must be forced to stream, got %v", gotBody["stream"])
	}
	if gotBody["store"] != false {
		t.Fatalf("upstream request must force store=false, got %v", gotBody["store"])
	}
	if gotBody["model"] != "gpt-5-codex" {
		t.Fatalf("model not forwarded, got %v", gotBody["model"])
	}

	records, err := repo.List(context.Background(), 10)
	if err != nil {
		t.Fatalf("list usage: %v", err)
	}
	var found bool
	for _, rec := range records {
		if rec.Provider != "chatgpt" {
			continue
		}
		found = true
		if rec.Cost != 0 {
			t.Fatalf("subscription usage must be recorded at zero cost, got %v", rec.Cost)
		}
		if rec.PromptTokens != 12 || rec.CompletionTokens != 34 {
			t.Fatalf("tokens must still be recorded, got %+v", rec)
		}
		if rec.Model != "gpt-5-codex" {
			t.Fatalf("model not attributed, got %q", rec.Model)
		}
	}
	if !found {
		t.Fatalf("no usage record for the chatgpt provider: %+v", records)
	}
	spent, err := repo.MonthlyCost(context.Background(), usage.CurrentMonth())
	if err != nil {
		t.Fatalf("monthly cost: %v", err)
	}
	if spent != 500 {
		t.Fatalf("subscription call must not add spend, monthly cost = %v", spent)
	}
}

func TestSubscriptionPlanLimitDoesNotFallBackToPaidProvider(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var paidCalls int
	paid := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paidCalls++
		_, _ = io.WriteString(w, `{"id":"resp_paid","model":"gpt-4o-mini","output":[]}`)
	}))
	defer paid.Close()

	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"type":"usage_limit_reached","message":"plan limit reached"}}`)
	}))
	defer limited.Close()

	s := config.Settings{
		GatewayToken: "tok", DBPath: "file:sub_plan_limit?mode=memory&cache=shared", BudgetMonthlyLimit: 100,
		Providers: []config.ProviderConfig{
			{Name: "chatgpt", Kind: "chatgpt", Subscription: true, BaseURL: limited.URL, APIKey: "tok-oauth", Model: "gpt-5-codex"},
			{Name: "paid", BaseURL: paid.URL, APIKey: "k", Model: "gpt-4o-mini"},
		},
	}
	r := NewRouter(s)

	w := postJSON(t, r, "/v1/responses", `{"model":"gpt-5-codex","input":"hi"}`)
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("want the plan-limit 429 surfaced, got %d; body=%q", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "usage_limit_reached") {
		t.Fatalf("upstream body should pass through, got %q", w.Body.String())
	}
	if paidCalls != 0 {
		t.Fatalf("plan limit must not silently fall back to a paid provider, paid calls = %d", paidCalls)
	}
}
