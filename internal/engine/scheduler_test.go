package engine_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/engine"
	"github.com/xiidea/eztl/internal/ports"
	"github.com/xiidea/eztl/internal/schedule"
	"github.com/xiidea/eztl/internal/testutil"
)

func newScheduler(t *testing.T, st ports.StateStore, id string, ttl time.Duration, ps ...*engine.Pipeline) *engine.Scheduler {
	t.Helper()
	s, err := engine.NewScheduler(engine.SchedulerConfig{
		InstanceID: id, TickInterval: 50 * time.Millisecond, MaxConcurrentRuns: 4,
		LeaseTTL: ttl, DrainTimeout: 2 * time.Second,
	}, st, ps, testutil.Logger(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// countingDest records how many times each (run_key, seq) is written.
type countingDest struct {
	mu     sync.Mutex
	writes map[string]int
	delay  time.Duration
}

func (d *countingDest) Write(ctx context.Context, wb domain.WriteBatch) error {
	if d.delay > 0 {
		select {
		case <-time.After(d.delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.writes[fmt.Sprintf("%s#%d", wb.RunKey, wb.Seq)]++
	return nil
}

func (d *countingDest) snapshot() map[string]int {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := map[string]int{}
	for k, v := range d.writes {
		out[k] = v
	}
	return out
}

// N replicas race RunSlot for the same slots; every slot must execute exactly
// once in total. Run with -race.
func TestNoDoubleExecutionUnderContention(t *testing.T) {
	for _, ns := range testutil.Stores(t) {
		t.Run(ns.Name, func(t *testing.T) {
			const replicas, slots = 8, 6
			var opens atomic.Int64
			dst := &countingDest{writes: map[string]int{}}
			scheds := make([]*engine.Scheduler, replicas)
			pipes := make([]*engine.Pipeline, replicas)
			srcs := make([]*testutil.MemSource, replicas)
			for i := range replicas {
				srcs[i] = &testutil.MemSource{Records: testutil.Records(40), BatchSize: 10, Scope: domain.ScopeRun}
				pipes[i] = pipeline("contended", srcs[i], dst, nil, engine.Concurrency{Buffer: 2, TransformWorkers: 1, LoadWorkers: 1})
				scheds[i] = newScheduler(t, ns.Store, fmt.Sprintf("pod-%d", i), 10*time.Second, pipes[i])
			}
			base := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
			outcomes := map[engine.Outcome]int{}
			var mu sync.Mutex
			for s := range slots {
				slot := base.Add(time.Duration(s) * time.Minute)
				// Two waves per slot: concurrent racers, then late arrivals.
				for wave := range 2 {
					var wg sync.WaitGroup
					start := make(chan struct{})
					for i := range replicas {
						wg.Add(1)
						go func() {
							defer wg.Done()
							<-start
							out, err := scheds[i].RunSlot(bg, pipes[i], slot)
							if err != nil {
								t.Errorf("replica %d slot %d: %v", i, s, err)
							}
							mu.Lock()
							outcomes[out]++
							mu.Unlock()
						}()
					}
					close(start)
					wg.Wait()
					_ = wave
				}
			}
			for _, src := range srcs {
				opens.Add(int64(len(src.Opens())))
			}
			if outcomes[engine.OutcomeSucceeded] != slots || opens.Load() != slots {
				t.Fatalf("succeeded=%d opens=%d want %d (outcomes %v)", outcomes[engine.OutcomeSucceeded], opens.Load(), slots, outcomes)
			}
			writes := dst.snapshot()
			if len(writes) != slots*4 {
				t.Fatalf("distinct (run,batch) writes = %d, want %d", len(writes), slots*4)
			}
			for k, n := range writes {
				if n != 1 {
					t.Fatalf("%s written %d times", k, n)
				}
			}
			for s := range slots {
				key := domain.RunKey("contended", base.Add(time.Duration(s)*time.Minute))
				r, found, _ := ns.Store.GetRun(bg, key)
				if !found || r.Status != domain.StatusSucceeded || r.Attempt != 1 || r.RecordsOut != 40 {
					t.Fatalf("run %s: %+v", key, r)
				}
			}
		})
	}
}

// Full tick loops on several replicas against wall-clock interval slots.
func TestTickingReplicasExecuteEachSlotOnce(t *testing.T) {
	ns := testutil.SQLiteStore(t)
	dst := &countingDest{writes: map[string]int{}, delay: 5 * time.Millisecond}
	ctx, cancel := context.WithTimeout(bg, 3500*time.Millisecond)
	defer cancel()
	var wg sync.WaitGroup
	for i := range 3 {
		src := &testutil.MemSource{Records: testutil.Records(30), BatchSize: 10, Scope: domain.ScopeRun}
		p := pipeline("ticking", src, dst, nil, engine.Concurrency{Buffer: 1, TransformWorkers: 1, LoadWorkers: 1})
		s := newScheduler(t, ns.Store, fmt.Sprintf("pod-%d", i), 5*time.Second, p)
		wg.Add(1)
		go func() { defer wg.Done(); _ = s.Run(ctx) }()
	}
	wg.Wait()
	writes := dst.snapshot()
	runs := map[string]bool{}
	for k, n := range writes {
		if n != 1 {
			t.Fatalf("%s written %d times", k, n)
		}
		runs[k[:len(k)-2]] = true
	}
	if len(runs) < 3 {
		t.Fatalf("expected >= 3 distinct slots executed, got %v", runs)
	}
	// Each executed slot has exactly one run record, owned by one replica,
	// claimed on the first attempt (interrupted only if cut by test shutdown).
	var finished int
	_ = ns.DB.QueryRow(`SELECT COUNT(*) FROM etl_runs WHERE status IN ('succeeded','interrupted') AND attempt = 1`).Scan(&finished)
	if finished != len(runs) {
		t.Fatalf("finished runs %d != executed slots %d", finished, len(runs))
	}
}

// A replica that crashes mid-run (stops renewing) is taken over after the
// lease TTL by another replica, which resumes from the checkpoint; the
// zombie can no longer persist anything.
func TestCrashedOwnerIsTakenOverAndFenced(t *testing.T) {
	ns := testutil.SQLiteStore(t)
	st := ns.Store
	slot := time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC)
	key := domain.RunKey("crashy", slot)

	// "pod-dead" claims the run, checkpoints 20 rows, then dies.
	zl, _, _ := st.Acquire(bg, domain.LeaseName("crashy"), "pod-dead", 300*time.Millisecond)
	if _, ok, _ := st.ClaimRun(bg, domain.ClaimRequest{RunKey: key, PipelineID: "crashy", ScheduledAt: slot, Owner: "pod-dead", FencingToken: zl.Token, MaxAttempts: 3}); !ok {
		t.Fatal("zombie claim")
	}
	_ = st.SaveCheckpoint(bg, domain.Checkpoint{PipelineID: "crashy", RunKey: key, Cursor: "20", FencingToken: zl.Token})

	src := &testutil.MemSource{Records: testutil.Records(50), BatchSize: 10}
	dst := testutil.NewMemDest()
	p := pipeline("crashy", src, dst, nil, engine.Concurrency{Buffer: 1, TransformWorkers: 1, LoadWorkers: 1})
	s := newScheduler(t, st, "pod-live", 5*time.Second, p)

	if out, _ := s.RunSlot(bg, p, slot); out != engine.OutcomeSkippedBusy {
		t.Fatalf("live lease must block takeover, got %s", out)
	}
	time.Sleep(400 * time.Millisecond)
	out, err := s.RunSlot(bg, p, slot)
	if err != nil || out != engine.OutcomeSucceeded {
		t.Fatalf("takeover: %s %v", out, err)
	}
	if opens := src.Opens(); len(opens) != 1 || opens[0] != "20" {
		t.Fatalf("did not resume from checkpoint: %v", opens)
	}
	r, _, _ := st.GetRun(bg, key)
	if r.Status != domain.StatusSucceeded || r.Owner != "pod-live" || r.Attempt != 2 || r.FencingToken <= zl.Token {
		t.Fatalf("run after takeover: %+v", r)
	}
	if err := st.SaveCheckpoint(bg, domain.Checkpoint{PipelineID: "crashy", RunKey: key, Cursor: "0", FencingToken: zl.Token}); !errors.Is(err, domain.ErrFenced) {
		t.Fatalf("zombie checkpoint must be fenced, got %v", err)
	}
}

func TestFailedRunRetriesUntilMaxAttempts(t *testing.T) {
	st := testutil.SQLiteStore(t).Store
	dst := testutil.NewMemDest()
	dst.FailWith = func(domain.WriteBatch, int) error { return domain.Permanent(errors.New("bad row")) }
	src := &testutil.MemSource{Records: testutil.Records(10), BatchSize: 10}
	p := pipeline("flaky", src, dst, nil, engine.Concurrency{Buffer: 1, TransformWorkers: 1, LoadWorkers: 1})
	s := newScheduler(t, st, "pod", 5*time.Second, p)
	slot := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	for i := 1; i <= 3; i++ {
		time.Sleep(5 * time.Millisecond) // > run_retry_delay
		if out, _ := s.RunSlot(bg, p, slot); out != engine.OutcomeFailed {
			t.Fatalf("attempt %d: %s", i, out)
		}
	}
	time.Sleep(10 * time.Millisecond)
	if out, _ := s.RunSlot(bg, p, slot); out != engine.OutcomeSkippedDone {
		t.Fatalf("after max attempts: %s", out)
	}
	r, _, _ := st.GetRun(bg, domain.RunKey("flaky", slot))
	if r.Status != domain.StatusFailed || r.Attempt != 3 || r.LastError == "" {
		t.Fatalf("run: %+v", r)
	}
}

func TestSucceededSlotIsNeverRerun(t *testing.T) {
	st := testutil.SQLiteStore(t).Store
	src := &testutil.MemSource{Records: testutil.Records(5), BatchSize: 10}
	p := pipeline("once", src, testutil.NewMemDest(), nil, engine.Concurrency{Buffer: 1, TransformWorkers: 1, LoadWorkers: 1})
	slot := time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)
	a := newScheduler(t, st, "pod-a", 5*time.Second, p)
	b := newScheduler(t, st, "pod-b", 5*time.Second, p) // e.g. a new pod after scale-up
	if out, _ := a.RunSlot(bg, p, slot); out != engine.OutcomeSucceeded {
		t.Fatal(out)
	}
	if out, _ := b.RunSlot(bg, p, slot); out != engine.OutcomeSkippedDone {
		t.Fatal(out)
	}
	if len(src.Opens()) != 1 {
		t.Fatal("source opened twice")
	}
}

// SIGTERM path: drain interrupts the run, persists a checkpoint, releases the
// lease, and another replica resumes the same slot without burning an attempt.
func TestGracefulShutdownInterruptsAndAnotherReplicaResumes(t *testing.T) {
	st := testutil.SQLiteStore(t).Store
	slot := time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC)
	dstA := testutil.NewMemDest()
	dstA.Delay = func(int64) time.Duration { return 10 * time.Millisecond }
	srcA := &testutil.MemSource{Records: testutil.Records(1000), BatchSize: 10}
	pA := pipeline("drainme", srcA, dstA, nil, engine.Concurrency{Buffer: 2, TransformWorkers: 1, LoadWorkers: 1})
	a := newScheduler(t, st, "pod-a", 5*time.Second, pA)

	done := make(chan engine.Outcome)
	go func() { out, _ := a.RunSlot(bg, pA, slot); done <- out }()
	time.Sleep(80 * time.Millisecond)
	if err := a.Shutdown(); err != nil {
		t.Fatal(err)
	}
	if out := <-done; out != engine.OutcomeInterrupted {
		t.Fatalf("outcome %s", out)
	}
	r, _, _ := st.GetRun(bg, domain.RunKey("drainme", slot))
	cp, _, _ := st.LoadCheckpoint(bg, "drainme")
	if r.Status != domain.StatusInterrupted || cp.Cursor == "" || cp.Cursor == "1000" {
		t.Fatalf("run %+v checkpoint %+v", r, cp)
	}

	srcB := &testutil.MemSource{Records: testutil.Records(1000), BatchSize: 50}
	pB := pipeline("drainme", srcB, testutil.NewMemDest(), nil, engine.Concurrency{Buffer: 2, TransformWorkers: 1, LoadWorkers: 1})
	b := newScheduler(t, st, "pod-b", 5*time.Second, pB)
	if out, err := b.RunSlot(bg, pB, slot); out != engine.OutcomeSucceeded {
		t.Fatalf("resume: %s %v", out, err)
	}
	if srcB.Opens()[0] != cp.Cursor {
		t.Fatalf("pod-b started at %q, checkpoint was %q", srcB.Opens()[0], cp.Cursor)
	}
	r, _, _ = st.GetRun(bg, domain.RunKey("drainme", slot))
	if r.Status != domain.StatusSucceeded || r.Attempt != 1 {
		t.Fatalf("interrupted run must not consume an attempt: %+v", r)
	}
	if r.RecordsIn != 1000 {
		t.Fatalf("records across interrupted+resumed attempts = %d, want exactly 1000", r.RecordsIn)
	}
}

func TestSchedulerRejectsBadConfig(t *testing.T) {
	st := testutil.SQLiteStore(t).Store
	sched, _ := schedule.Parse("", time.Second, "")
	good := pipeline("a", &testutil.MemSource{}, testutil.NewMemDest(), nil, engine.Concurrency{Buffer: 1, TransformWorkers: 1, LoadWorkers: 1})
	dup := *good
	bad := &engine.Pipeline{ID: "b", Schedule: sched}
	cfg := engine.SchedulerConfig{InstanceID: "x", TickInterval: time.Second, MaxConcurrentRuns: 1, LeaseTTL: time.Second, DrainTimeout: time.Second}
	if _, err := engine.NewScheduler(cfg, st, []*engine.Pipeline{good, &dup}, testutil.Logger(), nil); err == nil {
		t.Fatal("duplicate ids must be rejected")
	}
	if _, err := engine.NewScheduler(cfg, st, []*engine.Pipeline{bad}, testutil.Logger(), nil); err == nil {
		t.Fatal("invalid pipeline must be rejected")
	}
	cfg.InstanceID = ""
	if _, err := engine.NewScheduler(cfg, st, nil, testutil.Logger(), nil); err == nil {
		t.Fatal("missing instance id must be rejected")
	}
}
