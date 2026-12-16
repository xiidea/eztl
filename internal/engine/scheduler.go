package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sort"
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
	// Requests, when set, lets operators trigger runs outside the schedule.
	Requests ports.RunRequestStore
	// RequestTTL expires manual requests no worker could serve (default 1h).
	RequestTTL time.Duration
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

// entry is one live pipeline definition. Its drain channel lets Reconcile
// stop that pipeline's in-flight run (between batches, checkpointed) without
// touching any other pipeline.
type entry struct {
	p     *Pipeline
	drain chan struct{}
	once  sync.Once
}

func newEntry(p *Pipeline) *entry { return &entry{p: p, drain: make(chan struct{})} }
func (e *entry) stop()            { e.once.Do(func() { close(e.drain) }) }

// ReconcileResult summarises a Reconcile call.
type ReconcileResult struct {
	Added, Updated, Removed, Unchanged []string
}

// Scheduler evaluates due slots and executes them under the lease + claim
// protocol. Any number of replicas may run concurrently, and the set of
// pipelines can change at runtime via Reconcile.
type Scheduler struct {
	cfg   SchedulerConfig
	store ports.StateStore
	exec  *Executor
	log   *slog.Logger
	obs   Observer

	sem chan struct{}

	mu      sync.Mutex
	entries map[string]*entry
	order   []string             // sorted ids, for deterministic ticks
	active  map[string]bool      // pipeline id -> a run is in flight on this replica
	running map[*Pipeline]int    // definition instance -> in-flight runs (pool GC)
	done    map[string]time.Time // latest terminal slot per pipeline (local cache)

	wg        sync.WaitGroup
	drain     chan struct{} // global: closed on shutdown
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
	if cfg.RequestTTL <= 0 {
		cfg.RequestTTL = time.Hour
	}
	if obs == nil {
		obs = NopObserver{}
	}
	base, hardStop := context.WithCancelCause(context.Background())
	s := &Scheduler{
		cfg: cfg, store: store, log: log, obs: obs,
		sem:     make(chan struct{}, cfg.MaxConcurrentRuns),
		entries: map[string]*entry{}, active: map[string]bool{},
		running: map[*Pipeline]int{}, done: map[string]time.Time{},
		drain:   make(chan struct{}),
		runBase: base, hardStop: hardStop,
	}
	s.exec = &Executor{Checkpoints: store, Log: log, OnBatch: obs.BatchCommitted}
	s.lastTick.Store(time.Now().UnixNano())
	if _, err := s.Reconcile(pipelines); err != nil {
		return nil, err
	}
	return s, nil
}

// Reconcile replaces the set of pipelines this replica schedules.
//
//   - new ids are scheduled from the next tick;
//   - removed ids have their in-flight run drained (-> interrupted) and are dropped;
//   - ids whose Version changed have the old run drained; the new definition takes
//     over once it has stopped and resumes from the checkpoint;
//   - unchanged ids keep their existing instance (and its connection pools).
//
// Validation is all-or-nothing: an invalid set leaves the current one in place.
func (s *Scheduler) Reconcile(pipelines []*Pipeline) (ReconcileResult, error) {
	var res ReconcileResult
	next := make(map[string]*Pipeline, len(pipelines))
	for _, p := range pipelines {
		if err := p.Validate(); err != nil {
			return res, err
		}
		if _, dup := next[p.ID]; dup {
			return res, fmt.Errorf("scheduler: duplicate pipeline id %q", p.ID)
		}
		next[p.ID] = p
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, e := range s.entries {
		if _, keep := next[id]; !keep {
			e.stop()
			delete(s.entries, id)
			res.Removed = append(res.Removed, id)
		}
	}
	for id, p := range next {
		old, exists := s.entries[id]
		switch {
		case exists && old.p == p:
			res.Unchanged = append(res.Unchanged, id)
			continue
		case exists && p.Version != "" && old.p.Version == p.Version:
			res.Unchanged = append(res.Unchanged, id)
			continue
		case exists:
			old.stop()
			res.Updated = append(res.Updated, id)
		default:
			res.Added = append(res.Added, id)
		}
		e := newEntry(p)
		if s.draining.Load() {
			e.stop()
		}
		s.entries[id] = e
	}
	s.order = s.order[:0]
	for id := range s.entries {
		s.order = append(s.order, id)
	}
	sort.Strings(s.order)
	for _, l := range [][]string{res.Added, res.Updated, res.Removed, res.Unchanged} {
		sort.Strings(l)
	}
	return res, nil
}

// Pipelines returns the currently scheduled definitions, sorted by id.
func (s *Scheduler) Pipelines() []*Pipeline {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Pipeline, 0, len(s.order))
	for _, id := range s.order {
		out = append(out, s.entries[id].p)
	}
	return out
}

// IsRunning reports whether this exact definition instance has a run in
// flight (used to know when a replaced instance's resources can be freed).
func (s *Scheduler) IsRunning(p *Pipeline) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running[p] > 0
}

// LastTick is the time of the last scheduling pass (liveness).
func (s *Scheduler) LastTick() time.Time { return time.Unix(0, s.lastTick.Load()) }

// Draining reports whether shutdown has begun (readiness).
func (s *Scheduler) Draining() bool { return s.draining.Load() }

// ActiveRuns returns the number of runs executing on this replica.
func (s *Scheduler) ActiveRuns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, c := range s.running {
		n += c
	}
	return n
}

// Run ticks until ctx is cancelled, then drains in-flight runs.
func (s *Scheduler) Run(ctx context.Context) error {
	s.log.Info("scheduler started", "instance", s.cfg.InstanceID, "pipelines", len(s.Pipelines()),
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
		e    *entry
		slot time.Time
	}
	var todo []due
	s.mu.Lock()
	for _, id := range s.order {
		e := s.entries[id]
		if slot, ok := e.p.Schedule.Slot(now, 0); ok {
			todo = append(todo, due{e, slot})
		}
	}
	// Register all runs before Shutdown can possibly Wait on them.
	s.wg.Add(len(todo))
	s.mu.Unlock()
	stopWatch := context.AfterFunc(ctx, func() { _ = s.Shutdown() })
	defer stopWatch()
	var mu sync.Mutex
	var errs []error
	var wg sync.WaitGroup
	for _, d := range todo {
		e, slot := d.e, d.slot
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer s.wg.Done()
			s.sem <- struct{}{}
			defer func() { <-s.sem }()
			out, err := s.runSlot(ctx, e, slot, false)
			s.log.Info("run-once result", "pipeline", e.p.ID, "slot", slot, "outcome", out)
			if err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("%s: %w", e.p.ID, err))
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
	s.mu.Lock()
	entries := make([]*entry, 0, len(s.order))
	for _, id := range s.order {
		entries = append(entries, s.entries[id])
	}
	s.mu.Unlock()

	if s.cfg.Requests != nil {
		s.serveRunRequests(ctx, now)
	}
	for _, e := range entries {
		slot, ok := e.p.Schedule.Slot(now, e.p.MisfireGrace)
		if !ok {
			continue
		}
		s.mu.Lock()
		skip := s.active[e.p.ID] || !slot.After(s.done[e.p.ID])
		s.mu.Unlock()
		if skip {
			continue
		}
		if !s.start(e) {
			return // at capacity; remaining pipelines are evaluated next tick
		}
		go func() {
			defer s.finish(e)
			out, err := s.runSlot(ctx, e, slot, false)
			if err != nil && !errors.Is(err, context.Canceled) {
				s.log.Error("run did not succeed", "pipeline", e.p.ID, "slot", slot, "outcome", out, "err", err)
			}
		}()
	}
}

// start reserves a concurrency slot and marks the pipeline active; false when
// at capacity or already active.
func (s *Scheduler) start(e *entry) bool {
	select {
	case s.sem <- struct{}{}:
	default:
		return false
	}
	s.mu.Lock()
	if s.active[e.p.ID] {
		s.mu.Unlock()
		<-s.sem
		return false
	}
	s.active[e.p.ID] = true
	s.wg.Add(1)
	s.mu.Unlock()
	return true
}

func (s *Scheduler) finish(e *entry) {
	<-s.sem
	s.mu.Lock()
	delete(s.active, e.p.ID)
	s.mu.Unlock()
	s.wg.Done()
}

// serveRunRequests claims pending manual requests for pipelines this replica
// schedules and runs them. The pipeline lease still decides who executes:
// a request whose lease is busy goes back to pending for the next tick.
func (s *Scheduler) serveRunRequests(ctx context.Context, now time.Time) {
	reqs, err := s.cfg.Requests.PendingRunRequests(ctx, 20)
	if err != nil {
		s.log.Warn("listing run requests failed", "err", err)
		return
	}
	for _, r := range reqs {
		if now.Sub(r.RequestedAt) > s.cfg.RequestTTL {
			_ = s.cfg.Requests.FinishRunRequest(ctx, r.ID, domain.RunRequestExpired, "", "no worker served the request in time")
			continue
		}
		s.mu.Lock()
		e := s.entries[r.PipelineID]
		busy := e == nil || s.active[r.PipelineID]
		s.mu.Unlock()
		if busy {
			continue // unknown here (disabled/other config) or running: leave pending
		}
		ok, err := s.cfg.Requests.ClaimRunRequest(ctx, r.ID, s.cfg.InstanceID)
		if err != nil || !ok {
			continue
		}
		if !s.start(e) {
			_ = s.cfg.Requests.ReleaseRunRequest(ctx, r.ID)
			return
		}
		go func() {
			defer s.finish(e)
			slot := r.RequestedAt.UTC().Truncate(time.Second)
			out, err := s.runSlot(ctx, e, slot, true)
			fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			switch out {
			case OutcomeSkippedBusy, OutcomeNotClaimable, "":
				_ = s.cfg.Requests.ReleaseRunRequest(fctx, r.ID)
				return
			}
			msg := string(out)
			if err != nil {
				msg += ": " + err.Error()
			}
			_ = s.cfg.Requests.FinishRunRequest(fctx, r.ID, domain.RunRequestDone, domain.RunKey(e.p.ID, slot), msg)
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

// RunSlot executes one (pipeline, slot). If p is a registered definition its
// own drain channel is used; otherwise only global shutdown drains it.
func (s *Scheduler) RunSlot(ctx context.Context, p *Pipeline, slot time.Time) (Outcome, error) {
	s.mu.Lock()
	e := s.entries[p.ID]
	s.mu.Unlock()
	if e == nil || e.p != p {
		e = &entry{p: p, drain: s.drain}
		e.once.Do(func() {}) // never closed by Reconcile; global drain still applies
	}
	return s.runSlot(ctx, e, slot, false)
}

// runSlot executes one (pipeline, slot) under the anti-double-execution
// protocol:
//
//  1. cheap read: skip if the run is already terminal;
//  2. acquire the pipeline lease (atomic, DB-clock TTL, new fencing token);
//  3. claim the deterministic run_key (conditional upsert, never re-opens a
//     succeeded run, requires a higher fencing token than the last owner);
//  4. execute with heartbeat renewal; every checkpoint is fenced;
//  5. finalise the run (fenced) and release the lease.
//
// Manual runs (operator requests) never advance the local "done" cache, so a
// scheduled slot is never skipped because of one.
func (s *Scheduler) runSlot(ctx context.Context, e *entry, slot time.Time, manual bool) (Outcome, error) {
	p := e.p
	markDone := func(id string, slot time.Time) {
		if !manual {
			s.markDone(id, slot)
		}
	}
	key := domain.RunKey(p.ID, slot)
	log := s.log.With("pipeline", p.ID, "run_key", key)

	if r, found, err := s.store.GetRun(ctx, key); err != nil {
		return "", fmt.Errorf("get run: %w", err)
	} else if found && r.Terminal(p.MaxAttempts) {
		markDone(p.ID, slot)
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
			markDone(p.ID, slot)
			return OutcomeSkippedDone, nil
		}
		return OutcomeNotClaimable, nil
	}

	runCtx, cancelRun := context.WithCancelCause(s.runBase)
	defer cancelRun(nil)
	runCtx, cancelTimeout := context.WithTimeoutCause(runCtx, p.RunTimeout, domain.ErrRunTimeout)
	defer cancelTimeout()
	guard := startLeaseGuard(s.store, lease, s.cfg.LeaseTTL, requestedAt, cancelRun, log)

	s.mu.Lock()
	s.running[p]++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.running[p]--; s.running[p] <= 0 {
			delete(s.running, p)
		}
		s.mu.Unlock()
	}()

	log.Info("run started", "attempt", run.Attempt, "token", lease.Token, "manual", manual)
	s.obs.RunStarted(p.ID)
	started := time.Now()
	res, execErr := s.exec.Execute(runCtx, e.drain, p, run, guard)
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
		markDone(p.ID, slot)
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
	s.mu.Lock()
	for _, e := range s.entries {
		e.stop()
	}
	s.mu.Unlock()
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
