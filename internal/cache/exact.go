package cache

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"

	"llm-gateway/internal/provider"
)

var NowFunc = time.Now

// CachedResult carries the cached completion together with the token counts
// that produced it, so a cache hit can still be attributed to cost savings.
type CachedResult struct {
	Content          string
	PromptTokens     int
	CompletionTokens int
}

type entry struct {
	res     CachedResult
	expires time.Time
}

// defaultMaxEntries bounds the exact cache so a long-running gateway does not
// grow without limit (TTL alone only prevents hits, never reclaims memory).
const defaultMaxEntries = 5000

type Exact struct {
	mu    sync.RWMutex
	ttl   time.Duration
	max   int
	m     map[string]entry
	order []string
}

func NewExact(ttl time.Duration) *Exact {
	return NewExactSized(ttl, defaultMaxEntries)
}

func NewExactSized(ttl time.Duration, max int) *Exact {
	return &Exact{ttl: ttl, max: max, m: make(map[string]entry)}
}

// Key identifies an exact repeat of a chat request. Two requests share a key
// only when every field that can change the answer matches, including original
// body fields this gateway does not model (max_tokens, response_format, stop,
// top_p, seed, ...).
func (c *Exact) Key(req provider.ChatRequest) string {
	return RequestKey(req)
}

// RequestKey hashes the model, the parsed messages and the client's original
// request body. "stream" is dropped because it changes transport only: a
// streamed and a non-streamed request for the same prompt can share an answer.
func RequestKey(req provider.ChatRequest) string {
	b, _ := json.Marshal(struct {
		Model       string             `json:"model"`
		Messages    []provider.Message `json:"messages,omitempty"`
		Temperature *float64           `json:"temperature,omitempty"`
		Tools       json.RawMessage    `json:"tools,omitempty"`
		Params      json.RawMessage    `json:"params,omitempty"`
	}{req.Model, req.Messages, req.Temperature, req.Tools, params(req.Raw, "stream")})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ParamsKey hashes the model plus generation parameters, leaving the message
// list out so it can scope a semantic cache whose query is the last user turn.
func ParamsKey(req provider.ChatRequest) string {
	b, _ := json.Marshal(struct {
		Model  string          `json:"model"`
		Params json.RawMessage `json:"params,omitempty"`
	}{req.Model, params(req.Raw, "stream", "messages")})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// params returns the raw body with transport-only keys removed and object keys
// sorted, so equivalent JSON bodies (different key order, same values) map to
// the same fingerprint. An unparseable body is hashed verbatim, which can only
// cause extra misses.
func params(raw json.RawMessage, strip ...string) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var body map[string]any
	if err := dec.Decode(&body); err != nil {
		return raw
	}
	for _, k := range strip {
		delete(body, k)
	}
	out, err := json.Marshal(body)
	if err != nil {
		return raw
	}
	return out
}

func (c *Exact) Get(key string) (CachedResult, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	e, ok := c.m[key]
	if !ok || NowFunc().After(e.expires) {
		return CachedResult{}, false
	}
	return e.res, true
}

func (c *Exact) Set(key string, res CachedResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.m[key]; !exists {
		c.order = append(c.order, key)
	}
	c.m[key] = entry{res: res, expires: NowFunc().Add(c.ttl)}
	c.evictLocked()
}

// evictLocked drops expired entries, then oldest-inserted entries, until the
// cache is within its size bound. Caller must hold the write lock.
func (c *Exact) evictLocked() {
	if c.max <= 0 {
		return
	}
	now := NowFunc()
	for k, e := range c.m {
		if now.After(e.expires) {
			delete(c.m, k)
		}
	}
	for len(c.m) > c.max && len(c.order) > 0 {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.m, oldest)
	}
}
