// Package integration runs the engine end-to-end through the real
// composition root (config -> registry -> adapters -> scheduler).
//
// SQLite tests always run. PostgreSQL tests need `-tags integration` and
// ETL_TEST_POSTGRES_DSN (see Makefile `test-integration`).
package integration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/xiidea/eztl/internal/app"
	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/testutil"
)

// replicas runs n independent App instances (as separate pods would) that
// share the same configuration and state store.
type replicas struct {
	cancel context.CancelFunc
	wg     sync.WaitGroup
	errs   chan error
}

func startReplicas(t *testing.T, yaml string, env map[string]string, n int) *replicas {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &replicas{cancel: cancel, errs: make(chan error, n)}
	for i := range n {
		a := newApp(t, yaml, env, fmt.Sprintf("pod-%d", i))
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			defer a.Close()
			if err := a.Run(ctx, false); err != nil {
				r.errs <- err
			}
		}()
	}
	t.Cleanup(func() { r.stop(t) })
	return r
}

// stop sends the equivalent of SIGTERM to every replica and waits for drain.
func (r *replicas) stop(t *testing.T) {
	t.Helper()
	r.cancel()
	r.wg.Wait()
	select {
	case err := <-r.errs:
		t.Errorf("replica exited with error: %v", err)
	default:
	}
}

func newApp(t *testing.T, yaml string, env map[string]string, instance string) *app.App {
	t.Helper()
	lookup := func(k string) (string, bool) {
		if k == "ETL_INSTANCE_ID" {
			return instance, true
		}
		v, ok := env[k]
		return v, ok
	}
	cfg, err := config.Parse([]byte(yaml), lookup)
	if err != nil {
		t.Fatal(err)
	}
	a, err := app.New(cfg, app.DefaultRegistry(), testutil.Logger().With("instance", instance))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() (bool, error)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last error
	for time.Now().Before(deadline) {
		ok, err := cond()
		if ok {
			return
		}
		last = err
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s (last error: %v)", what, last)
}

func count(db *sql.DB, q string, args ...any) (int, error) {
	var n int
	err := db.QueryRow(q, args...).Scan(&n)
	return n, err
}

type runRow struct {
	key, status, owner string
	attempt            int
	in, out            int64
}

func runs(t *testing.T, db *sql.DB, table, pipeline, ph string) []runRow {
	t.Helper()
	rows, err := db.Query(fmt.Sprintf(`SELECT run_key, status, owner, attempt, records_in, records_out FROM %s WHERE pipeline_id = %s ORDER BY run_key`, table, ph), pipeline)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []runRow
	for rows.Next() {
		var r runRow
		if err := rows.Scan(&r.key, &r.status, &r.owner, &r.attempt, &r.in, &r.out); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	return out
}
