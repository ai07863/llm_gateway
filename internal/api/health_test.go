package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"llm-gateway/internal/config"
)

// /healthz needs no token, so it is the only endpoint the user can hit right
// after restarting to confirm that `codex login` was picked up.
func TestHealthzReportsMountedProvidersWithoutToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := config.Settings{
		GatewayToken: "tok",
		DBPath:       "file:healthz_providers?mode=memory&cache=shared",
		Providers: []config.ProviderConfig{
			{Name: "dashscope", BaseURL: "http://example.invalid", APIKey: "k", Model: "deepseek-v4.1-flash"},
			{Name: "chatgpt", Kind: "chatgpt", BaseURL: "http://example.invalid",
				APIKey: "t", Model: "gpt-5-codex", Subscription: true, AnyModel: true},
		},
	}
	r := NewRouter(s)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	var payload struct {
		Status    string `json:"status"`
		Providers []struct {
			Name         string `json:"name"`
			Subscription bool   `json:"subscription"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v; body=%q", err, w.Body.String())
	}
	if payload.Status != "ok" {
		t.Fatalf("status = %q", payload.Status)
	}
	if len(payload.Providers) != 2 {
		t.Fatalf("providers = %+v", payload.Providers)
	}
	if payload.Providers[0].Name != "dashscope" || payload.Providers[0].Subscription {
		t.Fatalf("first provider = %+v", payload.Providers[0])
	}
	if payload.Providers[1].Name != "chatgpt" || !payload.Providers[1].Subscription {
		t.Fatalf("chatgpt must be flagged as subscription: %+v", payload.Providers[1])
	}
}
