package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/platform/retry"
	"github.com/xiidea/eztl/internal/ports"
)

// Observer receives engine events (metrics). All methods must be cheap and
// concurrency-safe.
type Observer interface {
	RunStarted(pipelineID string)
	RunFinished(pipelineID string, status string, d time.Duration)
	LeaseContended(pipelineID string)
	BatchCommitted(pipelineID string, in, out int)
}

// NopObserver discards events.
type NopObserver struct{}

func (NopObserver) RunStarted(string)                         {}
func (NopObserver) RunFinished(string, string, time.Duration) {}
func (NopObserver) LeaseContended(string)                     {}
func (NopObserver) BatchCommitted(string, int, int)           {}

// SchedulerConfig tunes the scheduling loop.
type SchedulerConfig struct {
	InstanceID        string        // unique per replica (pod name)
	TickInterval      time.Duration // how often due slots are evaluated
	TickJitter        time.Duration // random delay per tick to de-synchronise replicas
	MaxConcurrentRuns int           // per-replica cap on simultaneous runs
	LeaseTTL          time.Duration
	DrainTimeout      time.Duration // graceful drain budget on shutdown
	Now               func() time.Time
}

// Outcome describes what RunSlot did.
type Outcome string

const (
	OutcomeSucceeded    Outcome = "succeeded"
	OutcomeFailed       Outcome = "failed"
	OutcomeInterrupted  Outcome = "interrupted"
	OutcomeLeaseLost    Outcome = "lease_lost"
	OutcomeSkippedDone  Outcome = "skipped_done"  // slot already terminal
	OutcomeSkippedBusy  Outcome = "skipped_busy"  // another replica holds the lease
	OutcomeNotClaimable Outcome = "not_claimable" // run exists but may not be (re)claimed yet
)

// Scheduler evaluates due slots and executes them under the lease + claim
// protocol. Any number of replicas may run concurrently.
type Scheduler struct {
	cfg       SchedulerConfig
	store     ports.StateStore
	pipelines []*Pipeline
	exec      *Executor
	log       *slog.Logger
	obs       Observer

	sem chan struct{}

	mu     sync.Mutex
	active map[string]bool
	done   map[string]time.Time // latest terminal slot per pipeline (local cache)

	wg        sync.WaitGroup
	drain     chan struct{}
	drainOnce sync.Once
	runBase   context.Context
	hardStop  context.CancelCauseFunc
	lastTick  atomic.Int64
	draining  atomic.Bool
}

// NewScheduler validates inputs and builds a scheduler.
func NewScheduler(cfg SchedulerConfig, store ports.StateStore, pipelines []*Pipeline, log *slog.Logger, obs Observer) (*Scheduler, error) {
	if cfg.InstanceID == "" {
		return nil, errors.New("scheduler: instance id is required")
	}
	if cfg.TickInterval <= 0 || cfg.LeaseTTL <= 0 || cfg.MaxConcurrentRuns < 1 || cfg.DrainTimeout <= 0 {
		return nil, fmt.Errorf("scheduler: invalid config %+v", cfg)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if obs == nil {
		obs = NopObserver{}
	}
	ids := map[string]bool{}
	for _, p := range pipelines {
		if err := p.Validate(); err != nil {
			return nil, err
		}
		if ids[p.ID] {
			return nil, fmt.Errorf("scheduler: duplicate pipeline id %q", p.ID)
		}
		ids[p.ID] = true
	}
	base, hardStop := context.WithCancelCause(context.Background())
	s := &Scheduler{
		cfg: cfg, store: store, pipelines: pipelines, log: log, obs: obs,
		sem:    make(chan struct{}, cfg.MaxConcurrentRuns),
		active: map[string]bool{}, done: map[string]time.Time{},
		drain:   make(chan struct{}),
		runBase: base, hardStop: hardStop,
	}
	s.exec = &Executor{Checkpoints: store, Log: log, OnBatch: obs.BatchCommitted}
	s.lastTick.Store(time.Now().UnixNano())
	return s, nil
}

// LastTick is the time of the last scheduling pass (liveness).
func (s *Scheduler) LastTick() time.Time { return time.Unix(0, s.lastTick.Load()) }

// Draining reports whether shutdown has begun (readiness).
func (s *Scheduler) Draining() bool { return s.draining.Load() }

// ActiveRuns returns the number of runs executing on this replica.
func (s *Scheduler) ActiveRuns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.active)
}

// Run ticks until ctx is cancelled, then drains in-flight runs.
func (s *Scheduler) Run(ctx context.Context) error {
	s.log.Info("scheduler started", "instance", s.cfg.InstanceID, "pipelines", len(s.pipelines),
		"tick", s.cfg.TickInterval, "lease_ttl", s.cfg.LeaseTTL, "max_concurrent_runs", s.cfg.MaxConcurrentRuns)
	t := time.NewTicker(s.cfg.TickInterval)
	defer t.Stop()
	s.tick(ctx)
	for {
		select {
		case <-ctx.Done():
			return s.Shutdown()
		case <-t.C:
			if j := s.cfg.TickJitter; j > 0 {
				select {
				case <-ctx.Done():
					return s.Shutdown()
				case <-time.After(rand.N(j)):
				}
			}
			s.tick(ctx)
		}
	}
}

// RunOnce executes the current slot of every pipeline once (same lease/claim
// protocol) and returns when all have finished. Useful for CronJobs and ops.
func (s *Scheduler) RunOnce(ctx context.Context) error {
	now := s.cfg.Now()
	type due struct {
		p    *Pipeline
		slot time.Time
	}
	var todo []due
	for _, p := range s.pipelines {
		if slot, ok := p.Schedule.Slot(now, 0); ok {
			todo = append(todo, due{p, slot})
		}
	}
	// Register all runs before Shutdown can possibly Wait on them.
	s.wg.Add(len(todo))
	stopWatch := context.AfterFunc(ctx, func() { _ = s.Shutdown() })
	defer stopWatch()
	var mu sync.Mutex
	var errs []error
	var wg sync.WaitGroup
	for _, d := range todo {
		p, slot := d.p, d.slot
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer s.wg.Done()
			s.sem <- struct{}{}
			defer func() { <-s.sem }()
			out, err := s.RunSlot(ctx, p, slot)
			s.log.Info("run-once result", "pipeline", p.ID, "slot", slot, "outcome", out)
			if err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("%s: %w", p.ID, err))
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (s *Scheduler) tick(ctx context.Context) {
	now := s.cfg.Now()
	s.lastTick.Store(time.Now().UnixNano())
	if s.draining.Load() {
		return
	}
	for _, p := range s.pipelines {
		slot, ok := p.Schedule.Slot(now, p.MisfireGrace)
		if !ok {
			continue
		}
		s.mu.Lock()
		skip := s.active[p.ID] || !slot.After(s.done[p.ID])
		s.mu.Unlock()
		if skip {
			continue
		}
		select {
		case s.sem <- struct{}{}:
		default:
			return // at capacity; remaining pipelines are evaluated next tick
		}
		s.mu.Lock()
		s.active[p.ID] = true
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() {
				<-s.sem
				s.mu.Lock()
				delete(s.active, p.ID)
				s.mu.Unlock()
			}()
			out, err := s.RunSlot(ctx, p, slot)
			if err != nil && !errors.Is(err, context.Canceled) {
				s.log.Error("run did not succeed", "pipeline", p.ID, "slot", slot, "outcome", out, "err", err)
			}
		}()
	}
}

func (s *Scheduler) markDone(id string, slot time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if slot.After(s.done[id]) {
		s.done[id] = slot
	}
}

// RunSlot executes one (pipeline, slot) under the anti-double-execution
// protocol:
//
//  1. cheap read: skip if the run is already terminal;
//  2. acquire the pipeline lease (atomic, DB-clock TTL, new fencing token);
//  3. claim the deterministic run_key (conditional upsert, never re-opens a
//     succeeded run, requires a higher fencing token than the last owner);
//  4. execute with heartbeat renewal; every checkpoint is fenced;
//  5. finalise the run (fenced) and release the lease.
func (s *Scheduler) RunSlot(ctx context.Context, p *Pipeline, slot time.Time) (Outcome, error) {
	key := domain.RunKey(p.ID, slot)
	log := s.log.With("pipeline", p.ID, "run_key", key)

	if r, found, err := s.store.GetRun(ctx, key); err != nil {
		return "", fmt.Errorf("get run: %w", err)
	} else if found && r.Terminal(p.MaxAttempts) {
		s.markDone(p.ID, slot)
		return OutcomeSkippedDone, nil
	}

	requestedAt := time.Now()
	lease, ok, err := s.store.Acquire(ctx, domain.LeaseName(p.ID), s.cfg.InstanceID, s.cfg.LeaseTTL)
	if err != nil {
		return "", fmt.Errorf("acquire lease: %w", err)
	}
	if !ok {
		s.obs.LeaseContended(p.ID)
		return OutcomeSkippedBusy, nil
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.store.Release(rctx, lease); err != nil {
			log.Warn("lease release failed; it will expire after TTL", "err", err)
		}
	}()

	run, claimed, err := s.store.ClaimRun(ctx, domain.ClaimRequest{
		RunKey: key, PipelineID: p.ID, ScheduledAt: slot, Owner: s.cfg.InstanceID,
		FencingToken: lease.Token, MaxAttempts: p.MaxAttempts,
	})
	if err != nil {
		return "", fmt.Errorf("claim run: %w", err)
	}
	if !claimed {
		if r, found, err := s.store.GetRun(ctx, key); err == nil && found && r.Terminal(p.MaxAttempts) {
			s.markDone(p.ID, slot)
			return OutcomeSkippedDone, nil
		}
		return OutcomeNotClaimable, nil
	}

	runCtx, cancelRun := context.WithCancelCause(s.runBase)
	defer cancelRun(nil)
	runCtx, cancelTimeout := context.WithTimeoutCause(runCtx, p.RunTimeout, domain.ErrRunTimeout)
	defer cancelTimeout()
	guard := startLeaseGuard(s.store, lease, s.cfg.LeaseTTL, requestedAt, cancelRun, log)

	log.Info("run started", "attempt", run.Attempt, "token", lease.Token)
	s.obs.RunStarted(p.ID)
	started := time.Now()
	res, execErr := s.exec.Execute(runCtx, s.drain, p, run, guard)
	guard.Stop()
	cause := context.Cause(runCtx)

	outcome := domain.RunOutcome{RecordsIn: res.RecordsIn, RecordsOut: res.RecordsOut}
	var result Outcome
	switch {
	case execErr == nil && res.Completed:
		outcome.Status, result = domain.StatusSucceeded, OutcomeSucceeded
	case execErr == nil, errors.Is(cause, domain.ErrShutdown), errors.Is(execErr, domain.ErrShutdown):
		outcome.Status, result = domain.StatusInterrupted, OutcomeInterrupted
	case errors.Is(cause, domain.ErrLeaseLost), errors.Is(execErr, domain.ErrLeaseLost), errors.Is(execErr, domain.ErrFenced):
		// Another replica may own the run now; it is not ours to finalise.
		log.Error("run aborted: lease lost", "err", execErr)
		s.obs.RunFinished(p.ID, string(OutcomeLeaseLost), time.Since(started))
		return OutcomeLeaseLost, errors.Join(domain.ErrLeaseLost, execErr)
	default:
		outcome.Status, result = domain.StatusFailed, OutcomeFailed
		outcome.RetryAfter = p.runRetryDelay(run.Attempt)
	}
	if execErr != nil {
		outcome.Error = execErr.Error()
	}

	fctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	finishPolicy := retry.Policy{MaxAttempts: 4, InitialBackoff: 100 * time.Millisecond, MaxBackoff: 2 * time.Second, Multiplier: 2}
	if err := retry.Do(fctx, finishPolicy, func(ctx context.Context) error { return s.store.FinishRun(ctx, run, outcome) }); err != nil {
		if errors.Is(err, domain.ErrFenced) {
			log.Error("run finalisation fenced: lease superseded", "status", outcome.Status)
			return OutcomeLeaseLost, errors.Join(domain.ErrLeaseLost, execErr)
		}
		log.Error("run finalisation failed; lease expiry will allow re-claim", "err", err)
		return result, errors.Join(execErr, err)
	}
	if outcome.Status == domain.StatusSucceeded || (outcome.Status == domain.StatusFailed && run.Attempt >= p.MaxAttempts) {
		s.markDone(p.ID, slot)
	}
	s.obs.RunFinished(p.ID, string(outcome.Status), time.Since(started))
	log.Info("run finished", "status", outcome.Status, "attempt", run.Attempt, "batches", res.Batches,
		"records_in", res.RecordsIn, "records_out", res.RecordsOut, "duration", time.Since(started), "err", execErr)
	return result, execErr
}

// Shutdown stops new claims, lets in-flight runs drain (finish their current
// batches and checkpoint), and hard-cancels whatever is still running after
// DrainTimeout. Safe to call multiple times.
func (s *Scheduler) Shutdown() error {
	s.draining.Store(true)
	s.drainOnce.Do(func() { close(s.drain) })
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
		s.log.Info("scheduler drained cleanly")
		return nil
	case <-time.After(s.cfg.DrainTimeout):
	}
	s.log.Warn("drain timeout reached; cancelling in-flight runs", "timeout", s.cfg.DrainTimeout)
	s.hardStop(domain.ErrShutdown)
	select {
	case <-done:
		return nil
	case <-time.After(10 * time.Second):
		return errors.New("scheduler: runs did not stop after cancellation")
	}
}
