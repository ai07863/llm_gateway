package tests

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"llm-gateway/internal/api"
	"llm-gateway/internal/config"
)

// go test ./tests -run '^$' -bench '^BenchmarkResponsesStream$' -benchtime=40x -count=1
// Each subbenchmark starts a fresh gateway with a healthy fallback. Counters on
// both HTTP servers include every retry. Four clients continuously issue requests.
func BenchmarkResponsesStream(b *testing.B) {
	gin.SetMode(gin.TestMode)
	for _, fault := range []string{"healthy", "sustained_503", "empty_eof", "partial_eof", "silent_stall"} {
		b.Run(fault, func(b *testing.B) {
			var attempts atomic.Int64
			primary := streamUpstream(fault, &attempts)
			defer primary.Close()
			fallback := streamUpstream("healthy", &attempts)
			defer fallback.Close()
			settings := config.Settings{
				GatewayToken: "benchmark", DBPath: ":memory:",
				Providers: []config.ProviderConfig{
					{Name: "primary", Model: "m", BaseURL: primary.URL},
					{Name: "fallback", Model: "m", BaseURL: fallback.URL},
				},
			}
			if fault == "silent_stall" {
				// JSON lets the exact same benchmark run on older revisions
				// that predate the first-frame timeout setting.
				if err := json.Unmarshal([]byte(`{"StreamFirstFrameTimeout":80000000}`), &settings); err != nil {
					b.Fatal(err)
				}
			}
			gateway := httptest.NewServer(api.NewRouter(settings))
			defer gateway.Close()
			client := gateway.Client()
			client.Timeout = 2 * time.Second

			samples := make([]streamObservation, b.N)
			var workers sync.WaitGroup
			const concurrency = 4
			b.ResetTimer()
			for worker := 0; worker < min(concurrency, b.N); worker++ {
				workers.Go(func() {
					for i := worker; i < b.N; i += concurrency {
						samples[i] = observeStream(client, gateway.URL, i)
					}
				})
			}
			workers.Wait()
			b.StopTimer()

			var events, deltas []time.Duration
			var complete, partial int
			for _, sample := range samples {
				if sample.event > 0 {
					events = append(events, sample.event)
				}
				if sample.text > 0 {
					deltas = append(deltas, sample.text)
				}
				if sample.completed {
					complete++
				} else if sample.text > 0 {
					partial++
				}
			}
			b.ReportMetric(float64(attempts.Load())/float64(b.N), "attempts/req")
			b.ReportMetric(float64(complete)*100/float64(b.N), "%complete")
			b.ReportMetric(float64(partial), "partial")
			b.ReportMetric(float64(len(events)), "event-samples")
			b.ReportMetric(float64(len(deltas)), "text-samples")
			b.ReportMetric(streamP95Millis(events), "event-p95-ms")
			b.ReportMetric(streamP95Millis(deltas), "text-p95-ms")
		})
	}
}

func streamUpstream(fault string, attempts *atomic.Int64) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		if fault == "sustained_503" {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		flush := w.(http.Flusher).Flush
		flush()
		switch fault {
		case "silent_stall":
			<-r.Context().Done()
			return
		case "empty_eof":
			time.Sleep(25 * time.Millisecond)
			return
		}
		time.Sleep(5 * time.Millisecond)
		fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"status\":\"in_progress\"}}\n\n")
		flush()
		time.Sleep(10 * time.Millisecond)
		fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n")
		flush()
		if fault != "partial_eof" {
			fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
		}
	}))
}

type streamObservation struct {
	event, text time.Duration
	completed   bool
}

func observeStream(client *http.Client, url string, id int) streamObservation {
	body := fmt.Sprintf(`{"model":"m","input":"ping %d","stream":true}`, id)
	req, err := http.NewRequest(http.MethodPost, url+"/v1/responses", strings.NewReader(body))
	if err != nil {
		panic(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer benchmark")
	var sample streamObservation
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return sample
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		io.Copy(io.Discard, resp.Body)
		return sample
	}

	var payload string
	var terminal, failed bool
	var output strings.Builder
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if data, ok := strings.CutPrefix(line, "data:"); ok {
			payload = strings.TrimSpace(data)
		}
		if line != "" || payload == "" {
			continue
		}
		var frame struct{ Type, Delta string }
		err := json.Unmarshal([]byte(payload), &frame)
		payload = ""
		if err != nil || frame.Type == "" {
			failed = true
			continue
		}
		if sample.event == 0 {
			sample.event = time.Since(start)
		}
		switch frame.Type {
		case "response.output_text.delta":
			if frame.Delta != "" && sample.text == 0 {
				sample.text = time.Since(start)
			}
			output.WriteString(frame.Delta)
		case "response.completed":
			terminal = true
		case "error", "response.failed", "response.incomplete":
			failed = true
		}
	}
	sample.completed = terminal && !failed && scanner.Err() == nil && output.String() == "hello"
	return sample
}

// Nearest-rank p95 over requests that actually received the event.
func streamP95Millis(samples []time.Duration) float64 {
	if len(samples) == 0 {
		return math.NaN()
	}
	slices.Sort(samples)
	return float64(samples[(95*len(samples)+99)/100-1]) / float64(time.Millisecond)
}
