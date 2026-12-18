package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

type ProviderConfig struct {
	Name       string
	BaseURL    string
	APIKey     string
	Model      string
	Models     []string
	EmbedModel string
	// Kind selects the provider implementation: "openai" (default) or "chatgpt".
	Kind string
	// Subscription marks plan-billed providers (ChatGPT): usage is recorded at
	// zero cost and the monthly spend guard does not reject or degrade them.
	Subscription bool
	// AccountID is the ChatGPT account id sent as chatgpt-account-id. When empty
	// it is derived from the OAuth access token claims.
	AccountID string
	// Originator and Beta override the Codex-facing headers for the ChatGPT
	// backend; empty values fall back to codex_cli_rs / responses=experimental.
	Originator string
	Beta       string
	// UserAgent overrides the User-Agent sent to the ChatGPT backend; empty
	// falls back to the caller's UA and then to a codex_cli_rs-style default.
	UserAgent string
	// AnyModel makes the provider accept every model slug the client sends.
	// Codex's model catalog changes between CLI releases, so a subscription
	// provider cannot enumerate the slugs the backend will accept.
	AnyModel bool
	// AuthFile / TokenCache / AuthWriteback / RefreshURL / ClientID drive the
	// OAuth token lifecycle for the ChatGPT backend (see provider/chatgpt_auth.go).
	AuthFile      string
	TokenCache    string
	AuthWriteback bool
	RefreshURL    string
	ClientID      string
	// HeaderTimeout bounds upstream response-header wait for OpenAI-compatible
	// providers. Non-positive values keep the default 30s transport timeout.
	HeaderTimeout time.Duration
	// SkipBreaker bypasses the gateway circuit breaker for local aggregators
	// (such as Cockpit) that already pool multiple accounts and cool down
	// individual credentials internally.
	SkipBreaker bool
}

// ModelList returns every routable model, always including the primary Model.
// Callers that build ProviderConfig directly (tests) may omit Models.
func (p ProviderConfig) ModelList() []string {
	if len(p.Models) > 0 {
		return p.Models
	}
	if p.Model == "" {
		return nil
	}
	return []string{p.Model}
}

// OwnsModel reports whether this provider explicitly lists model. AnyModel does
// not count: a catch-all must never shadow a model another provider owns, or a
// paid model would inherit the subscription provider's routing and pricing.
func (p ProviderConfig) OwnsModel(model string) bool {
	if model == "" || model == "*" {
		return false
	}
	for _, m := range p.ModelList() {
		if m == model {
			return true
		}
	}
	return false
}

// HasModel reports whether model is routable through this provider: explicitly
// listed, or any slug when AnyModel is set.
func (p ProviderConfig) HasModel(model string) bool {
	return p.OwnsModel(model) || (p.AnyModel && model != "")
}

type Settings struct {
	GatewayToken           string
	ListenAddr             string
	DBPath                 string
	BudgetMonthlyLimit     float64
	BudgetSoftRatio        float64
	PricingURL             string
	PricingRefreshInterval time.Duration
	// StreamFirstFrameTimeout bounds the time from issuing an upstream stream
	// request through receiving its first usable frame (including dialing and
	// response headers) before failover; an established stream has no total-time
	// limit.
	StreamFirstFrameTimeout time.Duration
	// RetentionDays > 0 prunes usage rows older than this; 0 keeps everything.
	RetentionDays int
	Providers     []ProviderConfig
}

func Load() (Settings, error) {
	_ = godotenv.Load()
	s := Settings{
		GatewayToken:            os.Getenv("GATEWAY_TOKEN"),
		ListenAddr:              getenv("LISTEN_ADDR", ":8080"),
		DBPath:                  getenv("DB_PATH", "gateway.db"),
		BudgetMonthlyLimit:      getfloat("BUDGET_MONTHLY_LIMIT", 20),
		BudgetSoftRatio:         getfloat("BUDGET_SOFT_RATIO", 0.8),
		PricingURL:              os.Getenv("PRICING_URL"),
		PricingRefreshInterval:  getduration("PRICING_REFRESH_INTERVAL", 6*time.Hour),
		StreamFirstFrameTimeout: getduration("STREAM_FIRST_FRAME_TIMEOUT", 30*time.Second),
		RetentionDays:           getint("RETENTION_DAYS", 0),
	}
	if key := os.Getenv("DEEPSEEK_API_KEY"); key != "" {
		model := getenv("DEEPSEEK_MODEL", "deepseek-chat")
		s.Providers = append(s.Providers, ProviderConfig{
			Name: "deepseek", BaseURL: getenv("DEEPSEEK_BASE_URL", "https://api.deepseek.com/v1"),
			APIKey: key, Model: model, Models: modelList(model, "DEEPSEEK_MODELS"),
			EmbedModel: os.Getenv("DEEPSEEK_EMBED_MODEL"),
		})
	}
	if key := os.Getenv("OPENAI_API_KEY"); key != "" {
		model := getenv("OPENAI_MODEL", "gpt-4o-mini")
		s.Providers = append(s.Providers, ProviderConfig{
			Name: "openai", BaseURL: getenv("OPENAI_BASE_URL", "https://api.openai.com/v1"),
			APIKey: key, Model: model, Models: modelList(model, "OPENAI_MODELS"),
			EmbedModel: os.Getenv("OPENAI_EMBED_MODEL"),
		})
	}
	// Alibaba Cloud DashScope (通义千问) exposes an OpenAI-compatible endpoint.
	if key := os.Getenv("DASHSCOPE_API_KEY"); key != "" {
		model := getenv("DASHSCOPE_MODEL", "qwen-plus")
		s.Providers = append(s.Providers, ProviderConfig{
			Name: "dashscope", BaseURL: getenv("DASHSCOPE_BASE_URL", "https://dashscope.aliyuncs.com/compatible-mode/v1"),
			APIKey: key, Model: model, Models: modelList(model, "DASHSCOPE_MODELS"),
			EmbedModel: os.Getenv("DASHSCOPE_EMBED_MODEL"),
		})
	}
	// Cockpit Tools API Service: a local OpenAI-compatible gateway that pools
	// multiple ChatGPT accounts and rotates them on quota exhaustion. Using it
	// here keeps token refresh in Cockpit (the gateway no longer reads
	// ~/.codex/auth.json directly).
	if key := os.Getenv("COCKPIT_API_KEY"); key != "" {
		model := getenv("COCKPIT_MODEL", "gpt-6.3-astra")
		skipBreaker := true
		if os.Getenv("COCKPIT_SKIP_BREAKER") != "" {
			skipBreaker = getbool("COCKPIT_SKIP_BREAKER")
		}
		s.Providers = append(s.Providers, ProviderConfig{
			Name: "cockpit", BaseURL: getenv("COCKPIT_BASE_URL", "http://127.0.0.1:50063/v1"),
			APIKey: key, Model: model, Models: modelList(model, "COCKPIT_MODELS"),
			Subscription: true, AnyModel: true, SkipBreaker: skipBreaker,
		})
	}
	// ChatGPT subscription backend: talks the Responses API with Codex's OAuth
	// credentials instead of a pay-as-you-go API key. Enabled by an explicit
	// token/file override, CHATGPT_ENABLED, or by the auth.json `codex login`
	// wrote - so a login done after the gateway was installed just works once
	// the gateway is restarted.
	authFile := os.Getenv("CHATGPT_AUTH_FILE")
	if authFile == "" {
		authFile = defaultCodexAuthFile()
	}
	if os.Getenv("CHATGPT_ACCESS_TOKEN") != "" || getbool("CHATGPT_ENABLED") || fileExists(authFile) {
		model := getenv("CHATGPT_MODEL", "gpt-5-codex")
		s.Providers = append(s.Providers, ProviderConfig{
			Name: "chatgpt", Kind: "chatgpt",
			BaseURL:       getenv("CHATGPT_BASE_URL", "https://chatgpt.com/backend-api/codex"),
			APIKey:        os.Getenv("CHATGPT_ACCESS_TOKEN"),
			Model:         model,
			Models:        modelList(model, "CHATGPT_MODELS"),
			Subscription:  true,
			AnyModel:      true,
			AccountID:     os.Getenv("CHATGPT_ACCOUNT_ID"),
			Originator:    os.Getenv("CHATGPT_ORIGINATOR"),
			Beta:          os.Getenv("CHATGPT_BETA"),
			UserAgent:     os.Getenv("CHATGPT_USER_AGENT"),
			AuthFile:      authFile,
			TokenCache:    getenv("CHATGPT_TOKEN_CACHE", "chatgpt-token.json"),
			AuthWriteback: getbool("CHATGPT_AUTH_WRITEBACK"),
			RefreshURL:    os.Getenv("CHATGPT_REFRESH_URL"),
			ClientID:      os.Getenv("CHATGPT_CLIENT_ID"),
		})
	}
	for i := range s.Providers {
		if s.Providers[i].HeaderTimeout <= 0 && s.StreamFirstFrameTimeout > 30*time.Second {
			s.Providers[i].HeaderTimeout = s.StreamFirstFrameTimeout
		}
	}
	return s, nil
}

// defaultCodexAuthFile returns the auth.json `codex login` writes.
func defaultCodexAuthFile() string {
	if home := os.Getenv("CODEX_HOME"); home != "" {
		return filepath.Join(home, "auth.json")
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(h, ".codex", "auth.json")
}

func fileExists(path string) bool {
	if path == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

func getbool(k string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(k))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// modelList builds the routable model list: the primary model first, then any
// comma-separated extras from envKey, de-duplicated and trimmed.
func modelList(primary, envKey string) []string {
	out := make([]string, 0, 4)
	seen := map[string]bool{}
	add := func(m string) {
		m = strings.TrimSpace(m)
		if m == "" || seen[m] {
			return
		}
		seen[m] = true
		out = append(out, m)
	}
	add(primary)
	for _, m := range strings.Split(os.Getenv(envKey), ",") {
		add(m)
	}
	return out
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func getfloat(k string, def float64) float64 {
	if v := os.Getenv(k); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

func getint(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return def
}

// getduration keeps the default interval when the value is unset, malformed,
// or non-positive, so a bad env var can't disable the pricing refresh loop.
func getduration(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return def
}
