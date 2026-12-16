package engine

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/ports"
)

// leaseGuard renews a lease in the background (every TTL/3) and tracks a
// conservative *local* validity deadline using the monotonic clock:
//
//	validUntil = (time the last successful renew was *sent*) + TTL - margin
//
// If renewal is rejected (token superseded) or the local deadline passes
// without a successful renewal (e.g. store partition), the run context is
// cancelled with ErrLeaseLost so the executor stops writing.
type leaseGuard struct {
	lm     ports.LeaseManager
	lease  domain.Lease
	ttl    time.Duration
	margin time.Duration
	cancel context.CancelCauseFunc
	log    *slog.Logger

	mu         sync.Mutex
	validUntil time.Time

	stop chan struct{}
	done chan struct{}
}

func startLeaseGuard(lm ports.LeaseManager, lease domain.Lease, ttl time.Duration, requestedAt time.Time, cancel context.CancelCauseFunc, log *slog.Logger) *leaseGuard {
	g := &leaseGuard{
		lm: lm, lease: lease, ttl: ttl, margin: ttl / 5, cancel: cancel, log: log,
		validUntil: requestedAt.Add(ttl - ttl/5),
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
	}
	go g.loop()
	return g
}

func (g *leaseGuard) Token() int64 { return g.lease.Token }

func (g *leaseGuard) Held() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return time.Now().Before(g.validUntil)
}

// Stop halts renewals and waits for the loop to exit.
func (g *leaseGuard) Stop() {
	close(g.stop)
	<-g.done
}

func (g *leaseGuard) loop() {
	defer close(g.done)
	interval := g.ttl / 3
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-g.stop:
			return
		case <-t.C:
		}
		sent := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), interval)
		err := g.lm.Renew(ctx, g.lease, g.ttl)
		cancel()
		switch {
		case err == nil:
			g.mu.Lock()
			g.validUntil = sent.Add(g.ttl - g.margin)
			g.mu.Unlock()
		case errors.Is(err, domain.ErrLeaseLost):
			g.log.Error("lease lost: fencing token superseded; aborting run")
			g.cancel(domain.ErrLeaseLost)
			return
		default:
			g.log.Warn("lease renewal failed", "err", err)
			if !g.Held() {
				g.log.Error("lease validity expired without successful renewal; aborting run")
				g.cancel(domain.ErrLeaseLost)
				return
			}
		}
	}
}
