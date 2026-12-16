package sqlstore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/xiidea/eztl/internal/adapters/sqldb"
	"github.com/xiidea/eztl/internal/domain"
)

// NewID returns a random 128-bit hex identifier.
func NewID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// CreateRunRequest queues a manual run and returns its id.
func (s *Store) CreateRunRequest(ctx context.Context, pipelineID, requestedBy string, at time.Time) (string, error) {
	id := NewID()
	q := s.d.Rebind(fmt.Sprintf(`INSERT INTO %s (id, pipeline_id, requested_by, requested_at, status, updated_at)
VALUES (?, ?, ?, ?, ?, %s)`, s.t("run_requests"), s.d.NowMillisExpr()))
	if _, err := s.db.ExecContext(ctx, q, id, pipelineID, requestedBy, at.UnixMilli(), domain.RunRequestPending); err != nil {
		return "", sqldb.Classify(fmt.Errorf("create run request: %w", err))
	}
	return id, nil
}

// PendingRunRequests implements ports.RunRequestStore.
func (s *Store) PendingRunRequests(ctx context.Context, limit int) ([]domain.RunRequest, error) {
	q := s.d.Rebind(fmt.Sprintf(`SELECT id, pipeline_id, requested_by, requested_at FROM %s
WHERE status = ? ORDER BY requested_at LIMIT %d`, s.t("run_requests"), limit))
	rows, err := s.db.QueryContext(ctx, q, domain.RunRequestPending)
	if err != nil {
		return nil, sqldb.Classify(err)
	}
	defer rows.Close()
	var out []domain.RunRequest
	for rows.Next() {
		var r domain.RunRequest
		var at int64
		if err := rows.Scan(&r.ID, &r.PipelineID, &r.RequestedBy, &at); err != nil {
			return nil, sqldb.Classify(err)
		}
		r.RequestedAt = time.UnixMilli(at).UTC()
		out = append(out, r)
	}
	return out, sqldb.Classify(rows.Err())
}

// ClaimRunRequest implements ports.RunRequestStore (atomic pending -> claimed).
func (s *Store) ClaimRunRequest(ctx context.Context, id, instance string) (bool, error) {
	q := s.d.Rebind(fmt.Sprintf(`UPDATE %s SET status = ?, claimed_by = ?, updated_at = %s
WHERE id = ? AND status = ?`, s.t("run_requests"), s.d.NowMillisExpr()))
	res, err := s.db.ExecContext(ctx, q, domain.RunRequestClaimed, instance, id, domain.RunRequestPending)
	if err != nil {
		return false, sqldb.Classify(err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ReleaseRunRequest implements ports.RunRequestStore.
func (s *Store) ReleaseRunRequest(ctx context.Context, id string) error {
	q := s.d.Rebind(fmt.Sprintf(`UPDATE %s SET status = ?, claimed_by = NULL, updated_at = %s
WHERE id = ? AND status = ?`, s.t("run_requests"), s.d.NowMillisExpr()))
	_, err := s.db.ExecContext(ctx, q, domain.RunRequestPending, id, domain.RunRequestClaimed)
	return sqldb.Classify(err)
}

// FinishRunRequest implements ports.RunRequestStore.
func (s *Store) FinishRunRequest(ctx context.Context, id, status, runKey, message string) error {
	q := s.d.Rebind(fmt.Sprintf(`UPDATE %s SET status = ?, run_key = ?, message = ?, updated_at = %s WHERE id = ?`,
		s.t("run_requests"), s.d.NowMillisExpr()))
	_, err := s.db.ExecContext(ctx, q, status, nullIfEmpty(runKey), nullIfEmpty(message), id)
	return sqldb.Classify(err)
}

// RunRequestView is a run request as shown to operators.
type RunRequestView struct {
	ID          string    `json:"id"`
	PipelineID  string    `json:"pipelineId"`
	RequestedBy string    `json:"requestedBy"`
	RequestedAt time.Time `json:"requestedAt"`
	Status      string    `json:"status"`
	ClaimedBy   string    `json:"claimedBy,omitempty"`
	RunKey      string    `json:"runKey,omitempty"`
	Message     string    `json:"message,omitempty"`
}

// GetRunRequest returns one request.
func (s *Store) GetRunRequest(ctx context.Context, id string) (RunRequestView, bool, error) {
	q := s.d.Rebind(fmt.Sprintf(`SELECT id, pipeline_id, requested_by, requested_at, status,
  COALESCE(claimed_by, ''), COALESCE(run_key, ''), COALESCE(message, '') FROM %s WHERE id = ?`, s.t("run_requests")))
	var v RunRequestView
	var at int64
	err := s.db.QueryRowContext(ctx, q, id).Scan(&v.ID, &v.PipelineID, &v.RequestedBy, &at, &v.Status, &v.ClaimedBy, &v.RunKey, &v.Message)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return v, false, nil
		}
		return v, false, sqldb.Classify(err)
	}
	v.RequestedAt = time.UnixMilli(at).UTC()
	return v, true, nil
}

// InstanceInfo is a worker heartbeat.
type InstanceInfo struct {
	InstanceID string         `json:"instanceId"`
	Version    string         `json:"version"`
	StartedAt  time.Time      `json:"startedAt"`
	LastSeen   time.Time      `json:"lastSeen"`
	ActiveRuns int            `json:"activeRuns"`
	Revision   int64          `json:"revision"`
	Info       map[string]any `json:"info"`
}

// Heartbeat upserts a worker's liveness row (last_seen uses the DB clock).
func (s *Store) Heartbeat(ctx context.Context, in InstanceInfo) error {
	info, err := json.Marshal(in.Info)
	if err != nil {
		return err
	}
	now := s.d.NowMillisExpr()
	q := s.d.Rebind(fmt.Sprintf(`INSERT INTO %[1]s (instance_id, version, started_at, last_seen, active_runs, revision, info)
VALUES (?, ?, ?, %[2]s, ?, ?, ?)
ON CONFLICT (instance_id) DO UPDATE SET version = excluded.version, started_at = excluded.started_at,
  last_seen = excluded.last_seen, active_runs = excluded.active_runs, revision = excluded.revision, info = excluded.info`,
		s.t("instances"), now))
	_, err = s.db.ExecContext(ctx, q, in.InstanceID, in.Version, in.StartedAt.UnixMilli(), in.ActiveRuns, in.Revision, string(info))
	return sqldb.Classify(err)
}

// Instances lists heartbeats seen within `within` (0 = all), newest first.
func (s *Store) Instances(ctx context.Context, within time.Duration) ([]InstanceInfo, error) {
	q := fmt.Sprintf(`SELECT instance_id, version, started_at, last_seen, active_runs, revision, info FROM %s`, s.t("instances"))
	var args []any
	if within > 0 {
		q += fmt.Sprintf(` WHERE last_seen >= %s - ?`, s.d.NowMillisExpr())
		args = append(args, within.Milliseconds())
	}
	q += ` ORDER BY last_seen DESC`
	rows, err := s.db.QueryContext(ctx, s.d.Rebind(q), args...)
	if err != nil {
		return nil, sqldb.Classify(err)
	}
	defer rows.Close()
	var out []InstanceInfo
	for rows.Next() {
		var in InstanceInfo
		var started, seen int64
		var info string
		if err := rows.Scan(&in.InstanceID, &in.Version, &started, &seen, &in.ActiveRuns, &in.Revision, &info); err != nil {
			return nil, sqldb.Classify(err)
		}
		in.StartedAt, in.LastSeen = time.UnixMilli(started).UTC(), time.UnixMilli(seen).UTC()
		_ = json.Unmarshal([]byte(info), &in.Info)
		out = append(out, in)
	}
	return out, sqldb.Classify(rows.Err())
}

// PruneInstances deletes heartbeats older than `olderThan`.
func (s *Store) PruneInstances(ctx context.Context, olderThan time.Duration) error {
	q := s.d.Rebind(fmt.Sprintf(`DELETE FROM %s WHERE last_seen < %s - ?`, s.t("instances"), s.d.NowMillisExpr()))
	_, err := s.db.ExecContext(ctx, q, olderThan.Milliseconds())
	return sqldb.Classify(err)
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// RemoveInstance deletes a worker's heartbeat (clean shutdown).
func (s *Store) RemoveInstance(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, s.d.Rebind(`DELETE FROM `+s.t("instances")+` WHERE instance_id = ?`), id)
	return sqldb.Classify(err)
}
