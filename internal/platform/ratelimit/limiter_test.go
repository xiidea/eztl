package ratelimit_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiidea/eztl/internal/platform/ratelimit"
)

func TestNilLimiterIsUnlimited(t *testing.T) {
	l := ratelimit.New(ratelimit.Config{})
	if l != nil {
		t.Fatal("expected nil limiter for qps=0")
	}
	start := time.Now()
	for range 10000 {
		if err := l.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Fatal("nil limiter should not block")
	}
}

func TestEnforcesRateAcrossGoroutines(t *testing.T) {
	const qps, burst = 50.0, 5
	l := ratelimit.New(ratelimit.Config{QPS: qps, Burst: burst})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	var n atomic.Int64
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for l.Wait(ctx) == nil {
				n.Add(1)
			}
		}()
	}
	wg.Wait()
	// 0.5s at 50 qps + burst 5 => ~30; allow scheduling slack.
	if got := n.Load(); got > 33 || got < 20 {
		t.Fatalf("allowed %d requests in 500ms, want ~30", got)
	}
}

func TestWaitHonoursContext(t *testing.T) {
	l := ratelimit.New(ratelimit.Config{QPS: 0.001, Burst: 1})
	_ = l.Wait(context.Background()) // consume burst
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := l.Wait(ctx); err == nil {
		t.Fatal("expected context error")
	}
}

func TestValidate(t *testing.T) {
	if (ratelimit.Config{QPS: -1}).Validate() == nil || (ratelimit.Config{Burst: -1}).Validate() == nil {
		t.Fatal("negative values must be rejected")
	}
}
