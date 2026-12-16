//go:build integration

package integration

import (
	"database/sql"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/xiidea/eztl/internal/adapters/sqldb"
	"github.com/xiidea/eztl/internal/testutil"
)

func postgres(t *testing.T) (*sql.DB, string) {
	t.Helper()
	dsn := os.Getenv(testutil.PostgresDSNEnv)
	if dsn == "" {
		t.Skipf("%s not set", testutil.PostgresDSNEnv)
	}
	db, _, err := sqldb.Open("postgres", dsn, sqldb.PoolConfig{MaxOpenConns: 10, MaxIdleConns: 10})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	return db, dsn
}

const pgPipelineYAML = `
engine:
  http_addr: 127.0.0.1:0
  tick_interval: 200ms
  tick_jitter: 50ms
  max_concurrent_runs: 2
  shutdown_timeout: 10s
store:
  connection: state
  table_prefix: "${PREFIX}"
  lease_ttl: 5s
connections:
  state:     { driver: postgres, dsn: "${PG_DSN}", max_open_conns: 3 }
  source:    { driver: postgres, dsn: "${PG_DSN}", max_open_conns: 2 }
  warehouse: { driver: postgres, dsn: "${PG_DSN}", max_open_conns: 3 }
pipelines:
  - id: pg-orders
    schedule: { interval: 1s }
    batch: { size: 250, buffer: 4, transform_workers: 3, load_workers: 2 }
    retry: { initial_backoff: 20ms, max_backoff: 500ms }
    source:
      type: rdbms
      connection: source
      table: "${SCHEMA}.orders"
      key_columns: [updated_at, id]
      rate_limit: { qps: 50 }
    transforms:
      - type: filter
        rules: [ { field: status, op: in, values: [paid, shipped, refunded] } ]
      - type: mask
        fields: [email]
        strategy: hash
        salt: s
    destination:
      type: rdbms
      connection: warehouse
      table: "${SCHEMA}.orders_dw"
      columns: { order_id: id, email_hash: email, status: status, amount_cents: amount_cents, source_updated_at: updated_at }
      conflict_keys: [order_id]
      version_column: source_updated_at
      run_key_column: etl_run_key
`

// Four replicas against real PostgreSQL: composite keyset incremental
// extraction, parallel loads made safe by version_column, and exactly-once
// extraction accounting across all replicas.
func TestE2E_Postgres_MultiReplica(t *testing.T) {
	db, dsn := postgres(t)
	suffix := rand.Int64N(1_000_000_000)
	schema := fmt.Sprintf("itest_%d", suffix)
	prefix := fmt.Sprintf("itest_%d_", suffix)
	testutil.Exec(t, db,
		`CREATE SCHEMA `+schema,
		`CREATE TABLE `+schema+`.orders (id BIGSERIAL PRIMARY KEY, email TEXT NOT NULL, status TEXT NOT NULL,
		   amount_cents BIGINT NOT NULL, updated_at TIMESTAMPTZ NOT NULL)`,
		`CREATE INDEX ON `+schema+`.orders (updated_at, id)`,
		`CREATE TABLE `+schema+`.orders_dw (order_id BIGINT PRIMARY KEY, email_hash TEXT, status TEXT,
		   amount_cents BIGINT, source_updated_at TIMESTAMPTZ, etl_run_key TEXT)`,
		`INSERT INTO `+schema+`.orders (email, status, amount_cents, updated_at)
		   SELECT 'u'||g||'@x.io', (ARRAY['draft','paid','shipped','refunded'])[1 + g % 4], g * 10,
		          TIMESTAMPTZ '2026-01-01' + g * interval '1 millisecond'
		   FROM generate_series(1, 5000) g`,
	)
	t.Cleanup(func() {
		_, _ = db.Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		for _, tbl := range []string{"leases", "runs", "checkpoints"} {
			_, _ = db.Exec(`DROP TABLE IF EXISTS ` + prefix + tbl)
		}
	})

	env := map[string]string{"PG_DSN": dsn, "SCHEMA": schema, "PREFIX": prefix}
	r := startReplicas(t, pgPipelineYAML, env, 4)

	waitFor(t, 60*time.Second, "initial load", func() (bool, error) {
		n, err := count(db, `SELECT COUNT(*) FROM `+schema+`.orders_dw`)
		return n == 3750, err
	})
	// Upstream updates: rows move to a new status and get a newer updated_at.
	testutil.Exec(t, db, `UPDATE `+schema+`.orders SET status = 'refunded', amount_cents = 0, updated_at = now() WHERE id <= 200`)
	waitFor(t, 60*time.Second, "incremental updates", func() (bool, error) {
		n, err := count(db, `SELECT COUNT(*) FROM `+schema+`.orders_dw WHERE status = 'refunded' AND amount_cents = 0`)
		return n == 200, err
	})
	r.stop(t)

	if n, _ := count(db, `SELECT COUNT(*) FROM `+schema+`.orders_dw`); n != 3800 {
		t.Fatalf("warehouse rows = %d, want 3800 (3750 + 50 former drafts now refunded)", n)
	}
	all := runs(t, db, prefix+"runs", "pg-orders", "$1")
	var totalIn int64
	owners := map[string]bool{}
	for _, rr := range all {
		if rr.attempt != 1 || (rr.status != "succeeded" && rr.status != "interrupted") {
			t.Errorf("unexpected run %+v", rr)
		}
		totalIn += rr.in
		owners[rr.owner] = true
	}
	if totalIn != 5200 {
		t.Fatalf("records extracted across all runs = %d, want exactly 5200", totalIn)
	}
	var hash string
	_ = db.QueryRow(`SELECT email_hash FROM ` + schema + `.orders_dw WHERE order_id = 2`).Scan(&hash)
	if len(hash) != 64 || strings.Contains(hash, "@") {
		t.Fatalf("email not hashed: %q", hash)
	}
	t.Logf("%d runs executed by %d distinct replicas", len(all), len(owners))
}
