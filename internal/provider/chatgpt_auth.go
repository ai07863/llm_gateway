package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"llm-gateway/internal/config"
)

// OAuth defaults mirror the Codex CLI: same client id and token endpoint, so a
// refresh performed here keeps the same session valid instead of forking it.
const (
	defaultRefreshURL = "https://auth.openai.com/oauth/token"
	defaultClientID   = "app_EMoamEEZ73f0CkXaXp7hrann"
	refreshScope      = "openid profile email"
	// refreshSkew renews slightly ahead of expiry so a request never races it.
	refreshSkew = 2 * time.Minute
)

// codexAuthFile mirrors the parts of ~/.codex/auth.json the gateway needs. The
// file is written by `codex login`; read-only unless write-back is enabled.
type codexAuthFile struct {
	Tokens *struct {
		IDToken      string `json:"id_token"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		AccountID    string `json:"account_id"`
	} `json:"tokens"`
}

type oauthTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	IDToken      string `json:"id_token"`
	ExpiresIn    int    `json:"expires_in"`
}

type tokenCacheFile struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	AccountID    string    `json:"account_id"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// chatGPTAuth owns the OAuth credential lifecycle: it prefers the file Codex
// wrote, falls back to its own refreshed cache, and renews with the refresh
// token when the access token is missing/expired or the backend rejects it.
type chatGPTAuth struct {
	mu sync.Mutex

	// static is an explicit CHATGPT_ACCESS_TOKEN override; it is never refreshed.
	static string

	access    string
	refresh   string
	accountID string
	expiry    time.Time

	authPath   string
	cachePath  string
	writeback  bool
	refreshURL string
	clientID   string
	client     *http.Client
	now        func() time.Time

	stamp fileStamp
}

type fileStamp struct {
	mod  time.Time
	size int64
}

func newChatGPTAuth(cfg config.ProviderConfig) *chatGPTAuth {
	a := &chatGPTAuth{
		static:     strings.TrimSpace(cfg.APIKey),
		accountID:  cfg.AccountID,
		authPath:   cfg.AuthFile,
		cachePath:  cfg.TokenCache,
		writeback:  cfg.AuthWriteback,
		refreshURL: cfg.RefreshURL,
		clientID:   cfg.ClientID,
		client:     &http.Client{Timeout: 30 * time.Second},
		now:        time.Now,
	}
	if a.refreshURL == "" {
		a.refreshURL = defaultRefreshURL
	}
	if a.clientID == "" {
		a.clientID = defaultClientID
	}
	a.loadCache()
	a.reloadAuthLocked(true)
	return a
}

// Token returns a usable access token and account id, refreshing if needed.
func (a *chatGPTAuth) Token(ctx context.Context) (string, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.static != "" {
		return a.static, a.accountID, nil
	}
	a.reloadAuthLocked(false)
	if a.access != "" && !a.expiredLocked() {
		return a.access, a.accountID, nil
	}
	if a.refresh != "" {
		if err := a.refreshLocked(ctx); err != nil {
			return "", "", err
		}
		return a.access, a.accountID, nil
	}
	if a.access != "" {
		// Expired and no renewal path: send it anyway, the upstream may still
		// accept it and it gives a more accurate error than failing locally.
		return a.access, a.accountID, nil
	}
	path := a.authPath
	if path == "" {
		path = "~/.codex/auth.json"
	}
	return "", "", fmt.Errorf("no ChatGPT credentials: set CHATGPT_ACCESS_TOKEN, or run `codex login` so %s exists", path)
}

// Invalidate handles a 401 from the backend: refresh once and return the new
// token. A caller that lost a refresh race gets the current token instead.
func (a *chatGPTAuth) Invalidate(ctx context.Context, used string) (string, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reloadAuthLocked(false)
	if a.access != "" && a.access != used {
		return a.access, a.accountID, nil
	}
	if a.refresh == "" {
		return "", "", fmt.Errorf("ChatGPT rejected the access token and no refresh token is available; run `codex login` again")
	}
	if err := a.refreshLocked(ctx); err != nil {
		return "", "", err
	}
	return a.access, a.accountID, nil
}

func (a *chatGPTAuth) expiredLocked() bool {
	return !a.expiry.IsZero() && !a.now().Before(a.expiry.Add(-refreshSkew))
}

// reloadAuthLocked adopts the token Codex wrote when it is at least as fresh as
// ours, or unconditionally when Codex switched to a different account.
// Comparing JWT expiry for the same account keeps our rotated refresh token
// when auth.json still holds the previous one.
func (a *chatGPTAuth) reloadAuthLocked(force bool) {
	if a.authPath == "" {
		return
	}
	st, err := os.Stat(a.authPath)
	if err != nil || st.IsDir() {
		return
	}
	stamp := fileStamp{mod: st.ModTime(), size: st.Size()}
	if !force && stamp == a.stamp {
		return
	}
	a.stamp = stamp
	b, err := os.ReadFile(a.authPath)
	if err != nil {
		return
	}
	var f codexAuthFile
	if json.Unmarshal(b, &f) != nil || f.Tokens == nil || f.Tokens.AccessToken == "" {
		return
	}
	tok := f.Tokens.AccessToken
	newAcct := f.Tokens.AccountID
	if newAcct == "" {
		newAcct = ChatGPTAccountID(tok)
	}
	curAcct := a.accountID
	if curAcct == "" {
		curAcct = ChatGPTAccountID(a.access)
	}
	switched := newAcct != "" && curAcct != "" && newAcct != curAcct
	if a.access != "" && !switched && tokenExpiry(tok).Before(tokenExpiry(a.access)) {
		return
	}
	a.access = tok
	if switched || f.Tokens.RefreshToken != "" {
		a.refresh = f.Tokens.RefreshToken
	}
	if switched || newAcct != "" {
		a.accountID = newAcct
	}
	a.expiry = tokenExpiry(tok)
}

func (a *chatGPTAuth) refreshLocked(ctx context.Context) error {
	payload, err := json.Marshal(map[string]string{
		"client_id":     a.clientID,
		"grant_type":    "refresh_token",
		"refresh_token": a.refresh,
		"scope":         refreshScope,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.refreshURL, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := a.client.Do(req)
	if err != nil {
		return fmt.Errorf("refresh ChatGPT token: %w", err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode >= 300 {
		return fmt.Errorf("refresh ChatGPT token: status %d: %s", res.StatusCode, truncate(string(body), 300))
	}
	var out oauthTokenResponse
	if err := json.Unmarshal(body, &out); err != nil || out.AccessToken == "" {
		return fmt.Errorf("refresh ChatGPT token: malformed response: %s", truncate(string(body), 300))
	}
	a.access = out.AccessToken
	if out.RefreshToken != "" {
		a.refresh = out.RefreshToken
	}
	switch exp := tokenExpiry(out.AccessToken); {
	case !exp.IsZero():
		a.expiry = exp
	case out.ExpiresIn > 0:
		a.expiry = a.now().Add(time.Duration(out.ExpiresIn) * time.Second)
	default:
		a.expiry = time.Time{}
	}
	if a.accountID == "" {
		a.accountID = ChatGPTAccountID(out.AccessToken)
	}
	a.persistLocked()
	if a.writeback {
		a.writebackLocked(out)
	}
	return nil
}

func (a *chatGPTAuth) loadCache() {
	if a.cachePath == "" {
		return
	}
	b, err := os.ReadFile(a.cachePath)
	if err != nil {
		return
	}
	var c tokenCacheFile
	if json.Unmarshal(b, &c) != nil || c.AccessToken == "" {
		return
	}
	a.access = c.AccessToken
	if c.RefreshToken != "" {
		a.refresh = c.RefreshToken
	}
	if c.AccountID != "" && a.accountID == "" {
		a.accountID = c.AccountID
	}
	a.expiry = c.ExpiresAt
	if a.expiry.IsZero() {
		a.expiry = tokenExpiry(c.AccessToken)
	}
}

func (a *chatGPTAuth) persistLocked() {
	if a.cachePath == "" {
		return
	}
	b, err := json.MarshalIndent(tokenCacheFile{
		AccessToken:  a.access,
		RefreshToken: a.refresh,
		AccountID:    a.accountID,
		ExpiresAt:    a.expiry,
	}, "", "  ")
	if err != nil {
		return
	}
	if dir := filepath.Dir(a.cachePath); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o700)
	}
	_ = writeFileAtomic(a.cachePath, b)
}

// writebackLocked mirrors a rotated token into ~/.codex/auth.json so Codex and
// the gateway do not drift apart. Off by default: it rewrites a file owned by
// another program.
func (a *chatGPTAuth) writebackLocked(out oauthTokenResponse) {
	b, err := os.ReadFile(a.authPath)
	if err != nil {
		return
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(b, &doc) != nil {
		return
	}
	tokens := map[string]json.RawMessage{}
	if raw, ok := doc["tokens"]; ok {
		_ = json.Unmarshal(raw, &tokens)
	}
	set := func(k, v string) {
		if v == "" {
			return
		}
		if raw, err := json.Marshal(v); err == nil {
			tokens[k] = raw
		}
	}
	set("access_token", out.AccessToken)
	set("refresh_token", out.RefreshToken)
	set("id_token", out.IDToken)
	tb, err := json.Marshal(tokens)
	if err != nil {
		return
	}
	doc["tokens"] = tb
	if lb, err := json.Marshal(a.now().UTC().Format(time.RFC3339)); err == nil {
		doc["last_refresh"] = lb
	}
	nb, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return
	}
	_ = writeFileAtomic(a.authPath, nb)
}

// writeFileAtomic replaces path via a temp file so a crash cannot leave a
// half-written credential behind.
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-auth-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	_ = tmp.Chmod(0o600)
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// tokenExpiry reads exp from a JWT without verifying the signature.
func tokenExpiry(token string) time.Time {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return time.Time{}
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		if payload, err = base64.URLEncoding.DecodeString(parts[1]); err != nil {
			return time.Time{}
		}
	}
	var claims struct {
		Exp float64 `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.Exp <= 0 {
		return time.Time{}
	}
	return time.Unix(int64(claims.Exp), 0)
}
