//go:build integration

package integration

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/xiidea/eztl/internal/testutil"
)

const pgAttributesYAML = `
engine:
  http_addr: 127.0.0.1:0
  tick_interval: 200ms
  tick_jitter: 50ms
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
  - id: pg-users
    schedule: { interval: 1s }
    batch: { size: 100, buffer: 4, transform_workers: 2, load_workers: 2 }
    retry: { initial_backoff: 20ms, max_backoff: 500ms }
    source:
      type: rdbms
      connection: source
      table: "${SCHEMA}.employees"
      key_columns: [updated_at, id]
    destination:
      type: rdbms
      connection: warehouse
      tables:
        - table: "${SCHEMA}.user_entity"
          columns: { username: username, email: email, first_name: first_name, last_name: last_name, source_updated_at: updated_at }
          values: { tenant_id: MyTenantId, user_type: STUDENT, priority: 3 }
          conflict_keys: [username, tenant_id]
          version_column: source_updated_at
        - table: "${SCHEMA}.user_attribute"
          columns: { username: username, source_updated_at: updated_at }
          values: { tenant_id: MyTenantId }
          attributes:
            fields: { dept: department, job_status: job_status, emp_pin: pin }
          conflict_keys: [username, tenant_id, name]
          version_column: source_updated_at
`

// One source row fans out (with static tenant and type values, and a
// composite tenant key) to an entity table and a key/value attribute table
// (with a foreign key between them) in one transaction, across two replicas
// with parallel loads. Cleared attributes become NULL values.
func TestE2E_Postgres_EntityAttributes(t *testing.T) {
	db, dsn := postgres(t)
	suffix := rand.Int64N(1_000_000_000)
	schema := fmt.Sprintf("itest_attr_%d", suffix)
	prefix := fmt.Sprintf("itest_attr_%d_", suffix)
	testutil.Exec(t, db,
		`CREATE SCHEMA `+schema,
		`CREATE TABLE `+schema+`.employees (id BIGSERIAL PRIMARY KEY, username TEXT NOT NULL UNIQUE, email TEXT,
		   first_name TEXT, last_name TEXT, department TEXT, job_status TEXT, pin INTEGER, updated_at TIMESTAMPTZ NOT NULL)`,
		`CREATE TABLE `+schema+`.user_entity (username TEXT NOT NULL, tenant_id TEXT NOT NULL, email TEXT, first_name TEXT,
		   last_name TEXT, user_type TEXT NOT NULL, priority INTEGER, source_updated_at TIMESTAMPTZ, PRIMARY KEY (username, tenant_id))`,
		`CREATE TABLE `+schema+`.user_attribute (username TEXT NOT NULL, tenant_id TEXT NOT NULL,
		   name TEXT NOT NULL, value TEXT, source_updated_at TIMESTAMPTZ, PRIMARY KEY (username, tenant_id, name),
		   FOREIGN KEY (username, tenant_id) REFERENCES `+schema+`.user_entity (username, tenant_id))`,
		`INSERT INTO `+schema+`.employees (username, email, first_name, last_name, department, job_status, pin, updated_at)
		   SELECT 'user'||g, 'user'||g||'@x.io', 'First'||g, 'Last'||g, (ARRAY['Ops','IT','HR'])[1 + g % 3],
		          'active', 1000 + g, TIMESTAMPTZ '2026-01-01' + g * interval '1 millisecond'
		   FROM generate_series(1, 1000) g`,
	)
	t.Cleanup(func() {
		_, _ = db.Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		for _, tbl := range []string{"leases", "runs", "checkpoints"} {
			_, _ = db.Exec(`DROP TABLE IF EXISTS ` + prefix + tbl)
		}
	})

	env := map[string]string{"PG_DSN": dsn, "SCHEMA": schema, "PREFIX": prefix}
	r := startReplicas(t, pgAttributesYAML, env, 2)
	waitFor(t, 60*time.Second, "initial load", func() (bool, error) {
		n, err := count(db, `SELECT COUNT(*) FROM `+schema+`.user_attribute`)
		return n == 3000, err
	})
	testutil.Exec(t, db, `UPDATE `+schema+`.employees SET department = NULL, job_status = 'left', updated_at = now() WHERE id <= 50`)
	waitFor(t, 60*time.Second, "cleared attributes", func() (bool, error) {
		n, err := count(db, `SELECT COUNT(*) FROM `+schema+`.user_attribute WHERE name = 'dept' AND value IS NULL`)
		return n == 50, err
	})
	r.stop(t)

	if n, _ := count(db, `SELECT COUNT(*) FROM `+schema+`.user_entity WHERE tenant_id = 'MyTenantId' AND user_type = 'STUDENT' AND priority = 3`); n != 1000 {
		t.Fatalf("entities with static values = %d", n)
	}
	if n, _ := count(db, `SELECT COUNT(*) FROM `+schema+`.user_attribute WHERE name = 'job_status' AND value = 'left'`); n != 50 {
		t.Fatalf("job_status=left rows = %d", n)
	}
	var pin string
	_ = db.QueryRow(`SELECT value FROM ` + schema + `.user_attribute WHERE username = 'user7' AND name = 'emp_pin'`).Scan(&pin)
	if pin != "1007" {
		t.Fatalf("emp_pin = %q", pin)
	}
}
