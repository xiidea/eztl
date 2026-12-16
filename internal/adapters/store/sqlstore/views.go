package sqlstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/xiidea/eztl/internal/adapters/sqldb"
)

// ErrBusy means the operation conflicts with a pipeline that is running.
var ErrBusy = errors.New("the pipeline is running; try again when its run has finished")

// RunView is a run as shown to operators.
type RunView struct {
	RunKey       string     `json:"runKey"`
	PipelineID   string     `json:"pipelineId"`
	ScheduledAt  time.Time  `json:"scheduledAt"`
	Status       string     `json:"status"`
	Owner        string     `json:"owner"`
	Attempt      int        `json:"attempt"`
	FencingToken int64      `json:"fencingToken"`
	StartedAt    *time.Time `json:"startedAt,omitempty"`
	FinishedAt   *time.Time `json:"finishedAt,omitempty"`
	DurationMs   *int64     `json:"durationMs,omitempty"`
	RecordsIn    int64      `json:"recordsIn"`
	RecordsOut   int64      `json:"recordsOut"`
	Error        string     `json:"error,omitempty"`
}

// runCols renders the RunView column list, optionally table-qualified.
func runCols(p string) string {
	return p + "run_key, " + p + "pipeline_id, " + p + "scheduled_at, " + p + "status, " + p + "owner, " +
		p + "attempt, " + p + "fencing_token, " + p + "started_at, " + p + "finished_at, " + p + "records_in, " +
		p + "records_out, COALESCE(" + p + "last_error, '')"
}

var runViewCols = runCols("")

func scanRunView(scan func(...any) error) (RunView, error) {
	var v RunView
	var sched int64
	var started, finished sql.NullInt64
	if err := scan(&v.RunKey, &v.PipelineID, &sched, &v.Status, &v.Owner, &v.Attempt, &v.FencingToken,
		&started, &finished, &v.RecordsIn, &v.RecordsOut, &v.Error); err != nil {
		return v, err
	}
	v.ScheduledAt = time.UnixMilli(sched).UTC()
	if started.Valid {
		t := time.UnixMilli(started.Int64).UTC()
		v.StartedAt = &t
	}
	if finished.Valid {
		t := time.UnixMilli(finished.Int64).UTC()
		v.FinishedAt = &t
		if started.Valid {
			d := finished.Int64 - started.Int64
			v.DurationMs = &d
		}
	}
	return v, nil
}

// RunFilter selects runs.
type RunFilter struct {
	PipelineID string
	Statuses   []string
	From, To   time.Time // on scheduled_at
	Limit      int
	Offset     int
}

// ListRuns returns runs newest first plus the total matching count.
func (s *Store) ListRuns(ctx context.Context, f RunFilter) ([]RunView, int, error) {
	var where []string
	var args []any
	if f.PipelineID != "" {
		where, args = append(where, "pipeline_id = ?"), append(args, f.PipelineID)
	}
	if len(f.Statuses) > 0 {
		ph := strings.TrimSuffix(strings.Repeat("?, ", len(f.Statuses)), ", ")
		where = append(where, "status IN ("+ph+")")
		for _, st := range f.Statuses {
			args = append(args, st)
		}
	}
	if !f.From.IsZero() {
		where, args = append(where, "scheduled_at >= ?"), append(args, f.From.UnixMilli())
	}
	if !f.To.IsZero() {
		where, args = append(where, "scheduled_at < ?"), append(args, f.To.UnixMilli())
	}
	cond := ""
	if len(where) > 0 {
		cond = " WHERE " + strings.Join(where, " AND ")
	}
	var total int
	if err := s.db.QueryRowContext(ctx, s.d.Rebind(`SELECT COUNT(*) FROM `+s.t("runs")+cond), args...).Scan(&total); err != nil {
		return nil, 0, sqldb.Classify(err)
	}
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	q := fmt.Sprintf(`SELECT %s FROM %s%s ORDER BY scheduled_at DESC, run_key LIMIT %d OFFSET %d`,
		runViewCols, s.t("runs"), cond, limit, max(f.Offset, 0))
	rows, err := s.db.QueryContext(ctx, s.d.Rebind(q), args...)
	if err != nil {
		return nil, 0, sqldb.Classify(err)
	}
	defer rows.Close()
	out := []RunView{}
	for rows.Next() {
		v, err := scanRunView(rows.Scan)
		if err != nil {
			return nil, 0, sqldb.Classify(err)
		}
		out = append(out, v)
	}
	return out, total, sqldb.Classify(rows.Err())
}

// GetRunView returns one run.
func (s *Store) GetRunView(ctx context.Context, key string) (RunView, bool, error) {
	v, err := scanRunView(s.db.QueryRowContext(ctx, s.d.Rebind(`SELECT `+runViewCols+` FROM `+s.t("runs")+` WHERE run_key = ?`), key).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return v, false, nil
	}
	return v, err == nil, sqldb.Classify(err)
}

// LatestRuns returns each pipeline's most recent run (by slot).
func (s *Store) LatestRuns(ctx context.Context) (map[string]RunView, error) {
	q := fmt.Sprintf(`SELECT %s FROM %s r JOIN (SELECT pipeline_id AS pid, MAX(scheduled_at) AS m FROM %s GROUP BY pipeline_id) x
  ON r.pipeline_id = x.pid AND r.scheduled_at = x.m`, runCols("r."), s.t("runs"), s.t("runs"))
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, sqldb.Classify(err)
	}
	defer rows.Close()
	out := map[string]RunView{}
	for rows.Next() {
		v, err := scanRunView(rows.Scan)
		if err != nil {
			return nil, sqldb.Classify(err)
		}
		out[v.PipelineID] = v
	}
	return out, sqldb.Classify(rows.Err())
}

// PipelineStats aggregates runs since a time.
type PipelineStats struct {
	ByStatus   map[string]int `json:"byStatus"`
	RecordsIn  int64          `json:"recordsIn"`
	RecordsOut int64          `json:"recordsOut"`
}

// RunStats aggregates runs scheduled at or after since, per pipeline.
func (s *Store) RunStats(ctx context.Context, since time.Time) (map[string]*PipelineStats, error) {
	rows, err := s.db.QueryContext(ctx, s.d.Rebind(`SELECT pipeline_id, status, COUNT(*), COALESCE(SUM(records_in), 0), COALESCE(SUM(records_out), 0)
FROM `+s.t("runs")+` WHERE scheduled_at >= ? GROUP BY pipeline_id, status`), since.UnixMilli())
	if err != nil {
		return nil, sqldb.Classify(err)
	}
	defer rows.Close()
	out := map[string]*PipelineStats{}
	for rows.Next() {
		var pid, status string
		var n int
		var in, outN int64
		if err := rows.Scan(&pid, &status, &n, &in, &outN); err != nil {
			return nil, sqldb.Classify(err)
		}
		ps := out[pid]
		if ps == nil {
			ps = &PipelineStats{ByStatus: map[string]int{}}
			out[pid] = ps
		}
		ps.ByStatus[status] += n
		ps.RecordsIn += in
		ps.RecordsOut += outN
	}
	return out, sqldb.Classify(rows.Err())
}

// LeaseView is a live pipeline lease.
type LeaseView struct {
	Holder    string    `json:"holder"`
	Token     int64     `json:"fencingToken"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// LiveLeases returns unexpired pipeline leases keyed by pipeline id.
func (s *Store) LiveLeases(ctx context.Context) (map[string]LeaseView, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, holder, fencing_token, expires_at FROM `+s.t("leases")+
		` WHERE expires_at > `+s.d.NowMillisExpr())
	if err != nil {
		return nil, sqldb.Classify(err)
	}
	defer rows.Close()
	out := map[string]LeaseView{}
	for rows.Next() {
		var name string
		var v LeaseView
		var exp int64
		if err := rows.Scan(&name, &v.Holder, &v.Token, &exp); err != nil {
			return nil, sqldb.Classify(err)
		}
		v.ExpiresAt = time.UnixMilli(exp).UTC()
		if id, ok := strings.CutPrefix(name, "pipeline:"); ok {
			out[id] = v
		}
	}
	return out, sqldb.Classify(rows.Err())
}

// DeleteCheckpoint resets a pipeline's position, refusing while a replica
// holds its lease (a running run would immediately re-save its position).
func (s *Store) DeleteCheckpoint(ctx context.Context, pipelineID string) (bool, error) {
	q := s.d.Rebind(`DELETE FROM ` + s.t("checkpoints") + ` WHERE pipeline_id = ? AND NOT EXISTS (
  SELECT 1 FROM ` + s.t("leases") + ` WHERE name = ? AND expires_at > ` + s.d.NowMillisExpr() + `)`)
	res, err := s.db.ExecContext(ctx, q, pipelineID, "pipeline:"+pipelineID)
	if err != nil {
		return false, sqldb.Classify(err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return true, nil
	}
	leases, err := s.LiveLeases(ctx)
	if err != nil {
		return false, err
	}
	if _, running := leases[pipelineID]; running {
		return false, ErrBusy
	}
	return false, nil // nothing to reset
}

// AuditEntry is one audit log row.
type AuditEntry struct {
	ID         string         `json:"id"`
	At         time.Time      `json:"at"`
	Actor      string         `json:"actor"`
	Action     string         `json:"action"`
	TargetType string         `json:"targetType"`
	TargetID   string         `json:"targetId"`
	Detail     map[string]any `json:"detail,omitempty"`
}

// AuditFilter selects audit entries.
type AuditFilter struct {
	Actor, TargetType, TargetID string
	Limit, Offset               int
}

// ListAudit returns audit entries newest first plus the total count.
func (s *Store) ListAudit(ctx context.Context, f AuditFilter) ([]AuditEntry, int, error) {
	var where []string
	var args []any
	for col, v := range map[string]string{"actor": f.Actor, "target_type": f.TargetType, "target_id": f.TargetID} {
		if v != "" {
			where, args = append(where, col+" = ?"), append(args, v)
		}
	}
	cond := ""
	if len(where) > 0 {
		cond = " WHERE " + strings.Join(where, " AND ")
	}
	var total int
	if err := s.db.QueryRowContext(ctx, s.d.Rebind(`SELECT COUNT(*) FROM `+s.t("audit_log")+cond), args...).Scan(&total); err != nil {
		return nil, 0, sqldb.Classify(err)
	}
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, s.d.Rebind(fmt.Sprintf(`SELECT id, at, actor, action, target_type, target_id, detail FROM %s%s
ORDER BY at DESC, id LIMIT %d OFFSET %d`, s.t("audit_log"), cond, limit, max(f.Offset, 0))), args...)
	if err != nil {
		return nil, 0, sqldb.Classify(err)
	}
	defer rows.Close()
	out := []AuditEntry{}
	for rows.Next() {
		var e AuditEntry
		var at int64
		var detail string
		if err := rows.Scan(&e.ID, &at, &e.Actor, &e.Action, &e.TargetType, &e.TargetID, &detail); err != nil {
			return nil, 0, sqldb.Classify(err)
		}
		e.At = time.UnixMilli(at).UTC()
		_ = json.Unmarshal([]byte(detail), &e.Detail)
		out = append(out, e)
	}
	return out, total, sqldb.Classify(rows.Err())
}
