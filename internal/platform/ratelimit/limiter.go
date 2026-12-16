// Package ratelimit provides a nil-safe token-bucket limiter.
package ratelimit

import (
	"context"
	"errors"

	"golang.org/x/time/rate"
)

// Config is the YAML shape used by adapters. QPS <= 0 disables limiting.
type Config struct {
	QPS   float64 `yaml:"qps"`
	Burst int     `yaml:"burst"`
}

// Validate checks the limiter settings.
func (c Config) Validate() error {
	if c.QPS < 0 {
		return errors.New("rate_limit.qps must be >= 0")
	}
	if c.Burst < 0 {
		return errors.New("rate_limit.burst must be >= 0")
	}
	return nil
}

// Limiter is a token bucket. A nil *Limiter never blocks.
type Limiter struct{ l *rate.Limiter }

// New returns nil (unlimited) when cfg.QPS <= 0. Burst defaults to
// max(1, ceil(QPS)).
func New(cfg Config) *Limiter {
	if cfg.QPS <= 0 {
		return nil
	}
	burst := cfg.Burst
	if burst <= 0 {
		burst = int(cfg.QPS)
		if float64(burst) < cfg.QPS {
			burst++
		}
		if burst < 1 {
			burst = 1
		}
	}
	return &Limiter{l: rate.NewLimiter(rate.Limit(cfg.QPS), burst)}
}

// Wait blocks until a token is available or ctx is done.
func (l *Limiter) Wait(ctx context.Context) error {
	if l == nil {
		return ctx.Err()
	}
	return l.l.Wait(ctx)
}
