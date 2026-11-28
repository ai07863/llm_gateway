package tests

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"llm-gateway/internal/api"
	"llm-gateway/internal/config"
)

// One benchmark iteration is one burst. Each round uses a new prompt and the
// upstream echoes it, so an answer left over from another round fails validation.
func BenchmarkChatColdBurst(b *testing.B) {
	gin.SetMode(gin.TestMode)
	for _, clients := range []int{1, 8, 32} {
		b.Run(fmt.Sprintf("clients=%d", clients), func(b *testing.B) {
			var calls atomic.Int64
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/chat/completions" {
					http.NotFound(w, r)
					return
				}
				calls.Add(1)
				var req struct{ Messages []struct{ Content string } }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 1 {
					http.Error(w, "expected one message", http.StatusBadRequest)
					return
				}
				time.Sleep(50 * time.Millisecond)
				fmt.Fprintf(w, `{"model":"m","choices":[{"message":{"role":"assistant","content":%q}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`, req.Messages[0].Content)
			}))
			defer up.Close()
			router := api.NewRouter(config.Settings{GatewayToken: "benchmark", DBPath: ":memory:",
				Providers: []config.ProviderConfig{{Name: "local", Model: "m", BaseURL: up.URL}},
			})
			gw := httptest.NewServer(router)
			defer gw.Close()
			client := gw.Client()
			client.Timeout = 5 * time.Second

			var latencies []time.Duration
			var firstErr error
			b.ResetTimer()
			for round := 0; round < b.N; round++ {
				prompt := fmt.Sprintf("round-%d", round)
				body := fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":%q}]}`, prompt)
				start := make(chan struct{})
				var ready, done sync.WaitGroup
				ready.Add(clients)
				times := make([]time.Duration, clients)
				errs := make([]error, clients)
				var released time.Time
				for i := range clients {
					done.Go(func() {
						ready.Done()
						<-start
						errs[i] = checkChatReply(client, gw.URL, body, prompt)
						times[i] = time.Since(released)
					})
				}
				ready.Wait()
				released = time.Now()
				close(start)
				done.Wait()
				for i, err := range errs {
					if err == nil {
						latencies = append(latencies, times[i])
					} else if firstErr == nil {
						firstErr = err
					}
				}
			}
			b.StopTimer()
			total := b.N * clients
			b.ReportMetric(float64(total), "requests")
			b.ReportMetric(float64(calls.Load()), "upstream-calls")
			b.ReportMetric(100*float64(len(latencies))/float64(total), "%success")
			b.ReportMetric(p95Millis(latencies), "p95-ms")
			if firstErr != nil {
				b.Fatalf("%d/%d failed, first error: %v", total-len(latencies), total, firstErr)
			}

			// A late client can hit the exact cache after the leader returns.
			// Report these separately rather than counting every saved call as coalesced.
			req := httptest.NewRequest(http.MethodGet, "/v1/admin/health", nil)
			req.Header.Set("Authorization", "Bearer benchmark")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			var health struct {
				Hits map[string]int `json:"cache_hits_by_layer"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &health); err != nil || w.Code != http.StatusOK || health.Hits == nil {
				b.Fatalf("reading cache counters: status %d, body %q", w.Code, w.Body.String())
			}
			exact, coalesced := health.Hits["exact"], health.Hits["coalesced"]
			b.ReportMetric(float64(exact), "exact-hits")
			b.ReportMetric(float64(coalesced), "coalesced")
			if int(calls.Load())+exact+coalesced != total {
				b.Fatalf("accounting mismatch: upstream=%d exact=%d coalesced=%d total=%d", calls.Load(), exact, coalesced, total)
			}
		})
	}
}

func checkChatReply(client *http.Client, url, body, want string) error {
	req, err := http.NewRequest(http.MethodPost, url+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer benchmark")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	var reply struct {
		Choices []struct{ Message struct{ Content string } }
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &reply) != nil || len(reply.Choices) != 1 || reply.Choices[0].Message.Content != want {
		return fmt.Errorf("expected reply %q, got status %d and body %q", want, resp.StatusCode, raw)
	}
	return nil
}
