package metrics

import (
	"math"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

var latencyBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 30, 60, 120}

// Time-to-first-byte deserves finer buckets than end-to-end latency because a
// healthy stream should start well below one second.
var streamBuckets = []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 20, 30, 60}

type Registry struct {
	reg              *prometheus.Registry
	startedAt        time.Time
	Requests         *prometheus.CounterVec
	Latency          *prometheus.HistogramVec
	Tokens           *prometheus.CounterVec
	CacheHits        *prometheus.CounterVec
	StreamAttempts   *prometheus.CounterVec
	StreamFirstEvent *prometheus.HistogramVec
	StreamFirstText  *prometheus.HistogramVec
	BreakerOpen      *prometheus.GaugeVec
	BreakerFailures  *prometheus.GaugeVec
}

func New() *Registry {
	reg := prometheus.NewRegistry()
	m := &Registry{
		reg:       reg,
		startedAt: time.Now(),
		Requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_requests_total", Help: "total requests",
		}, []string{"provider", "status"}),
		Latency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "gateway_request_duration_seconds", Help: "request latency",
			Buckets: latencyBuckets,
		}, []string{"provider"}),
		Tokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_tokens_total", Help: "tokens used",
		}, []string{"provider", "kind"}),
		CacheHits: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_cache_hits_total", Help: "responses served from the cache by layer",
		}, []string{"layer"}),
		StreamAttempts: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "gateway_stream_attempts_total", Help: "upstream streaming attempts",
		}, []string{"protocol", "provider"}),
		StreamFirstEvent: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "gateway_stream_first_event_seconds", Help: "time until the first forwarded stream event",
			Buckets: streamBuckets,
		}, []string{"protocol", "provider"}),
		StreamFirstText: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "gateway_stream_first_text_seconds", Help: "time until the first non-empty text delta",
			Buckets: streamBuckets,
		}, []string{"protocol", "provider"}),
		BreakerOpen: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "gateway_stream_breaker_open", Help: "1 when the protocol/provider circuit is rejecting attempts",
		}, []string{"protocol", "provider"}),
		BreakerFailures: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "gateway_stream_breaker_failures", Help: "consecutive streaming failures for a protocol/provider circuit",
		}, []string{"protocol", "provider"}),
	}
	reg.MustRegister(m.Requests, m.Latency, m.Tokens, m.CacheHits, m.StreamAttempts, m.StreamFirstEvent, m.StreamFirstText,
		m.BreakerOpen, m.BreakerFailures)
	return m
}

func (m *Registry) Handler() gin.HandlerFunc {
	h := promhttp.HandlerFor(m.reg, promhttp.HandlerOpts{})
	return func(c *gin.Context) { h.ServeHTTP(c.Writer, c.Request) }
}

type StatusCount struct {
	Provider string `json:"provider"`
	Status   string `json:"status"`
	Count    int    `json:"count"`
}

type LatencyMS struct {
	Avg float64 `json:"avg"`
	P50 float64 `json:"p50"`
	P95 float64 `json:"p95"`
}

type Snapshot struct {
	RequestsTotal    int               `json:"requests_total"`
	CacheHitsByLayer map[string]uint64 `json:"cache_hits_by_layer"`
	ErrorRate        float64           `json:"error_rate"`
	LatencyMS        LatencyMS         `json:"latency_ms"`
	ByStatus         []StatusCount     `json:"by_status"`
	StartedAt        time.Time         `json:"started_at"`
	UptimeSeconds    int64             `json:"uptime_seconds"`
}

func (m *Registry) Snapshot() Snapshot {
	out := Snapshot{
		ByStatus:         []StatusCount{},
		CacheHitsByLayer: map[string]uint64{"exact": 0, "semantic": 0, "coalesced": 0},
		StartedAt:        m.startedAt,
		UptimeSeconds:    int64(time.Since(m.startedAt).Seconds()),
	}
	families, err := m.reg.Gather()
	if err != nil {
		return out
	}

	var errCount int
	var latencyCount uint64
	var latencySum float64
	buckets := map[float64]uint64{}

	for _, family := range families {
		switch family.GetName() {
		case "gateway_cache_hits_total":
			for _, metric := range family.GetMetric() {
				for _, label := range metric.GetLabel() {
					if label.GetName() == "layer" {
						out.CacheHitsByLayer[label.GetValue()] = uint64(metric.GetCounter().GetValue())
					}
				}
			}
		case "gateway_requests_total":
			for _, metric := range family.GetMetric() {
				labels := map[string]string{}
				for _, pair := range metric.GetLabel() {
					labels[pair.GetName()] = pair.GetValue()
				}
				count := int(metric.GetCounter().GetValue())
				out.RequestsTotal += count
				status := labels["status"]
				// Cache hits are successful requests even though their status
				// label is not numeric.
				if !strings.HasPrefix(status, "2") && status != "hit" {
					errCount += count
				}
				out.ByStatus = append(out.ByStatus, StatusCount{
					Provider: labels["provider"],
					Status:   status,
					Count:    count,
				})
			}
		case "gateway_request_duration_seconds":
			for _, metric := range family.GetMetric() {
				h := metric.GetHistogram()
				latencyCount += h.GetSampleCount()
				latencySum += h.GetSampleSum()
				for _, bucket := range h.GetBucket() {
					buckets[bucket.GetUpperBound()] += bucket.GetCumulativeCount()
				}
			}
		}
	}

	if out.RequestsTotal > 0 {
		out.ErrorRate = float64(errCount) / float64(out.RequestsTotal)
	}
	if latencyCount > 0 {
		out.LatencyMS.Avg = latencySum / float64(latencyCount) * 1000
		out.LatencyMS.P50 = percentile(buckets, latencyCount, 0.50) * 1000
		out.LatencyMS.P95 = percentile(buckets, latencyCount, 0.95) * 1000
	}
	return out
}

func percentile(buckets map[float64]uint64, count uint64, p float64) float64 {
	if count == 0 {
		return 0
	}
	bounds := make([]float64, 0, len(buckets))
	for bound := range buckets {
		bounds = append(bounds, bound)
	}
	sort.Float64s(bounds)

	target := p * float64(count)
	var prevBound float64
	var prevCum uint64
	for _, bound := range bounds {
		cum := buckets[bound]
		if float64(cum) >= target {
			if math.IsInf(bound, 1) || cum == prevCum {
				return prevBound
			}
			frac := (target - float64(prevCum)) / float64(cum-prevCum)
			return prevBound + frac*(bound-prevBound)
		}
		prevBound, prevCum = bound, cum
	}
	return bounds[len(bounds)-1]
}

// BreakerState is the scrape-time view of one circuit. The gateway refreshes
// these gauges before serving /metrics so the exported state always reflects
// the live router instead of a counter that can drift.
type BreakerState struct {
	Protocol string
	Provider string
	Open     bool
	Failures int
}

// SyncBreakers replaces the exported circuit series. Reset keeps providers that
// disappeared from configuration from lingering in the scrape output.
func (m *Registry) SyncBreakers(states []BreakerState) {
	m.BreakerOpen.Reset()
	m.BreakerFailures.Reset()
	for _, s := range states {
		open := 0.0
		if s.Open {
			open = 1
		}
		m.BreakerOpen.WithLabelValues(s.Protocol, s.Provider).Set(open)
		m.BreakerFailures.WithLabelValues(s.Protocol, s.Provider).Set(float64(s.Failures))
	}
}
