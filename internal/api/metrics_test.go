package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"llm-gateway/internal/config"
	"llm-gateway/internal/usage"
)

func TestChatSuccessRecordsMetrics(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"gpt-4o-mini","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`)
	}))
	defer upstream.Close()

	s := config.Settings{
		GatewayToken:       "tok",
		DBPath:             "file:metrics_chat?mode=memory&cache=shared",
		BudgetMonthlyLimit: 100,
		Providers:          []config.ProviderConfig{{Name: "up", BaseURL: upstream.URL, APIKey: "k", Model: "gpt-4o-mini"}},
	}
	r := NewRouter(s)

	body := strings.NewReader(`{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer tok")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d; body=%q", w.Code, w.Body.String())
	}

	mreq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	mreq.Header.Set("Authorization", "Bearer tok")
	mw := httptest.NewRecorder()
	r.ServeHTTP(mw, mreq)
	out := mw.Body.String()

	if !strings.Contains(out, `gateway_requests_total{provider="up",status="200"} 1`) {
		t.Fatalf("requests counter not recorded: %s", out)
	}
	if !strings.Contains(out, `gateway_tokens_total{kind="prompt",provider="up"} 3`) {
		t.Fatalf("prompt tokens not recorded: %s", out)
	}
	if !strings.Contains(out, `gateway_tokens_total{kind="completion",provider="up"} 2`) {
		t.Fatalf("completion tokens not recorded: %s", out)
	}
	if !strings.Contains(out, "gateway_request_duration_seconds") || !strings.Contains(out, `provider="up"`) {
		t.Fatalf("latency histogram not observed for provider: %s", out)
	}
}

func TestCacheMetricsSeparateExactAndSemanticHits(t *testing.T) {
	gin.SetMode(gin.TestMode)
	upstream, chatCalls := embeddingUpstream(t)
	defer upstream.Close()

	r := NewRouter(config.Settings{
		GatewayToken: "tok", DBPath: "file:" + newRequestID() + "?mode=memory&cache=shared", BudgetMonthlyLimit: 100,
		Providers: []config.ProviderConfig{{Name: "up", BaseURL: upstream.URL, APIKey: "k", Model: "deepseek-chat", EmbedModel: "embed"}},
	})

	exact := `{"model":"deepseek-chat","messages":[{"role":"user","content":"alpha"}]}`
	sendChat(t, r, exact)
	sendChat(t, r, exact)
	sendChat(t, r, `{"model":"deepseek-chat","messages":[{"role":"user","content":"beta"}]}`)

	if got := chatCalls(); got != 1 {
		t.Fatalf("the semantic request should reuse the first answer, chat calls = %d", got)
	}
	out := scrapeMetrics(r)
	for _, want := range []string{
		`gateway_cache_hits_total{layer="exact"} 1`,
		`gateway_cache_hits_total{layer="semantic"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing metric %q in %s", want, out)
		}
	}
}

func scrapeMetrics(r http.Handler) string {
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer tok")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Body.String()
}

func TestStreamMetricsDistinguishEventsAndTextOnFailedStreams(t *testing.T) {
	for _, tc := range []struct {
		protocol, path, body, metadata, text string
	}{
		{"chat", "/v1/chat/completions", `{"model":"m","messages":[],"stream":true}`,
			`data: {"choices":[{"delta":{"role":"assistant"}}]}`, `data: {"choices":[{"delta":{"content":"hi"}}]}`},
		{"responses", "/v1/responses", `{"model":"m","input":"hi","stream":true}`,
			`data: {"type":"response.created"}`, `data: {"type":"response.output_text.delta","delta":"hi"}`},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			var calls int
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, "%s\n\n", tc.metadata)
				calls++
				if calls == 2 {
					fmt.Fprintf(w, "%s\n\n%s\n\n", tc.text, tc.text)
				}
				// EOF before the terminal event on both requests.
			}))
			defer up.Close()
			db := "file:" + newRequestID() + "?mode=memory&cache=shared"
			r := NewRouter(config.Settings{GatewayToken: "tok", DBPath: db, BudgetMonthlyLimit: 100,
				Providers: []config.ProviderConfig{{Name: "up", BaseURL: up.URL, Model: "m"}}})
			for i := 0; i < 2; i++ {
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
				req.Header.Set("Authorization", "Bearer tok")
				w := newCloseNotifierRecorder()
				r.ServeHTTP(w, req)
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), tc.metadata) || !strings.Contains(w.Body.String(), `"error"`) {
					t.Fatalf("expected metadata and an SSE error, got %d %q", w.Code, w.Body.String())
				}
			}
			labels := fmt.Sprintf(`{protocol=%q,provider="up"}`, tc.protocol)
			out := scrapeMetrics(r)
			for _, want := range []string{
				"gateway_stream_attempts_total" + labels + " 2\n",
				"gateway_stream_first_event_seconds_count" + labels + " 2\n",
				"gateway_stream_first_text_seconds_count" + labels + " 1\n",
				`gateway_requests_total{provider="up",status="500"} 2`,
			} {
				if !strings.Contains(out, want) {
					t.Errorf("missing metric %q", want)
				}
			}
			repo, err := usage.NewSQLite(db)
			if err != nil {
				t.Fatal(err)
			}
			defer repo.Close()
			if records, err := repo.List(context.Background(), 10); err != nil || len(records) != 0 {
				t.Fatalf("partial streams recorded usage: records=%+v err=%v", records, err)
			}
		})
	}
}
