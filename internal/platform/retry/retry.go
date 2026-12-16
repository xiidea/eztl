// Package retry implements capped exponential backoff with full jitter that
// honours server-requested delays (Retry-After) and fails fast on permanent
// errors.
package retry

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"time"

	"github.com/xiidea/eztl/internal/domain"
)

// Policy configures retries for a single operation.
type Policy struct {
	MaxAttempts    int           `yaml:"max_attempts"`    // total tries, including the first
	InitialBackoff time.Duration `yaml:"initial_backoff"` // base delay
	MaxBackoff     time.Duration `yaml:"max_backoff"`     // cap for the exponential delay
	Multiplier     float64       `yaml:"multiplier"`      // growth factor
	MaxRetryAfter  time.Duration `yaml:"max_retry_after"` // cap for server-requested delays

	// Classify overrides domain.Classify (tests, special adapters).
	Classify func(error) (bool, time.Duration) `yaml:"-"`
	// Notify is called before each sleep (logging/metrics).
	Notify func(attempt int, err error, wait time.Duration) `yaml:"-"`
}

// DefaultPolicy is a conservative policy for network/DB operations.
func DefaultPolicy() Policy {
	return Policy{
		MaxAttempts:    5,
		InitialBackoff: 200 * time.Millisecond,
		MaxBackoff:     30 * time.Second,
		Multiplier:     2,
		MaxRetryAfter:  5 * time.Minute,
	}
}

// WithDefaults fills zero fields from DefaultPolicy.
func (p Policy) WithDefaults() Policy {
	d := DefaultPolicy()
	if p.MaxAttempts == 0 {
		p.MaxAttempts = d.MaxAttempts
	}
	if p.InitialBackoff == 0 {
		p.InitialBackoff = d.InitialBackoff
	}
	if p.MaxBackoff == 0 {
		p.MaxBackoff = d.MaxBackoff
	}
	if p.Multiplier == 0 {
		p.Multiplier = d.Multiplier
	}
	if p.MaxRetryAfter == 0 {
		p.MaxRetryAfter = d.MaxRetryAfter
	}
	return p
}

// Validate checks the policy is usable.
func (p Policy) Validate() error {
	var errs []error
	if p.MaxAttempts < 1 || p.MaxAttempts > 100 {
		errs = append(errs, fmt.Errorf("max_attempts must be in [1,100], got %d", p.MaxAttempts))
	}
	if p.InitialBackoff <= 0 || p.MaxBackoff < p.InitialBackoff {
		errs = append(errs, fmt.Errorf("need 0 < initial_backoff (%s) <= max_backoff (%s)", p.InitialBackoff, p.MaxBackoff))
	}
	if p.Multiplier < 1 {
		errs = append(errs, fmt.Errorf("multiplier must be >= 1, got %v", p.Multiplier))
	}
	if p.MaxRetryAfter < 0 {
		errs = append(errs, errors.New("max_retry_after must be >= 0"))
	}
	return errors.Join(errs...)
}

// Backoff returns the full-jitter delay before retry number `attempt` (1-based):
// uniform in [0, min(MaxBackoff, InitialBackoff*Multiplier^(attempt-1))].
func (p Policy) Backoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	ceil := float64(p.InitialBackoff) * math.Pow(p.Multiplier, float64(attempt-1))
	if ceil > float64(p.MaxBackoff) || math.IsInf(ceil, 0) {
		ceil = float64(p.MaxBackoff)
	}
	if ceil <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(ceil) + 1))
}

// Do runs fn until it succeeds, returns a non-retryable error, attempts are
// exhausted, or ctx is done.
func Do(ctx context.Context, p Policy, fn func(ctx context.Context) error) error {
	classify := p.Classify
	if classify == nil {
		classify = domain.Classify
	}
	var err error
	for attempt := 1; ; attempt++ {
		if cerr := ctx.Err(); cerr != nil {
			if err != nil {
				return fmt.Errorf("%w (last error: %v)", context.Cause(ctx), err)
			}
			return context.Cause(ctx)
		}
		err = fn(ctx)
		if err == nil {
			return nil
		}
		retryable, after := classify(err)
		if !retryable {
			return err
		}
		if attempt >= p.MaxAttempts {
			return fmt.Errorf("giving up after %d attempts: %w", attempt, err)
		}
		wait := p.Backoff(attempt)
		if after > 0 {
			if p.MaxRetryAfter > 0 && after > p.MaxRetryAfter {
				after = p.MaxRetryAfter
			}
			if after > wait {
				wait = after
			}
		}
		if p.Notify != nil {
			p.Notify(attempt, err, wait)
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return fmt.Errorf("%w (last error: %v)", context.Cause(ctx), err)
		case <-t.C:
		}
	}
}
