// Package engine orchestrates scheduled pipeline runs: slot evaluation,
// lease/claim protocol, and the bounded extract -> transform -> load executor.
// It depends only on ports, never on concrete adapters.
package engine

import (
	"errors"
	"fmt"
	"time"

	"github.com/xiidea/eztl/internal/platform/retry"
	"github.com/xiidea/eztl/internal/ports"
	"github.com/xiidea/eztl/internal/schedule"
)

// Concurrency bounds the in-memory pipeline. Peak memory per run is roughly
// (Buffer + TransformWorkers + LoadWorkers + 2) * batch size records.
type Concurrency struct {
	Buffer           int // capacity, in batches, between stages
	TransformWorkers int
	LoadWorkers      int // >1 trades cross-batch write ordering for throughput
}

// Pipeline is a fully wired, validated pipeline ready for execution.
type Pipeline struct {
	ID string
	// Version fingerprints the definition (spec + referenced connections).
	// Reconcile keeps a running instance when the version is unchanged.
	Version     string
	Schedule    schedule.Schedule
	Source      ports.Source
	Transformer ports.Transformer // nil = identity
	Destination ports.Destination
	Concurrency Concurrency
	Retry       retry.Policy // per-operation retries (source fetch, destination write)

	MaxAttempts   int           // run-level attempts per slot
	RunTimeout    time.Duration // hard cap per run
	MisfireGrace  time.Duration // how late a slot may still start
	RunRetryDelay time.Duration // base delay before re-claiming a failed run
}

// Validate checks engine-level invariants.
func (p *Pipeline) Validate() error {
	var errs []error
	if p.ID == "" {
		errs = append(errs, errors.New("id is required"))
	}
	if p.Schedule == nil || p.Source == nil || p.Destination == nil {
		errs = append(errs, errors.New("schedule, source and destination are required"))
	}
	c := p.Concurrency
	if c.Buffer < 1 || c.TransformWorkers < 1 || c.LoadWorkers < 1 {
		errs = append(errs, fmt.Errorf("concurrency values must be >= 1: %+v", c))
	}
	if p.MaxAttempts < 1 {
		errs = append(errs, errors.New("max_attempts must be >= 1"))
	}
	if p.RunTimeout <= 0 {
		errs = append(errs, errors.New("run_timeout must be > 0"))
	}
	if err := p.Retry.Validate(); err != nil {
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("pipeline %q: %w", p.ID, err)
	}
	return nil
}

// runRetryDelay is the exponential, capped delay before attempt+1 may claim.
func (p *Pipeline) runRetryDelay(attempt int) time.Duration {
	base := p.RunRetryDelay
	if base <= 0 {
		base = 30 * time.Second
	}
	d := base
	for i := 1; i < attempt && d < 10*time.Minute; i++ {
		d *= 2
	}
	return min(d, 10*time.Minute)
}
