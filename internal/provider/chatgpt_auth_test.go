package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"llm-gateway/internal/config"
)

// jwtExpiring builds a fake JWT that expires at exp.
func jwtExpiring(t *testing.T, exp time.Time) string {
	t.Helper()
	return fakeJWT(t, map[string]any{"exp": exp.Unix()})
}

// writeCodexAuth writes an auth.json in the shape `codex login` produces.
func writeCodexAuth(t *testing.T, path, access, refresh, account string) {
	t.Helper()
	doc := map[string]any{
		"OPENAI_API_KEY": nil,
		"tokens": map[string]any{
			"id_token":      "id-1",
			"access_token":  access,
			"refresh_token": refresh,
			"account_id":    account,
		},
		"last_refresh": "2026-11-20T00:00:00Z",
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func authProvider(t *testing.T, dir, refreshURL string, writeback bool) (*chatGPTProvider, string, string) {
	t.Helper()
	authPath := filepath.Join(dir, "auth.json")
	cachePath := filepath.Join(dir, "cache.json")
	p := newTestChatGPT(config.ProviderConfig{
		Name: "chatgpt", Kind: "chatgpt", BaseURL: "http://example.invalid",
		Subscription: true, AnyModel: true,
		AuthFile: authPath, TokenCache: cachePath, AuthWriteback: writeback,
		RefreshURL: refreshURL, ClientID: "client-x",
	})
	return p, authPath, cachePath
}

func TestChatGPTAuthRefreshesExpiredCodexToken(t *testing.T) {
	var gotBody map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		newTok := jwtExpiring(t, time.Now().Add(time.Hour))
		fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"rt-2","expires_in":3600}`, newTok)
	}))
	defer srv.Close()

	dir := t.TempDir()
	stale := jwtExpiring(t, time.Now().Add(-time.Hour))
	p, _, cachePath := authProvider(t, dir, srv.URL, false)
	writeCodexAuth(t, p.auth.authPath, stale, "rt-1", "acct-1")

	tok, acct, err := p.auth.Token(context.Background())
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	if tok == stale || tok == "" {
		t.Fatalf("expected a refreshed token, got %q", tok)
	}
	if acct != "acct-1" {
		t.Errorf("account = %q", acct)
	}
	if gotBody["grant_type"] != "refresh_token" || gotBody["refresh_token"] != "rt-1" || gotBody["client_id"] != "client-x" {
		t.Errorf("refresh request = %+v", gotBody)
	}
	if gotBody["scope"] != "openid profile email" {
		t.Errorf("scope = %q", gotBody["scope"])
	}

	// The rotated refresh token must survive a restart via the gateway cache.
	var cache tokenCacheFile
	b, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatalf("cache not written: %v", err)
	}
	if err := json.Unmarshal(b, &cache); err != nil {
		t.Fatalf("cache decode: %v", err)
	}
	if cache.RefreshToken != "rt-2" {
		t.Errorf("cache refresh token = %q", cache.RefreshToken)
	}
}

func TestChatGPTAuthKeepsValidCodexTokenAndSkipsRefresh(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		fmt.Fprint(w, `{"access_token":"unused"}`)
	}))
	defer srv.Close()

	dir := t.TempDir()
	fresh := jwtExpiring(t, time.Now().Add(time.Hour))
	p, _, _ := authProvider(t, dir, srv.URL, false)
	writeCodexAuth(t, p.auth.authPath, fresh, "rt-1", "acct-1")

	tok, _, err := p.auth.Token(context.Background())
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	if tok != fresh {
		t.Errorf("valid token must be reused, got %q", tok)
	}
	if hits != 0 {
		t.Errorf("refresh endpoint hit %d times", hits)
	}
}

func TestChatGPTAuthPrefersNewerCachedToken(t *testing.T) {
	dir := t.TempDir()
	p, _, cachePath := authProvider(t, dir, "http://127.0.0.1:1", false)

	newer := jwtExpiring(t, time.Now().Add(3*time.Hour))
	b, _ := json.Marshal(tokenCacheFile{AccessToken: newer, RefreshToken: "rt-new", ExpiresAt: time.Now().Add(3 * time.Hour)})
	if err := os.WriteFile(cachePath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	older := jwtExpiring(t, time.Now().Add(time.Hour))
	writeCodexAuth(t, p.auth.authPath, older, "rt-old", "acct-1")

	// Rebuild so the cache is loaded the same way a restart would.
	p2 := newTestChatGPT(config.ProviderConfig{
		Name: "chatgpt", Kind: "chatgpt", BaseURL: "http://example.invalid",
		AuthFile: p.auth.authPath, TokenCache: cachePath, RefreshURL: "http://127.0.0.1:1",
	})
	tok, _, err := p2.auth.Token(context.Background())
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	if tok != newer {
		t.Fatalf("stale auth.json must not override a fresher rotated token")
	}
}

func TestChatGPTAuthWritebackPreservesCodexFile(t *testing.T) {
	newTok := jwtExpiring(t, time.Now().Add(time.Hour))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"access_token":%q,"refresh_token":"rt-2","id_token":"id-2","expires_in":3600}`, newTok)
	}))
	defer srv.Close()

	dir := t.TempDir()
	stale := jwtExpiring(t, time.Now().Add(-time.Hour))
	p, authPath, _ := authProvider(t, dir, srv.URL, true)
	writeCodexAuth(t, authPath, stale, "rt-1", "acct-1")

	if _, _, err := p.auth.Token(context.Background()); err != nil {
		t.Fatalf("Token: %v", err)
	}

	var doc map[string]json.RawMessage
	b, err := os.ReadFile(authPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatalf("auth.json no longer valid JSON: %v", err)
	}
	if _, ok := doc["OPENAI_API_KEY"]; !ok {
		t.Errorf("write-back dropped unrelated keys: %s", b)
	}
	var tokens map[string]string
	if err := json.Unmarshal(doc["tokens"], &tokens); err != nil {
		t.Fatal(err)
	}
	if tokens["access_token"] != newTok || tokens["refresh_token"] != "rt-2" {
		t.Errorf("tokens not updated: %+v", tokens)
	}
	if tokens["account_id"] != "acct-1" {
		t.Errorf("account_id must be preserved: %+v", tokens)
	}
}

func TestChatGPTAuthMissingCredentialsIs401(t *testing.T) {
	dir := t.TempDir()
	p, _, _ := authProvider(t, dir, "http://127.0.0.1:1", false)

	_, _, err := p.auth.Token(context.Background())
	if err == nil || !strings.Contains(err.Error(), "codex login") {
		t.Fatalf("want a codex login hint, got %v", err)
	}

	_, err = p.Responses(context.Background(), ResponsesRequest{Model: "gpt-5-codex", Raw: []byte(`{"model":"gpt-5-codex"}`)})
	if err == nil {
		t.Fatal("expected an error")
	}
	var pe *Error
	if !errors.As(err, &pe) {
		t.Fatalf("want *Error, got %T", err)
	}
	if pe.StatusCode != http.StatusUnauthorized || pe.Retryable {
		t.Errorf("status=%d retryable=%v", pe.StatusCode, pe.Retryable)
	}
	if !strings.Contains(pe.Body, "authentication_error") {
		t.Errorf("body should use the OpenAI error shape: %s", pe.Body)
	}
}

func TestChatGPTRetriesOnceOn401(t *testing.T) {
	newTok := jwtExpiring(t, time.Now().Add(time.Hour))
	var backendHits, refreshHits int
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendHits++
		if r.Header.Get("Authorization") != "Bearer "+newTok {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"error":{"message":"bad token"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"type":"response.completed","response":{"id":"r1","usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`+"\n\n")
	}))
	defer backend.Close()
	refresh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshHits++
		fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600}`, newTok)
	}))
	defer refresh.Close()

	dir := t.TempDir()
	p, authPath, _ := authProvider(t, dir, refresh.URL, false)
	// A different expiry keeps this token textually distinct from newTok.
	old := jwtExpiring(t, time.Now().Add(2*time.Hour))
	writeCodexAuth(t, authPath, old, "rt-1", "acct-1")
	p.cfg.BaseURL = backend.URL

	res, err := p.Responses(context.Background(), ResponsesRequest{Model: "gpt-5-codex", Raw: []byte(`{"model":"gpt-5-codex"}`)})
	if err != nil {
		t.Fatalf("Responses: %v", err)
	}
	if backendHits != 2 || refreshHits != 1 {
		t.Errorf("backend hits=%d refresh hits=%d, want 2/1", backendHits, refreshHits)
	}
	if res.TotalTokens != 3 {
		t.Errorf("tokens = %d", res.TotalTokens)
	}
}

func TestChatGPTAuthReloadsSwitchedAccountWithEarlierExpiry(t *testing.T) {
	dir := t.TempDir()
	p, authPath, _ := authProvider(t, dir, "http://127.0.0.1:1", false)

	acct1Tok := jwtExpiring(t, time.Now().Add(5*time.Hour))
	writeCodexAuth(t, authPath, acct1Tok, "rt-1", "acct-1")

	tok, acct, err := p.auth.Token(context.Background())
	if err != nil {
		t.Fatalf("Token acct-1: %v", err)
	}
	if tok != acct1Tok || acct != "acct-1" {
		t.Fatalf("got (%q, %q), want acct-1", tok, acct)
	}

	// Switch to a different account whose JWT expires earlier than acct-1.
	acct2Tok := jwtExpiring(t, time.Now().Add(time.Hour))
	writeCodexAuth(t, authPath, acct2Tok, "", "acct-2")
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(authPath, future, future); err != nil {
		t.Fatal(err)
	}

	tok, acct, err = p.auth.Token(context.Background())
	if err != nil {
		t.Fatalf("Token acct-2: %v", err)
	}
	if tok != acct2Tok || acct != "acct-2" {
		t.Fatalf("switched account must override earlier expiry: got (%q, %q), want (%q, acct-2)", tok, acct, acct2Tok)
	}
	if p.auth.refresh != "" {
		t.Errorf("old account refresh token leaked across switch: %q", p.auth.refresh)
	}
}
