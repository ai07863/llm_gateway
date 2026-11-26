package provider

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// QuotaWindow is the last valid observation for one Codex subscription window.
type QuotaWindow struct {
	RemainingPercent float64   `json:"remaining_percent"`
	WindowMinutes    int64     `json:"window_minutes,omitempty"`
	ResetAt          int64     `json:"reset_at,omitempty"`
	UpdatedAt        time.Time `json:"updated_at"`
}

type CodexQuota struct {
	Primary   *QuotaWindow `json:"primary,omitempty"`
	Secondary *QuotaWindow `json:"secondary,omitempty"`
}

type quotaStore struct {
	mu      sync.Mutex
	account string
	latest  CodexQuota
}

func (p *chatGPTProvider) CodexQuota() CodexQuota {
	p.quota.mu.Lock()
	defer p.quota.mu.Unlock()
	return p.quota.latest // Windows are immutable once published.
}

type reportedWindow struct {
	UsedPercent *float64 `json:"used_percent"`
	Minutes     int64    `json:"window_minutes"`
	ResetAt     int64    `json:"reset_at"`
}

func (w reportedWindow) snapshot(now time.Time) *QuotaWindow {
	if w.UsedPercent == nil {
		return nil
	}
	used := *w.UsedPercent
	if math.IsNaN(used) || used < 0 || used > 100 {
		return nil
	}
	minutes, reset := max(w.Minutes, 0), max(w.ResetAt, 0)
	// The backend also sends all-zero placeholders for unused windows.
	if used == 0 && minutes == 0 && reset == 0 {
		return nil
	}
	return &QuotaWindow{100 - used, minutes, reset, now}
}

func headerWindow(h http.Header, prefix string) reportedWindow {
	used, err := strconv.ParseFloat(h.Get(prefix+"-used-percent"), 64)
	if err != nil {
		return reportedWindow{}
	}
	minutes, err := strconv.ParseInt(h.Get(prefix+"-window-minutes"), 10, 64)
	if err != nil {
		minutes = 0
	}
	reset, err := strconv.ParseInt(h.Get(prefix+"-reset-at"), 10, 64)
	if err != nil {
		reset = 0
	}
	return reportedWindow{&used, minutes, reset}
}

func (s *quotaStore) headers(account string, h http.Header) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if account != s.account {
		s.account = account
		s.latest = CodexQuota{}
	}
	s.update(headerWindow(h, "x-codex-primary"), headerWindow(h, "x-codex-secondary"))
}

func (s *quotaStore) event(account, payload string) {
	var e struct {
		MeteredLimit string                                      `json:"metered_limit_name"`
		Limit        string                                      `json:"limit_name"`
		Windows      struct{ Primary, Secondary reportedWindow } `json:"rate_limits"`
	}
	if json.Unmarshal([]byte(payload), &e) != nil {
		return
	}
	limit := e.MeteredLimit
	if limit == "" {
		limit = e.Limit
	}
	if limit != "" && !strings.EqualFold(limit, "codex") {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.account == account {
		s.update(e.Windows.Primary, e.Windows.Secondary)
	}
}

// Caller holds mu. An omitted window keeps its own observation timestamp.
func (s *quotaStore) update(primary, secondary reportedWindow) {
	now := time.Now().UTC()
	if w := primary.snapshot(now); w != nil {
		s.latest.Primary = w
	}
	if w := secondary.snapshot(now); w != nil {
		s.latest.Secondary = w
	}
}
