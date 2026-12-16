package engine_test

import (
	"context"
	"errors"
	"math/rand/v2"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiidea/eztl/internal/adapters/store/sqlstore"
	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/engine"
	"github.com/xiidea/eztl/internal/platform/retry"
	"github.com/xiidea/eztl/internal/ports"
	"github.com/xiidea/eztl/internal/schedule"
	"github.com/xiidea/eztl/internal/testutil"
)

var bg = context.Background()

type fence struct {
	token int64
	held  atomic.Bool
}

func newFence(token int64) *fence { f := &fence{token: token}; f.held.Store(true); return f }
func (f *fence) Held() bool       { return f.held.Load() }
func (f *fence) Token() int64     { return f.token }

func fastRetry() retry.Policy {
	return retry.Policy{MaxAttempts: 5, InitialBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond, Multiplier: 2}
}

func pipeline(id string, src ports.Source, dst ports.Destination, tr ports.Transformer, c engine.Concurrency) *engine.Pipeline {
	sched, _ := schedule.Parse("", time.Second, "")
	return &engine.Pipeline{
		ID: id, Schedule: sched, Source: src, Transformer: tr, Destination: dst, Concurrency: c,
		Retry: fastRetry(), MaxAttempts: 3, RunTimeout: time.Minute, MisfireGrace: time.Hour, RunRetryDelay: time.Millisecond,
	}
}

// runFixture acquires a real lease (checkpoints are fenced against it).
func runFixture(t *testing.T, st *sqlstore.Store, pipelineID, key string) (domain.Run, *fence) {
	t.Helper()
	l, ok, err := st.Acquire(bg, domain.LeaseName(pipelineID), "test", time.Minute)
	if err != nil || !ok {
		t.Fatalf("acquire: %v %v", ok, err)
	}
	return domain.Run{Key: key, PipelineID: pipelineID, FencingToken: l.Token}, newFence(l.Token)
}

// slowTransform sleeps a random amount so parallel workers finish out of order.
type slowTransform struct{}

func (slowTransform) Transform(_ context.Context, in []domain.Record) ([]domain.Record, error) {
	time.Sleep(time.Duration(rand.IntN(3)) * time.Millisecond)
	return in, nil
}

func TestExecutorPreservesOrderThroughParallelTransforms(t *testing.T) {
	st := testutil.SQLiteStore(t).Store
	src := &testutil.MemSource{Records: testutil.Records(500), BatchSize: 10}
	dst := testutil.NewMemDest()
	p := pipeline("ordered", src, dst, slowTransform{}, engine.Concurrency{Buffer: 4, TransformWorkers: 8, LoadWorkers: 1})
	run, f := runFixture(t, st, p.ID, "ordered@1")

	x := &engine.Executor{Checkpoints: st, Log: testutil.Logger()}
	res, err := x.Execute(bg, nil, p, run, f)
	if err != nil || !res.Completed || res.Batches != 50 || res.RecordsIn != 500 || res.RecordsOut != 500 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	for i, w := range dst.Writes() {
		if w.Seq != int64(i) {
			t.Fatalf("write %d has seq %d: order not preserved", i, w.Seq)
		}
		if w.RunKey != "ordered@1" || w.FencingToken != f.token {
			t.Fatalf("write metadata: %+v", w)
		}
	}
	cp, _, _ := st.LoadCheckpoint(bg, p.ID)
	if cp.Cursor != "500" || cp.RunKey != "ordered@1" {
		t.Fatalf("checkpoint %+v", cp)
	}
}

// A slow destination must throttle extraction: the number of batches pulled
// but not yet written is bounded by the channel capacities + workers.
func TestExecutorBackpressureBoundsInflight(t *testing.T) {
	st := testutil.SQLiteStore(t).Store
	src := &testutil.MemSource{Records: testutil.Records(400), BatchSize: 5}
	dst := testutil.NewMemDest()
	dst.Delay = func(int64) time.Duration { return 3 * time.Millisecond }
	c := engine.Concurrency{Buffer: 2, TransformWorkers: 2, LoadWorkers: 2}
	p := pipeline("bp", src, dst, nil, c)
	run, f := runFixture(t, st, p.ID, "bp@1")

	bound := int64((c.Buffer + c.TransformWorkers) + 2*c.LoadWorkers + 2)
	var maxAhead atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			ahead := src.Pulled() - int64(len(dst.Writes()))
			if ahead > maxAhead.Load() {
				maxAhead.Store(ahead)
			}
			time.Sleep(200 * time.Microsecond)
		}
	}()
	x := &engine.Executor{Checkpoints: st, Log: testutil.Logger()}
	res, err := x.Execute(bg, nil, p, run, f)
	close(stop)
	wg.Wait()
	if err != nil || !res.Completed || dst.Len() != 400 {
		t.Fatalf("res=%+v err=%v rows=%d", res, err, dst.Len())
	}
	if m := maxAhead.Load(); m > bound {
		t.Fatalf("extraction ran %d batches ahead of loading; bound is %d", m, bound)
	}
	if dst.MaxInflight() > c.LoadWorkers {
		t.Fatalf("destination concurrency %d exceeded load_workers %d", dst.MaxInflight(), c.LoadWorkers)
	}
}

// recordingStore asserts that every saved checkpoint only covers data that
// is already in the destination (no checkpoint ahead of loaded data).
type recordingStore struct {
	ports.CheckpointStore
	dst   *testutil.MemDest
	t     *testing.T
	mu    sync.Mutex
	saved []int
}

func (r *recordingStore) SaveCheckpoint(ctx context.Context, cp domain.Checkpoint) error {
	n, _ := strconv.Atoi(string(cp.Cursor))
	for id := range n {
		if !r.dst.Has(int64(id)) {
			r.t.Errorf("checkpoint %d saved before record %d was loaded", n, id)
			break
		}
	}
	r.mu.Lock()
	if len(r.saved) > 0 && n <= r.saved[len(r.saved)-1] {
		r.t.Errorf("checkpoint went backwards: %d after %d", n, r.saved[len(r.saved)-1])
	}
	r.saved = append(r.saved, n)
	r.mu.Unlock()
	return r.CheckpointStore.SaveCheckpoint(ctx, cp)
}

func TestExecutorCheckpointIsContiguousWatermarkWithParallelLoads(t *testing.T) {
	st := testutil.SQLiteStore(t).Store
	src := &testutil.MemSource{Records: testutil.Records(300), BatchSize: 10}
	dst := testutil.NewMemDest()
	dst.Delay = func(seq int64) time.Duration { return time.Duration(rand.IntN(4)) * time.Millisecond }
	p := pipeline("wm", src, dst, nil, engine.Concurrency{Buffer: 4, TransformWorkers: 2, LoadWorkers: 4})
	run, f := runFixture(t, st, p.ID, "wm@1")
	rec := &recordingStore{CheckpointStore: st, dst: dst, t: t}
	x := &engine.Executor{Checkpoints: rec, Log: testutil.Logger()}
	if res, err := x.Execute(bg, nil, p, run, f); err != nil || !res.Completed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if last := rec.saved[len(rec.saved)-1]; last != 300 {
		t.Fatalf("final checkpoint %d", last)
	}
}

func TestExecutorResumesFromCheckpointAfterFailure(t *testing.T) {
	st := testutil.SQLiteStore(t).Store
	src := &testutil.MemSource{Records: testutil.Records(100), BatchSize: 10}
	dst := testutil.NewMemDest()
	var failing atomic.Bool
	failing.Store(true)
	dst.FailWith = func(wb domain.WriteBatch, _ int) error {
		if failing.Load() && wb.Seq == 5 {
			return domain.Permanent(errors.New("constraint violation"))
		}
		return nil
	}
	p := pipeline("resume", src, dst, nil, engine.Concurrency{Buffer: 2, TransformWorkers: 1, LoadWorkers: 1})
	x := &engine.Executor{Checkpoints: st, Log: testutil.Logger()}

	run1, f1 := runFixture(t, st, p.ID, "resume@1")
	if _, err := x.Execute(bg, nil, p, run1, f1); err == nil {
		t.Fatal("expected failure")
	}
	cp, _, _ := st.LoadCheckpoint(bg, p.ID)
	if cp.Cursor != "50" {
		t.Fatalf("checkpoint after failure: %q", cp.Cursor)
	}
	_ = st.Release(bg, domain.Lease{Name: domain.LeaseName(p.ID), Holder: "test", Token: f1.token})

	failing.Store(false)
	run2, f2 := runFixture(t, st, p.ID, "resume@2")
	res, err := x.Execute(bg, nil, p, run2, f2)
	if err != nil || !res.Completed || res.RecordsIn != 50 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if opens := src.Opens(); opens[1] != "50" {
		t.Fatalf("second run started at %q", opens[1])
	}
	if dst.Len() != 100 {
		t.Fatalf("rows=%d", dst.Len())
	}
}

func TestExecutorRunScopedCursorStartsFreshForNewRun(t *testing.T) {
	st := testutil.SQLiteStore(t).Store
	src := &testutil.MemSource{Records: testutil.Records(20), BatchSize: 10, Scope: domain.ScopeRun}
	p := pipeline("scoped", src, testutil.NewMemDest(), nil, engine.Concurrency{Buffer: 1, TransformWorkers: 1, LoadWorkers: 1})
	x := &engine.Executor{Checkpoints: st, Log: testutil.Logger()}
	run1, f1 := runFixture(t, st, p.ID, "scoped@1")
	if _, err := x.Execute(bg, nil, p, run1, f1); err != nil {
		t.Fatal(err)
	}
	_ = st.Release(bg, domain.Lease{Name: domain.LeaseName(p.ID), Holder: "test", Token: f1.token})
	run2, f2 := runFixture(t, st, p.ID, "scoped@2")
	if _, err := x.Execute(bg, nil, p, run2, f2); err != nil {
		t.Fatal(err)
	}
	if opens := src.Opens(); opens[1] != "" {
		t.Fatalf("run-scoped cursor leaked into next run: %q", opens[1])
	}
}

func TestExecutorRetriesTransientWrites(t *testing.T) {
	st := testutil.SQLiteStore(t).Store
	src := &testutil.MemSource{Records: testutil.Records(30), BatchSize: 10}
	dst := testutil.NewMemDest()
	dst.FailWith = func(_ domain.WriteBatch, call int) error {
		if call <= 2 {
			return domain.Retryable(errors.New("deadlock detected"), 0)
		}
		return nil
	}
	p := pipeline("transient", src, dst, nil, engine.Concurrency{Buffer: 1, TransformWorkers: 1, LoadWorkers: 1})
	run, f := runFixture(t, st, p.ID, "transient@1")
	x := &engine.Executor{Checkpoints: st, Log: testutil.Logger()}
	if res, err := x.Execute(bg, nil, p, run, f); err != nil || !res.Completed || dst.Len() != 30 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestExecutorDrainStopsBetweenBatches(t *testing.T) {
	st := testutil.SQLiteStore(t).Store
	src := &testutil.MemSource{Records: testutil.Records(1000), BatchSize: 10, Delay: 2 * time.Millisecond}
	dst := testutil.NewMemDest()
	p := pipeline("drain", src, dst, nil, engine.Concurrency{Buffer: 2, TransformWorkers: 1, LoadWorkers: 1})
	run, f := runFixture(t, st, p.ID, "drain@1")
	drain := make(chan struct{})
	time.AfterFunc(40*time.Millisecond, func() { close(drain) })
	x := &engine.Executor{Checkpoints: st, Log: testutil.Logger()}
	res, err := x.Execute(bg, drain, p, run, f)
	if err != nil || res.Completed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	cp, _, _ := st.LoadCheckpoint(bg, p.ID)
	n, _ := strconv.Atoi(string(cp.Cursor))
	if n == 0 || n >= 1000 || n != dst.Len() || int64(n) != res.RecordsIn {
		t.Fatalf("checkpoint %d, rows %d, res %+v", n, dst.Len(), res)
	}
}

func TestExecutorStopsWritingWhenLeaseLost(t *testing.T) {
	st := testutil.SQLiteStore(t).Store
	src := &testutil.MemSource{Records: testutil.Records(200), BatchSize: 10}
	dst := testutil.NewMemDest()
	run, f := runFixture(t, st, "lost", "lost@1")
	dst.FailWith = func(wb domain.WriteBatch, _ int) error {
		if wb.Seq == 3 {
			f.held.Store(false) // lease expires mid-run
		}
		return nil
	}
	p := pipeline("lost", src, dst, nil, engine.Concurrency{Buffer: 1, TransformWorkers: 1, LoadWorkers: 1})
	x := &engine.Executor{Checkpoints: st, Log: testutil.Logger()}
	_, err := x.Execute(bg, nil, p, run, f)
	if !errors.Is(err, domain.ErrLeaseLost) {
		t.Fatalf("want ErrLeaseLost, got %v", err)
	}
	if n := len(dst.Writes()); n != 4 {
		t.Fatalf("wrote %d batches after losing the lease", n-4)
	}
}

type failingTransform struct{}

func (failingTransform) Transform(context.Context, []domain.Record) ([]domain.Record, error) {
	return nil, errors.New("cannot cast")
}

func TestExecutorTransformErrorFailsFast(t *testing.T) {
	st := testutil.SQLiteStore(t).Store
	src := &testutil.MemSource{Records: testutil.Records(100), BatchSize: 10}
	dst := testutil.NewMemDest()
	p := pipeline("tf", src, dst, failingTransform{}, engine.Concurrency{Buffer: 2, TransformWorkers: 3, LoadWorkers: 1})
	run, f := runFixture(t, st, p.ID, "tf@1")
	x := &engine.Executor{Checkpoints: st, Log: testutil.Logger()}
	_, err := x.Execute(bg, nil, p, run, f)
	if ok, _ := domain.Classify(err); err == nil || ok {
		t.Fatalf("want permanent error, got %v", err)
	}
	if dst.Len() != 0 {
		t.Fatal("nothing should be written")
	}
}
