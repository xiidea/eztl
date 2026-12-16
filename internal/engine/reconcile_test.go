package engine_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/engine"
	"github.com/xiidea/eztl/internal/testutil"
)

func conc() engine.Concurrency {
	return engine.Concurrency{Buffer: 1, TransformWorkers: 1, LoadWorkers: 1}
}

func TestReconcileAddUpdateRemove(t *testing.T) {
	st := testutil.SQLiteStore(t).Store
	a := pipeline("a", &testutil.MemSource{}, testutil.NewMemDest(), nil, conc())
	a.Version = "v1"
	s := newScheduler(t, st, "pod", 5*time.Second, a)

	a2 := pipeline("a", &testutil.MemSource{}, testutil.NewMemDest(), nil, conc())
	a2.Version = "v1" // same definition rebuilt: keep the running instance
	b := pipeline("b", &testutil.MemSource{}, testutil.NewMemDest(), nil, conc())
	res, err := s.Reconcile([]*engine.Pipeline{a2, b})
	if err != nil || fmt.Sprint(res.Added, res.Unchanged, res.Updated, res.Removed) != "[b] [a] [] []" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if got := s.Pipelines(); got[0] != a {
		t.Fatal("unchanged version must keep the existing instance")
	}

	a3 := pipeline("a", &testutil.MemSource{}, testutil.NewMemDest(), nil, conc())
	a3.Version = "v2"
	res, _ = s.Reconcile([]*engine.Pipeline{a3})
	if fmt.Sprint(res.Updated, res.Removed) != "[a] [b]" || s.Pipelines()[0] != a3 {
		t.Fatalf("res=%+v", res)
	}

	dup := pipeline("a", &testutil.MemSource{}, testutil.NewMemDest(), nil, conc())
	if _, err := s.Reconcile([]*engine.Pipeline{a3, dup}); err == nil {
		t.Fatal("duplicate ids must be rejected")
	}
	if len(s.Pipelines()) != 1 || s.Pipelines()[0] != a3 {
		t.Fatal("a rejected reconcile must leave the current set untouched")
	}
}

// Changing a pipeline while it runs drains the old run (interrupted, with a
// checkpoint); the new definition then resumes the same slot from that
// checkpoint. No row is loaded twice and the slot succeeds exactly once.
func TestReconcileDrainsChangedPipelineAndResumes(t *testing.T) {
	st := testutil.SQLiteStore(t).Store
	slot := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
	dstOld := testutil.NewMemDest()
	dstOld.Delay = func(int64) time.Duration { return 10 * time.Millisecond }
	old := pipeline("hot", &testutil.MemSource{Records: testutil.Records(500), BatchSize: 10}, dstOld, nil, conc())
	old.Version = "v1"
	s := newScheduler(t, st, "pod", 5*time.Second, old)

	done := make(chan engine.Outcome)
	go func() { out, _ := s.RunSlot(bg, old, slot); done <- out }()
	time.Sleep(60 * time.Millisecond)

	dstNew := testutil.NewMemDest()
	srcNew := &testutil.MemSource{Records: testutil.Records(500), BatchSize: 50}
	next := pipeline("hot", srcNew, dstNew, nil, conc())
	next.Version = "v2"
	if _, err := s.Reconcile([]*engine.Pipeline{next}); err != nil {
		t.Fatal(err)
	}
	if out := <-done; out != engine.OutcomeInterrupted {
		t.Fatalf("old run: %s", out)
	}
	if s.IsRunning(old) {
		t.Fatal("old instance still reported running")
	}
	cp, _, _ := st.LoadCheckpoint(bg, "hot")
	if out, err := s.RunSlot(bg, next, slot); out != engine.OutcomeSucceeded {
		t.Fatalf("new run: %s %v", out, err)
	}
	if srcNew.Opens()[0] != cp.Cursor || dstOld.Len()+dstNew.Len() != 500 {
		t.Fatalf("resume at %q (checkpoint %q), rows old=%d new=%d", srcNew.Opens()[0], cp.Cursor, dstOld.Len(), dstNew.Len())
	}
	r, _, _ := st.GetRun(bg, domain.RunKey("hot", slot))
	if r.Status != domain.StatusSucceeded || r.Attempt != 1 || r.RecordsIn != 500 {
		t.Fatalf("run %+v", r)
	}
}

// Many workers race to serve the same manual request: exactly one run happens.
func TestManualRunRequestsExecuteOnce(t *testing.T) {
	for _, ns := range testutil.Stores(t) {
		t.Run(ns.Name, func(t *testing.T) {
			st := ns.Store
			dst := &countingDest{writes: map[string]int{}}
			var scheds []*engine.Scheduler
			for i := range 4 {
				p := pipeline("manual", &testutil.MemSource{Records: testutil.Records(20), BatchSize: 10, Scope: domain.ScopeRun}, dst, nil, conc())
				p.Schedule = neverSchedule{}
				sch, err := engine.NewScheduler(engine.SchedulerConfig{
					InstanceID: fmt.Sprintf("pod-%d", i), TickInterval: 30 * time.Millisecond, MaxConcurrentRuns: 2,
					LeaseTTL: 5 * time.Second, DrainTimeout: 2 * time.Second, Requests: st,
				}, st, []*engine.Pipeline{p}, testutil.Logger(), nil)
				if err != nil {
					t.Fatal(err)
				}
				scheds = append(scheds, sch)
			}
			id, err := st.CreateRunRequest(bg, "manual", "alice", time.Now())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := contextWithTimeout(2 * time.Second)
			defer cancel()
			var wg sync.WaitGroup
			for _, sch := range scheds {
				wg.Add(1)
				go func() { defer wg.Done(); _ = sch.Run(ctx) }()
			}
			deadline := time.Now().Add(2 * time.Second)
			var req struct{ status, runKey string }
			for time.Now().Before(deadline) {
				v, _, _ := st.GetRunRequest(bg, id)
				if req.status, req.runKey = v.Status, v.RunKey; v.Status == domain.RunRequestDone {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
			cancel()
			wg.Wait()
			if req.status != domain.RunRequestDone || req.runKey == "" {
				t.Fatalf("request not served: %+v", req)
			}
			writes := dst.snapshot()
			if len(writes) != 2 {
				t.Fatalf("writes %v", writes)
			}
			for k, n := range writes {
				if n != 1 {
					t.Fatalf("%s written %d times", k, n)
				}
			}
			r, _, _ := st.GetRun(bg, req.runKey)
			if r.Status != domain.StatusSucceeded {
				t.Fatalf("run %+v", r)
			}
		})
	}
}

// neverSchedule has no due slots, so only manual requests trigger runs.
type neverSchedule struct{}

func (neverSchedule) Slot(time.Time, time.Duration) (time.Time, bool) { return time.Time{}, false }
func (neverSchedule) Next(now time.Time) time.Time                    { return now.Add(time.Hour) }
func (neverSchedule) String() string                                  { return "never" }

func contextWithTimeout(d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), d)
}
