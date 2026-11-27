package cache

import (
	"context"
	"sync"
	"time"

	"llm-gateway/internal/provider"
	"llm-gateway/internal/similarity"
)

type semanticEntry struct {
	scope   string
	vec     []float64
	res     CachedResult
	expires time.Time
}

type Semantic struct {
	mu        sync.RWMutex
	embedder  provider.Embedder
	threshold float64
	max       int
	ttl       time.Duration
	entries   []semanticEntry
}

// NewSemantic builds a semantic cache capped at max entries. ttl bounds how
// long an answer may be reused; without it a similar-looking question could
// keep receiving a stale answer for the life of the process.
func NewSemantic(e provider.Embedder, threshold float64, max int, ttl time.Duration) *Semantic {
	return &Semantic{embedder: e, threshold: threshold, max: max, ttl: ttl}
}

// Lookup embeds text once and returns the best matching result for the given
// scope. The query vector is returned too (when the embed succeeds) so the
// caller can reuse it for Store and avoid a second embedding call.
func (s *Semantic) Lookup(ctx context.Context, scope, text string) (CachedResult, []float64, bool) {
	vecs, err := s.embedder.Embed(ctx, []string{text})
	if err != nil || len(vecs) == 0 {
		return CachedResult{}, nil, false
	}
	q := vecs[0]
	now := NowFunc()
	s.mu.RLock()
	defer s.mu.RUnlock()
	var best CachedResult
	bestScore := 0.0
	for _, e := range s.entries {
		if e.scope != scope || now.After(e.expires) {
			continue
		}
		if sc := similarity.Cosine(q, e.vec); sc > bestScore {
			bestScore, best = sc, e.res
		}
	}
	if bestScore >= s.threshold {
		return best, q, true
	}
	return CachedResult{}, q, false
}

// Store records res under scope using a precomputed query vector (from
// Lookup). An empty vector is a no-op, so a failed embed never breaks a request.
func (s *Semantic) Store(scope string, qvec []float64, res CachedResult) error {
	if len(qvec) == 0 {
		return nil
	}
	now := NowFunc()
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.entries[:0]
	for _, e := range s.entries {
		if now.After(e.expires) {
			continue
		}
		kept = append(kept, e)
	}
	s.entries = append(kept, semanticEntry{scope: scope, vec: qvec, res: res, expires: now.Add(s.ttl)})
	if s.max > 0 && len(s.entries) > s.max {
		s.entries = s.entries[len(s.entries)-s.max:]
	}
	return nil
}
