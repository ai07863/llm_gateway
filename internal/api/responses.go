package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"llm-gateway/internal/provider"
)

type responsesProbe struct {
	Model  string `json:"model"`
	Stream bool   `json:"stream"`
}

type responsesSSEError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

func registerResponses(
	v1 *gin.RouterGroup,
	responses func(c *gin.Context, req provider.ResponsesRequest) (provider.ResponsesResult, error),
	responsesStream func(c *gin.Context, req provider.ResponsesRequest) error,
) {
	v1.POST("/responses", func(c *gin.Context) {
		raw, err := io.ReadAll(c.Request.Body)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": err.Error()}})
			return
		}
		var probe responsesProbe
		if err := json.Unmarshal(raw, &probe); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": err.Error()}})
			return
		}
		if probe.Model == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "model is required"}})
			return
		}
		req := provider.ResponsesRequest{
			Model:          probe.Model,
			Stream:         probe.Stream,
			Raw:            raw,
			SessionID:      c.GetHeader("session_id"),
			ConversationID: c.GetHeader("conversation_id"),
			UserAgent:      c.GetHeader("User-Agent"),
			ExtraHeaders:   codexHeaders(c),
		}
		if probe.Stream {
			if err := responsesStream(c, req); err != nil && !c.Writer.Written() {
				writeResponsesError(c, err)
			}
			return
		}
		res, err := responses(c, req)
		if err != nil {
			writeResponsesError(c, err)
			return
		}
		c.Data(http.StatusOK, "application/json", res.Raw)
	})
}

// codexHeaderAllowlist are the Codex-specific request headers worth passing to
// the subscription backend. Everything else the client sends stays local: the
// gateway is not an open header proxy.
var codexHeaderAllowlist = []string{
	"x-codex-beta-features",
	"x-codex-turn-state",
	"x-codex-routing-hint",
	"x-codex-parent-thread-id",
}

func codexHeaders(c *gin.Context) map[string]string {
	var out map[string]string
	for _, name := range codexHeaderAllowlist {
		if v := c.GetHeader(name); v != "" {
			if out == nil {
				out = make(map[string]string, len(codexHeaderAllowlist))
			}
			out[name] = v
		}
	}
	return out
}

// writeResponsesError mirrors writeError but passes a 4xx upstream body through
// untouched so clients see the provider's native error shape.
func writeResponsesError(c *gin.Context, err error) {
	var pe *provider.Error
	if errors.As(err, &pe) && pe.StatusCode >= 400 && pe.StatusCode < 500 {
		c.Data(pe.StatusCode, "application/json", []byte(pe.Body))
		return
	}
	var se *StatusError
	if errors.As(err, &se) {
		c.JSON(se.Status, gin.H{"error": gin.H{"message": se.Msg}})
		return
	}
	c.JSON(http.StatusBadGateway, gin.H{"error": gin.H{"message": err.Error()}})
}

type responsesFrameInfo struct {
	event bool
	text  bool
	err   bool
}

// inspectResponsesFrame asks whether a forwarded frame contains data, text, or
// a native terminal error. Providers flush one SSE frame per chunk.
func inspectResponsesFrame(raw string) responsesFrameInfo {
	var info responsesFrameInfo
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		info.event = true
		var ev struct {
			Type  string `json:"type"`
			Delta string `json:"delta"`
		}
		if json.Unmarshal([]byte(payload), &ev) != nil {
			continue
		}
		if ev.Type == "response.output_text.delta" && ev.Delta != "" {
			info.text = true
		}
		if ev.Type == "response.failed" || ev.Type == "error" {
			info.err = true
		}
	}
	return info
}

// writeResponsesSSE forwards frames verbatim. Responses streams are terminated
// by response.completed, so no [DONE] sentinel is appended.
func writeResponsesSSE(c *gin.Context, ch <-chan provider.ResponsesChunk) (int, int, error) {
	return writeResponsesSSEWithObserver(c, ch, nil)
}

func writeResponsesSSEWithObserver(c *gin.Context, ch <-chan provider.ResponsesChunk, observe func(firstEvent, firstText bool)) (int, int, error) {
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("X-Accel-Buffering", "no")
	var prompt, completion int
	var streamErr error
	var firstEvent, firstText, nativeErr bool
	c.Stream(func(w io.Writer) bool {
		chunk, ok := <-ch
		if !ok {
			return false
		}
		if chunk.Raw != "" {
			fmt.Fprint(w, chunk.Raw)
			info := inspectResponsesFrame(chunk.Raw)
			if info.err {
				nativeErr = true
			}
			if observe != nil && info.event {
				event := !firstEvent
				text := !firstText && info.text
				if event {
					firstEvent = true
				}
				if text {
					firstText = true
				}
				if event || text {
					observe(event, text)
				}
			}
		}
		if chunk.Done {
			prompt, completion = chunk.PromptTokens, chunk.CompletionTokens
			if chunk.Err != nil {
				streamErr = chunk.Err
				if !nativeErr {
					fmt.Fprintf(w, "event: error\ndata: %s\n\n", mustJSON(responsesSSEError{Type: "error", Message: chunk.Err.Error()}))
				}
			}
			return false
		}
		if chunk.Err != nil {
			streamErr = chunk.Err
			if !nativeErr {
				fmt.Fprintf(w, "event: error\ndata: %s\n\n", mustJSON(responsesSSEError{Type: "error", Message: chunk.Err.Error()}))
			}
			return false
		}
		return true
	})
	return prompt, completion, streamErr
}
