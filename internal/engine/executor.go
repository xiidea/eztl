package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/platform/retry"
	"github.com/xiidea/eztl/internal/ports"
)

// Fence lets the executor check, before every destination write, that this
// replica still holds the pipeline lease.
type Fence interface {
	Held() bool
	Token() int64
}

// ExecResult summarises one execution.
type ExecResult struct {
	Completed  bool // source exhausted and every batch loaded + checkpointed
	Batches    int64
	RecordsIn  int64
	RecordsOut int64
}

// Executor runs a single pipeline run with bounded, backpressured stages:
//
//	extract ──jobs(buf)──▶ transform×N ──┐
//	   └──────order(buf)──────────────────┴─▶ sequencer ──loads──▶ load×M ──acks──▶ committer
//
// The extractor pulls only when there is room in `jobs`/`order`, so a slow
// destination throttles source reads. `order` carries per-batch futures in
// extraction order, which preserves ordering through parallel transforms with
// bounded memory. The committer persists the checkpoint only for the highest
// *contiguous* loaded batch, so a crash never skips unloaded data.
type Executor struct {
	Checkpoints ports.CheckpointStore
	Log         *slog.Logger
	// OnBatch (optional) observes committed batches, e.g. for metrics.
	OnBatch func(pipelineID string, in, out int)
}

type job struct {
	seq   int64
	batch domain.Batch
	out   []domain.Record
	in    int
	outN  int
	done  chan error // cap 1: transform result
}

// Execute runs until the source is exhausted, drain is closed (graceful
// stop between batches), ctx is cancelled (hard stop), or an error occurs.
func (x *Executor) Execute(ctx context.Context, drain <-chan struct{}, p *Pipeline, run domain.Run, fence Fence) (ExecResult, error) {
	var res ExecResult
	log := x.Log.With("pipeline", p.ID, "run_key", run.Key, "token", run.FencingToken)

	from, err := x.startCursor(ctx, p, run)
	if err != nil {
		return res, err
	}
	stream, err := p.Source.Open(ctx, from)
	if err != nil {
		return res, fmt.Errorf("open source: %w", err)
	}
	defer stream.Close()

	c := p.Concurrency
	jobs := make(chan *job, c.Buffer)
	order := make(chan *job, c.Buffer+c.TransformWorkers)
	loads := make(chan *job, c.LoadWorkers)
	acks := make(chan *job, c.LoadWorkers)
	var exhausted atomic.Bool

	policy := p.Retry
	policy.Notify = func(attempt int, err error, wait time.Duration) {
		log.Warn("transient error, retrying", "attempt", attempt, "wait", wait, "err", err)
	}

	// stageCtx lets the committer abort the pipeline while it keeps draining
	// acks; checkpoint saves use ctx (the run context) so progress already
	// loaded is still persisted when a sibling stage fails.
	stageCtx, abort := context.WithCancelCause(ctx)
	defer abort(nil)
	g, gctx := errgroup.WithContext(stageCtx)

	// Extract: sequential pulls; blocks on full channels (backpressure).
	g.Go(func() error {
		defer close(jobs)
		defer close(order)
		for seq := int64(0); ; seq++ {
			select {
			case <-drain:
				log.Info("drain requested; stopping extraction", "next_seq", seq)
				return nil
			default:
			}
			var b domain.Batch
			err := retry.Do(gctx, policy, func(ctx context.Context) error {
				var e error
				b, e = stream.Next(ctx)
				return e
			})
			if errors.Is(err, io.EOF) {
				exhausted.Store(true)
				return nil
			}
			if err != nil {
				return fmt.Errorf("extract batch %d: %w", seq, err)
			}
			j := &job{seq: seq, batch: b, in: len(b.Records), done: make(chan error, 1)}
			if !send(gctx, order, j) || !send(gctx, jobs, j) {
				return context.Cause(gctx)
			}
		}
	})

	// Transform workers: CPU-bound, order-agnostic; results go to the job future.
	for range c.TransformWorkers {
		g.Go(func() error {
			for j := range jobs {
				if gctx.Err() != nil {
					j.done <- context.Cause(gctx)
					continue
				}
				out := j.batch.Records
				var err error
				if p.Transformer != nil {
					out, err = p.Transformer.Transform(gctx, out)
				}
				j.out, j.outN = out, len(out)
				j.batch.Records = nil
				if err != nil {
					err = domain.Permanent(fmt.Errorf("transform batch %d: %w", j.seq, err))
				}
				j.done <- err
				if err != nil {
					return err
				}
			}
			return nil
		})
	}

	// Sequencer: hands batches to loaders strictly in extraction order.
	g.Go(func() error {
		defer close(loads)
		for j := range order {
			select {
			case err := <-j.done:
				if err != nil {
					return err
				}
			case <-gctx.Done():
				return context.Cause(gctx)
			}
			if !send(gctx, loads, j) {
				return context.Cause(gctx)
			}
		}
		return nil
	})

	// Loaders: idempotent, retried writes; fenced by the lease.
	var lwg sync.WaitGroup
	for range c.LoadWorkers {
		lwg.Add(1)
		g.Go(func() error {
			defer lwg.Done()
			for j := range loads {
				if len(j.out) > 0 {
					if !fence.Held() {
						return domain.ErrLeaseLost
					}
					wb := domain.WriteBatch{PipelineID: p.ID, RunKey: run.Key, Seq: j.seq, FencingToken: fence.Token(), Records: j.out}
					if err := retry.Do(gctx, policy, func(ctx context.Context) error { return p.Destination.Write(ctx, wb) }); err != nil {
						return fmt.Errorf("load batch %d: %w", j.seq, err)
					}
				}
				j.out = nil // release records; only the cursor is retained from here
				acks <- j   // never blocks forever: the committer drains until close
			}
			return nil
		})
	}
	g.Go(func() error { lwg.Wait(); close(acks); return nil })

	// Committer: advances the contiguous watermark and persists it (fenced).
	g.Go(func() error {
		next := int64(0)
		pending := map[int64]*job{}
		var commitErr error
		for j := range acks {
			if commitErr != nil {
				continue // keep draining so loaders never block
			}
			pending[j.seq] = j
			var last *job
			for {
				pj, ok := pending[next]
				if !ok {
					break
				}
				delete(pending, next)
				last = pj
				next++
				res.Batches++
				res.RecordsIn += int64(pj.in)
				res.RecordsOut += int64(pj.outN)
				if x.OnBatch != nil {
					x.OnBatch(p.ID, pj.in, pj.outN)
				}
			}
			if last == nil {
				continue
			}
			cp := domain.Checkpoint{PipelineID: p.ID, RunKey: run.Key, Cursor: last.batch.Cursor, FencingToken: fence.Token()}
			if err := retry.Do(ctx, policy, func(ctx context.Context) error { return x.Checkpoints.SaveCheckpoint(ctx, cp) }); err != nil {
				commitErr = fmt.Errorf("save checkpoint after batch %d: %w", last.seq, err)
				abort(commitErr)
			}
		}
		return commitErr
	})

	err = g.Wait()
	res.Completed = err == nil && exhausted.Load()
	return res, err
}

func (x *Executor) startCursor(ctx context.Context, p *Pipeline, run domain.Run) (domain.Cursor, error) {
	var cp domain.Checkpoint
	var found bool
	err := retry.Do(ctx, p.Retry, func(ctx context.Context) error {
		var e error
		cp, found, e = x.Checkpoints.LoadCheckpoint(ctx, p.ID)
		return e
	})
	if err != nil {
		return "", fmt.Errorf("load checkpoint: %w", err)
	}
	if !found {
		return "", nil
	}
	if p.Source.CursorScope() == domain.ScopeRun && cp.RunKey != run.Key {
		return "", nil // run-scoped position from a previous slot: start fresh
	}
	return cp.Cursor, nil
}

// send blocks until v is sent or ctx is done.
func send[T any](ctx context.Context, ch chan<- T, v T) bool {
	select {
	case ch <- v:
		return true
	case <-ctx.Done():
		return false
	}
}
