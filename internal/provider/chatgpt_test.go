package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"llm-gateway/internal/config"
)

// fakeJWT builds a token with the given claims payload (no real signature) so
// account-id extraction can be tested without a live OAuth token.
func fakeJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	enc := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	return enc(map[string]string{"alg": "none", "typ": "JWT"}) + "." + enc(claims) + ".sig"
}

// newTestChatGPT returns the concrete type so tests can call the Responses
// methods without an interface assertion on every call site.
func newTestChatGPT(cfg config.ProviderConfig) *chatGPTProvider {
	return NewChatGPT(cfg).(*chatGPTProvider)
}

func TestChatGPTAccountIDFromJWT(t *testing.T) {
	tok := fakeJWT(t, map[string]any{
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "acct-123"},
	})
	if got := ChatGPTAccountID(tok); got != "acct-123" {
		t.Fatalf("nested claim: got %q", got)
	}
	flat := fakeJWT(t, map[string]any{"chatgpt_account_id": "acct-456"})
	if got := ChatGPTAccountID(flat); got != "acct-456" {
		t.Fatalf("flat claim: got %q", got)
	}
	if got := ChatGPTAccountID("opaque-token-without-dots"); got != "" {
		t.Fatalf("opaque token: got %q, want empty", got)
	}
}

func TestChatGPTResponsesInjectsHeadersAndAggregates(t *testing.T) {
	var gotPath, gotAuth, gotAccount, gotOriginator, gotBeta, gotSession, gotConv, gotAccept string
	var gotUA, gotBetaFeatures string
	var gotBody map[string]json.RawMessage

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotAccount = r.Header.Get("chatgpt-account-id")
		gotOriginator = r.Header.Get("originator")
		gotBeta = r.Header.Get("OpenAI-Beta")
		gotSession = r.Header.Get("session_id")
		gotConv = r.Header.Get("conversation_id")
		gotAccept = r.Header.Get("Accept")
		gotUA = r.Header.Get("User-Agent")
		gotBetaFeatures = r.Header.Get("x-codex-beta-features")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)

		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: response.created\n")
		fmt.Fprint(w, "data: {\"type\":\"response.created\"}\n\n")
		fmt.Fprint(w, "event: response.completed\n")
		fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"resp_1","model":"gpt-5-codex","usage":{"input_tokens":11,"output_tokens":22,"total_tokens":33}}}`+"\n\n")
	}))
	defer srv.Close()

	tok := fakeJWT(t, map[string]any{"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "acct-9"}})
	p := newTestChatGPT(config.ProviderConfig{
		Name: "chatgpt", Kind: "chatgpt", BaseURL: srv.URL, APIKey: tok, Subscription: true,
	})

	req := ResponsesRequest{
		Model:          "deepseek-v4.1-flash",
		Stream:         false,
		Raw:            []byte(`{"model":"deepseek-v4.1-flash","stream":false,"store":true,"input":"hi"}`),
		SessionID:      "sess-1",
		ConversationID: "conv-1",
		UserAgent:      "codex_cli_rs/0.44.0 (Windows 11; x86_64)",
		ExtraHeaders:   map[string]string{"x-codex-beta-features": "alpha,beta"},
	}
	res, err := p.Responses(context.Background(), req)
	if err != nil {
		t.Fatalf("Responses: %v", err)
	}

	if gotPath != "/responses" {
		t.Errorf("path = %q", gotPath)
	}
	if gotAuth != "Bearer "+tok {
		t.Errorf("authorization not forwarded")
	}
	if gotAccount != "acct-9" {
		t.Errorf("chatgpt-account-id = %q", gotAccount)
	}
	if gotOriginator != "codex_cli_rs" {
		t.Errorf("originator = %q", gotOriginator)
	}
	if gotBeta != "responses=experimental" {
		t.Errorf("OpenAI-Beta = %q", gotBeta)
	}
	if gotSession != "sess-1" || gotConv != "conv-1" {
		t.Errorf("session headers = %q / %q", gotSession, gotConv)
	}
	if !strings.Contains(gotAccept, "text/event-stream") {
		t.Errorf("accept = %q", gotAccept)
	}
	if gotUA != "codex_cli_rs/0.44.0 (Windows 11; x86_64)" {
		t.Errorf("client UA not forwarded: %q", gotUA)
	}
	if gotBetaFeatures != "alpha,beta" {
		t.Errorf("allowlisted codex header not forwarded: %q", gotBetaFeatures)
	}
	if string(gotBody["stream"]) != "true" {
		t.Errorf("stream not forced: %s", string(gotBody["stream"]))
	}
	if string(gotBody["store"]) != "false" {
		t.Errorf("store not forced false: %s", string(gotBody["store"]))
	}
	if string(gotBody["model"]) != `"deepseek-v4.1-flash"` {
		t.Errorf("model not preserved: %s", string(gotBody["model"]))
	}
	if string(gotBody["input"]) != `"hi"` {
		t.Errorf("unmodelled field dropped: %s", string(gotBody["input"]))
	}

	if res.Model != "gpt-5-codex" {
		t.Errorf("result model = %q", res.Model)
	}
	if res.PromptTokens != 11 || res.CompletionTokens != 22 || res.TotalTokens != 33 {
		t.Errorf("usage = %d/%d/%d", res.PromptTokens, res.CompletionTokens, res.TotalTokens)
	}
	var final map[string]any
	if err := json.Unmarshal(res.Raw, &final); err != nil {
		t.Fatalf("aggregated body is not JSON: %v", err)
	}
	if final["id"] != "resp_1" {
		t.Errorf("aggregated response id = %v", final["id"])
	}
}

func TestChatGPTStripsReasoningInputContent(t *testing.T) {
	var gotInput []map[string]json.RawMessage

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		if err := json.Unmarshal(body["input"], &gotInput); err != nil {
			t.Errorf("upstream input not an array: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: response.completed\n")
		fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"r","usage":{"total_tokens":1}}}`+"\n\n")
	}))
	defer srv.Close()

	p := newTestChatGPT(config.ProviderConfig{Name: "chatgpt", Kind: "chatgpt", BaseURL: srv.URL, APIKey: "opaque"})
	raw := []byte("{\"model\":\"gpt-6.2-astra\",\"input\":[" +
		"{\"type\":\"message\",\"role\":\"user\",\"content\":[{\"type\":\"input_text\",\"text\":\"hi\"}]}," +
		"{\"type\":\"reasoning\",\"id\":\"rs_1\",\"summary\":[],\"content\":[{\"type\":\"reasoning_text\",\"text\":\"thinking\"}],\"encrypted_content\":null}," +
		"{\"type\":\"reasoning\",\"id\":\"rs_2\",\"summary\":[],\"content\":[]}," +
		"{\"type\":\"reasoning\",\"id\":\"rs_3\",\"summary\":[],\"content\":[{\"type\":\"reasoning_text\",\"text\":\"kept\"}],\"encrypted_content\":\"blob\"}," +
		"{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}]}")
	ch, err := p.ResponsesStream(context.Background(), ResponsesRequest{Model: "gpt-6.2-astra", Stream: true, Raw: raw})
	if err != nil {
		t.Fatalf("ResponsesStream: %v", err)
	}
	for range ch {
	}

	// Reasoning items without encrypted_content are dropped: the backend cannot
	// resolve their ids when store=false, which fails the whole request.
	if len(gotInput) != 3 {
		t.Fatalf("upstream input has %d items, want 3 (two content-less reasoning items dropped)", len(gotInput))
	}
	if string(gotInput[1]["id"]) != "\"rs_3\"" {
		t.Errorf("reasoning item with encrypted_content must survive, got id %s", string(gotInput[1]["id"]))
	}
	if string(gotInput[1]["content"]) != "[]" {
		t.Errorf("reasoning content not stripped: %s", string(gotInput[1]["content"]))
	}
	if string(gotInput[1]["encrypted_content"]) != "\"blob\"" {
		t.Errorf("encrypted_content must be preserved: %s", string(gotInput[1]["encrypted_content"]))
	}
	if !strings.Contains(string(gotInput[0]["content"]), "input_text") {
		t.Errorf("non-reasoning content must be preserved: %s", string(gotInput[0]["content"]))
	}
	if !strings.Contains(string(gotInput[2]["content"]), "output_text") {
		t.Errorf("assistant content must be preserved: %s", string(gotInput[2]["content"]))
	}
}

func TestChatGPTSanitizesCustomToolCallIDs(t *testing.T) {
	var gotInput []map[string]json.RawMessage

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		_ = json.Unmarshal(body["input"], &gotInput)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: response.completed\n")
		fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"r","usage":{"total_tokens":1}}}`+"\n\n")
	}))
	defer srv.Close()

	p := newTestChatGPT(config.ProviderConfig{Name: "chatgpt", Kind: "chatgpt", BaseURL: srv.URL, APIKey: "opaque"})
	raw := []byte(`{"model":"gpt-6.2-astra","input":[` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]},` +
		`{"type":"custom_tool_call","id":"msg_bad-id","call_id":"call_1","name":"exec","input":"{}"},` +
		`{"type":"custom_tool_call","id":"ctc_good","call_id":"call_2","name":"exec","input":"{}"},` +
		`{"type":"custom_tool_call_output","call_id":"call_1","output":"ok"},` +
		`{"type":"custom_tool_call_output","call_id":"call_2","output":"ok"}]}`)
	ch, err := p.ResponsesStream(context.Background(), ResponsesRequest{Model: "gpt-6.2-astra", Stream: true, Raw: raw})
	if err != nil {
		t.Fatalf("ResponsesStream: %v", err)
	}
	for range ch {
	}

	if len(gotInput) != 5 {
		t.Fatalf("upstream input has %d items, want 5", len(gotInput))
	}
	if _, ok := gotInput[1]["id"]; ok {
		t.Errorf("non-ctc custom_tool_call id should be dropped, got %s", string(gotInput[1]["id"]))
	}
	if string(gotInput[1]["call_id"]) != `"call_1"` {
		t.Errorf("call_id must be preserved: %s", string(gotInput[1]["call_id"]))
	}
	if string(gotInput[2]["id"]) != `"ctc_good"` {
		t.Errorf("valid ctc id must be preserved: %s", string(gotInput[2]["id"]))
	}
}

func TestChatGPTStreamForwardsFramesVerbatim(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: response.output_text.delta\n")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n")
		fmt.Fprint(w, "event: response.completed\n")
		fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"resp_2","usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`+"\n\n")
	}))
	defer srv.Close()

	p := newTestChatGPT(config.ProviderConfig{Name: "chatgpt", Kind: "chatgpt", BaseURL: srv.URL, APIKey: "opaque", Subscription: true})
	ch, err := p.ResponsesStream(context.Background(), ResponsesRequest{
		Model: "gpt-5-codex", Stream: true, Raw: []byte(`{"model":"gpt-5-codex","stream":true}`),
	})
	if err != nil {
		t.Fatalf("ResponsesStream: %v", err)
	}
	var frames []string
	var done ResponsesChunk
	for c := range ch {
		if c.Raw != "" {
			frames = append(frames, c.Raw)
		}
		if c.Done {
			done = c
		}
	}
	if len(frames) == 0 {
		t.Fatal("no frames forwarded")
	}
	joined := strings.Join(frames, "")
	if !strings.Contains(joined, `"delta":"hi"`) {
		t.Errorf("delta frame not forwarded: %q", joined)
	}
	if done.Err != nil {
		t.Fatalf("stream error: %v", done.Err)
	}
	if len(done.Final) == 0 || done.TotalTokens != 3 {
		t.Errorf("terminal event not captured: final=%s tokens=%d", done.Final, done.TotalTokens)
	}
}

func TestChatGPTPlanLimitIsNotRetried(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"type":"usage_limit_reached","message":"You've hit your usage limit"}}`)
	}))
	defer srv.Close()

	p := newTestChatGPT(config.ProviderConfig{Name: "chatgpt", Kind: "chatgpt", BaseURL: srv.URL, APIKey: "opaque"})
	_, err := p.Responses(context.Background(), ResponsesRequest{
		Model: "gpt-5-codex", Raw: []byte(`{"model":"gpt-5-codex"}`),
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	if IsRetryable(err) {
		t.Errorf("plan limit must not be retryable: %v", err)
	}
	if !strings.Contains(err.Error(), "plan limit") {
		t.Errorf("message should explain the plan limit: %v", err)
	}

	// A plain 429 (not a plan limit) must stay retryable.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"message":"rate limited"}}`)
	}))
	defer srv2.Close()
	p2 := newTestChatGPT(config.ProviderConfig{Name: "chatgpt", Kind: "chatgpt", BaseURL: srv2.URL, APIKey: "opaque"})
	_, err = p2.Responses(context.Background(), ResponsesRequest{Model: "gpt-5-codex", Raw: []byte(`{"model":"gpt-5-codex"}`)})
	if err == nil || !IsRetryable(err) {
		t.Errorf("ordinary 429 should stay retryable, got %v", err)
	}
}

func TestChatGPTChatIsUnsupported(t *testing.T) {
	p := newTestChatGPT(config.ProviderConfig{Name: "chatgpt", Kind: "chatgpt", BaseURL: "http://127.0.0.1:1", APIKey: "opaque"})
	_, err := p.Chat(context.Background(), ChatRequest{Model: "gpt-5-codex"})
	if err == nil || !strings.Contains(err.Error(), "responses only") {
		t.Fatalf("want unsupported error, got %v", err)
	}
	if IsRetryable(err) {
		t.Fatalf("unsupported errors must not be retried")
	}
}

func TestChatGPTUserAgentPrecedence(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: response.completed\n")
		fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"r","usage":{"total_tokens":1}}}`+"\n\n")
	}))
	defer srv.Close()

	drain := func(p *chatGPTProvider, req ResponsesRequest) {
		t.Helper()
		ch, err := p.ResponsesStream(context.Background(), req)
		if err != nil {
			t.Fatalf("ResponsesStream: %v", err)
		}
		for range ch {
		}
	}

	base := config.ProviderConfig{Name: "chatgpt", Kind: "chatgpt", BaseURL: srv.URL, APIKey: "opaque"}
	req := ResponsesRequest{Model: "gpt-5-codex", Stream: true, Raw: []byte(`{"model":"gpt-5-codex","stream":true}`)}

	drain(newTestChatGPT(base), req)
	if got != defaultChatGPTUserAgent {
		t.Errorf("default UA = %q, want %q", got, defaultChatGPTUserAgent)
	}

	cfg := base
	cfg.UserAgent = "codex_cli_rs/9.9.9 (Configured)"
	drain(newTestChatGPT(cfg), req)
	if got != cfg.UserAgent {
		t.Errorf("configured UA should win over default, got %q", got)
	}

	withClient := req
	withClient.UserAgent = "codex_cli_rs/0.44.0 (Windows 11; x86_64) codex_cli_rs/0.44.0"
	drain(newTestChatGPT(cfg), withClient)
	if got != withClient.UserAgent {
		t.Errorf("client UA should win over configured value, got %q", got)
	}

	withClient.UserAgent = "bad\r\nagent"
	drain(newTestChatGPT(cfg), withClient)
	if strings.ContainsAny(got, "\r\n") {
		t.Errorf("header value not sanitized: %q", got)
	}
}

func TestChatGPTBetaCanBeDisabled(t *testing.T) {
	var gotBeta string
	var sent bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBeta = r.Header.Get("OpenAI-Beta")
		_, sent = r.Header["Openai-Beta"]
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: response.completed\n")
		fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"r","usage":{"total_tokens":1}}}`+"\n\n")
	}))
	defer srv.Close()

	p := newTestChatGPT(config.ProviderConfig{Name: "chatgpt", Kind: "chatgpt", BaseURL: srv.URL, APIKey: "opaque", Beta: "off"})
	ch, err := p.ResponsesStream(context.Background(), ResponsesRequest{Model: "m", Stream: true, Raw: []byte(`{"model":"m"}`)})
	if err != nil {
		t.Fatalf("ResponsesStream: %v", err)
	}
	for range ch {
	}
	if sent || gotBeta != "" {
		t.Errorf("beta header must be omitted, got %q", gotBeta)
	}
}
