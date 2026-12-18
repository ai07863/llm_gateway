package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"llm-gateway/internal/budget"
	"llm-gateway/internal/cache"
	"llm-gateway/internal/config"
	"llm-gateway/internal/metrics"
	"llm-gateway/internal/pricing"
	"llm-gateway/internal/provider"
	"llm-gateway/internal/proxy"
	"llm-gateway/internal/usage"
)

func NewRouter(s config.Settings) *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery(), RequestIDMiddleware())
	registerDashboard(r)
	// /healthz stays unauthenticated for probes, but reports which backends are
	// mounted so a restart after `codex login` can be verified without the token.
	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok", "providers": providerHealth(s.Providers)})
	})

	m := metrics.New()
	streamRouter := proxy.NewStreamRouterWithFirstFrameTimeout(s.StreamFirstFrameTimeout)
	r.GET("/metrics", AuthMiddleware(s.GatewayToken), metricsHandler(m, streamRouter))

	v1 := r.Group("/v1", AuthMiddleware(s.GatewayToken))

	providers := make([]provider.Provider, 0, len(s.Providers))
	models := make([]string, 0, len(s.Providers))
	modelCandidates := make([]budget.Model, 0, len(s.Providers))
	for _, pc := range s.Providers {
		providers = append(providers, provider.New(pc))
		for _, model := range pc.ModelList() {
			// "*" is the AnyModel marker, not a real model id.
			if model == "*" {
				continue
			}
			models = append(models, model)
			if score, ok := pricing.Score(model); ok {
				modelCandidates = append(modelCandidates, budget.Model{Name: model, Price: score})
			}
		}
	}
	// subscriptionModel reports whether model is served by a plan-billed provider;
	// such requests are free at the margin, so the spend guard must not touch them.
	// An explicit owner always wins: a subscription catch-all (AnyModel) only
	// covers slugs no other provider lists, so a paid model is never treated as
	// free just because the subscription provider accepts every slug.
	subscriptionModel := func(model string) bool {
		var catchAll bool
		for _, pc := range s.Providers {
			if pc.OwnsModel(model) {
				return pc.Subscription
			}
			if pc.Subscription && pc.AnyModel {
				catchAll = true
			}
		}
		return catchAll
	}
	// subscriptionProvider reports whether the named provider is plan-billed.
	subscriptionProvider := func(name string) bool {
		for _, pc := range s.Providers {
			if pc.Name == name {
				return pc.Subscription
			}
		}
		return false
	}

	repo, err := usage.NewSQLite(s.DBPath)
	if err != nil {
		panic(err)
	}
	if s.RetentionDays > 0 {
		startRetention(repo, s.RetentionDays)
	}
	// budgetDecision applies the monthly spend guard, except for plan-billed models:
	// subscription calls are prepaid by the plan, so counting them as spend would
	// reject or degrade traffic the user already paid for.
	budgetDecision := func(ctx context.Context, model string) budget.Decision {
		if subscriptionModel(model) {
			return budget.Allow
		}
		cost, _ := repo.MonthlyCost(ctx, usage.CurrentMonth())
		return budget.Evaluate(cost, s.BudgetMonthlyLimit, s.BudgetSoftRatio)
	}

	registerModels(v1, models)
	registerAdmin(v1, repo, streamRouter)
	registerPricing(v1)
	registerSummary(v1, repo, s, providers...)
	registerRequests(v1, repo)
	registerHealth(v1, m)
	hub := newUsageHub()
	registerUsageStream(v1, hub)
	registerEmbeddings(v1, providers)

	exact := cache.NewExact(10 * time.Minute)
	flights := newFlightGroup()
	var semantic *cache.Semantic
	if len(providers) > 0 && s.Providers[0].EmbedModel != "" {
		if emb, ok := providers[0].(provider.Embedder); ok {
			semantic = cache.NewSemantic(emb, 0.95, 2000, 10*time.Minute)
		}
	}

	publish := func(rec usage.Record) {
		rec.CreatedAt = usage.NowFunc()
		if err := repo.Record(context.Background(), rec); err == nil {
			hub.publish(rec)
		}
	}

	recordUsage := func(model, providerName string, promptTokens, completionTokens int) {
		// Plan-billed providers cost nothing per token, so recording a price
		// would overstate spend and poison the monthly budget guard.
		cost := 0.0
		if !subscriptionProvider(providerName) {
			cost = pricing.Cost(model, promptTokens, completionTokens)
		}
		publish(usage.Record{
			ID:               newRequestID(),
			Model:            model,
			Provider:         providerName,
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			Cost:             cost,
		})
	}

	recordCacheHit := func(model string, promptTokens, completionTokens int) {
		publish(usage.Record{
			ID:               newRequestID(),
			Model:            model,
			Provider:         "cache",
			PromptTokens:     promptTokens,
			CompletionTokens: completionTokens,
			Cost:             0,
			SavedCost:        pricing.Cost(model, promptTokens, completionTokens),
			CacheHit:         true,
		})
	}

	targetsForModel := func(model string) []proxy.Target {
		// owners: providers that list this exact slug and get it verbatim.
		// catchAll: subscription providers that accept any slug; they are only
		//   used when nobody owns the model, never as a failover for a paid
		//   model (the subscription backend would reject that slug anyway).
		// others: remaining non-subscription providers, tried last only as a
		//   fallback for non-subscription models so a GPT/subscription request
		//   never silently falls back to an unrelated model such as DeepSeek.
		var owners, subOwners, catchAll, others []proxy.Target
		for i, pc := range s.Providers {
			tgt := proxy.Target{Provider: providers[i], Model: model}
			switch {
			case pc.OwnsModel(model):
				if pc.Subscription {
					subOwners = append(subOwners, tgt)
				} else {
					owners = append(owners, tgt)
				}
			case pc.Subscription && pc.AnyModel:
				catchAll = append(catchAll, tgt)
			case !pc.Subscription:
				others = append(others, proxy.Target{Provider: providers[i], Model: pc.Model})
			}
		}
		if len(subOwners) > 0 {
			return append(subOwners, catchAll...)
		}
		if len(owners) > 0 {
			return append(owners, others...)
		}
		if len(catchAll) > 0 {
			return catchAll
		}
		if len(others) > 0 {
			return others
		}
		if len(providers) == 0 {
			return nil
		}
		return []proxy.Target{{Provider: providers[0], Model: model}}
	}

	registerChat(v1,
		func(c *gin.Context, req provider.ChatRequest) (provider.ChatResponse, error) {
			// Tool-calling requests must not be served from cache: a stale answer
			// could carry tool_calls that no longer match the client's state.
			useCache := cacheable(req)
			key := exact.Key(req)
			if useCache {
				if cached, ok := exact.Get(key); ok {
					m.Requests.WithLabelValues("cache", "hit").Inc()
					m.CacheHits.WithLabelValues("exact").Inc()
					recordCacheHit(req.Model, cached.PromptTokens, cached.CompletionTokens)
					return provider.ChatResponse{Model: req.Model, Content: cached.Content, PromptTokens: cached.PromptTokens, CompletionTokens: cached.CompletionTokens, TotalTokens: cached.PromptTokens + cached.CompletionTokens}, nil
				}
			}
			lastUser := lastUserMessage(req.Messages)
			scope := semanticScope(req)
			var semanticVec []float64
			if useCache && semantic != nil && lastUser != "" {
				if hit, vec, ok := semantic.Lookup(c.Request.Context(), scope, lastUser); ok {
					m.Requests.WithLabelValues("cache", "hit").Inc()
					m.CacheHits.WithLabelValues("semantic").Inc()
					recordCacheHit(req.Model, hit.PromptTokens, hit.CompletionTokens)
					return provider.ChatResponse{Model: req.Model, Content: hit.Content, PromptTokens: hit.PromptTokens, CompletionTokens: hit.CompletionTokens, TotalTokens: hit.PromptTokens + hit.CompletionTokens}, nil
				} else {
					semanticVec = vec
				}
			}
			if subscriptionModel(req.Model) {
				m.Requests.WithLabelValues("unsupported", "400").Inc()
				return provider.ChatResponse{}, fmt.Errorf("%w: model %s is served by a subscription provider that only speaks /v1/responses", provider.ErrUnsupported, req.Model)
			}
			switch budgetDecision(c.Request.Context(), req.Model) {
			case budget.Reject:
				m.Requests.WithLabelValues("budget", "429").Inc()
				return provider.ChatResponse{}, &StatusError{Status: http.StatusTooManyRequests, Msg: "monthly budget exceeded"}
			case budget.Degrade:
				score, _ := pricing.Score(req.Model)
				req.Model = budget.CheaperModel(req.Model, score, modelCandidates)
			}
			if len(providers) == 0 {
				m.Requests.WithLabelValues("none", "502").Inc()
				return provider.ChatResponse{}, errors.New("no provider configured")
			}
			start := time.Now()
			// The upstream call and its accounting run once per exact request,
			// even when several clients ask for the same uncached prompt at the
			// same moment. Followers replay the leader's answer as a cache hit,
			// so concurrent misses neither multiply upstream spend nor double
			// count it in usage records.
			upstream := func() (provider.ChatResponse, error) {
				resp, used, err := proxy.ChatWithFailover(c.Request.Context(), targetsForModel(req.Model), req)
				if err != nil {
					return provider.ChatResponse{}, err
				}
				if useCache {
					exact.Set(key, cache.CachedResult{Content: resp.Content, PromptTokens: resp.PromptTokens, CompletionTokens: resp.CompletionTokens})
					if semantic != nil {
						_ = semantic.Store(scope, semanticVec, cache.CachedResult{Content: resp.Content, PromptTokens: resp.PromptTokens, CompletionTokens: resp.CompletionTokens})
					}
				}
				recordUsage(resp.Model, used.Name(), resp.PromptTokens, resp.CompletionTokens)
				m.Latency.WithLabelValues(used.Name()).Observe(time.Since(start).Seconds())
				m.Requests.WithLabelValues(used.Name(), "200").Inc()
				m.Tokens.WithLabelValues(used.Name(), "prompt").Add(float64(resp.PromptTokens))
				m.Tokens.WithLabelValues(used.Name(), "completion").Add(float64(resp.CompletionTokens))
				return resp, nil
			}
			var resp provider.ChatResponse
			var err error
			shared := false
			if useCache {
				resp, shared, err = flights.Do(c.Request.Context(), key, upstream)
			} else {
				resp, err = upstream()
			}
			if err != nil {
				m.Requests.WithLabelValues("unknown", "502").Inc()
				return provider.ChatResponse{}, err
			}
			if shared {
				m.Requests.WithLabelValues("cache", "hit").Inc()
				m.CacheHits.WithLabelValues("coalesced").Inc()
				recordCacheHit(resp.Model, resp.PromptTokens, resp.CompletionTokens)
			}
			return resp, nil
		},
		func(c *gin.Context, req provider.ChatRequest) error {
			useCache := cacheable(req)
			key := exact.Key(req)
			if useCache {
				if cached, ok := exact.Get(key); ok {
					m.Requests.WithLabelValues("cache", "hit").Inc()
					m.CacheHits.WithLabelValues("exact").Inc()
					recordCacheHit(req.Model, cached.PromptTokens, cached.CompletionTokens)
					// A cache hit has no upstream attempt; record zero latency so
					// dashboards do not need a separate provider label for it.
					m.StreamFirstEvent.WithLabelValues("chat", "cache").Observe(0)
					m.StreamFirstText.WithLabelValues("chat", "cache").Observe(0)
					writeSSEChunk(c, cached.Content)
					return nil
				}
			}
			if subscriptionModel(req.Model) {
				m.Requests.WithLabelValues("unsupported", "400").Inc()
				return fmt.Errorf("%w: model %s is served by a subscription provider that only speaks /v1/responses", provider.ErrUnsupported, req.Model)
			}
			switch budgetDecision(c.Request.Context(), req.Model) {
			case budget.Reject:
				m.Requests.WithLabelValues("budget", "429").Inc()
				return &StatusError{Status: http.StatusTooManyRequests, Msg: "monthly budget exceeded"}
			case budget.Degrade:
				score, _ := pricing.Score(req.Model)
				req.Model = budget.CheaperModel(req.Model, score, modelCandidates)
			}
			if len(providers) == 0 {
				m.Requests.WithLabelValues("none", "502").Inc()
				return errors.New("no provider configured")
			}
			start := time.Now()
			result, err := streamRouter.ChatStream(c.Request.Context(), targetsForModel(req.Model), req)
			recordStreamAttempts(m, "chat", result.Attempts)
			if err != nil {
				m.Requests.WithLabelValues("unknown", "502").Inc()
				return err
			}
			used := result.Target.Provider
			providerName := used.Name()
			ch := result.Chunks
			c.Header("Content-Type", "text/event-stream")
			c.Header("Cache-Control", "no-cache")
			var prompt, completion int
			var streamErr error
			var content strings.Builder
			var firstEvent, firstText bool
			c.Stream(func(w io.Writer) bool {
				chunk, ok := <-ch
				if !ok {
					fmt.Fprint(w, "data: [DONE]\n\n")
					return false
				}
				if chunk.Err != nil {
					streamErr = chunk.Err
					fmt.Fprintf(w, "data: %s\n\n", mustJSON(gin.H{"error": gin.H{"message": chunk.Err.Error()}}))
					fmt.Fprint(w, "data: [DONE]\n\n")
					return false
				}
				if chunk.Done {
					prompt, completion = chunk.PromptTokens, chunk.CompletionTokens
					fmt.Fprint(w, "data: [DONE]\n\n")
					return false
				}
				if !firstEvent && (chunk.Raw != "" || chunk.Content != "") {
					firstEvent = true
					m.StreamFirstEvent.WithLabelValues("chat", providerName).Observe(time.Since(start).Seconds())
				}
				if !firstText && chunk.Content != "" {
					firstText = true
					m.StreamFirstText.WithLabelValues("chat", providerName).Observe(time.Since(start).Seconds())
				}
				content.WriteString(chunk.Content)
				if chunk.Raw != "" {
					fmt.Fprintf(w, "data: %s\n\n", chunk.Raw)
				} else {
					fmt.Fprintf(w, "data: %s\n\n", mustJSON(gin.H{"choices": []gin.H{{"delta": gin.H{"content": chunk.Content}}}}))
				}
				return true
			})
			// Only cache/record when the stream finished cleanly AND the client
			// is still connected — a client abort must not poison the cache with
			// partial content or log a spurious zero-token record.
			switch {
			case streamErr != nil:
				m.Requests.WithLabelValues(providerName, "500").Inc()
			case c.Request.Context().Err() != nil:
				m.Requests.WithLabelValues(providerName, "canceled").Inc()
			default:
				if useCache {
					exact.Set(key, cache.CachedResult{Content: content.String(), PromptTokens: prompt, CompletionTokens: completion})
				}
				recordUsage(result.Target.Model, providerName, prompt, completion)
				m.Latency.WithLabelValues(providerName).Observe(time.Since(start).Seconds())
				m.Requests.WithLabelValues(providerName, "200").Inc()
				m.Tokens.WithLabelValues(providerName, "prompt").Add(float64(prompt))
				m.Tokens.WithLabelValues(providerName, "completion").Add(float64(completion))
			}
			return nil
		},
	)

	registerResponses(v1,
		func(c *gin.Context, req provider.ResponsesRequest) (provider.ResponsesResult, error) {
			switch budgetDecision(c.Request.Context(), req.Model) {
			case budget.Reject:
				m.Requests.WithLabelValues("budget", "429").Inc()
				return provider.ResponsesResult{}, &StatusError{Status: http.StatusTooManyRequests, Msg: "monthly budget exceeded"}
			case budget.Degrade:
				score, _ := pricing.Score(req.Model)
				req.Model = budget.CheaperModel(req.Model, score, modelCandidates)
			}
			if len(providers) == 0 {
				m.Requests.WithLabelValues("none", "502").Inc()
				return provider.ResponsesResult{}, errors.New("no provider configured")
			}
			start := time.Now()
			res, used, err := proxy.ResponsesWithFailover(c.Request.Context(), targetsForModel(req.Model), req)
			if err != nil {
				m.Requests.WithLabelValues("unknown", "502").Inc()
				return provider.ResponsesResult{}, err
			}
			name := used.Provider.Name()
			recordUsage(res.Model, name, res.PromptTokens, res.CompletionTokens)
			m.Latency.WithLabelValues(name).Observe(time.Since(start).Seconds())
			m.Requests.WithLabelValues(name, "200").Inc()
			m.Tokens.WithLabelValues(name, "prompt").Add(float64(res.PromptTokens))
			m.Tokens.WithLabelValues(name, "completion").Add(float64(res.CompletionTokens))
			return res, nil
		},
		func(c *gin.Context, req provider.ResponsesRequest) error {
			switch budgetDecision(c.Request.Context(), req.Model) {
			case budget.Reject:
				m.Requests.WithLabelValues("budget", "429").Inc()
				return &StatusError{Status: http.StatusTooManyRequests, Msg: "monthly budget exceeded"}
			case budget.Degrade:
				score, _ := pricing.Score(req.Model)
				req.Model = budget.CheaperModel(req.Model, score, modelCandidates)
			}
			if len(providers) == 0 {
				m.Requests.WithLabelValues("none", "502").Inc()
				return errors.New("no provider configured")
			}
			start := time.Now()
			result, err := streamRouter.ResponsesStream(c.Request.Context(), targetsForModel(req.Model), req)
			recordStreamAttempts(m, "responses", result.Attempts)
			if err != nil {
				m.Requests.WithLabelValues("unknown", "502").Inc()
				return err
			}
			name := result.Target.Provider.Name()
			prompt, completion, streamErr := writeResponsesSSEWithObserver(c, result.Chunks, func(firstEvent, firstText bool) {
				elapsed := time.Since(start).Seconds()
				if firstEvent {
					m.StreamFirstEvent.WithLabelValues("responses", name).Observe(elapsed)
				}
				if firstText {
					m.StreamFirstText.WithLabelValues("responses", name).Observe(elapsed)
				}
			})
			switch {
			case streamErr != nil:
				m.Requests.WithLabelValues(name, "500").Inc()
			case c.Request.Context().Err() != nil:
				m.Requests.WithLabelValues(name, "canceled").Inc()
			default:
				recordUsage(result.Target.Model, name, prompt, completion)
				m.Latency.WithLabelValues(name).Observe(time.Since(start).Seconds())
				m.Requests.WithLabelValues(name, "200").Inc()
				m.Tokens.WithLabelValues(name, "prompt").Add(float64(prompt))
				m.Tokens.WithLabelValues(name, "completion").Add(float64(completion))
			}
			return nil
		},
	)

	return r
}

// metricsHandler refreshes the circuit gauges from the live router before each
// scrape so operators can see which protocol/provider pairs are open.
func metricsHandler(m *metrics.Registry, router *proxy.StreamRouter) gin.HandlerFunc {
	h := m.Handler()
	return func(c *gin.Context) {
		snapshot := router.BreakerSnapshot()
		states := make([]metrics.BreakerState, 0, len(snapshot))
		for _, s := range snapshot {
			states = append(states, metrics.BreakerState{
				Protocol: s.Protocol,
				Provider: s.Provider,
				Open:     s.Open,
				Failures: s.Failures,
			})
		}
		m.SyncBreakers(states)
		h(c)
	}
}

// recordStreamAttempts reports every upstream call, including ones that failed
// before any frame was committed, so failover cost is visible in metrics.
func recordStreamAttempts(m *metrics.Registry, protocol string, attempts []proxy.StreamAttempt) {
	for _, attempt := range attempts {
		m.StreamAttempts.WithLabelValues(protocol, attempt.Provider).Inc()
	}
}

// providerHealth reports mounted backends by name. It never includes endpoints,
// model slugs or credentials: /healthz is reachable without the gateway token.
func providerHealth(ps []config.ProviderConfig) []gin.H {
	out := make([]gin.H, 0, len(ps))
	for _, p := range ps {
		entry := gin.H{"name": p.Name}
		if p.Subscription {
			entry["subscription"] = true
		}
		out = append(out, entry)
	}
	return out
}

// startRetention prunes old usage rows now and then once a day.
func startRetention(repo usage.Repo, days int) {
	prune := func() {
		cutoff := usage.NowFunc().AddDate(0, 0, -days)
		n, err := repo.DeleteBefore(context.Background(), cutoff)
		if err != nil {
			log.Printf("usage retention: %v", err)
			return
		}
		if n > 0 {
			log.Printf("usage retention: deleted %d rows older than %s", n, cutoff.Format("2006-01-02"))
		}
	}
	prune()
	go func() {
		t := time.NewTicker(24 * time.Hour)
		defer t.Stop()
		for range t.C {
			prune()
		}
	}()
}

func writeSSEChunk(c *gin.Context, content string) {
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Stream(func(w io.Writer) bool {
		fmt.Fprintf(w, "data: %s\n\n", mustJSON(gin.H{"choices": []gin.H{{"delta": gin.H{"content": content}}}}))
		fmt.Fprint(w, "data: [DONE]\n\n")
		return false
	})
}

func lastUserMessage(messages []provider.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			return messages[i].Content
		}
	}
	return ""
}

// semanticScope isolates answers by model, generation parameters and the
// conversation that led up to the last user turn. Two chats that end with the
// same question but carry different history must never share a cached answer.
func semanticScope(req provider.ChatRequest) string {
	history := historyWithoutLastUser(req.Messages)
	b, _ := json.Marshal(history)
	sum := sha256.Sum256(b)
	return cache.ParamsKey(req) + "\x00" + hex.EncodeToString(sum[:])
}

// historyWithoutLastUser returns the messages that provide context for the
// final question: every message except the last user message, which is the
// semantic query itself. Every other message (earlier turns, system prompts,
// tool results) stays part of the fingerprint.
func historyWithoutLastUser(messages []provider.Message) []provider.Message {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			out := make([]provider.Message, 0, len(messages)-1)
			out = append(out, messages[:i]...)
			out = append(out, messages[i+1:]...)
			return out
		}
	}
	return messages
}
