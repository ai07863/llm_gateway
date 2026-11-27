package cache

import (
	"encoding/json"
	"testing"
	"time"

	"llm-gateway/internal/provider"
)

func TestExactCacheHitAndMiss(t *testing.T) {
	c := NewExact(time.Minute)
	req := provider.ChatRequest{Model: "m", Messages: []provider.Message{{Role: "user", Content: "hi"}}}
	key := c.Key(req)

	if _, ok := c.Get(key); ok {
		t.Fatal("expected miss")
	}
	c.Set(key, CachedResult{Content: "answer", PromptTokens: 10, CompletionTokens: 20})
	got, ok := c.Get(key)
	if !ok || got.Content != "answer" || got.PromptTokens != 10 || got.CompletionTokens != 20 {
		t.Fatalf("expected hit with tokens, got %+v %v", got, ok)
	}
}

func TestExactCacheKeyDistinguishesTemperature(t *testing.T) {
	c := NewExact(time.Minute)
	zero := 0.0
	one := 1.0
	base := provider.ChatRequest{Model: "m", Messages: []provider.Message{{Role: "user", Content: "hi"}}}

	reqZero := base
	reqZero.Temperature = &zero
	reqOne := base
	reqOne.Temperature = &one

	keyZero := c.Key(reqZero)
	keyOne := c.Key(reqOne)
	if keyZero == keyOne {
		t.Fatal("keys for different temperatures must differ")
	}

	c.Set(keyZero, CachedResult{Content: "zero-answer"})
	if _, ok := c.Get(keyOne); ok {
		t.Fatal("value cached under temperature=0 must not be returned for temperature=1")
	}
	if got, ok := c.Get(keyZero); !ok || got.Content != "zero-answer" {
		t.Fatalf("expected hit 'zero-answer', got %+v %v", got, ok)
	}
}

func TestExactCacheExpiry(t *testing.T) {
	now := time.Now()
	NowFunc = func() time.Time { return now }
	defer func() { NowFunc = time.Now }()

	c := NewExact(time.Second)
	key := "k"
	c.Set(key, CachedResult{Content: "v"})
	now = now.Add(2 * time.Second)
	if _, ok := c.Get(key); ok {
		t.Fatal("expected expired")
	}
}

func TestExactCacheEvictsOldestWhenFull(t *testing.T) {
	c := NewExactSized(time.Hour, 2)
	c.Set("k1", CachedResult{Content: "v1"})
	c.Set("k2", CachedResult{Content: "v2"})
	c.Set("k3", CachedResult{Content: "v3"})

	if _, ok := c.Get("k1"); ok {
		t.Fatal("oldest entry k1 should have been evicted")
	}
	if _, ok := c.Get("k2"); !ok {
		t.Fatal("k2 should still be present")
	}
	if _, ok := c.Get("k3"); !ok {
		t.Fatal("k3 should be present")
	}
}

func rawRequest(raw string) provider.ChatRequest {
	return provider.ChatRequest{
		Model:    "m",
		Messages: []provider.Message{{Role: "user", Content: "hi"}},
		Raw:      json.RawMessage(raw),
	}
}

func TestExactCacheKeyIncludesUnmodeledParams(t *testing.T) {
	c := NewExact(time.Minute)
	base := rawRequest(`{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":10}`)
	more := rawRequest(`{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":20}`)
	format := rawRequest(`{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":10,"response_format":{"type":"json_object"}}`)
	stop := rawRequest(`{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":10,"stop":["END"]}`)

	key := c.Key(base)
	for name, req := range map[string]provider.ChatRequest{"max_tokens": more, "response_format": format, "stop": stop} {
		if c.Key(req) == key {
			t.Fatalf("%s must produce a distinct cache key", name)
		}
	}
}

func TestExactCacheKeyIgnoresStreamAndKeyOrder(t *testing.T) {
	c := NewExact(time.Minute)
	plain := rawRequest(`{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":10}`)
	stream := rawRequest(`{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":10,"stream":true}`)
	reordered := rawRequest(`{"max_tokens":10,"messages":[{"role":"user","content":"hi"}],"model":"m"}`)

	if c.Key(plain) != c.Key(stream) {
		t.Fatal("stream flag only changes transport and must not split the cache key")
	}
	if c.Key(plain) != c.Key(reordered) {
		t.Fatal("equivalent JSON bodies with different key order must share a cache key")
	}
}

func TestParamsKeyIgnoresMessagesButKeepsGenerationSettings(t *testing.T) {
	a := rawRequest(`{"model":"m","messages":[{"role":"user","content":"hi"}],"temperature":0.2}`)
	b := rawRequest(`{"model":"m","messages":[{"role":"user","content":"something else"}],"temperature":0.2}`)
	warmer := rawRequest(`{"model":"m","messages":[{"role":"user","content":"hi"}],"temperature":0.9}`)

	if ParamsKey(a) != ParamsKey(b) {
		t.Fatal("ParamsKey must ignore messages; scope adds conversation context separately")
	}
	if ParamsKey(a) == ParamsKey(warmer) {
		t.Fatal("ParamsKey must distinguish generation settings")
	}
}
