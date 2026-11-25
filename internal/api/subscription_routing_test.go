package api

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"llm-gateway/internal/config"
)

func testJWT(t *testing.T, exp time.Time) string {
	t.Helper()
	enc := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	return enc(map[string]string{"alg": "none", "typ": "JWT"}) + "." +
		enc(map[string]any{"exp": exp.Unix()}) + ".sig"
}

// Subscription providers accept slugs they never listed, which is what lets a
// newer Codex catalog keep working through the gateway.
func TestResponsesRoutesUnknownModelToSubscriptionProvider(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var gotModel, gotAuth, gotAccount, gotSession string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(raw, &body)
		gotModel = body.Model
		gotAuth = r.Header.Get("Authorization")
		gotAccount = r.Header.Get("chatgpt-account-id")
		gotSession = r.Header.Get("session_id")
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"r1","model":"gpt-6.2-sol","usage":{"input_tokens":2,"output_tokens":3,"total_tokens":5}}}`+"\n\n")
	}))
	defer upstream.Close()

	dir := t.TempDir()
	authPath := filepath.Join(dir, "auth.json")
	tok := testJWT(t, time.Now().Add(time.Hour))
	doc := fmt.Sprintf(`{"tokens":{"access_token":%q,"refresh_token":"rt-1","account_id":"acct-7"}}`, tok)
	if err := os.WriteFile(authPath, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}

	s := config.Settings{
		GatewayToken: "tok",
		DBPath:       "file:sub-any-model?mode=memory&cache=shared",
		Providers: []config.ProviderConfig{
			{Name: "deepseek", BaseURL: "http://127.0.0.1:1", APIKey: "k", Model: "deepseek-chat"},
			{Name: "chatgpt", Kind: "chatgpt", BaseURL: upstream.URL,
				Model: "gpt-5-codex", Models: []string{"gpt-5-codex"},
				Subscription: true, AnyModel: true,
				AuthFile: authPath, TokenCache: filepath.Join(dir, "cache.json")},
		},
	}
	r := NewRouter(s)

	body := `{"model":"gpt-6.2-sol","stream":true,"store":false,"input":"hi"}`
	// Streaming needs a real connection: gin's c.Stream type-asserts CloseNotifier,
	// which httptest.ResponseRecorder does not implement.
	srv := httptest.NewServer(r)
	defer srv.Close()

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/responses", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("session_id", "sess-9")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	respBody, _ := io.ReadAll(res.Body)

	if res.StatusCode != http.StatusOK {
		t.Fatalf("want 200, got %d body=%q", res.StatusCode, respBody)
	}
	if gotModel != "gpt-6.2-sol" {
		t.Errorf("upstream model = %q, want the client's slug untouched", gotModel)
	}
	if gotAuth != "Bearer "+tok {
		t.Errorf("upstream authorization = %q", gotAuth)
	}
	if gotAccount != "acct-7" {
		t.Errorf("chatgpt-account-id = %q", gotAccount)
	}
	if gotSession != "sess-9" {
		t.Errorf("session_id = %q", gotSession)
	}
	if !strings.Contains(string(respBody), "response.completed") {
		t.Errorf("stream not forwarded: %q", respBody)
	}
}
