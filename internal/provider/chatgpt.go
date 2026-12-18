package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"llm-gateway/internal/config"
)

// Defaults for the Codex-facing headers the ChatGPT subscription backend expects.
const (
	defaultChatGPTOriginator = "codex_cli_rs"
	defaultChatGPTBeta       = "responses=experimental"
	// defaultChatGPTUserAgent keeps the upstream edge from seeing Go's default
	// agent, which it treats as a non-Codex client.
	defaultChatGPTUserAgent = "codex_cli_rs/0.0.0 (llm-gateway)"
)

// chatGPTProvider serves the Responses API against the ChatGPT subscription
// backend using a Codex OAuth access token. That backend only streams and never
// persists responses, so non-streaming callers are served by aggregating the
// terminal SSE event locally.
type chatGPTProvider struct {
	quota        quotaStore
	cfg          config.ProviderConfig
	client       *http.Client
	streamClient *http.Client
	auth         *chatGPTAuth
	originator   string
	beta         string
}

func NewChatGPT(cfg config.ProviderConfig) Provider {
	// Same transport tuning as the API-key provider: keep the default pool and
	// proxy handling, bound only the header wait. Reasoning models are slow to
	// first token, so the non-streaming total budget is generous.
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 60 * time.Second
	p := &chatGPTProvider{
		cfg:          cfg,
		client:       &http.Client{Timeout: 10 * time.Minute, Transport: tr},
		streamClient: &http.Client{Transport: tr.Clone()},
		auth:         newChatGPTAuth(cfg),
		originator:   cfg.Originator,
		beta:         cfg.Beta,
	}
	if p.originator == "" {
		p.originator = defaultChatGPTOriginator
	}
	switch strings.ToLower(strings.TrimSpace(p.beta)) {
	case "":
		p.beta = defaultChatGPTBeta
	case "-", "none", "off":
		// Escape hatch: the beta flag is not part of the public API and may be
		// retired; allow turning it off without a rebuild.
		p.beta = ""
	}
	return p
}

func (p *chatGPTProvider) Name() string { return p.cfg.Name }

// Chat is unsupported: the subscription backend only speaks the Responses API.
func (p *chatGPTProvider) Chat(context.Context, ChatRequest) (ChatResponse, error) {
	return ChatResponse{}, fmt.Errorf("%w: provider %s serves /v1/responses only", ErrUnsupported, p.cfg.Name)
}

func (p *chatGPTProvider) ChatStream(context.Context, ChatRequest) (<-chan StreamChunk, error) {
	return nil, fmt.Errorf("%w: provider %s serves /v1/responses only", ErrUnsupported, p.cfg.Name)
}

// ChatGPTAccountID extracts chatgpt_account_id from a Codex OAuth access token.
// The claim lives under "https://api.openai.com/auth"; a bare top-level claim is
// accepted too. Returns "" when the token is opaque or the claim is absent, in
// which case the provider simply omits the header and lets Codex supply it.
func ChatGPTAccountID(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return ""
	}
	var claims struct {
		Auth struct {
			AccountID string `json:"chatgpt_account_id"`
		} `json:"https://api.openai.com/auth"`
		AccountID string `json:"chatgpt_account_id"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}
	if claims.Auth.AccountID != "" {
		return claims.Auth.AccountID
	}
	return claims.AccountID
}

// sanitizeInputItems normalizes input history that was produced by a
// non-OpenAI provider before it is replayed to the ChatGPT backend:
//
//   - reasoning items: the backend rejects non-empty plaintext "content"
//     ("array ... maximum length 0"). DashScope emits reasoning_text, so a
//     conversation started on DeepSeek and continued on a GPT model carries
//     content the backend refuses. The backend ignores plaintext reasoning
//     content anyway, so emptying it keeps the request valid.
//   - custom_tool_call items: the backend requires ids to begin with "ctc".
//     Ids copied from another provider may not; the id is not needed to
//     correlate the call (the output references call_id), so drop it.
//
// Both normalizations only affect the upstream request, not what the caller
// receives.
func sanitizeInputItems(m map[string]json.RawMessage) {
	raw, ok := m["input"]
	if !ok {
		return
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		// input may be a plain string; leave it untouched.
		return
	}
	changed := false
	kept := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(item, &obj); err != nil {
			kept = append(kept, item)
			continue
		}
		var typ string
		if t, ok := obj["type"]; ok {
			_ = json.Unmarshal(t, &typ)
		}
		itemChanged := false
		switch typ {
		case "reasoning":
			// A reasoning item without encrypted_content cannot be replayed to
			// the ChatGPT backend: with store=false nothing is persisted
			// server-side, so the id resolves to nothing and the request fails
			// with 404 "Item with id 'rs_...' not found". Such items carry no
			// usable state (their plaintext content is emptied below and the
			// backend ignores it anyway), so drop them instead.
			if !hasEncryptedReasoning(obj) {
				changed = true
				continue
			}
			if c, ok := obj["content"]; ok && string(c) != "[]" && string(c) != "null" {
				obj["content"] = json.RawMessage("[]")
				itemChanged = true
			}
		case "custom_tool_call":
			if idRaw, ok := obj["id"]; ok {
				var id string
				_ = json.Unmarshal(idRaw, &id)
				if !strings.HasPrefix(id, "ctc") {
					delete(obj, "id")
					itemChanged = true
				}
			}
		}
		if itemChanged {
			nb, err := json.Marshal(obj)
			if err != nil {
				kept = append(kept, item)
				continue
			}
			item = nb
			changed = true
		}
		kept = append(kept, item)
	}
	if !changed {
		return
	}
	if nb, err := json.Marshal(kept); err == nil {
		m["input"] = nb
	}
}

// hasEncryptedReasoning reports whether a reasoning item carries the opaque
// encrypted_content blob the ChatGPT backend needs to replay it statelessly.
// Items produced by other providers store null or omit the field entirely,
// and those are unusable upstream.
func hasEncryptedReasoning(obj map[string]json.RawMessage) bool {
	raw, ok := obj["encrypted_content"]
	if !ok {
		return false
	}
	switch strings.TrimSpace(string(raw)) {
	case "", "null", "\"\"", "{}":
		return false
	}
	return true
}

// newRequest builds the upstream call, always as a stream because the backend
// rejects non-streaming requests.
func (p *chatGPTProvider) newRequest(ctx context.Context, req ResponsesRequest, token, accountID string) (*http.Request, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(req.Raw, &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]json.RawMessage{}
	}
	sanitizeInputItems(m)
	model, err := json.Marshal(req.Model)
	if err != nil {
		return nil, err
	}
	m["model"] = model
	m["stream"] = json.RawMessage("true")
	m["store"] = json.RawMessage("false")
	body, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	url := strings.TrimRight(p.cfg.BaseURL, "/") + "/responses"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	h := httpReq.Header
	h.Set("Content-Type", "application/json")
	h.Set("Authorization", "Bearer "+token)
	h.Set("Accept", "text/event-stream")
	h.Set("originator", p.originator)
	if p.beta != "" {
		h.Set("OpenAI-Beta", p.beta)
	}
	if accountID == "" {
		accountID = ChatGPTAccountID(token)
	}
	if accountID != "" {
		h.Set("chatgpt-account-id", accountID)
	}
	if req.SessionID != "" {
		h.Set("session_id", req.SessionID)
	}
	if req.ConversationID != "" {
		h.Set("conversation_id", req.ConversationID)
	}
	h.Set("User-Agent", p.userAgent(req.UserAgent))
	for name, value := range req.ExtraHeaders {
		if value != "" {
			h.Set(name, value)
		}
	}
	return httpReq, nil
}

// userAgent picks the upstream User-Agent: the caller's own first (Codex sends
// a genuine codex_cli_rs/<version> string), then the configured override, then
// the built-in default.
func (p *chatGPTProvider) userAgent(incoming string) string {
	if ua := sanitizeHeaderValue(incoming); ua != "" {
		return ua
	}
	if ua := sanitizeHeaderValue(p.cfg.UserAgent); ua != "" {
		return ua
	}
	return defaultChatGPTUserAgent
}

// sanitizeHeaderValue keeps printable ASCII and bounds the length so a
// malformed client header cannot make net/http reject the upstream request.
func sanitizeHeaderValue(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	b := make([]byte, 0, len(v))
	for i := 0; i < len(v) && len(b) < 256; i++ {
		if c := v[i]; c >= 0x20 && c < 0x7f {
			b = append(b, c)
		}
	}
	return strings.TrimSpace(string(b))
}

// Responses serves a non-streaming client by draining the upstream stream and
// returning the terminal response object.
func (p *chatGPTProvider) Responses(ctx context.Context, req ResponsesRequest) (ResponsesResult, error) {
	ch, err := p.ResponsesStream(ctx, req)
	if err != nil {
		return ResponsesResult{}, err
	}
	var final json.RawMessage
	var prompt, completion, total int
	for chunk := range ch {
		if len(chunk.Final) > 0 {
			final = chunk.Final
		}
		if chunk.Done {
			prompt, completion, total = chunk.PromptTokens, chunk.CompletionTokens, chunk.TotalTokens
			if chunk.Err != nil {
				return ResponsesResult{}, chunk.Err
			}
		}
	}
	if len(final) == 0 {
		return ResponsesResult{}, fmt.Errorf("provider %s: stream ended without a completed response", p.cfg.Name)
	}
	var parsed struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(final, &parsed)
	model := parsed.Model
	if model == "" {
		model = req.Model
	}
	return ResponsesResult{
		Model:            model,
		PromptTokens:     prompt,
		CompletionTokens: completion,
		TotalTokens:      total,
		Raw:              final,
	}, nil
}

type chatGPTEvent struct {
	Type     string          `json:"type"`
	Response json.RawMessage `json:"response"`
}

type chatGPTUsage struct {
	Model string `json:"model"`
	Usage struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
		TotalTokens  int `json:"total_tokens"`
	} `json:"usage"`
}

// openStream sends one request and, on a 401, renews the OAuth token once and
// retries. The retry is bounded so a revoked session fails fast instead of
// looping against the token endpoint.
func (p *chatGPTProvider) openStream(ctx context.Context, req ResponsesRequest) (*http.Response, error) {
	for attempt := 0; ; attempt++ {
		token, accountID, err := p.auth.Token(ctx)
		if err != nil {
			return nil, p.authError(err)
		}
		httpReq, err := p.newRequest(ctx, req, token, accountID)
		if err != nil {
			return nil, err
		}
		res, err := p.streamClient.Do(httpReq)
		if err != nil {
			return nil, NewNetworkError(p.cfg.Name, err)
		}
		if res.StatusCode == http.StatusUnauthorized && attempt == 0 {
			_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4<<10))
			res.Body.Close()
			if _, _, refreshErr := p.auth.Invalidate(ctx, token); refreshErr != nil {
				return nil, p.authError(refreshErr)
			}
			continue
		}
		if res.StatusCode == http.StatusOK || res.StatusCode == http.StatusTooManyRequests {
			p.quota.headers(httpReq.Header.Get("chatgpt-account-id"), res.Header)
		}
		if res.StatusCode >= 400 {
			b, _ := io.ReadAll(res.Body)
			res.Body.Close()
			return nil, p.classifyStatus(res.StatusCode, string(b))
		}
		return res, nil
	}
}

// authError reports a credential problem as a 401 in the OpenAI error shape so
// the Codex TUI shows "log in again" instead of a generic gateway failure.
func (p *chatGPTProvider) authError(err error) error {
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{
			"type":    "authentication_error",
			"code":    "chatgpt_auth_unavailable",
			"message": err.Error(),
		},
	})
	return &Error{
		Provider:   p.cfg.Name,
		StatusCode: http.StatusUnauthorized,
		Retryable:  false,
		Body:       string(body),
		Err:        fmt.Errorf("provider %s: %w", p.cfg.Name, err),
	}
}

func (p *chatGPTProvider) ResponsesStream(ctx context.Context, req ResponsesRequest) (<-chan ResponsesChunk, error) {
	res, err := p.openStream(ctx, req)
	if err != nil {
		return nil, err
	}

	ch := make(chan ResponsesChunk)
	go func() {
		defer close(ch)
		defer res.Body.Close()
		send := func(c ResponsesChunk) bool {
			select {
			case ch <- c:
				return true
			case <-ctx.Done():
				return false
			}
		}

		var frame strings.Builder
		var final json.RawMessage
		var prompt, completion, total int
		var terminal bool
		var terminalErr error

		flush := func() bool {
			if frame.Len() == 0 {
				return true
			}
			raw := frame.String() + "\n"
			frame.Reset()
			return send(ResponsesChunk{Raw: raw})
		}

		scanner := bufio.NewScanner(res.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			line := strings.TrimSuffix(scanner.Text(), "\r")
			if line == "" {
				if !flush() {
					return
				}
				if terminal {
					send(ResponsesChunk{Done: true, Err: terminalErr, Final: final, PromptTokens: prompt, CompletionTokens: completion, TotalTokens: total})
					return
				}
				continue
			}
			frame.WriteString(line)
			frame.WriteByte('\n')
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			var ev chatGPTEvent
			if err := json.Unmarshal([]byte(payload), &ev); err != nil {
				continue
			}
			switch ev.Type {
			case "codex.rate_limits":
				p.quota.event(res.Request.Header.Get("chatgpt-account-id"), payload)
			case "response.completed", "response.incomplete":
				terminal = true
				final = ev.Response
				var parsed chatGPTUsage
				if err := json.Unmarshal(ev.Response, &parsed); err == nil {
					prompt = parsed.Usage.InputTokens
					completion = parsed.Usage.OutputTokens
					total = parsed.Usage.TotalTokens
				}
			case "response.failed", "error":
				terminal = true
				msg := terminalMessage(ev.Response)
				if msg == "" {
					msg = ev.Type
				}
				terminalErr = fmt.Errorf("provider %s: %s", p.cfg.Name, msg)
			}
		}
		if !flush() {
			return
		}
		if err := scanner.Err(); err != nil {
			send(ResponsesChunk{Done: true, Err: err, Final: final, PromptTokens: prompt, CompletionTokens: completion, TotalTokens: total})
			return
		}
		if terminal {
			send(ResponsesChunk{Done: true, Err: terminalErr, Final: final, PromptTokens: prompt, CompletionTokens: completion, TotalTokens: total})
			return
		}
		send(ResponsesChunk{Done: true, Err: errors.New("upstream stream ended before response.completed"), Final: final, PromptTokens: prompt, CompletionTokens: completion, TotalTokens: total})
	}()
	return ch, nil
}

// terminalMessage digs the human-readable reason out of a failed/error event.
func terminalMessage(raw json.RawMessage) string {
	var failed struct {
		Error struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &failed); err != nil {
		return ""
	}
	if failed.Error.Message != "" {
		return failed.Error.Message
	}
	if failed.Error.Code != "" {
		return failed.Error.Code
	}
	return failed.Message
}

// classifyStatus turns an upstream HTTP error into a gateway error. Plan limits
// (429 usage/quota) are terminal: retrying wastes a call and silently falling
// back to a paid provider would spend money the user did not ask to spend.
func (p *chatGPTProvider) classifyStatus(status int, body string) error {
	if status == http.StatusTooManyRequests && isPlanLimit(body) {
		return &Error{
			Provider:   p.cfg.Name,
			StatusCode: status,
			Retryable:  false,
			Body:       body,
			Err:        fmt.Errorf("provider %s: ChatGPT plan limit reached (no retry, no fallback): %s", p.cfg.Name, truncate(body, 300)),
		}
	}
	return NewStatusError(p.cfg.Name, status, body)
}

// isPlanLimit recognises subscription-quota rejections versus ordinary rate
// limiting, which should still be retried.
func isPlanLimit(body string) bool {
	b := strings.ToLower(body)
	for _, marker := range []string{"usage_limit_reached", "usage limit", "quota", "limit reached", "insufficient_quota"} {
		if strings.Contains(b, marker) {
			return true
		}
	}
	return false
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
