package app

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiidea/eztl/internal/adapters/sqldb"
	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/testutil"
)

// A read-only connection must be enforced by the database itself: reads work,
// every write is refused, even if some code path tried to write through it.
func TestReadOnlyConnectionsCannotWrite(t *testing.T) {
	ctx := context.Background()
	type target struct{ name, dialect, dsn, table string }
	sqlitePath := filepath.Join(t.TempDir(), "ro.db")
	targets := []target{{"sqlite", "sqlite", testutil.SQLiteDSNAt(sqlitePath), "items"}}
	if pg := os.Getenv(testutil.PostgresDSNEnv); pg != "" {
		table := fmt.Sprintf("ro_test_%d", rand.Int64N(1_000_000))
		targets = append(targets, target{"postgres-url", "postgres", pg, table})
		// The same database through a keyword/value DSN.
		if kv := keywordDSN(pg); kv != "" {
			targets = append(targets, target{"postgres-keyword", "postgres", kv, table})
		}
	}
	for _, tg := range targets {
		t.Run(tg.name, func(t *testing.T) {
			rw, _, err := sqldb.Open(tg.dialect, tg.dsn, sqldb.PoolConfig{MaxOpenConns: 2})
			if err != nil {
				t.Fatal(err)
			}
			defer rw.Close()
			testutil.Exec(t, rw, "CREATE TABLE IF NOT EXISTS "+tg.table+" (id INTEGER PRIMARY KEY)",
				"DELETE FROM "+tg.table, "INSERT INTO "+tg.table+" VALUES (1)")
			t.Cleanup(func() { _, _ = rw.Exec("DROP TABLE IF EXISTS " + tg.table) })

			cc := config.ConnectionConfig{Type: tg.dialect, DSN: tg.dsn, ReadOnly: true}
			cc.Normalize()
			h, err := openHandle("ro", "ro@x", cc)
			if err != nil {
				t.Fatal(err)
			}
			defer h.close()
			if !h.sql.ReadOnly {
				t.Fatal("handle must be marked read-only")
			}
			var n int
			if err := h.sql.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tg.table).Scan(&n); err != nil || n != 1 {
				t.Fatalf("read through read-only connection: %d %v", n, err)
			}
			for _, stmt := range []string{
				"INSERT INTO " + tg.table + " VALUES (2)",
				"UPDATE " + tg.table + " SET id = 3",
				"DELETE FROM " + tg.table,
			} {
				if _, err := h.sql.DB.ExecContext(ctx, stmt); err == nil {
					t.Fatalf("%q succeeded through a read-only connection", stmt)
				} else if !strings.Contains(strings.ToLower(err.Error()), "read-only") && !strings.Contains(strings.ToLower(err.Error()), "readonly") {
					t.Logf("%q refused: %v", stmt, err)
				}
			}
		})
	}
}

// keywordDSN converts postgres://user:pass@host:port/db?sslmode=x to key=value form.
func keywordDSN(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	pw, _ := u.User.Password()
	parts := []string{"host=" + u.Hostname(), "port=" + u.Port(), "user=" + u.User.Username(),
		"password=" + pw, "dbname=" + strings.TrimPrefix(u.Path, "/")}
	for k, v := range u.Query() {
		parts = append(parts, k+"="+v[0])
	}
	return strings.Join(parts, " ")
}

func TestHTTPConnectionSendsSecretHeadersAndQuery(t *testing.T) {
	cc := config.ConnectionConfig{Type: "http", BaseURL: "https://api.example.com/v1",
		Headers: map[string]string{"X-Client": "eztl"}, Query: map[string]string{"tenant": "7"},
		SecretHeaders: map[string]string{"X-Api-Key": "k-123"}, SecretQuery: map[string]string{"api_key": "q-456"}}
	cc.Normalize()
	if err := cc.Validate(); err != nil {
		t.Fatal(err)
	}
	hc, tr, err := OpenHTTP("api", cc)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.CloseIdleConnections()
	if hc.Headers.Get("X-Api-Key") != "k-123" || hc.Headers.Get("X-Client") != "eztl" {
		t.Fatalf("headers %v", hc.Headers)
	}
	if hc.Query.Get("api_key") != "q-456" || hc.Query.Get("tenant") != "7" {
		t.Fatalf("query %v", hc.Query)
	}
	if !hc.ReadOnly {
		t.Fatal("http connections are read-only")
	}
}

func TestSecretHeaderValidation(t *testing.T) {
	bad := []config.ConnectionConfig{
		{Type: "http", BaseURL: "https://x", SecretHeaders: map[string]string{"Bad Header": "v"}},
		{Type: "http", BaseURL: "https://x", SecretHeaders: map[string]string{"X-Key": ""}},
		{Type: "http", BaseURL: "https://x", Headers: map[string]string{"x-key": "a"}, SecretHeaders: map[string]string{"X-Key": "b"}},
		{Type: "http", BaseURL: "https://x", Query: map[string]string{"k": "a"}, SecretQuery: map[string]string{"k": "b"}},
		{Type: "postgres", DSN: "x", SecretHeaders: map[string]string{"X-Key": "v"}},
	}
	for i, c := range bad {
		c.Normalize()
		if c.Validate() == nil {
			t.Errorf("case %d: expected an error", i)
		}
	}
}
