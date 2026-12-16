package rdbmssource_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/xiidea/eztl/internal/adapters/source/rdbmssource"
	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/ports"
	"github.com/xiidea/eztl/internal/testutil"
)

func setup(t *testing.T, n int) ports.BuildContext {
	t.Helper()
	db := testutil.OpenSQLite(t)
	testutil.Exec(t, db, `CREATE TABLE orders (id INTEGER PRIMARY KEY, tenant TEXT NOT NULL, amount REAL, note BLOB)`)
	for i := 1; i <= n; i++ {
		tenant := "a"
		if i%2 == 0 {
			tenant = "b"
		}
		testutil.Exec(t, db, fmt.Sprintf(`INSERT INTO orders VALUES (%d, '%s', %d.5, x'6869')`, i, tenant, i))
	}
	return ports.BuildContext{BatchSize: 4, Connections: testutil.Conns{"src": {Name: "src", Dialect: "sqlite", DB: db}}}
}

func drain(t *testing.T, s ports.Source, from domain.Cursor) ([]domain.Record, []domain.Cursor) {
	t.Helper()
	st, err := s.Open(context.Background(), from)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var recs []domain.Record
	var curs []domain.Cursor
	for {
		b, err := st.Next(context.Background())
		if errors.Is(err, io.EOF) {
			return recs, curs
		}
		if err != nil {
			t.Fatal(err)
		}
		recs = append(recs, b.Records...)
		curs = append(curs, b.Cursor)
	}
}

func TestKeysetPaginatesAndResumes(t *testing.T) {
	bc := setup(t, 10)
	src, err := rdbmssource.New(bc, map[string]any{"connection": "src", "table": "orders", "key_columns": []any{"id"}, "columns": []any{"tenant", "amount", "note"}})
	if err != nil {
		t.Fatal(err)
	}
	if src.CursorScope() != domain.ScopePipeline {
		t.Fatal("keyset should be pipeline-scoped")
	}
	recs, curs := drain(t, src, "")
	if len(recs) != 10 || len(curs) != 3 {
		t.Fatalf("records=%d batches=%d", len(recs), len(curs))
	}
	if recs[0]["id"] != int64(1) || recs[9]["id"] != int64(10) || recs[0]["note"] != "hi" {
		t.Fatalf("unexpected rows: %v .. %v", recs[0], recs[9])
	}
	// Resume from the cursor after the first batch (ids 1..4).
	rest, _ := drain(t, src, curs[0])
	if len(rest) != 6 || rest[0]["id"] != int64(5) {
		t.Fatalf("resume: %d rows, first=%v", len(rest), rest[0])
	}
	// Incremental: nothing new after the final cursor.
	if none, _ := drain(t, src, curs[len(curs)-1]); len(none) != 0 {
		t.Fatalf("expected no rows, got %d", len(none))
	}
}

func TestCompositeKeysetWithWhere(t *testing.T) {
	bc := setup(t, 9)
	src, err := rdbmssource.New(bc, map[string]any{
		"connection": "src", "table": "orders", "key_columns": []any{"tenant", "id"}, "where": "amount > 2", "batch_size": 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	recs, _ := drain(t, src, "")
	var got []string
	for _, r := range recs {
		got = append(got, fmt.Sprint(r["tenant"], r["id"]))
	}
	want := "[a3 a5 a7 a9 b2 b4 b6 b8]"
	if fmt.Sprint(got) != want {
		t.Fatalf("got %v want %s", got, want)
	}
}

func TestOffsetMode(t *testing.T) {
	bc := setup(t, 7)
	src, err := rdbmssource.New(bc, map[string]any{"connection": "src", "table": "orders", "key_columns": []any{"id"}, "mode": "offset", "batch_size": 3})
	if err != nil {
		t.Fatal(err)
	}
	if src.CursorScope() != domain.ScopeRun {
		t.Fatal("offset should be run-scoped")
	}
	recs, curs := drain(t, src, "")
	if len(recs) != 7 || curs[0] != "3" || curs[2] != "7" {
		t.Fatalf("records=%d cursors=%v", len(recs), curs)
	}
	rest, _ := drain(t, src, "6")
	if len(rest) != 1 || rest[0]["id"] != int64(7) {
		t.Fatalf("resume: %v", rest)
	}
}

func TestPermanentErrorOnMissingTable(t *testing.T) {
	bc := setup(t, 1)
	src, _ := rdbmssource.New(bc, map[string]any{"connection": "src", "table": "nope", "key_columns": []any{"id"}})
	st, _ := src.Open(context.Background(), "")
	_, err := st.Next(context.Background())
	if ok, _ := domain.Classify(err); err == nil || ok {
		t.Fatalf("want permanent error, got %v", err)
	}
}

// A NULL keyset key must fail loudly instead of becoming a cursor that
// matches nothing (which would stall the pipeline forever).
func TestNullKeyFailsLoudly(t *testing.T) {
	bc := setup(t, 3)
	db, _ := bc.Connections.SQL("src")
	testutil.Exec(t, db.DB, `CREATE TABLE events (id INTEGER PRIMARY KEY, updated_at TEXT)`,
		`INSERT INTO events VALUES (1, '2026-01-01'), (2, NULL)`)
	src, err := rdbmssource.New(bc, map[string]any{"connection": "src", "table": "events", "key_columns": []any{"updated_at", "id"}})
	if err != nil {
		t.Fatal(err)
	}
	st, _ := src.Open(context.Background(), "")
	_, err = st.Next(context.Background())
	if ok, _ := domain.Classify(err); err == nil || ok || !strings.Contains(err.Error(), "NOT NULL") {
		t.Fatalf("want permanent NOT NULL error, got %v", err)
	}
	// Excluding NULLs via `where` is the documented workaround.
	src, _ = rdbmssource.New(bc, map[string]any{"connection": "src", "table": "events", "key_columns": []any{"updated_at", "id"}, "where": "updated_at IS NOT NULL"})
	if recs, _ := drain(t, src, ""); len(recs) != 1 {
		t.Fatalf("got %d rows", len(recs))
	}
}

func TestConfigValidation(t *testing.T) {
	bc := setup(t, 0)
	bad := []map[string]any{
		{"connection": "src", "table": "orders"},                                                     // no keys
		{"connection": "src", "table": "orders; drop", "key_columns": []any{"id"}},                   // bad table
		{"connection": "src", "table": "orders", "key_columns": []any{"id"}, "mode": "random"},       // bad mode
		{"connection": "src", "table": "orders", "key_columns": []any{"id"}, "where": "1=1; drop x"}, // stacked
		{"connection": "nope", "table": "orders", "key_columns": []any{"id"}},                        // unknown conn
		{"connection": "src", "table": "orders", "key_columns": []any{"id"}, "unknown_key": 1},       // strict decode
	}
	for i, raw := range bad {
		if _, err := rdbmssource.New(bc, raw); err == nil {
			t.Errorf("case %d: expected error", i)
		}
	}
}
