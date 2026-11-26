package proxy

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"llm-gateway/internal/provider"
)

// unsupportedProviderOnly: a provider that cannot serve chat completions, the way
// a subscription backend serves only /v1/responses.
type unsupportedProvider struct{ name string }

func (u unsupportedProvider) Name() string { return u.name }
func (u unsupportedProvider) Chat(context.Context, provider.ChatRequest) (provider.ChatResponse, error) {
	return provider.ChatResponse{}, fmt.Errorf("%w: responses only", provider.ErrUnsupported)
}
func (u unsupportedProvider) ChatStream(context.Context, provider.ChatRequest) (<-chan provider.StreamChunk, error) {
	return nil, fmt.Errorf("%w: responses only", provider.ErrUnsupported)
}

type okProvider struct{ name string }

func (o okProvider) Name() string { return o.name }
func (o okProvider) Chat(context.Context, provider.ChatRequest) (provider.ChatResponse, error) {
	return provider.ChatResponse{Model: "ok-model", Content: "hello"}, nil
}
func (o okProvider) ChatStream(context.Context, provider.ChatRequest) (<-chan provider.StreamChunk, error) {
	ch := make(chan provider.StreamChunk, 1)
	ch <- provider.StreamChunk{Done: true}
	close(ch)
	return ch, nil
}

func TestChatWithFailoverSkipsUnsupportedProvider(t *testing.T) {
	targets := []Target{
		{Provider: unsupportedProvider{name: "chatgpt"}, Model: "gpt-5-codex"},
		{Provider: okProvider{name: "deepseek"}, Model: "deepseek-chat"},
	}
	resp, used, err := ChatWithFailover(context.Background(), targets, provider.ChatRequest{Model: "gpt-5-codex"})
	if err != nil {
		t.Fatalf("failover should have skipped the unsupported provider: %v", err)
	}
	if used.Name() != "deepseek" || resp.Content != "hello" {
		t.Fatalf("got provider %s content %q", used.Name(), resp.Content)
	}
}

func TestChatWithFailoverReturnsUnsupportedWhenNothingElse(t *testing.T) {
	targets := []Target{{Provider: unsupportedProvider{name: "chatgpt"}, Model: "gpt-5-codex"}}
	_, _, err := ChatWithFailover(context.Background(), targets, provider.ChatRequest{Model: "gpt-5-codex"})
	if !errors.Is(err, provider.ErrUnsupported) {
		t.Fatalf("want ErrUnsupported, got %v", err)
	}
}
