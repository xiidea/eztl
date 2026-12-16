// Package testutil provides shared fixtures for unit and integration tests.
package testutil

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiidea/eztl/internal/adapters/sqldb"
	"github.com/xiidea/eztl/internal/adapters/store/sqlstore"
	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/ports"
)

// PostgresDSNEnv enables PostgreSQL-backed variants of store tests.
const PostgresDSNEnv = "ETL_TEST_POSTGRES_DSN"

// Logger is silent unless ETL_TEST_LOG=1.
func Logger() *slog.Logger {
	if os.Getenv("ETL_TEST_LOG") == "1" {
		return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// SQLiteDSN returns a file-backed SQLite DSN tuned for concurrent access
// (WAL, busy timeout, IMMEDIATE transactions).
func SQLiteDSN(t testing.TB) string {
	return SQLiteDSNAt(filepath.Join(t.TempDir(), "etl.db"))
}

// SQLiteDSNAt builds a tuned DSN for a specific file.
func SQLiteDSNAt(path string) string {
	return "file:" + path + "?_pragma=busy_timeout(20000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate"
}

// OpenSQLite opens a fresh SQLite database.
func OpenSQLite(t testing.TB) *sql.DB {
	t.Helper()
	db, _, err := sqldb.Open("sqlite", SQLiteDSN(t), sqldb.PoolConfig{MaxOpenConns: 8, MaxIdleConns: 8})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// NamedStore is a migrated store plus its handle, for table-driven tests.
type NamedStore struct {
	Name    string
	Store   *sqlstore.Store
	DB      *sql.DB
	Dialect sqldb.Dialect
}

// Stores returns a SQLite store and, when ETL_TEST_POSTGRES_DSN is set, a
// PostgreSQL store using a unique table prefix (tests don't interfere).
func Stores(t testing.TB) []NamedStore {
	t.Helper()
	out := []NamedStore{SQLiteStore(t)}
	if dsn := os.Getenv(PostgresDSNEnv); dsn != "" {
		out = append(out, PostgresStore(t, dsn))
	}
	return out
}

// SQLiteStore returns a migrated SQLite-backed store.
func SQLiteStore(t testing.TB) NamedStore {
	t.Helper()
	db := OpenSQLite(t)
	d, _ := sqldb.DialectFor("sqlite")
	return migrate(t, "sqlite", db, d, "etl_")
}

// PostgresStore returns a migrated PostgreSQL store with a random prefix.
func PostgresStore(t testing.TB, dsn string) NamedStore {
	t.Helper()
	db, d, err := sqldb.Open("postgres", dsn, sqldb.PoolConfig{MaxOpenConns: 20, MaxIdleConns: 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	prefix := fmt.Sprintf("t%d_", rand.Int64N(1_000_000_000))
	ns := migrate(t, "postgres", db, d, prefix)
	t.Cleanup(func() {
		for _, tbl := range []string{"leases", "runs", "checkpoints"} {
			_, _ = db.Exec("DROP TABLE IF EXISTS " + prefix + tbl)
		}
	})
	return ns
}

func migrate(t testing.TB, name string, db *sql.DB, d sqldb.Dialect, prefix string) NamedStore {
	t.Helper()
	st, err := sqlstore.New(db, d, prefix)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate %s: %v", name, err)
	}
	return NamedStore{Name: name, Store: st, DB: db, Dialect: d}
}

// Conns is a simple ports.ConnectionProvider.
type Conns map[string]ports.SQLConn

func (c Conns) SQL(name string) (ports.SQLConn, error) {
	conn, ok := c[name]
	if !ok {
		return ports.SQLConn{}, fmt.Errorf("unknown connection %q", name)
	}
	return conn, nil
}

func (c Conns) HTTP(name string) (ports.HTTPConn, error) {
	return ports.HTTPConn{}, fmt.Errorf("unknown http connection %q", name)
}

// MemSource is an in-memory source over a fixed record set. Cursor = next index.
type MemSource struct {
	Records   []domain.Record
	BatchSize int
	Scope     domain.CursorScope
	Delay     time.Duration

	mu     sync.Mutex
	opens  []domain.Cursor
	pulled int64 // batches handed out
}

func (s *MemSource) CursorScope() domain.CursorScope { return s.Scope }

// Opens returns the cursors each Open was called with.
func (s *MemSource) Opens() []domain.Cursor {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]domain.Cursor(nil), s.opens...)
}

// Pulled returns the number of batches extracted so far.
func (s *MemSource) Pulled() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pulled
}

func (s *MemSource) Open(_ context.Context, from domain.Cursor) (ports.Stream, error) {
	s.mu.Lock()
	s.opens = append(s.opens, from)
	s.mu.Unlock()
	pos := 0
	if from != "" {
		n, err := strconv.Atoi(string(from))
		if err != nil {
			return nil, domain.Permanent(err)
		}
		pos = n
	}
	return &memStream{s: s, pos: pos}, nil
}

type memStream struct {
	s   *MemSource
	pos int
}

func (m *memStream) Close() error { return nil }

func (m *memStream) Next(ctx context.Context) (domain.Batch, error) {
	if m.s.Delay > 0 {
		select {
		case <-time.After(m.s.Delay):
		case <-ctx.Done():
			return domain.Batch{}, ctx.Err()
		}
	}
	if m.pos >= len(m.s.Records) {
		return domain.Batch{}, io.EOF
	}
	end := min(m.pos+m.s.BatchSize, len(m.s.Records))
	recs := make([]domain.Record, 0, end-m.pos)
	for _, r := range m.s.Records[m.pos:end] {
		recs = append(recs, r.Clone())
	}
	m.pos = end
	m.s.mu.Lock()
	m.s.pulled++
	m.s.mu.Unlock()
	return domain.Batch{Records: recs, Cursor: domain.Cursor(strconv.Itoa(end))}, nil
}

// Records builds n records {id: i, name: "name-i", amount: i*1.5}.
func Records(n int) []domain.Record {
	out := make([]domain.Record, n)
	for i := range out {
		out[i] = domain.Record{"id": int64(i), "name": "name-" + strconv.Itoa(i), "amount": float64(i) * 1.5}
	}
	return out
}

// MemDest is an in-memory idempotent destination keyed by record "id".
type MemDest struct {
	Delay func(seq int64) time.Duration
	// FailWith, if set, is consulted before each write.
	FailWith func(wb domain.WriteBatch, call int) error

	mu       sync.Mutex
	rows     map[string]domain.Record
	calls    int
	writes   []domain.WriteBatch // successful writes (records omitted)
	inflight int
	maxInfl  int
}

// NewMemDest creates an empty destination.
func NewMemDest() *MemDest { return &MemDest{rows: map[string]domain.Record{}} }

func (d *MemDest) Write(ctx context.Context, wb domain.WriteBatch) error {
	d.mu.Lock()
	d.calls++
	call := d.calls
	d.inflight++
	d.maxInfl = max(d.maxInfl, d.inflight)
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		d.inflight--
		d.mu.Unlock()
	}()
	if d.Delay != nil {
		select {
		case <-time.After(d.Delay(wb.Seq)):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if d.FailWith != nil {
		if err := d.FailWith(wb, call); err != nil {
			return err
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, r := range wb.Records {
		d.rows[fmt.Sprint(r["id"])] = r.Clone()
	}
	meta := wb
	meta.Records = nil
	d.writes = append(d.writes, meta)
	return nil
}

// Len returns the number of distinct rows.
func (d *MemDest) Len() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.rows)
}

// Has reports whether a row with this id exists.
func (d *MemDest) Has(id any) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.rows[fmt.Sprint(id)]
	return ok
}

// Row returns a stored row.
func (d *MemDest) Row(id any) domain.Record {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.rows[fmt.Sprint(id)]
}

// Writes returns metadata of successful writes, in completion order.
func (d *MemDest) Writes() []domain.WriteBatch {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]domain.WriteBatch(nil), d.writes...)
}

// MaxInflight returns the peak number of concurrent Write calls.
func (d *MemDest) MaxInflight() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.maxInfl
}

// Exec runs statements, failing the test on error.
func Exec(t testing.TB, db *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if strings.TrimSpace(s) == "" {
			continue
		}
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("exec %q: %v", s, err)
		}
	}
}

// CountRows returns SELECT COUNT(*) of a table.
func CountRows(t testing.TB, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
