package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiidea/eztl/internal/adapters/sqldb"
	"github.com/xiidea/eztl/internal/testutil"
)

func openFile(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, _, err := sqldb.Open("sqlite", testutil.SQLiteDSNAt(path), sqldb.PoolConfig{MaxOpenConns: 4, MaxIdleConns: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func seedOrders(t *testing.T, db *sql.DB, from, to int) {
	t.Helper()
	tx, _ := db.Begin()
	for i := from; i <= to; i++ {
		status := []string{"draft", "paid", "shipped", "refunded"}[i%4]
		if _, err := tx.Exec(`INSERT INTO orders (id, email, status, amount) VALUES (?, ?, ?, ?)`,
			i, fmt.Sprintf("user%d@example.com", i), status, fmt.Sprintf("%d.50", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

const rdbmsPipelineYAML = `
engine:
  http_addr: 127.0.0.1:0
  tick_interval: 200ms
  tick_jitter: 50ms
  max_concurrent_runs: 2
  shutdown_timeout: 5s
store:
  connection: state
  lease_ttl: 5s
connections:
  state:     { driver: sqlite, dsn: "${STATE_DSN}", max_open_conns: 4 }
  source:    { driver: sqlite, dsn: "${SOURCE_DSN}", max_open_conns: 2 }
  warehouse: { driver: sqlite, dsn: "${WAREHOUSE_DSN}", max_open_conns: 2 }
pipelines:
  - id: orders
    schedule: { interval: 1s }
    batch: { size: 50, buffer: 3, transform_workers: 3, load_workers: 1 }
    retry: { initial_backoff: 10ms, max_backoff: 200ms }
    source:
      type: rdbms
      connection: source
      table: orders
      key_columns: [id]
    transforms:
      - type: cast
        fields: { amount: { type: float } }
      - type: filter
        rules: [ { field: status, op: ne, value: draft } ]
      - type: mask
        fields: [email]
        strategy: partial
        keep_last: 6
      - type: rename
        mapping: { amount: amount_usd }
    destination:
      type: rdbms
      connection: warehouse
      table: orders
      columns: { id: id, email: email, status: status, amount: amount_usd }
      conflict_keys: [id]
      run_key_column: etl_run_key
      chunk_size: 20
`

// Three replicas share one state store; every source row must be extracted
// exactly once across all runs and replicas, and incremental rows picked up.
func TestE2E_RDBMSToRDBMS_MultiReplica_SQLite(t *testing.T) {
	dir := t.TempDir()
	src := openFile(t, filepath.Join(dir, "source.db"))
	wh := openFile(t, filepath.Join(dir, "warehouse.db"))
	state := openFile(t, filepath.Join(dir, "state.db"))
	testutil.Exec(t, src, `CREATE TABLE orders (id INTEGER PRIMARY KEY, email TEXT, status TEXT, amount TEXT)`)
	testutil.Exec(t, wh, `CREATE TABLE orders (id INTEGER PRIMARY KEY, email TEXT, status TEXT, amount REAL, etl_run_key TEXT)`)
	seedOrders(t, src, 1, 1000)

	env := map[string]string{
		"STATE_DSN":     testutil.SQLiteDSNAt(filepath.Join(dir, "state.db")),
		"SOURCE_DSN":    testutil.SQLiteDSNAt(filepath.Join(dir, "source.db")),
		"WAREHOUSE_DSN": testutil.SQLiteDSNAt(filepath.Join(dir, "warehouse.db")),
	}
	r := startReplicas(t, rdbmsPipelineYAML, env, 3)

	waitFor(t, 20*time.Second, "initial load", func() (bool, error) {
		n, err := count(wh, `SELECT COUNT(*) FROM orders`)
		return n == 750, err
	})
	seedOrders(t, src, 1001, 1100) // new rows arrive upstream
	waitFor(t, 20*time.Second, "incremental load", func() (bool, error) {
		n, err := count(wh, `SELECT COUNT(*) FROM orders`)
		return n == 825, err
	})
	r.stop(t)

	var email string
	var amount float64
	if err := wh.QueryRow(`SELECT email, amount FROM orders WHERE id = 1001`).Scan(&email, &amount); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(email, "le.com") || !strings.HasPrefix(email, "****") || amount != 1001.5 {
		t.Fatalf("transform chain not applied: email=%q amount=%v", email, amount)
	}

	all := runs(t, state, "etl_runs", "orders", "?")
	var totalIn int64
	owners := map[string]bool{}
	for _, rr := range all {
		if rr.status != "succeeded" && rr.status != "interrupted" {
			t.Errorf("unexpected run %+v", rr)
		}
		if rr.attempt != 1 {
			t.Errorf("run %s needed %d attempts", rr.key, rr.attempt)
		}
		totalIn += rr.in
		owners[rr.owner] = true
	}
	if totalIn != 1100 {
		t.Fatalf("records extracted across all runs = %d, want exactly 1100 (no double extraction)", totalIn)
	}
	t.Logf("%d runs executed by %d distinct replicas", len(all), len(owners))

	var cursor string
	_ = state.QueryRow(`SELECT cursor_value FROM etl_checkpoints WHERE pipeline_id = 'orders'`).Scan(&cursor)
	keys, err := sqldb.DecodeValues(cursor)
	if err != nil || keys[0] != int64(1100) {
		t.Fatalf("checkpoint cursor %q -> %v (%v)", cursor, keys, err)
	}
}

const restPipelineYAML = `
engine:
  instance_id: once-runner
  shutdown_timeout: 5s
store:
  connection: state
connections:
  state:     { driver: sqlite, dsn: "${STATE_DSN}" }
  warehouse: { driver: sqlite, dsn: "${WAREHOUSE_DSN}" }
pipelines:
  - id: products
    schedule: { cron: "0 * * * *" }
    retry: { initial_backoff: 10ms, max_backoff: 100ms }
    source:
      type: rest
      url: "${API_URL}/products"
      auth: { type: header, header: X-Api-Key, value: "${API_KEY}" }
      records_path: data
      pagination: { type: page, page_param: page, size_param: size, page_size: 10 }
      rate_limit: { qps: 100 }
    transforms:
      - type: select
        fields: [sku, price, active]
      - type: cast
        fields:
          price: { type: float }
          active: { type: bool, default: true }
    destination:
      type: rdbms
      connection: warehouse
      table: products
      columns: { sku: sku, price: price, active: active }
      conflict_keys: [sku]
`

func TestE2E_RESTToRDBMS_Once_SQLite(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "k3y" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if calls.Add(1) == 2 { // transient upstream hiccup mid-pagination
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		size, _ := strconv.Atoi(r.URL.Query().Get("size"))
		var items []map[string]any
		for i := (page - 1) * size; i < min(page*size, 45); i++ {
			item := map[string]any{"sku": fmt.Sprintf("SKU-%03d", i), "price": fmt.Sprintf("%d.99", i), "internal": "drop-me"}
			if i%5 != 0 {
				item["active"] = i%2 == 0
			}
			items = append(items, item)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": items})
	}))
	defer api.Close()

	dir := t.TempDir()
	wh := openFile(t, filepath.Join(dir, "warehouse.db"))
	state := openFile(t, filepath.Join(dir, "state.db"))
	testutil.Exec(t, wh, `CREATE TABLE products (sku TEXT PRIMARY KEY, price REAL, active BOOLEAN)`)
	env := map[string]string{
		"STATE_DSN":     testutil.SQLiteDSNAt(filepath.Join(dir, "state.db")),
		"WAREHOUSE_DSN": testutil.SQLiteDSNAt(filepath.Join(dir, "warehouse.db")),
		"API_URL":       api.URL, "API_KEY": "k3y",
	}
	a := newApp(t, restPipelineYAML, env, "once-runner")
	defer a.Close()
	if err := a.Run(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if n, _ := count(wh, `SELECT COUNT(*) FROM products`); n != 45 {
		t.Fatalf("products=%d", n)
	}
	var price float64
	var active bool
	_ = wh.QueryRow(`SELECT price, active FROM products WHERE sku = 'SKU-010'`).Scan(&price, &active)
	if price != 10.99 || !active {
		t.Fatalf("price=%v active=%v", price, active)
	}
	rs := runs(t, state, "etl_runs", "products", "?")
	if len(rs) != 1 || rs[0].status != "succeeded" || rs[0].out != 45 {
		t.Fatalf("runs: %+v", rs)
	}

	// Running again for the same slot is a no-op (idempotent run key).
	before := calls.Load()
	a2 := newApp(t, restPipelineYAML, env, "another-pod")
	defer a2.Close()
	if err := a2.Run(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != before {
		t.Fatal("same slot executed twice")
	}
}
