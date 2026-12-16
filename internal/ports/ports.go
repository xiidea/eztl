// Package ports defines the interfaces between the engine and its adapters.
package ports

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/xiidea/eztl/internal/domain"
)

// Source extracts records. One Source instance lives for the process lifetime
// and is shared across runs; per-run state lives in the Stream.
type Source interface {
	// Open starts a stream positioned after `from` (empty = beginning).
	Open(ctx context.Context, from domain.Cursor) (Stream, error)
	// CursorScope declares whether cursors persist across runs.
	CursorScope() domain.CursorScope
}

// Stream is a pull-based, single-consumer batch iterator. Pull semantics give
// natural backpressure: nothing is fetched until the engine asks.
type Stream interface {
	// Next returns the next batch or io.EOF when exhausted. Implementations
	// must not advance their position when returning an error, so the engine
	// can safely retry a failed Next.
	Next(ctx context.Context) (domain.Batch, error)
	Close() error
}

// Transformer is a composable, batch-level pipeline stage. It owns the input
// slice and may mutate records in place. Returning fewer records filters.
type Transformer interface {
	Transform(ctx context.Context, in []domain.Record) ([]domain.Record, error)
}

// Destination loads records. Write MUST be idempotent: the engine retries it,
// and a batch may be replayed after a crash (at-least-once delivery between
// checkpoints). Upserts keyed on natural keys satisfy this.
type Destination interface {
	Write(ctx context.Context, batch domain.WriteBatch) error
}

// LeaseManager provides distributed, fenced leases.
type LeaseManager interface {
	// Acquire takes the lease if it is free or expired. ok=false means another
	// holder has a live lease.
	Acquire(ctx context.Context, name, holder string, ttl time.Duration) (lease domain.Lease, ok bool, err error)
	// Renew extends a held lease; returns domain.ErrLeaseLost if the token is stale.
	Renew(ctx context.Context, lease domain.Lease, ttl time.Duration) error
	// Release expires the lease immediately (the token is kept, so it stays monotonic).
	Release(ctx context.Context, lease domain.Lease) error
}

// RunStore persists idempotent run records keyed by run_key.
type RunStore interface {
	ClaimRun(ctx context.Context, req domain.ClaimRequest) (run domain.Run, claimed bool, err error)
	FinishRun(ctx context.Context, run domain.Run, outcome domain.RunOutcome) error
	GetRun(ctx context.Context, runKey string) (run domain.Run, found bool, err error)
}

// CheckpointStore persists source positions with fencing.
type CheckpointStore interface {
	LoadCheckpoint(ctx context.Context, pipelineID string) (cp domain.Checkpoint, found bool, err error)
	// SaveCheckpoint returns domain.ErrFenced if cp.FencingToken is no longer
	// the current lease token.
	SaveCheckpoint(ctx context.Context, cp domain.Checkpoint) error
}

// RunRequestStore queues manual "run now" requests from the admin API.
type RunRequestStore interface {
	// PendingRunRequests lists the oldest pending requests.
	PendingRunRequests(ctx context.Context, limit int) ([]domain.RunRequest, error)
	// ClaimRunRequest atomically moves a pending request to claimed; false if another
	// worker got it first.
	ClaimRunRequest(ctx context.Context, id, instance string) (bool, error)
	// ReleaseRunRequest returns a claimed request to pending (e.g. lease busy).
	ReleaseRunRequest(ctx context.Context, id string) error
	// FinishRunRequest records the final state and the run it produced.
	FinishRunRequest(ctx context.Context, id, status, runKey, message string) error
}

// StateStore is the externalized scheduling/progress state.
type StateStore interface {
	LeaseManager
	RunStore
	CheckpointStore
	Ping(ctx context.Context) error
}

// SQLConn is a named, pooled database handle configured under `connections:`.
type SQLConn struct {
	Name     string
	Dialect  string // "postgres" | "sqlite"
	DB       *sql.DB
	ReadOnly bool // sessions are read-only; destinations must refuse it
}

// HTTPConn is a resolved HTTP API connection. Every pipeline using the same
// connection shares its client (connection limits, TLS) and its rate limiter.
type HTTPConn struct {
	Name    string
	BaseURL *url.URL
	Headers http.Header // defaults, including the resolved auth header
	Query   url.Values  // default query parameters
	Timeout time.Duration
	Client  *http.Client
	Limiter interface{ Wait(context.Context) error } // never nil
	// ReadOnly is always true: HTTP connections are source-only.
	ReadOnly bool
}

// ConnectionProvider resolves named connections for adapters.
type ConnectionProvider interface {
	SQL(name string) (SQLConn, error)
	HTTP(name string) (HTTPConn, error)
}

// BuildContext is handed to every adapter factory.
type BuildContext struct {
	PipelineID  string
	BatchSize   int
	Logger      *slog.Logger
	HTTPClient  *http.Client
	Connections ConnectionProvider
}
