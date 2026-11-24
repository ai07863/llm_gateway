package provider

import "llm-gateway/internal/config"

// New builds a provider from config, dispatching on Kind so a plan-billed
// backend (ChatGPT subscription) can sit next to ordinary API-key providers.
func New(cfg config.ProviderConfig) Provider {
	switch cfg.Kind {
	case "chatgpt":
		return NewChatGPT(cfg)
	default:
		return NewOpenAICompat(cfg)
	}
}
