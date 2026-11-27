package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"llm-gateway/internal/config"
	"llm-gateway/internal/proxy"
)

func TestAdminBreakersExposeStateAndReset(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldMax, oldBackoff := proxy.MaxAttempts, proxy.RetryBackoff
	proxy.MaxAttempts, proxy.RetryBackoff = 1, time.Millisecond
	t.Cleanup(func() { proxy.MaxAttempts, proxy.RetryBackoff = oldMax, oldBackoff })

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
	}))
	defer upstream.Close()
	r := NewRouter(config.Settings{GatewayToken: "tok", DBPath: "file:" + newRequestID() + "?mode=memory&cache=shared",
		BudgetMonthlyLimit: 100, Providers: []config.ProviderConfig{{Name: "primary", BaseURL: upstream.URL, Model: "a"}}})

	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
			strings.NewReader(`{"model":"a","messages":[],"stream":true}`))
		req.Header.Set("Authorization", "Bearer tok")
		r.ServeHTTP(newCloseNotifierRecorder(), req)
	}

	list := func() []proxy.BreakerStatus {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/admin/breakers", nil)
		req.Header.Set("Authorization", "Bearer tok")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("list status %d: %s", w.Code, w.Body.String())
		}
		var body struct {
			Breakers []proxy.BreakerStatus `json:"breakers"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return body.Breakers
	}

	breakers := list()
	if len(breakers) != 1 {
		t.Fatalf("want one circuit, got %+v", breakers)
	}
	got := breakers[0]
	if got.Protocol != "chat" || got.Provider != "primary" || !got.Open || got.Failures != got.Threshold {
		t.Fatalf("unexpected circuit: %+v", got)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/admin/breakers/reset",
		strings.NewReader(`{"protocol":"chat","provider":"primary"}`))
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"reset":1`) {
		t.Fatalf("reset: status=%d body=%s", w.Code, w.Body.String())
	}

	breakers = list()
	if len(breakers) != 1 || breakers[0].Open || breakers[0].Failures != 0 {
		t.Fatalf("circuit survived reset: %+v", breakers)
	}
}

func TestAdminBreakerResetRejectsInvalidJSON(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := NewRouter(config.Settings{GatewayToken: "tok", DBPath: "file:" + newRequestID() + "?mode=memory&cache=shared",
		BudgetMonthlyLimit: 100})
	req := httptest.NewRequest(http.MethodPost, "/v1/admin/breakers/reset", strings.NewReader(`{`))
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d: %s", w.Code, w.Body.String())
	}
}
