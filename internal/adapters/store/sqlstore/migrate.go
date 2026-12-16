package sqlstore

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/xiidea/eztl/internal/adapters/sqldb"
)

// migrationLockID is an arbitrary constant for pg_advisory_lock so concurrent
// pods starting together don't race on DDL.
const migrationLockID = 7_311_420_055

// migration is one forward-only schema step. Statements use {p} for the table
// prefix. All timestamps are BIGINT Unix milliseconds, JSON is TEXT, so the
// same DDL runs on PostgreSQL and SQLite.
type migration struct {
	version int
	name    string
	stmts   []string
}

var migrations = []migration{
	{1, "scheduling state", []string{
		// Identical to the v0.1 schema, so databases created before versioned
		// migrations upgrade in place.
		`CREATE TABLE IF NOT EXISTS {p}leases (
  name          VARCHAR(255) PRIMARY KEY,
  holder        VARCHAR(255) NOT NULL,
  fencing_token BIGINT       NOT NULL,
  expires_at    BIGINT       NOT NULL,
  acquired_at   BIGINT       NOT NULL
)`,
		`CREATE TABLE IF NOT EXISTS {p}runs (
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
)`,
		`CREATE INDEX IF NOT EXISTS {p}runs_pipeline_idx ON {p}runs (pipeline_id, scheduled_at)`,
		`CREATE TABLE IF NOT EXISTS {p}checkpoints (
  pipeline_id   VARCHAR(128) PRIMARY KEY,
  run_key       VARCHAR(320) NOT NULL,
  cursor_value  TEXT         NOT NULL,
  fencing_token BIGINT       NOT NULL,
  updated_at    BIGINT       NOT NULL
)`,
	}},
	{2, "definitions", []string{
		`CREATE TABLE IF NOT EXISTS {p}connections (
  name        VARCHAR(128) PRIMARY KEY,
  type        VARCHAR(32)  NOT NULL,
  description TEXT         NOT NULL,
  config      TEXT         NOT NULL,
  secrets     TEXT         NOT NULL,
  version     BIGINT       NOT NULL,
  created_at  BIGINT       NOT NULL,
  created_by  VARCHAR(255) NOT NULL,
  updated_at  BIGINT       NOT NULL,
  updated_by  VARCHAR(255) NOT NULL
)`,
		`CREATE TABLE IF NOT EXISTS {p}pipelines (
  id          VARCHAR(128) PRIMARY KEY,
  enabled     BOOLEAN      NOT NULL,
  description TEXT         NOT NULL,
  spec        TEXT         NOT NULL,
  version     BIGINT       NOT NULL,
  created_at  BIGINT       NOT NULL,
  created_by  VARCHAR(255) NOT NULL,
  updated_at  BIGINT       NOT NULL,
  updated_by  VARCHAR(255) NOT NULL
)`,
		`CREATE TABLE IF NOT EXISTS {p}definitions_revision (
  id       INTEGER PRIMARY KEY,
  revision BIGINT  NOT NULL
)`,
		`INSERT INTO {p}definitions_revision (id, revision) VALUES (1, 0) ON CONFLICT (id) DO NOTHING`,
	}},
	{3, "operations", []string{
		`CREATE TABLE IF NOT EXISTS {p}instances (
  instance_id VARCHAR(255) PRIMARY KEY,
  version     VARCHAR(64)  NOT NULL,
  started_at  BIGINT       NOT NULL,
  last_seen   BIGINT       NOT NULL,
  active_runs INTEGER      NOT NULL,
  revision    BIGINT       NOT NULL,
  info        TEXT         NOT NULL
)`,
		`CREATE TABLE IF NOT EXISTS {p}run_requests (
  id           VARCHAR(64)  PRIMARY KEY,
  pipeline_id  VARCHAR(128) NOT NULL,
  requested_by VARCHAR(255) NOT NULL,
  requested_at BIGINT       NOT NULL,
  status       VARCHAR(16)  NOT NULL,
  claimed_by   VARCHAR(255),
  run_key      VARCHAR(320),
  message      TEXT,
  updated_at   BIGINT       NOT NULL
)`,
		`CREATE INDEX IF NOT EXISTS {p}run_requests_status_idx ON {p}run_requests (status, requested_at)`,
	}},
	{4, "identity and audit", []string{
		`CREATE TABLE IF NOT EXISTS {p}users (
  id                   VARCHAR(64)  PRIMARY KEY,
  username             VARCHAR(128) NOT NULL UNIQUE,
  password_hash        VARCHAR(255) NOT NULL,
  display_name         VARCHAR(255) NOT NULL,
  email                VARCHAR(255) NOT NULL,
  roles                TEXT         NOT NULL,
  enabled              BOOLEAN      NOT NULL,
  must_change_password BOOLEAN      NOT NULL,
  token_version        BIGINT       NOT NULL,
  created_at           BIGINT       NOT NULL,
  created_by           VARCHAR(255) NOT NULL,
  updated_at           BIGINT       NOT NULL
)`,
		`CREATE TABLE IF NOT EXISTS {p}audit_log (
  id          VARCHAR(64)  PRIMARY KEY,
  at          BIGINT       NOT NULL,
  actor       VARCHAR(255) NOT NULL,
  action      VARCHAR(64)  NOT NULL,
  target_type VARCHAR(32)  NOT NULL,
  target_id   VARCHAR(320) NOT NULL,
  detail      TEXT         NOT NULL
)`,
		`CREATE INDEX IF NOT EXISTS {p}audit_log_at_idx ON {p}audit_log (at)`,
	}},
	{5, "named secrets", []string{
		// Values referenced from pipeline specs as ${secret:name}; sealed like
		// connection secrets, never returned by the API.
		`CREATE TABLE IF NOT EXISTS {p}secrets (
  name        VARCHAR(128) PRIMARY KEY,
  description TEXT         NOT NULL,
  value       TEXT         NOT NULL,
  version     BIGINT       NOT NULL,
  created_at  BIGINT       NOT NULL,
  created_by  VARCHAR(255) NOT NULL,
  updated_at  BIGINT       NOT NULL,
  updated_by  VARCHAR(255) NOT NULL
)`,
	}},
}

// SchemaVersion is the latest migration this build knows.
func SchemaVersion() int { return migrations[len(migrations)-1].version }

// Migrate applies pending migrations, each in its own transaction, under a
// PostgreSQL advisory lock so concurrently starting pods don't race.
func (s *Store) Migrate(ctx context.Context) error {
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
	table := s.t("schema_migrations")
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+table+` (
  version    INTEGER      PRIMARY KEY,
  name       VARCHAR(128) NOT NULL,
  applied_at BIGINT       NOT NULL
)`); err != nil {
		return sqldb.Classify(fmt.Errorf("migrate: %w", err))
	}
	applied := map[int]bool{}
	rows, err := conn.QueryContext(ctx, `SELECT version FROM `+table)
	if err != nil {
		return sqldb.Classify(err)
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return sqldb.Classify(err)
		}
		applied[v] = true
	}
	rows.Close()

	for _, m := range migrations {
		if applied[m.version] {
			continue
		}
		if err := s.apply(ctx, conn, table, m); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) apply(ctx context.Context, conn *sql.Conn, table string, m migration) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return sqldb.Classify(err)
	}
	defer tx.Rollback() //nolint:errcheck
	// Re-check inside the transaction: SQLite has no advisory lock, but its
	// write transactions serialise, so a concurrent process that got here
	// first is visible now.
	var n int
	if err := tx.QueryRowContext(ctx, s.d.Rebind(`SELECT COUNT(*) FROM `+table+` WHERE version = ?`), m.version).Scan(&n); err != nil {
		return sqldb.Classify(err)
	}
	if n > 0 {
		return nil
	}
	for _, stmt := range m.stmts {
		if _, err := tx.ExecContext(ctx, strings.ReplaceAll(stmt, "{p}", s.prefix)); err != nil {
			return sqldb.Classify(fmt.Errorf("migration %d (%s): %w", m.version, m.name, err))
		}
	}
	q := s.d.Rebind(`INSERT INTO ` + table + ` (version, name, applied_at) VALUES (?, ?, ` + s.d.NowMillisExpr() + `)`)
	if _, err := tx.ExecContext(ctx, q, m.version, m.name); err != nil {
		return sqldb.Classify(fmt.Errorf("record migration %d: %w", m.version, err))
	}
	return sqldb.Classify(tx.Commit())
}

// DB exposes the handle for packages that share the state store
// (definitions, admin queries).
func (s *Store) DB() *sql.DB { return s.db }

// Dialect exposes the store's SQL dialect.
func (s *Store) Dialect() sqldb.Dialect { return s.d }

// Prefix exposes the table prefix.
func (s *Store) Prefix() string { return s.prefix }
