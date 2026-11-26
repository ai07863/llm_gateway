package main

import (
	"log"

	"llm-gateway/internal/api"
	"llm-gateway/internal/config"
	"llm-gateway/internal/pricing"
)

func main() {
	s, err := config.Load()
	if err != nil {
		log.Fatal(err)
	}
	pricing.StartAutoRefresh(s.PricingURL, s.PricingRefreshInterval)
	if len(s.Providers) == 0 {
		log.Printf("warning: no providers configured; every request will fail")
	}
	for _, p := range s.Providers {
		kind := "api-key"
		if p.Subscription {
			kind = "subscription"
		}
		extra := ""
		if p.AnyModel {
			extra = " (accepts any model slug)"
		}
		log.Printf("provider %s [%s] models=%v%s", p.Name, kind, p.ModelList(), extra)
	}
	r := api.NewRouter(s)
	log.Printf("listening on %s", s.ListenAddr)
	if err := r.Run(s.ListenAddr); err != nil {
		log.Fatal(err)
	}
}
