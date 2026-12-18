package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"llm-gateway/internal/config"
)

type responsesCaller interface {
	Responses(context.Context, ResponsesRequest) (ResponsesResult, error)
}

func TestOpenAICompatResponsesRewritesModelAndParsesUsage(t *testing.T) {
	const upstreamBody = `{"id":"resp_1","object":"response","model":"m2","output":[],"usage":{"input_tokens":11,"output_tokens":7,"total_tokens":18}}`
	var got map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/responses" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, upstreamBody)
	}))
	defer srv.Close()

	p := NewOpenAICompat(config.ProviderConfig{Name: "fake", BaseURL: srv.URL, APIKey: "k", Model: "m1"}).(responsesCaller)
	res, err := p.Responses(context.Background(), ResponsesRequest{
		Model: "m2",
		Raw:   []byte(`{"model":"m1","input":"hi","custom":{"keep":true}}`),
	})
	if err != nil {
		t.Fatalf("responses error: %v", err)
	}
	if string(got["model"]) != `"m2"` {
		t.Fatalf("upstream model must be rewritten to m2, got %s", got["model"])
	}
	if string(got["custom"]) != `{"keep":true}` {
		t.Fatalf("unknown field must survive, got %s", got["custom"])
	}
	if res.PromptTokens != 11 || res.CompletionTokens != 7 || res.TotalTokens != 18 {
		t.Fatalf("unexpected usage: %+v", res)
	}
	if string(res.Raw) != upstreamBody {
		t.Fatalf("raw body must pass through unchanged, got %q", res.Raw)
	}
}

func TestOpenAICompatResponsesStripsEncryptedContentParts(t *testing.T) {
	var got map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"model":"m2","output":[],"usage":{}}`)
	}))
	defer srv.Close()

	raw := `{"model":"m1","input":[` +
		`{"type":"message","role":"assistant","content":[{"type":"input_text","text":"done"},{"type":"encrypted_content","encrypted_content":"blob"}]},` +
		`{"type":"reasoning","id":"rs_1","content":[],"encrypted_content":"keep-top-level"}` +
		`]}`
	p := NewOpenAICompat(config.ProviderConfig{Name: "fake", BaseURL: srv.URL, APIKey: "k", Model: "m1"}).(responsesCaller)
	if _, err := p.Responses(context.Background(), ResponsesRequest{Model: "m2", Raw: []byte(raw)}); err != nil {
		t.Fatalf("responses error: %v", err)
	}

	var items []map[string]json.RawMessage
	if err := json.Unmarshal(got["input"], &items); err != nil {
		t.Fatalf("decode input: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("want 2 items, got %d", len(items))
	}
	var content []struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(items[0]["content"], &content); err != nil {
		t.Fatalf("decode content: %v", err)
	}
	if len(content) != 1 || content[0].Type != "input_text" {
		t.Fatalf("encrypted_content part must be stripped, got %s", items[0]["content"])
	}
	if string(items[1]["encrypted_content"]) != `"keep-top-level"` {
		t.Fatalf("top-level reasoning encrypted_content must survive, got %s", items[1]["encrypted_content"])
	}
}

func TestOpenAICompatResponses4xxExposesBodyAndIsNotRetryable(t *testing.T) {
	const errBody = `{"error":{"message":"bad input"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, errBody)
	}))
	defer srv.Close()

	p := NewOpenAICompat(config.ProviderConfig{Name: "fake", BaseURL: srv.URL, APIKey: "k", Model: "m"}).(responsesCaller)
	_, err := p.Responses(context.Background(), ResponsesRequest{Model: "m", Raw: []byte(`{"model":"m","input":"hi"}`)})
	if err == nil {
		t.Fatal("want error")
	}
	if IsRetryable(err) {
		t.Fatalf("4xx must not be retryable: %v", err)
	}
	var pe *Error
	if !errors.As(err, &pe) {
		t.Fatalf("want *provider.Error, got %T", err)
	}
	if pe.StatusCode != http.StatusBadRequest || pe.Body != errBody {
		t.Fatalf("want status 400 and upstream body, got %d %q", pe.StatusCode, pe.Body)
	}
}

func TestOpenAICompatResponsesStreamForwardsFramesAndParsesUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if string(body["model"]) != `"m2"` {
			t.Errorf("model not rewritten: %s", body["model"])
		}
		if string(body["stream"]) != "true" {
			t.Errorf("stream not forced: %s", body["stream"])
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "id:1\nevent:response.created\n:HTTP_STATUS/200\ndata:{\"type\":\"response.created\"}\n\n")
		_, _ = io.WriteString(w, "id:2\nevent:response.completed\n:HTTP_STATUS/200\ndata:{\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":5,\"output_tokens\":2,\"total_tokens\":7}}}\n\n")
	}))
	defer srv.Close()

	p := NewOpenAICompat(config.ProviderConfig{Name: "fake", BaseURL: srv.URL, APIKey: "k", Model: "m1"}).(ResponsesProvider)
	ch, err := p.ResponsesStream(context.Background(), ResponsesRequest{Model: "m2", Stream: true, Raw: []byte(`{"model":"m1","input":"hi"}`)})
	if err != nil {
		t.Fatalf("stream error: %v", err)
	}

	var raw strings.Builder
	var done ResponsesChunk
	for c := range ch {
		if c.Done {
			done = c
			break
		}
		raw.WriteString(c.Raw)
	}
	if !strings.Contains(raw.String(), "event:response.created") || !strings.Contains(raw.String(), ":HTTP_STATUS/200") {
		t.Fatalf("frames must be forwarded verbatim, got %q", raw.String())
	}
	if done.Err != nil {
		t.Fatalf("unexpected done error: %v", done.Err)
	}
	if done.PromptTokens != 5 || done.CompletionTokens != 2 || done.TotalTokens != 7 {
		t.Fatalf("unexpected usage: %+v", done)
	}
}

func TestOpenAICompatResponsesStreamEarlyEOFIsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "id:1\nevent:response.created\ndata:{\"type\":\"response.created\"}\n\n")
	}))
	defer srv.Close()

	p := NewOpenAICompat(config.ProviderConfig{Name: "fake", BaseURL: srv.URL, APIKey: "k", Model: "m"}).(ResponsesProvider)
	ch, err := p.ResponsesStream(context.Background(), ResponsesRequest{Model: "m", Stream: true, Raw: []byte(`{"model":"m","input":"hi"}`)})
	if err != nil {
		t.Fatalf("stream error: %v", err)
	}
	var done ResponsesChunk
	for c := range ch {
		if c.Done {
			done = c
		}
	}
	if done.Err == nil {
		t.Fatal("want error when upstream closes before response.completed")
	}
}

func TestOpenAICompatResponsesStreamIncompleteIsTerminalSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data:{\"type\":\"response.incomplete\",\"response\":{\"usage\":{\"input_tokens\":6,\"output_tokens\":1,\"total_tokens\":7}}}\n\n")
	}))
	defer srv.Close()

	p := NewOpenAICompat(config.ProviderConfig{Name: "fake", BaseURL: srv.URL, APIKey: "k", Model: "m"}).(ResponsesProvider)
	ch, err := p.ResponsesStream(context.Background(), ResponsesRequest{Model: "m", Stream: true, Raw: []byte(`{"model":"m","input":"hi"}`)})
	if err != nil {
		t.Fatalf("stream error: %v", err)
	}
	var done ResponsesChunk
	for c := range ch {
		if c.Done {
			done = c
		}
	}
	if done.Err != nil {
		t.Fatalf("response.incomplete must be terminal success, got error: %v", done.Err)
	}
	if done.PromptTokens != 6 || done.CompletionTokens != 1 || done.TotalTokens != 7 {
		t.Fatalf("unexpected usage: %+v", done)
	}
}

func TestOpenAICompatResponsesStreamFailedIsTerminalError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data:{\"type\":\"response.failed\",\"response\":{\"error\":{\"message\":\"upstream exploded\"}}}\n\n")
	}))
	defer srv.Close()

	p := NewOpenAICompat(config.ProviderConfig{Name: "fake", BaseURL: srv.URL, APIKey: "k", Model: "m"}).(ResponsesProvider)
	ch, err := p.ResponsesStream(context.Background(), ResponsesRequest{Model: "m", Stream: true, Raw: []byte(`{"model":"m","input":"hi"}`)})
	if err != nil {
		t.Fatalf("stream error: %v", err)
	}
	var done ResponsesChunk
	for c := range ch {
		if c.Done {
			done = c
		}
	}
	if done.Err == nil || done.Err.Error() != "upstream exploded" {
		t.Fatalf("want terminal error carrying upstream message, got %v", done.Err)
	}
}

func TestOpenAICompatResponsesStreamStopsAfterTerminalEvent(t *testing.T) {
	unblock := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data:{\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":5,\"output_tokens\":2,\"total_tokens\":7}}}\n\n")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-unblock
	}))
	defer srv.Close()
	defer close(unblock)

	p := NewOpenAICompat(config.ProviderConfig{Name: "fake", BaseURL: srv.URL, APIKey: "k", Model: "m"}).(ResponsesProvider)
	ch, err := p.ResponsesStream(context.Background(), ResponsesRequest{Model: "m", Stream: true, Raw: []byte(`{"model":"m","input":"hi"}`)})
	if err != nil {
		t.Fatalf("stream error: %v", err)
	}

	timeout := time.After(2 * time.Second)
	for {
		select {
		case c, ok := <-ch:
			if !ok {
				t.Fatal("stream closed without Done after terminal event")
			}
			if c.Done {
				if c.Err != nil {
					t.Fatalf("unexpected done error: %v", c.Err)
				}
				if c.TotalTokens != 7 {
					t.Fatalf("unexpected usage: %+v", c)
				}
				return
			}
			case <-timeout:
			t.Fatal("timed out waiting for Done; reader must stop after terminal event")
		}
	}
}

func TestOpenAICompatSubscriptionForwardsCodexHeadersAndSanitizesReasoning(t *testing.T) {
	var gotSession, gotConv, gotUA, gotTurnState string
	var gotBody map[string]json.RawMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSession = r.Header.Get("session_id")
		gotConv = r.Header.Get("conversation_id")
		gotUA = r.Header.Get("User-Agent")
		gotTurnState = r.Header.Get("x-codex-turn-state")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		time.Sleep(40 * time.Millisecond)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data:{\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
	}))
	defer srv.Close()

	p := NewOpenAICompat(config.ProviderConfig{
		Name: "cockpit", BaseURL: srv.URL, APIKey: "agt", Model: "gpt-6.3-astra",
		Subscription: true, HeaderTimeout: 500 * time.Millisecond,
	}).(ResponsesProvider)
	raw := `{"model":"gpt-6.3-astra","input":[{"type":"reasoning","id":"rs_no_enc","content":["thought"]},{"type":"reasoning","id":"rs_enc","encrypted_content":"blob","content":["x"]},{"type":"message","role":"user","content":"hi"}]}`
	ch, err := p.ResponsesStream(context.Background(), ResponsesRequest{
		Model:          "gpt-6.3-astra",
		Stream:         true,
		Raw:            []byte(raw),
		SessionID:      "sess-1",
		ConversationID: "conv-1",
		UserAgent:      "codex_cli_rs/0.166.0",
		ExtraHeaders:   map[string]string{"x-codex-turn-state": "ts-1"},
	})
	if err != nil {
		t.Fatalf("stream error: %v", err)
	}
	for c := range ch {
		if c.Done && c.Err != nil {
			t.Fatalf("unexpected stream err: %v", c.Err)
		}
	}
	if gotSession != "sess-1" || gotConv != "conv-1" || gotUA != "codex_cli_rs/0.166.0" || gotTurnState != "ts-1" {
		t.Fatalf("codex headers lost: sess=%q conv=%q ua=%q ts=%q", gotSession, gotConv, gotUA, gotTurnState)
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(gotBody["input"], &items); err != nil {
		t.Fatalf("decode input: %v", err)
	}
	if len(items) != 2 || string(items[0]["id"]) != `"rs_enc"` {
		t.Fatalf("expected unencrypted reasoning dropped and encrypted kept, got %s", gotBody["input"])
	}
}
