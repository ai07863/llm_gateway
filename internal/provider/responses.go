package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

type ResponsesRequest struct {
	Model  string
	Stream bool
	Raw    []byte
	// SessionID / ConversationID are forwarded as the session_id and
	// conversation_id headers the Codex backend uses for conversation affinity.
	SessionID      string
	ConversationID string
	// UserAgent is the caller's own User-Agent. The ChatGPT backend rejects
	// generic agents, so the subscription provider prefers it over its default.
	UserAgent string
	// ExtraHeaders carries a small allowlist of Codex-specific headers the
	// backend understands (x-codex-beta-features and friends).
	ExtraHeaders map[string]string
}

type ResponsesResult struct {
	Model            string
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
	Raw              []byte
}

type ResponsesChunk struct {
	Raw string
	// Final carries the terminal event's full response object when the upstream
	// reports one, so non-streaming callers can aggregate a streamed answer.
	Final json.RawMessage

	Done             bool
	PromptTokens     int
	CompletionTokens int
	TotalTokens      int
	Err              error
}

type ResponsesProvider interface {
	Responses(ctx context.Context, req ResponsesRequest) (ResponsesResult, error)
	ResponsesStream(ctx context.Context, req ResponsesRequest) (<-chan ResponsesChunk, error)
}

var _ ResponsesProvider = (*openAICompat)(nil)

type responsesPayload struct {
	Model string `json:"model"`
	Usage struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
		TotalTokens  int `json:"total_tokens"`
	} `json:"usage"`
}

// prepareResponsesBody rewrites the top-level model and, for streams, forces
// stream=true while leaving every other client field untouched. When
// subscription is true (e.g. Cockpit pooling ChatGPT accounts), it keeps
// encrypted reasoning blobs and drops non-OpenAI reasoning items instead.
func prepareResponsesBody(raw []byte, model string, stream, subscription bool) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	mb, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	m["model"] = mb
	if stream {
		m["stream"] = json.RawMessage("true")
	}
	if subscription {
		sanitizeInputItems(m)
	} else if in, ok := m["input"]; ok {
		if fixed, changed := stripEncryptedContentParts(in); changed {
			m["input"] = fixed
		}
	}
	return json.Marshal(m)
}

func (p *openAICompat) newResponsesHTTPRequest(ctx context.Context, req ResponsesRequest, stream bool) (*http.Request, error) {
	body, err := prepareResponsesBody(req.Raw, req.Model, stream, p.cfg.Subscription)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(p.cfg.BaseURL, "/")+"/responses", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
	if req.SessionID != "" {
		httpReq.Header.Set("session_id", req.SessionID)
	}
	if req.ConversationID != "" {
		httpReq.Header.Set("conversation_id", req.ConversationID)
	}
	if ua := sanitizeHeaderValue(req.UserAgent); ua != "" {
		httpReq.Header.Set("User-Agent", ua)
	}
	for name, value := range req.ExtraHeaders {
		if value != "" {
			httpReq.Header.Set(name, value)
		}
	}
	return httpReq, nil
}

// stripEncryptedContentParts removes content parts of type "encrypted_content"
// from every input item. OpenAI reasoning and agent items carry opaque
// encrypted_content blobs that OpenAI-compatible upstreams such as DashScope
// reject for assistant-role messages ("Invalid content type: encrypted_content"),
// which aborts the stream before response.completed. Those upstreams cannot use
// the blobs anyway, so dropping them keeps the readable text and tool history.
func stripEncryptedContentParts(raw json.RawMessage) (json.RawMessage, bool) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return raw, false
	}
	changed := false
	for i, item := range items {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(item, &obj); err != nil {
			continue
		}
		contentRaw, ok := obj["content"]
		if !ok {
			continue
		}
		var parts []json.RawMessage
		if err := json.Unmarshal(contentRaw, &parts); err != nil {
			continue
		}
		kept := make([]json.RawMessage, 0, len(parts))
		dropped := false
		for _, part := range parts {
			var p struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(part, &p) == nil && p.Type == "encrypted_content" {
				dropped = true
				continue
			}
			kept = append(kept, part)
		}
		if !dropped {
			continue
		}
		newContent, err := json.Marshal(kept)
		if err != nil {
			continue
		}
		obj["content"] = newContent
		newItem, err := json.Marshal(obj)
		if err != nil {
			continue
		}
		items[i] = newItem
		changed = true
	}
	if !changed {
		return raw, false
	}
	out, err := json.Marshal(items)
	if err != nil {
		return raw, false
	}
	return out, true
}

func (p *openAICompat) Responses(ctx context.Context, req ResponsesRequest) (ResponsesResult, error) {
	httpReq, err := p.newResponsesHTTPRequest(ctx, req, false)
	if err != nil {
		return ResponsesResult{}, err
	}

	res, err := p.client.Do(httpReq)
	if err != nil {
		return ResponsesResult{}, NewNetworkError(p.cfg.Name, err)
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		b, _ := io.ReadAll(res.Body)
		return ResponsesResult{}, NewStatusError(p.cfg.Name, res.StatusCode, string(b))
	}
	respBody, err := io.ReadAll(res.Body)
	if err != nil {
		return ResponsesResult{}, err
	}
	var parsed responsesPayload
	_ = json.Unmarshal(respBody, &parsed)
	model := parsed.Model
	if model == "" {
		model = req.Model
	}
	return ResponsesResult{
		Model:            model,
		PromptTokens:     parsed.Usage.InputTokens,
		CompletionTokens: parsed.Usage.OutputTokens,
		TotalTokens:      parsed.Usage.TotalTokens,
		Raw:              respBody,
	}, nil
}

type responsesEvent struct {
	Type  string `json:"type"`
	Error struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	} `json:"error"`
	Response struct {
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
			TotalTokens  int `json:"total_tokens"`
		} `json:"usage"`
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	} `json:"response"`
}

func (p *openAICompat) ResponsesStream(ctx context.Context, req ResponsesRequest) (<-chan ResponsesChunk, error) {
	httpReq, err := p.newResponsesHTTPRequest(ctx, req, true)
	if err != nil {
		return nil, err
	}

	res, err := p.streamClient.Do(httpReq)
	if err != nil {
		return nil, NewNetworkError(p.cfg.Name, err)
	}
	if res.StatusCode >= 400 {
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return nil, NewStatusError(p.cfg.Name, res.StatusCode, string(b))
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
		var prompt, completion, total int
		var terminal bool
		var terminalErr error
		scanner := bufio.NewScanner(res.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

		flush := func() bool {
			if frame.Len() == 0 {
				return true
			}
			raw := frame.String() + "\n"
			frame.Reset()
			return send(ResponsesChunk{Raw: raw})
		}

		handleEvent := func(ev responsesEvent) {
			switch ev.Type {
			case "response.completed", "response.incomplete":
				terminal = true
				prompt = ev.Response.Usage.InputTokens
				completion = ev.Response.Usage.OutputTokens
				total = ev.Response.Usage.TotalTokens
			case "response.failed", "error":
				terminal = true
				msg := ev.Response.Error.Message
				if msg == "" {
					msg = ev.Error.Message
				}
				if msg == "" {
					msg = ev.Type
				}
				terminalErr = errors.New(msg)
			}
		}

		for scanner.Scan() {
			line := strings.TrimSuffix(scanner.Text(), "\r")
			if line == "" {
				if !flush() {
					return
				}
				if terminal {
					send(ResponsesChunk{Done: true, Err: terminalErr, PromptTokens: prompt, CompletionTokens: completion, TotalTokens: total})
					return
				}
				continue
			}
			frame.WriteString(line)
			frame.WriteByte('\n')
			if strings.HasPrefix(line, "data:") {
				payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				var ev responsesEvent
				if err := json.Unmarshal([]byte(payload), &ev); err == nil {
					handleEvent(ev)
				}
			}
		}
		if !flush() {
			return
		}
		if err := scanner.Err(); err != nil {
			send(ResponsesChunk{Done: true, Err: err, PromptTokens: prompt, CompletionTokens: completion, TotalTokens: total})
			return
		}
		if terminal {
			send(ResponsesChunk{Done: true, Err: terminalErr, PromptTokens: prompt, CompletionTokens: completion, TotalTokens: total})
			return
		}
		send(ResponsesChunk{Done: true, Err: errors.New("upstream stream ended before response.completed"), PromptTokens: prompt, CompletionTokens: completion, TotalTokens: total})
	}()
	return ch, nil
}
