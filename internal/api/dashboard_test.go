package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestDashboardServesHTML(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerDashboard(r)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "LLM Gateway") {
		t.Fatalf("want dashboard html, got %d", w.Code)
	}
}

func TestDashboardUsesPreciseCostFormatting(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerDashboard(r)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	body := w.Body.String()
	if strings.Contains(body, "toFixed(3)") {
		t.Fatal("dashboard must not round cost/saved to 3 decimals: sub-cent spend shows as 0")
	}
}

func TestDashboardRemembersToken(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerDashboard(r)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(w.Body.String(), "localStorage") {
		t.Fatal("dashboard should persist the gateway token so the user does not retype it every visit")
	}
}

func TestDashboardShowsModelPerRecord(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerDashboard(r)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	body := w.Body.String()
	if !strings.Contains(body, `id="records"`) || !strings.Contains(body, "r.model") {
		t.Fatal("dashboard should render a per-call table including the model name")
	}
}

func TestDashboardAutoRefreshes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerDashboard(r)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(w.Body.String(), "setInterval") {
		t.Fatal("dashboard should poll so the numbers update while the user keeps calling the gateway")
	}
}

func TestDashboardIsNotCached(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerDashboard(r)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if got := w.Header().Get("Cache-Control"); !strings.Contains(got, "no-store") {
		t.Fatalf("dashboard must not be cached, otherwise browsers keep the old polling page: Cache-Control=%q", got)
	}
}

func TestDashboardUsesRealtimeStream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerDashboard(r)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	body := w.Body.String()
	if !strings.Contains(body, "/v1/admin/usage/stream") || !strings.Contains(body, "getReader") {
		t.Fatal("dashboard should subscribe to the usage SSE stream for real-time updates")
	}
	if strings.Contains(body, "}, 5000)") {
		t.Fatal("dashboard should not poll every 5 seconds")
	}
}

func TestDashboardSupportsTokenQuery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerDashboard(r)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	body := w.Body.String()
	if !strings.Contains(body, "URLSearchParams") || !strings.Contains(body, "replaceState") {
		t.Fatal("dashboard should accept a ?token= URL param and strip it, so a bookmarked URL never prompts again")
	}
}

func TestDashboardSendsHardeningHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerDashboard(r)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))

	if got := w.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("referrer policy: %q", got)
	}
	csp := w.Header().Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'self'", "connect-src 'self'", "frame-ancestors 'none'", "img-src 'self' data:"} {
		if !strings.Contains(csp, want) {
			t.Fatalf("csp missing %q: %q", want, csp)
		}
	}
	if got := w.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("x-content-type-options: %q", got)
	}
}

func TestDashboardServesChartJS(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerDashboard(r)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/assets/chart.js", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", w.Code)
	}
	if w.Body.Len() < 100000 {
		t.Fatalf("chart.js looks truncated: %d bytes", w.Body.Len())
	}
	if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Fatalf("content type: %q", ct)
	}
}

func TestDashboardHasNoExternalAssets(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerDashboard(r)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	body := w.Body.String()
	for _, bad := range []string{"cdn.jsdelivr.net", "unpkg.com", "cdnjs.cloudflare.com"} {
		if strings.Contains(body, bad) {
			t.Fatalf("dashboard must not depend on %s", bad)
		}
	}
	if !strings.Contains(body, "/assets/chart.js") {
		t.Fatal("dashboard should load the vendored chart.js")
	}
}

func TestDashboardShowsStreamBreakers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	registerDashboard(r)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	body := w.Body.String()
	for _, want := range []string{`id="breakers"`, "/v1/admin/breakers", "resetBreaker"} {
		if !strings.Contains(body, want) {
			t.Fatalf("dashboard should expose circuit state and reset (%q missing)", want)
		}
	}
}
