package retry_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/platform/retry"
)

func fast() retry.Policy {
	return retry.Policy{MaxAttempts: 5, InitialBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond, Multiplier: 2, MaxRetryAfter: time.Second}
}

func TestRetriesTransientThenSucceeds(t *testing.T) {
	calls := 0
	err := retry.Do(context.Background(), fast(), func(context.Context) error {
		calls++
		if calls < 3 {
			return domain.Retryable(errors.New("flaky"), 0)
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestPermanentFailsFast(t *testing.T) {
	calls := 0
	err := retry.Do(context.Background(), fast(), func(context.Context) error {
		calls++
		return domain.Permanent(errors.New("schema mismatch"))
	})
	if calls != 1 || err == nil {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestEOFAndCancellationAreNotRetried(t *testing.T) {
	for _, e := range []error{io.EOF, context.Canceled, domain.ErrLeaseLost, domain.ErrFenced} {
		calls := 0
		err := retry.Do(context.Background(), fast(), func(context.Context) error { calls++; return e })
		if calls != 1 || !errors.Is(err, e) {
			t.Fatalf("%v: err=%v calls=%d", e, err, calls)
		}
	}
}

func TestGivesUpAfterMaxAttempts(t *testing.T) {
	calls := 0
	base := errors.New("down")
	err := retry.Do(context.Background(), fast(), func(context.Context) error { calls++; return base })
	if calls != 5 || !errors.Is(err, base) {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
}

func TestHonoursRetryAfter(t *testing.T) {
	p := fast()
	var waits []time.Duration
	p.Notify = func(_ int, _ error, w time.Duration) { waits = append(waits, w) }
	calls := 0
	start := time.Now()
	_ = retry.Do(context.Background(), p, func(context.Context) error {
		calls++
		if calls == 1 {
			return domain.Retryable(errors.New("429"), 60*time.Millisecond)
		}
		return nil
	})
	if len(waits) != 1 || waits[0] < 60*time.Millisecond || time.Since(start) < 60*time.Millisecond {
		t.Fatalf("waits=%v elapsed=%s", waits, time.Since(start))
	}
}

func TestRetryAfterIsCapped(t *testing.T) {
	p := fast()
	p.MaxRetryAfter = 10 * time.Millisecond
	var waits []time.Duration
	p.Notify = func(_ int, _ error, w time.Duration) { waits = append(waits, w) }
	calls := 0
	_ = retry.Do(context.Background(), p, func(context.Context) error {
		calls++
		if calls == 1 {
			return domain.Retryable(errors.New("429"), time.Hour)
		}
		return nil
	})
	if waits[0] > 10*time.Millisecond {
		t.Fatalf("wait not capped: %v", waits[0])
	}
}

func TestContextCancelDuringBackoff(t *testing.T) {
	p := fast()
	p.InitialBackoff, p.MaxBackoff = time.Hour, time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	err := retry.Do(ctx, p, func(context.Context) error { return errors.New("x") })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestBackoffBoundsAndJitter(t *testing.T) {
	p := retry.Policy{InitialBackoff: 100 * time.Millisecond, MaxBackoff: time.Second, Multiplier: 2}
	seen := map[time.Duration]bool{}
	for attempt := 1; attempt <= 10; attempt++ {
		ceil := min(time.Duration(float64(100*time.Millisecond)*float64(int(1)<<(attempt-1))), time.Second)
		for range 50 {
			d := p.Backoff(attempt)
			if d < 0 || d > ceil {
				t.Fatalf("attempt %d: %s outside [0,%s]", attempt, d, ceil)
			}
			seen[d] = true
		}
	}
	if len(seen) < 100 {
		t.Fatalf("jitter looks degenerate: %d distinct values", len(seen))
	}
}

func TestValidate(t *testing.T) {
	if err := retry.DefaultPolicy().Validate(); err != nil {
		t.Fatal(err)
	}
	bad := retry.Policy{MaxAttempts: 0, InitialBackoff: time.Second, MaxBackoff: time.Millisecond, Multiplier: 0.5}
	if err := bad.Validate(); err == nil {
		t.Fatal("expected validation error")
	}
}
