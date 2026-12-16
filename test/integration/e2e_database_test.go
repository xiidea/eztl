package integration

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiidea/eztl/internal/app"
	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/platform/secrets"
	"github.com/xiidea/eztl/internal/service"
	"github.com/xiidea/eztl/internal/testutil"
)

const dbWorkerYAML = `
engine:
  http_addr: 127.0.0.1:0
  tick_interval: 200ms
  tick_jitter: 50ms
  shutdown_timeout: 5s
store:
  connection: state
  lease_ttl: 5s
definitions:
  source: database
  poll_interval: 500ms
connections:
  state: { type: sqlite, dsn: "${STATE_DSN}" }
`

const dbDefinitionsYAML = `
connections:
  catalog:
    type: http
    description: Product catalogue API
    base_url: "${API_URL}/api"
    auth: { type: bearer, token: "${API_TOKEN}" }
    rate_limit: { qps: 200 }
  warehouse:
    type: sqlite
    dsn: "${WAREHOUSE_DSN}"
pipelines:
  - id: products
    description: Catalogue to warehouse
    schedule: { interval: 1s }
    retry: { initial_backoff: 10ms, max_backoff: 100ms }
    source:
      type: rest
      connection: catalog
      path: /products
      records_path: data
      pagination: { type: page, page_param: page, size_param: size, page_size: 10 }
    destination:
      type: rdbms
      connection: warehouse
      table: products
      columns: { sku: sku, price: price }
      conflict_keys: [sku]
`

func TestE2E_DatabaseDefinitions_HotReloadAndManualRun(t *testing.T) {
	var priceBump atomic.Int64
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok-42" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		size, _ := strconv.Atoi(r.URL.Query().Get("size"))
		var items []map[string]any
		for i := (page - 1) * size; i < min(page*size, 25); i++ {
			items = append(items, map[string]any{"sku": fmt.Sprintf("SKU-%02d", i), "price": float64(i) + float64(priceBump.Load())})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": items})
	}))
	defer api.Close()

	dir := t.TempDir()
	wh := openFile(t, filepath.Join(dir, "warehouse.db"))
	testutil.Exec(t, wh, `CREATE TABLE products (sku TEXT PRIMARY KEY, price REAL, etl_run TEXT)`)
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	keys, _ := secrets.NewKeyring("k1", map[string][]byte{"k1": k})
	env := map[string]string{
		"STATE_DSN":     testutil.SQLiteDSNAt(filepath.Join(dir, "state.db")),
		"WAREHOUSE_DSN": testutil.SQLiteDSNAt(filepath.Join(dir, "warehouse.db")),
		"API_URL":       api.URL, "API_TOKEN": "tok-42",
	}
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }

	// Workers first (they migrate the store), then import like `eztl import`.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var apps []*app.App
	var wg sync.WaitGroup
	for i := range 2 {
		cfg, err := config.Parse([]byte(dbWorkerYAML), func(k string) (string, bool) {
			if k == "ETL_INSTANCE_ID" {
				return fmt.Sprintf("pod-%d", i), true
			}
			return lookup(k)
		})
		if err != nil {
			t.Fatal(err)
		}
		a, err := app.New(cfg, app.DefaultRegistry(), testutil.Logger(), app.Options{Version: "test", Keys: keys})
		if err != nil {
			t.Fatal(err)
		}
		if err := a.WaitForStore(ctx); err != nil {
			t.Fatal(err)
		}
		apps = append(apps, a)
	}
	svc := &service.Service{Repo: apps[0].Repo, Registry: app.DefaultRegistry(), FileConns: map[string]config.ConnectionConfig{"state": {}}, Log: testutil.Logger()}
	defs, err := config.ParseDefinitions([]byte(dbDefinitionsYAML), lookup)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := svc.Import(ctx, defs, "test", true); err != nil || len(res.Created) != 3 {
		t.Fatalf("dry run: %+v %v", res, err)
	}
	if n, _ := count(wh, `SELECT COUNT(*) FROM products`); n != 0 {
		t.Fatal("dry run wrote data")
	}
	if _, err := svc.Import(ctx, defs, "test", false); err != nil {
		t.Fatal(err)
	}
	for _, a := range apps {
		wg.Add(1)
		go func() { defer wg.Done(); defer a.Close(); _ = a.Run(ctx, false) }()
	}

	waitFor(t, 20*time.Second, "initial load via http connection", func() (bool, error) {
		n, err := count(wh, `SELECT COUNT(*) FROM products`)
		return n == 25, err
	})
	waitFor(t, 10*time.Second, "both workers heartbeating", func() (bool, error) {
		in, err := apps[0].Store.Instances(ctx, time.Minute)
		return len(in) == 2, err
	})

	// Hot reload: add a run-key column to the destination; no restart.
	rec, err := apps[0].Repo.GetPipeline(ctx, "products")
	if err != nil {
		t.Fatal(err)
	}
	spec := rec.Spec
	spec.Destination.Options["run_key_column"] = "etl_run"
	if _, err := apps[0].Repo.UpdatePipeline(ctx, spec, spec.Description, rec.Version, "test"); err != nil {
		t.Fatal(err)
	}
	rev, _ := apps[0].Repo.Revision(ctx)
	waitFor(t, 10*time.Second, "workers applied new revision", func() (bool, error) {
		return apps[0].Revision() == rev && apps[1].Revision() == rev, nil
	})
	priceBump.Store(100)
	waitFor(t, 20*time.Second, "new definition in effect", func() (bool, error) {
		n, err := count(wh, `SELECT COUNT(*) FROM products WHERE etl_run IS NOT NULL AND price >= 100`)
		return n == 25, err
	})

	// Manual run of a disabled-schedule pipeline is still served by the lease holder.
	id, err := apps[0].Store.CreateRunRequest(ctx, "products", "alice", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "manual run served", func() (bool, error) {
		v, _, err := apps[0].Store.GetRunRequest(ctx, id)
		return v.Status == domain.RunRequestDone && v.RunKey != "", err
	})

	cancel()
	wg.Wait()
	state := openFile(t, filepath.Join(dir, "state.db"))
	if n, err := count(state, `SELECT COUNT(*) FROM etl_instances`); err != nil || n != 0 {
		t.Fatalf("clean shutdown must remove heartbeats, got %d (%v)", n, err)
	}
}
