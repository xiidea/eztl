package rdbmsdest_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/xiidea/eztl/internal/adapters/destination/rdbmsdest"
	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/ports"
	"github.com/xiidea/eztl/internal/testutil"
)

func setup(t *testing.T) (*sql.DB, ports.BuildContext) {
	t.Helper()
	db := testutil.OpenSQLite(t)
	testutil.Exec(t, db, `CREATE TABLE dst (order_id INTEGER PRIMARY KEY, amount REAL, meta TEXT, version INTEGER, etl_run TEXT)`)
	return db, ports.BuildContext{Connections: testutil.Conns{"dw": {Name: "dw", Dialect: "sqlite", DB: db}}}
}

func newDest(t *testing.T, bc ports.BuildContext, extra map[string]any) ports.Destination {
	t.Helper()
	raw := map[string]any{
		"connection": "dw", "table": "dst",
		"columns":       map[string]any{"order_id": "id", "amount": "amount", "meta": "meta", "version": "v"},
		"conflict_keys": []any{"order_id"},
	}
	for k, v := range extra {
		raw[k] = v
	}
	d, err := rdbmsdest.New(bc, raw)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func write(t *testing.T, d ports.Destination, recs ...domain.Record) {
	t.Helper()
	if err := d.Write(context.Background(), domain.WriteBatch{RunKey: "p@1", Records: recs}); err != nil {
		t.Fatal(err)
	}
}

func amount(t *testing.T, db *sql.DB, id int) float64 {
	t.Helper()
	var a float64
	if err := db.QueryRow(`SELECT amount FROM dst WHERE order_id = ?`, id).Scan(&a); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestUpsertIsIdempotentAndChunked(t *testing.T) {
	db, bc := setup(t)
	d := newDest(t, bc, map[string]any{"chunk_size": 3, "run_key_column": "etl_run"})
	var recs []domain.Record
	for i := range 10 {
		recs = append(recs, domain.Record{"id": int64(i), "amount": float64(i), "meta": map[string]any{"k": i}})
	}
	write(t, d, recs...)
	write(t, d, recs...) // replay after a crash: no duplicates, no error
	if n := testutil.CountRows(t, db, "dst"); n != 10 {
		t.Fatalf("rows=%d", n)
	}
	write(t, d, domain.Record{"id": int64(3), "amount": 99.0})
	if a := amount(t, db, 3); a != 99 {
		t.Fatalf("upsert did not update: %v", a)
	}
	var meta, run string
	_ = db.QueryRow(`SELECT meta, etl_run FROM dst WHERE order_id = 1`).Scan(&meta, &run)
	if meta != `{"k":1}` || run != "p@1" {
		t.Fatalf("meta=%q run=%q", meta, run)
	}
}

func TestDuplicateKeysInBatchAreDeduplicated(t *testing.T) {
	db, bc := setup(t)
	d := newDest(t, bc, nil)
	write(t, d,
		domain.Record{"id": int64(1), "amount": 1.0},
		domain.Record{"id": int64(1), "amount": 2.0},
		domain.Record{"id": int64(2), "amount": 3.0})
	if n := testutil.CountRows(t, db, "dst"); n != 2 {
		t.Fatalf("rows=%d", n)
	}
	if a := amount(t, db, 1); a != 2 {
		t.Fatalf("last occurrence should win, got %v", a)
	}
}

func TestVersionColumnPreventsStaleOverwrite(t *testing.T) {
	db, bc := setup(t)
	d := newDest(t, bc, map[string]any{"version_column": "version"})
	write(t, d, domain.Record{"id": int64(1), "amount": 10.0, "v": int64(5)})
	write(t, d, domain.Record{"id": int64(1), "amount": 1.0, "v": int64(4)}) // stale/out-of-order
	if a := amount(t, db, 1); a != 10 {
		t.Fatalf("stale write applied: %v", a)
	}
	write(t, d, domain.Record{"id": int64(1), "amount": 11.0, "v": int64(6)})
	if a := amount(t, db, 1); a != 11 {
		t.Fatalf("newer write not applied: %v", a)
	}
}

func TestInsertIgnore(t *testing.T) {
	db, bc := setup(t)
	d := newDest(t, bc, map[string]any{"mode": "insert_ignore"})
	write(t, d, domain.Record{"id": int64(1), "amount": 1.0})
	write(t, d, domain.Record{"id": int64(1), "amount": 5.0})
	if a := amount(t, db, 1); a != 1 {
		t.Fatalf("insert_ignore overwrote: %v", a)
	}
}

func TestBatchIsAtomic(t *testing.T) {
	db, bc := setup(t)
	d := newDest(t, bc, map[string]any{"mode": "insert", "conflict_keys": []any{}, "chunk_size": 1})
	write(t, d, domain.Record{"id": int64(1), "amount": 1.0})
	err := d.Write(context.Background(), domain.WriteBatch{Records: []domain.Record{
		{"id": int64(2), "amount": 2.0}, {"id": int64(1), "amount": 3.0}, // PK violation in chunk 2
	}})
	if ok, _ := domain.Classify(err); err == nil || ok {
		t.Fatalf("want permanent constraint error, got %v", err)
	}
	if n := testutil.CountRows(t, db, "dst"); n != 1 {
		t.Fatalf("partial batch committed: rows=%d", n)
	}
}

func TestConfigValidation(t *testing.T) {
	_, bc := setup(t)
	bad := []map[string]any{
		{"connection": "dw", "table": "dst", "columns": map[string]any{"a": "a"}},                                          // upsert w/o keys
		{"connection": "dw", "table": "dst", "columns": map[string]any{"a": "a"}, "conflict_keys": []any{"b"}},             // key not mapped
		{"connection": "dw", "table": "dst;x", "columns": map[string]any{"a": "a"}, "mode": "insert"},                      // bad table
		{"connection": "dw", "table": "dst", "columns": map[string]any{}, "mode": "insert"},                                // no columns
		{"connection": "dw", "table": "dst", "columns": map[string]any{"a": "a"}, "mode": "merge"},                         // bad mode
		{"connection": "dw", "table": "dst", "columns": map[string]any{"a": "a"}, "mode": "insert", "version_column": "a"}, // version needs upsert
	}
	for i, raw := range bad {
		if _, err := rdbmsdest.New(bc, raw); err == nil {
			t.Errorf("case %d: expected error", i)
		}
	}
}

func TestReadOnlyConnectionRefused(t *testing.T) {
	db := testutil.OpenSQLite(t)
	bc := ports.BuildContext{Connections: testutil.Conns{"ro": {Name: "ro", Dialect: "sqlite", DB: db, ReadOnly: true}}}
	_, err := rdbmsdest.New(bc, map[string]any{"connection": "ro", "table": "t", "columns": map[string]any{"a": "a"}, "mode": "insert"})
	if err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("want read-only refusal, got %v", err)
	}
}
