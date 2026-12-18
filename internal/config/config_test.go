package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeDotEnv(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func chdir(t *testing.T, dir string) {
	t.Helper()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	// Keep provider auto-detection deterministic: never pick up the real
	// ~/.codex/auth.json of whoever runs the tests.
	t.Setenv("CHATGPT_AUTH_FILE", filepath.Join(dir, "codex-auth.json"))
	t.Setenv("CHATGPT_ENABLED", "")
	t.Cleanup(func() { _ = os.Chdir(old) })
}

func clearEnv(t *testing.T, keys ...string) {
	t.Helper()
	for _, k := range keys {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
}

func TestLoadAutoLoadsDotEnv(t *testing.T) {
	dir := t.TempDir()
	writeDotEnv(t, dir, "GATEWAY_TOKEN=from-dotenv\nBUDGET_MONTHLY_LIMIT=42\nDEEPSEEK_API_KEY=sk-test\n")
	clearEnv(t, "GATEWAY_TOKEN", "BUDGET_MONTHLY_LIMIT", "DEEPSEEK_API_KEY", "OPENAI_API_KEY")
	chdir(t, dir)

	s, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if s.GatewayToken != "from-dotenv" {
		t.Fatalf("want token from .env, got %q", s.GatewayToken)
	}
	if s.BudgetMonthlyLimit != 42 {
		t.Fatalf("want budget 42, got %v", s.BudgetMonthlyLimit)
	}
	if len(s.Providers) != 1 || s.Providers[0].Name != "deepseek" {
		t.Fatalf("want deepseek provider from .env, got %+v", s.Providers)
	}
}

func TestLoadAddsDashscopeProvider(t *testing.T) {
	dir := t.TempDir()
	writeDotEnv(t, dir, "DASHSCOPE_API_KEY=sk-test\n")
	clearEnv(t, "DEEPSEEK_API_KEY", "OPENAI_API_KEY", "DASHSCOPE_API_KEY",
		"DASHSCOPE_BASE_URL", "DASHSCOPE_MODEL", "DASHSCOPE_EMBED_MODEL")
	chdir(t, dir)

	s, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	var got *ProviderConfig
	for i := range s.Providers {
		if s.Providers[i].Name == "dashscope" {
			got = &s.Providers[i]
		}
	}
	if got == nil {
		t.Fatalf("want dashscope provider from .env, got %+v", s.Providers)
	}
	if got.BaseURL != "https://dashscope.aliyuncs.com/compatible-mode/v1" {
		t.Fatalf("want dashscope OpenAI-compatible base url, got %q", got.BaseURL)
	}
	if got.Model != "qwen-plus" {
		t.Fatalf("want default model qwen-plus, got %q", got.Model)
	}
	if got.APIKey != "sk-test" {
		t.Fatalf("want key from .env, got %q", got.APIKey)
	}
}

func TestLoadAddsCockpitProvider(t *testing.T) {
	dir := t.TempDir()
	writeDotEnv(t, dir, "COCKPIT_API_KEY=agt-test\nCOCKPIT_MODELS=gpt-6.3-astra,gpt-6.2-sol\nSTREAM_FIRST_FRAME_TIMEOUT=180s\n")
	clearEnv(t, "DEEPSEEK_API_KEY", "OPENAI_API_KEY", "DASHSCOPE_API_KEY",
		"COCKPIT_API_KEY", "COCKPIT_BASE_URL", "COCKPIT_MODEL", "COCKPIT_MODELS",
		"COCKPIT_SKIP_BREAKER", "STREAM_FIRST_FRAME_TIMEOUT")
	chdir(t, dir)

	s, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	var got *ProviderConfig
	for i := range s.Providers {
		if s.Providers[i].Name == "cockpit" {
			got = &s.Providers[i]
		}
	}
	if got == nil {
		t.Fatalf("want cockpit provider from .env, got %+v", s.Providers)
	}
	if got.BaseURL != "http://127.0.0.1:50063/v1" {
		t.Fatalf("want cockpit local base url, got %q", got.BaseURL)
	}
	if got.Model != "gpt-6.3-astra" {
		t.Fatalf("want default model gpt-6.3-astra, got %q", got.Model)
	}
	if got.APIKey != "agt-test" {
		t.Fatalf("want key from .env, got %q", got.APIKey)
	}
	if len(got.Models) != 2 || got.Models[1] != "gpt-6.2-sol" {
		t.Fatalf("want extra cockpit models, got %+v", got.Models)
	}
	if !got.Subscription || !got.AnyModel || !got.SkipBreaker {
		t.Fatalf("cockpit must be subscription catch-all with SkipBreaker: %+v", *got)
	}
	if got.HeaderTimeout != 180*time.Second {
		t.Fatalf("want HeaderTimeout 180s, got %v", got.HeaderTimeout)
	}
}

func TestLoadEnvTakesPrecedenceOverDotEnv(t *testing.T) {
	dir := t.TempDir()
	writeDotEnv(t, dir, "GATEWAY_TOKEN=from-dotenv\n")
	clearEnv(t, "GATEWAY_TOKEN")
	t.Setenv("GATEWAY_TOKEN", "from-env")
	chdir(t, dir)

	s, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if s.GatewayToken != "from-env" {
		t.Fatalf("want env to win over .env, got %q", s.GatewayToken)
	}
}

func TestLoadPricingSettings(t *testing.T) {
	dir := t.TempDir()
	writeDotEnv(t, dir, "PRICING_URL=https://example.com/pricing.json\nPRICING_REFRESH_INTERVAL=30m\n")
	clearEnv(t, "PRICING_URL", "PRICING_REFRESH_INTERVAL")
	chdir(t, dir)

	s, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if s.PricingURL != "https://example.com/pricing.json" {
		t.Fatalf("want pricing url from .env, got %q", s.PricingURL)
	}
	if s.PricingRefreshInterval != 30*time.Minute {
		t.Fatalf("want 30m interval, got %v", s.PricingRefreshInterval)
	}
}

func TestLoadPricingDefaultsTo6h(t *testing.T) {
	dir := t.TempDir()
	writeDotEnv(t, dir, "GATEWAY_TOKEN=x\n")
	clearEnv(t, "PRICING_URL", "PRICING_REFRESH_INTERVAL", "GATEWAY_TOKEN")
	chdir(t, dir)

	s, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if s.PricingURL != "" {
		t.Fatalf("want empty pricing url, got %q", s.PricingURL)
	}
	if s.PricingRefreshInterval != 6*time.Hour {
		t.Fatalf("want 6h default, got %v", s.PricingRefreshInterval)
	}
}

func TestLoadStreamFirstFrameTimeout(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	clearEnv(t, "STREAM_FIRST_FRAME_TIMEOUT", "DEEPSEEK_API_KEY", "OPENAI_API_KEY", "DASHSCOPE_API_KEY")

	t.Setenv("STREAM_FIRST_FRAME_TIMEOUT", "12s")
	s, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if s.StreamFirstFrameTimeout != 12*time.Second {
		t.Fatalf("want 12s, got %v", s.StreamFirstFrameTimeout)
	}

	// Unset, malformed and non-positive values must keep the 30s production
	// default rather than disabling the silent-upstream guard.
	for _, value := range []string{"", "soon", "0", "-3s"} {
		t.Setenv("STREAM_FIRST_FRAME_TIMEOUT", value)
		s, err = Load()
		if err != nil {
			t.Fatalf("load with %q: %v", value, err)
		}
		if s.StreamFirstFrameTimeout != 30*time.Second {
			t.Fatalf("value %q must fall back to 30s, got %v", value, s.StreamFirstFrameTimeout)
		}
	}
}

func TestLoadRetentionDays(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	clearEnv(t, "RETENTION_DAYS", "DEEPSEEK_API_KEY", "OPENAI_API_KEY", "DASHSCOPE_API_KEY")

	t.Setenv("RETENTION_DAYS", "30")
	s, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if s.RetentionDays != 30 {
		t.Fatalf("want 30, got %d", s.RetentionDays)
	}

	t.Setenv("RETENTION_DAYS", "not-a-number")
	s, err = Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if s.RetentionDays != 0 {
		t.Fatalf("invalid value must fall back to 0, got %d", s.RetentionDays)
	}
}
func TestLoadAdditionalModels(t *testing.T) {
	dir := t.TempDir()
	chdir(t, dir)
	clearEnv(t, "DEEPSEEK_API_KEY", "OPENAI_API_KEY", "DASHSCOPE_API_KEY",
		"DASHSCOPE_BASE_URL", "DASHSCOPE_MODEL", "DASHSCOPE_MODELS", "DASHSCOPE_EMBED_MODEL")
	t.Setenv("DASHSCOPE_API_KEY", "sk-test")
	t.Setenv("DASHSCOPE_MODEL", "deepseek-v4.1-flash")
	t.Setenv("DASHSCOPE_MODELS", " deepseek-v4.1-flash-1017 , ,deepseek-v4.1-flash ,other-model ")

	s, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	var got []string
	for _, p := range s.Providers {
		if p.Name == "dashscope" {
			got = p.Models
		}
	}
	want := []string{"deepseek-v4.1-flash", "deepseek-v4.1-flash-1017", "other-model"}
	if len(got) != len(want) {
		t.Fatalf("want models %v, got %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("want models %v, got %v", want, got)
		}
	}
}

func TestLoadChatGPTProvider(t *testing.T) {
	dir := t.TempDir()
	writeDotEnv(t, dir, "CHATGPT_ACCESS_TOKEN=tok-123\nCHATGPT_ACCOUNT_ID=acct-1\nCHATGPT_MODELS=gpt-5,gpt-5.1-codex\n")
	clearEnv(t, "GATEWAY_TOKEN", "DEEPSEEK_API_KEY", "OPENAI_API_KEY", "DASHSCOPE_API_KEY",
		"CHATGPT_ACCESS_TOKEN", "CHATGPT_ACCOUNT_ID", "CHATGPT_MODELS", "CHATGPT_MODEL")
	chdir(t, dir)

	s, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(s.Providers) != 1 {
		t.Fatalf("want exactly the chatgpt provider, got %+v", s.Providers)
	}
	p := s.Providers[0]
	if p.Name != "chatgpt" || p.Kind != "chatgpt" {
		t.Fatalf("want chatgpt provider, got name=%q kind=%q", p.Name, p.Kind)
	}
	if !p.Subscription {
		t.Fatal("chatgpt provider must be marked as a subscription plan")
	}
	if p.BaseURL != "https://chatgpt.com/backend-api/codex" {
		t.Fatalf("unexpected default base url %q", p.BaseURL)
	}
	if p.APIKey != "tok-123" || p.AccountID != "acct-1" {
		t.Fatalf("token/account not loaded: %+v", p)
	}
	if got := p.ModelList(); len(got) != 3 || got[0] != "gpt-5-codex" {
		t.Fatalf("want default model first plus extras, got %v", got)
	}
}

func TestLoadChatGPTProviderFromCodexAuthFile(t *testing.T) {
	dir := t.TempDir()
	writeDotEnv(t, dir, "")
	clearEnv(t, "GATEWAY_TOKEN", "DEEPSEEK_API_KEY", "OPENAI_API_KEY", "DASHSCOPE_API_KEY",
		"CHATGPT_ACCESS_TOKEN", "CHATGPT_ENABLED")
	chdir(t, dir)

	// chdir pins CHATGPT_AUTH_FILE to codex-auth.json inside the temp dir.
	authPath := filepath.Join(dir, "codex-auth.json")
	body := `{"tokens":{"access_token":"tok-file","refresh_token":"rt-1","account_id":"acct-9"},"last_refresh":"2026-11-20T00:00:00Z"}`
	if err := os.WriteFile(authPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(s.Providers) != 1 || s.Providers[0].Kind != "chatgpt" {
		t.Fatalf("want chatgpt provider from auth.json, got %+v", s.Providers)
	}
	p := s.Providers[0]
	if p.APIKey != "" || p.AuthFile != authPath {
		t.Fatalf("auth file not wired: %+v", p)
	}
	if !p.AnyModel || !p.HasModel("gpt-6.2-sol") {
		t.Fatalf("subscription provider must accept any model slug")
	}
	if p.TokenCache != "chatgpt-token.json" {
		t.Fatalf("token cache default = %q", p.TokenCache)
	}
}

func TestLoadSkipsChatGPTWithoutToken(t *testing.T) {
	dir := t.TempDir()
	writeDotEnv(t, dir, "")
	clearEnv(t, "GATEWAY_TOKEN", "DEEPSEEK_API_KEY", "OPENAI_API_KEY", "DASHSCOPE_API_KEY", "CHATGPT_ACCESS_TOKEN")
	chdir(t, dir)

	s, err := Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	for _, p := range s.Providers {
		if p.Kind == "chatgpt" {
			t.Fatalf("chatgpt provider must not appear without a token: %+v", p)
		}
	}
}
