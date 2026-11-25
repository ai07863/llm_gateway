package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"llm-gateway/internal/config"
)

// A subscription provider accepts any slug, but "*" is a routing marker and
// must never show up as a model id.
func TestModelsSkipsAnyModelMarker(t *testing.T) {
	gin.SetMode(gin.TestMode)

	s := config.Settings{
		GatewayToken: "tok",
		DBPath:       "file:models-anymodel?mode=memory&cache=shared",
		Providers: []config.ProviderConfig{{
			Name: "chatgpt", Kind: "chatgpt", BaseURL: "http://example.invalid",
			Model: "gpt-5-codex", Models: []string{"gpt-5-codex", "*"},
			Subscription: true, AnyModel: true,
		}},
	}
	r := NewRouter(s)

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer tok")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(payload.Data) != 1 || payload.Data[0].ID != "gpt-5-codex" {
		t.Fatalf("unexpected model list: %+v", payload.Data)
	}
}
