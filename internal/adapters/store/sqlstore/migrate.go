package sqlstore

import (
	"context"
	"fmt"

	"github.com/xiidea/eztl/internal/adapters/sqldb"
)

// migrationLockID is an arbitrary constant for pg_advisory_lock so concurrent
// pods starting together don't race on CREATE TABLE.
const migrationLockID = 7_311_420_055

// Migrate creates the state tables if needed. All timestamps are stored as
// BIGINT Unix milliseconds (DB clock) for portability across dialects.
func (s *Store) Migrate(ctx context.Context) error {
	stmts := []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
  name          VARCHAR(255) PRIMARY KEY,
  holder        VARCHAR(255) NOT NULL,
  fencing_token BIGINT       NOT NULL,
  expires_at    BIGINT       NOT NULL,
  acquired_at   BIGINT       NOT NULL
)`, s.t("leases")),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
  run_key       VARCHAR(320) PRIMARY KEY,
  pipeline_id   VARCHAR(128) NOT NULL,
  scheduled_at  BIGINT       NOT NULL,
  status        VARCHAR(16)  NOT NULL,
  owner         VARCHAR(255) NOT NULL,
  fencing_token BIGINT       NOT NULL,
  attempt       INTEGER      NOT NULL,
  not_before    BIGINT       NOT NULL DEFAULT 0,
  started_at    BIGINT,
  finished_at   BIGINT,
  updated_at    BIGINT       NOT NULL,
  records_in    BIGINT       NOT NULL DEFAULT 0,
  records_out   BIGINT       NOT NULL DEFAULT 0,
  last_error    TEXT
)`, s.t("runs")),
		fmt.Sprintf(`CREATE INDEX IF NOT EXISTS %s ON %s (pipeline_id, scheduled_at)`, s.t("runs_pipeline_idx"), s.t("runs")),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
  pipeline_id   VARCHAR(128) PRIMARY KEY,
  run_key       VARCHAR(320) NOT NULL,
  cursor_value  TEXT         NOT NULL,
  fencing_token BIGINT       NOT NULL,
  updated_at    BIGINT       NOT NULL
)`, s.t("checkpoints")),
	}

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return sqldb.Classify(err)
	}
	defer conn.Close()
	if s.d.Name() == "postgres" {
		if _, err := conn.ExecContext(ctx, "SELECT pg_advisory_lock($1)", migrationLockID); err != nil {
			return sqldb.Classify(fmt.Errorf("migration lock: %w", err))
		}
		defer conn.ExecContext(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", migrationLockID) //nolint:errcheck
	}
	for _, q := range stmts {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return sqldb.Classify(fmt.Errorf("migrate: %w", err))
		}
	}
	return nil
}
