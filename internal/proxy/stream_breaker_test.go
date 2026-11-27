package proxy

import (
	"sync"
	"testing"
	"time"
)

func mustAcquireBreaker(t *testing.T, b *streamBreaker, key string, now time.Time) breakerPermit {
	t.Helper()
	p, ok := b.acquire(key, now)
	if !ok {
		t.Fatalf("breaker rejected %q at %v", key, now)
	}
	return p
}

func TestStreamBreakerCountsConsecutiveFailuresPerKey(t *testing.T) {
	now := time.Unix(100, 0)
	b := newStreamBreaker(2, time.Minute)

	for _, result := range []breakerResult{
		breakerFailure, breakerSuccess, breakerFailure, breakerNeutral, breakerFailure,
	} {
		b.finish(mustAcquireBreaker(t, b, "primary", now), result, now)
	}
	if _, ok := b.acquire("primary", now); ok {
		t.Fatal("two transient failures since last success should open primary")
	}
	mustAcquireBreaker(t, b, "backup", now)
	otherRouter := newStreamBreaker(2, time.Minute)
	mustAcquireBreaker(t, otherRouter, "primary", now)
}

func TestStreamBreakerProbeLifecycle(t *testing.T) {
	now := time.Unix(100, 0)
	const cooldown = 10 * time.Second
	b := newStreamBreaker(1, cooldown)
	b.finish(mustAcquireBreaker(t, b, "p", now), breakerFailure, now)

	probeTime := now.Add(cooldown)
	if _, ok := b.acquire("p", probeTime.Add(-time.Nanosecond)); ok {
		t.Fatal("admitted a probe before cooldown elapsed")
	}
	probe := mustAcquireBreaker(t, b, "p", probeTime)
	later := probeTime.Add(cooldown)
	if _, ok := b.acquire("p", later); ok {
		t.Fatal("admitted another request while probe was in flight")
	}
	b.finish(probe, breakerNeutral, later)
	retry := mustAcquireBreaker(t, b, "p", later)
	b.finish(retry, breakerFailure, later)
	if _, ok := b.acquire("p", later.Add(cooldown-time.Nanosecond)); ok {
		t.Fatal("failed probe should start a new cooldown")
	}
	recoveredAt := later.Add(cooldown)
	b.finish(mustAcquireBreaker(t, b, "p", recoveredAt), breakerSuccess, recoveredAt)
	mustAcquireBreaker(t, b, "p", recoveredAt)
	mustAcquireBreaker(t, b, "p", recoveredAt)
}

func TestStreamBreakerIgnoresOldPermits(t *testing.T) {
	now := time.Unix(100, 0)
	b := newStreamBreaker(1, time.Minute)
	lateSuccess := mustAcquireBreaker(t, b, "p", now)
	lateFailure := mustAcquireBreaker(t, b, "p", now)
	b.finish(mustAcquireBreaker(t, b, "p", now), breakerFailure, now)
	b.finish(lateSuccess, breakerSuccess, now)
	if _, ok := b.acquire("p", now); ok {
		t.Fatal("late success closed an open circuit")
	}
	now = now.Add(time.Minute)
	b.finish(mustAcquireBreaker(t, b, "p", now), breakerSuccess, now)
	b.finish(lateFailure, breakerFailure, now)
	mustAcquireBreaker(t, b, "p", now)
}

func TestStreamBreakerAdmitsOneConcurrentProbe(t *testing.T) {
	now := time.Unix(100, 0)
	b := newStreamBreaker(1, time.Second)
	b.finish(mustAcquireBreaker(t, b, "p", now), breakerFailure, now)
	now = now.Add(time.Second)

	const callers = 32
	start := make(chan struct{})
	admitted := make(chan breakerPermit, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Go(func() {
			<-start
			if p, ok := b.acquire("p", now); ok {
				admitted <- p
			}
		})
	}
	close(start)
	wg.Wait()
	if got := len(admitted); got != 1 {
		t.Fatalf("admitted %d concurrent probes, want 1", got)
	}
	b.finish(<-admitted, breakerSuccess, now)
	mustAcquireBreaker(t, b, "p", now)
}

func TestBreakerSnapshotReportsPerProtocolCircuits(t *testing.T) {
	now := time.Unix(100, 0)
	router := newStreamRouter(2, time.Minute)
	chatPrimary := Target{Provider: fakeProvider{name: "primary"}, Model: "m"}
	responsesBackup := Target{Provider: fakeProvider{name: "backup"}, Model: "m"}
	chatKey := streamBreakerKey("chat", chatPrimary)
	responsesKey := streamBreakerKey("responses", responsesBackup)

	router.breaker.finish(mustAcquireBreaker(t, router.breaker, chatKey, now), breakerFailure, now)
	router.breaker.finish(mustAcquireBreaker(t, router.breaker, chatKey, now), breakerFailure, now)
	router.breaker.finish(mustAcquireBreaker(t, router.breaker, responsesKey, now), breakerSuccess, now)

	snapshot := router.BreakerSnapshot()
	if len(snapshot) != 2 {
		t.Fatalf("want two circuits, got %+v", snapshot)
	}
	open := snapshot[0]
	if open.Protocol != "chat" || open.Provider != "primary" || !open.Open || open.Failures != 2 || open.Threshold != 2 {
		t.Fatalf("chat circuit not reported as open: %+v", open)
	}
	closed := snapshot[1]
	if closed.Protocol != "responses" || closed.Provider != "backup" || closed.Open || closed.Failures != 0 {
		t.Fatalf("responses circuit not reported as closed: %+v", closed)
	}
}

func TestResetBreakersClearsOnlyMatchingCircuits(t *testing.T) {
	now := time.Unix(100, 0)
	router := newStreamRouter(1, time.Minute)
	primary := Target{Provider: fakeProvider{name: "primary"}, Model: "m"}
	backup := Target{Provider: fakeProvider{name: "backup"}, Model: "m"}
	for _, key := range []string{
		streamBreakerKey("chat", primary),
		streamBreakerKey("chat", backup),
		streamBreakerKey("responses", primary),
	} {
		router.breaker.finish(mustAcquireBreaker(t, router.breaker, key, now), breakerFailure, now)
	}

	if got := router.ResetBreakers("chat", "primary"); got != 1 {
		t.Fatalf("want one matched circuit, got %d", got)
	}
	snapshot := router.BreakerSnapshot()
	for _, status := range snapshot {
		wantOpen := status.Protocol == "responses" || status.Provider == "backup"
		if status.Open != wantOpen {
			t.Fatalf("circuit %s/%s open=%v, want %v", status.Protocol, status.Provider, status.Open, wantOpen)
		}
	}
	if got := router.ResetBreakers("", ""); got != 3 {
		t.Fatalf("reset all should report three circuits, got %d", got)
	}
	for _, status := range router.BreakerSnapshot() {
		if status.Open || status.Failures != 0 {
			t.Fatalf("circuit survived reset: %+v", status)
		}
	}
}

func TestResetBreakersRejectsLateFinishFromOldGeneration(t *testing.T) {
	now := time.Unix(100, 0)
	router := newStreamRouter(1, time.Minute)
	key := streamBreakerKey("chat", Target{Provider: fakeProvider{name: "primary"}, Model: "m"})
	permit := mustAcquireBreaker(t, router.breaker, key, now)
	router.breaker.finish(permit, breakerFailure, now)
	if got := router.ResetBreakers("chat", "primary"); got != 1 {
		t.Fatalf("want one reset, got %d", got)
	}

	router.breaker.finish(permit, breakerFailure, now)
	status := router.BreakerSnapshot()[0]
	if status.Open || status.Failures != 0 {
		t.Fatalf("late finish re-opened reset circuit: %+v", status)
	}
	mustAcquireBreaker(t, router.breaker, key, now)
}
