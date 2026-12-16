// Package sqlstore implements ports.StateStore on PostgreSQL (production) or
// SQLite (local/tests) using plain tables, so no extra infrastructure is
// needed beyond the RDBMS.
//
// Correctness model:
//   - Leases: one row per pipeline; acquisition is a single atomic
//     INSERT .. ON CONFLICT DO UPDATE .. WHERE expires_at <= now, so exactly one
//     contender wins. Every change of ownership increments fencing_token.
//   - Time: all expiry math uses the *database* clock, so pod clock skew can't
//     make two pods believe they both hold a lease.
//   - Fencing: checkpoint and run-finalisation writes run in a transaction that
//     first locks the lease row and verifies the caller's token. A paused or
//     partitioned "zombie" pod therefore cannot persist progress once a newer
//     holder exists.
//   - Runs: run_key is the primary key; claims are conditional upserts that can
//     never re-open a succeeded run.
package sqlstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/xiidea/eztl/internal/adapters/sqldb"
	"github.com/xiidea/eztl/internal/domain"
)

// Store is a SQL-backed state store.
type Store struct {
	db      *sql.DB
	d       sqldb.Dialect
	prefix  string
	queries queries
}

type queries struct {
	acquire, renew, release              string
	claim, finish, getRun                string
	lockLease, saveCheckpoint, loadCheck string
}

// New creates a store using tables named <prefix>leases, <prefix>runs,
// <prefix>checkpoints. Prefix must be a plain identifier fragment.
func New(db *sql.DB, d sqldb.Dialect, prefix string) (*Store, error) {
	if prefix == "" {
		prefix = "etl_"
	}
	if !sqldb.ValidIdent(prefix+"x") || strings.Contains(prefix, ".") {
		return nil, fmt.Errorf("invalid table prefix %q", prefix)
	}
	s := &Store{db: db, d: d, prefix: prefix}
	s.queries = s.buildQueries()
	return s, nil
}

func (s *Store) t(name string) string { return s.prefix + name }

func (s *Store) buildQueries() queries {
	now := s.d.NowMillisExpr()
	leases, runs, cps := s.t("leases"), s.t("runs"), s.t("checkpoints")
	r := s.d.Rebind
	return queries{
		acquire: r(fmt.Sprintf(`INSERT INTO %[1]s (name, holder, fencing_token, expires_at, acquired_at)
VALUES (?, ?, 1, %[2]s + ?, %[2]s)
ON CONFLICT (name) DO UPDATE SET
  holder = excluded.holder,
  fencing_token = %[1]s.fencing_token + 1,
  expires_at = excluded.expires_at,
  acquired_at = excluded.acquired_at
WHERE %[1]s.expires_at <= %[2]s
RETURNING fencing_token, expires_at`, leases, now)),

		renew: r(fmt.Sprintf(`UPDATE %s SET expires_at = %s + ?
WHERE name = ? AND holder = ? AND fencing_token = ?`, leases, now)),

		release: r(fmt.Sprintf(`UPDATE %s SET expires_at = 0
WHERE name = ? AND holder = ? AND fencing_token = ?`, leases)),

		// A no-op UPDATE that takes the row lock and proves the token is current.
		lockLease: r(fmt.Sprintf(`UPDATE %s SET fencing_token = fencing_token
WHERE name = ? AND fencing_token = ?`, leases)),

		claim: r(fmt.Sprintf(`INSERT INTO %[1]s
  (run_key, pipeline_id, scheduled_at, status, owner, fencing_token, attempt, not_before, started_at, updated_at, records_in, records_out)
VALUES (?, ?, ?, 'running', ?, ?, 1, 0, %[2]s, %[2]s, 0, 0)
ON CONFLICT (run_key) DO UPDATE SET
  status = 'running',
  owner = excluded.owner,
  fencing_token = excluded.fencing_token,
  attempt = CASE WHEN %[1]s.status = 'interrupted' THEN %[1]s.attempt ELSE %[1]s.attempt + 1 END,
  started_at = excluded.started_at,
  updated_at = excluded.updated_at,
  finished_at = NULL,
  last_error = NULL
WHERE %[1]s.status <> 'succeeded'
  AND %[1]s.fencing_token < excluded.fencing_token
  AND %[1]s.not_before <= %[2]s
  AND (%[1]s.status = 'interrupted' OR %[1]s.attempt < ?)
RETURNING attempt`, runs, now)),

		finish: r(fmt.Sprintf(`UPDATE %[1]s SET
  status = ?, last_error = ?, records_in = records_in + ?, records_out = records_out + ?,
  finished_at = %[2]s, updated_at = %[2]s, not_before = %[2]s + ?
WHERE run_key = ? AND fencing_token = ?`, runs, now)),

		getRun: r(fmt.Sprintf(`SELECT run_key, pipeline_id, scheduled_at, status, owner, fencing_token, attempt,
  COALESCE(last_error, ''), records_in, records_out
FROM %s WHERE run_key = ?`, runs)),

		saveCheckpoint: r(fmt.Sprintf(`INSERT INTO %[1]s (pipeline_id, run_key, cursor_value, fencing_token, updated_at)
VALUES (?, ?, ?, ?, %[2]s)
ON CONFLICT (pipeline_id) DO UPDATE SET
  run_key = excluded.run_key,
  cursor_value = excluded.cursor_value,
  fencing_token = excluded.fencing_token,
  updated_at = excluded.updated_at
WHERE %[1]s.fencing_token <= excluded.fencing_token`, cps, now)),

		loadCheck: r(fmt.Sprintf(`SELECT run_key, cursor_value, fencing_token, updated_at
FROM %s WHERE pipeline_id = ?`, cps)),
	}
}

// Ping checks store connectivity.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// Acquire implements ports.LeaseManager.
func (s *Store) Acquire(ctx context.Context, name, holder string, ttl time.Duration) (domain.Lease, bool, error) {
	var token, expires int64
	err := s.db.QueryRowContext(ctx, s.queries.acquire, name, holder, ttl.Milliseconds()).Scan(&token, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Lease{}, false, nil
	}
	if err != nil {
		return domain.Lease{}, false, sqldb.Classify(fmt.Errorf("acquire lease %s: %w", name, err))
	}
	return domain.Lease{Name: name, Holder: holder, Token: token, ExpiresAt: time.UnixMilli(expires).UTC()}, true, nil
}

// Renew implements ports.LeaseManager.
func (s *Store) Renew(ctx context.Context, l domain.Lease, ttl time.Duration) error {
	res, err := s.db.ExecContext(ctx, s.queries.renew, ttl.Milliseconds(), l.Name, l.Holder, l.Token)
	if err != nil {
		return sqldb.Classify(fmt.Errorf("renew lease %s: %w", l.Name, err))
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return domain.ErrLeaseLost
	}
	return nil
}

// Release implements ports.LeaseManager.
func (s *Store) Release(ctx context.Context, l domain.Lease) error {
	if _, err := s.db.ExecContext(ctx, s.queries.release, l.Name, l.Holder, l.Token); err != nil {
		return sqldb.Classify(fmt.Errorf("release lease %s: %w", l.Name, err))
	}
	return nil
}

// ClaimRun implements ports.RunStore.
func (s *Store) ClaimRun(ctx context.Context, req domain.ClaimRequest) (domain.Run, bool, error) {
	var attempt int
	err := s.db.QueryRowContext(ctx, s.queries.claim,
		req.RunKey, req.PipelineID, req.ScheduledAt.UnixMilli(), req.Owner, req.FencingToken, req.MaxAttempts,
	).Scan(&attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Run{}, false, nil
	}
	if err != nil {
		return domain.Run{}, false, sqldb.Classify(fmt.Errorf("claim run %s: %w", req.RunKey, err))
	}
	return domain.Run{
		Key: req.RunKey, PipelineID: req.PipelineID, ScheduledAt: req.ScheduledAt.UTC(),
		Status: domain.StatusRunning, Owner: req.Owner, FencingToken: req.FencingToken, Attempt: attempt,
	}, true, nil
}

// FinishRun implements ports.RunStore; fenced by the lease token. Record
// counts accumulate across attempts (interrupted/taken-over runs report the
// total committed for the slot).
func (s *Store) FinishRun(ctx context.Context, run domain.Run, o domain.RunOutcome) error {
	return s.fenced(ctx, run.PipelineID, run.FencingToken, func(tx *sql.Tx) error {
		var errText any
		if o.Error != "" {
			errText = truncate(o.Error, 4000)
		}
		res, err := tx.ExecContext(ctx, s.queries.finish,
			string(o.Status), errText, o.RecordsIn, o.RecordsOut, o.RetryAfter.Milliseconds(), run.Key, run.FencingToken)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return domain.ErrFenced
		}
		return nil
	})
}

// GetRun implements ports.RunStore.
func (s *Store) GetRun(ctx context.Context, runKey string) (domain.Run, bool, error) {
	var r domain.Run
	var status string
	var sched int64
	err := s.db.QueryRowContext(ctx, s.queries.getRun, runKey).Scan(
		&r.Key, &r.PipelineID, &sched, &status, &r.Owner, &r.FencingToken, &r.Attempt, &r.LastError, &r.RecordsIn, &r.RecordsOut)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Run{}, false, nil
	}
	if err != nil {
		return domain.Run{}, false, sqldb.Classify(fmt.Errorf("get run %s: %w", runKey, err))
	}
	r.Status = domain.RunStatus(status)
	r.ScheduledAt = time.UnixMilli(sched).UTC()
	return r, true, nil
}

// LoadCheckpoint implements ports.CheckpointStore.
func (s *Store) LoadCheckpoint(ctx context.Context, pipelineID string) (domain.Checkpoint, bool, error) {
	cp := domain.Checkpoint{PipelineID: pipelineID}
	var cursor string
	var updated int64
	err := s.db.QueryRowContext(ctx, s.queries.loadCheck, pipelineID).Scan(&cp.RunKey, &cursor, &cp.FencingToken, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.Checkpoint{}, false, nil
	}
	if err != nil {
		return domain.Checkpoint{}, false, sqldb.Classify(fmt.Errorf("load checkpoint %s: %w", pipelineID, err))
	}
	cp.Cursor = domain.Cursor(cursor)
	cp.UpdatedAt = time.UnixMilli(updated).UTC()
	return cp, true, nil
}

// SaveCheckpoint implements ports.CheckpointStore; fenced by the lease token.
func (s *Store) SaveCheckpoint(ctx context.Context, cp domain.Checkpoint) error {
	return s.fenced(ctx, cp.PipelineID, cp.FencingToken, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, s.queries.saveCheckpoint, cp.PipelineID, cp.RunKey, string(cp.Cursor), cp.FencingToken)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return domain.ErrFenced
		}
		return nil
	})
}

// fenced runs fn in a transaction that holds the pipeline's lease row lock
// and has verified token is still current.
func (s *Store) fenced(ctx context.Context, pipelineID string, token int64, fn func(*sql.Tx) error) (err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return sqldb.Classify(err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	res, err := tx.ExecContext(ctx, s.queries.lockLease, domain.LeaseName(pipelineID), token)
	if err != nil {
		return sqldb.Classify(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return domain.ErrFenced
	}
	if err = fn(tx); err != nil {
		if errors.Is(err, domain.ErrFenced) {
			return err
		}
		return sqldb.Classify(err)
	}
	if err = tx.Commit(); err != nil {
		return sqldb.Classify(err)
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
