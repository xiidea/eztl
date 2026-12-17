package rdbmsdest_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"github.com/xiidea/eztl/internal/adapters/destination/rdbmsdest"
	"github.com/xiidea/eztl/internal/adapters/sqldb"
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

// entityAttrs opens a database with an entity table and a key/value attribute
// table linked by a foreign key, plus a destination writing both.
func entityAttrs(t *testing.T, attrs map[string]any) (*sql.DB, ports.Destination) {
	t.Helper()
	db, _, err := sqldb.Open("sqlite", testutil.SQLiteDSN(t)+"&_pragma=foreign_keys(1)", sqldb.PoolConfig{MaxOpenConns: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	testutil.Exec(t, db,
		`CREATE TABLE user_entity (username TEXT PRIMARY KEY, email TEXT, first_name TEXT, version INTEGER)`,
		`CREATE TABLE user_attribute (
			username TEXT NOT NULL REFERENCES user_entity(username),
			name TEXT NOT NULL, value TEXT, version INTEGER,
			PRIMARY KEY (username, name))`)
	a := map[string]any{"fields": map[string]any{"dept": "department", "job_status": "status", "emp_pin": "pin"}}
	for k, v := range attrs {
		a[k] = v
	}
	bc := ports.BuildContext{Connections: testutil.Conns{"dw": {Name: "dw", Dialect: "sqlite", DB: db}}}
	d, err := rdbmsdest.New(bc, map[string]any{
		"connection": "dw",
		"tables": []any{
			map[string]any{
				"table":          "user_entity",
				"columns":        map[string]any{"username": "username", "email": "email", "first_name": "first", "version": "v"},
				"conflict_keys":  []any{"username"},
				"version_column": "version",
			},
			map[string]any{
				"table":          "user_attribute",
				"columns":        map[string]any{"username": "username", "version": "v"},
				"attributes":     a,
				"conflict_keys":  []any{"username", "name"},
				"version_column": "version",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return db, d
}

func attributes(t *testing.T, db *sql.DB, user string) map[string]any {
	t.Helper()
	rows, err := db.Query(`SELECT name, value FROM user_attribute WHERE username = ?`, user)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]any{}
	for rows.Next() {
		var name string
		var value sql.NullString
		if err := rows.Scan(&name, &value); err != nil {
			t.Fatal(err)
		}
		out[name] = nil
		if value.Valid {
			out[name] = value.String
		}
	}
	return out
}

func TestEntityAndAttributeTables(t *testing.T) {
	db, d := entityAttrs(t, nil)
	alice := domain.Record{"username": "alice", "email": "a@x", "first": "Alice", "v": int64(1),
		"department": "Ops", "status": "active", "pin": int64(1234)}
	bob := domain.Record{"username": "bob", "email": "b@x", "first": "Bob", "v": int64(1),
		"department": "IT", "status": "leave", "pin": nil}
	write(t, d, alice, bob)
	write(t, d, alice, bob) // replay: idempotent
	if n := testutil.CountRows(t, db, "user_entity"); n != 2 {
		t.Fatalf("entities=%d", n)
	}
	if n := testutil.CountRows(t, db, "user_attribute"); n != 6 {
		t.Fatalf("attributes=%d", n)
	}
	got := attributes(t, db, "alice")
	if got["dept"] != "Ops" || got["job_status"] != "active" || got["emp_pin"] != "1234" {
		t.Fatalf("alice=%v", got)
	}
	if v, ok := attributes(t, db, "bob")["emp_pin"]; !ok || v != nil {
		t.Fatalf("null attribute should be a NULL row, got %v (present=%v)", v, ok)
	}

	// A cleared attribute overwrites the old value; a stale version doesn't.
	write(t, d, domain.Record{"username": "alice", "email": "a@x", "first": "Alice", "v": int64(2),
		"department": nil, "status": "active", "pin": int64(1234)})
	write(t, d, domain.Record{"username": "alice", "email": "old@x", "first": "Alice", "v": int64(1),
		"department": "Stale", "status": "active", "pin": int64(1)})
	if got := attributes(t, db, "alice"); got["dept"] != nil || got["emp_pin"] != "1234" {
		t.Fatalf("alice after update=%v", got)
	}
	var email string
	_ = db.QueryRow(`SELECT email FROM user_entity WHERE username = 'alice'`).Scan(&email)
	if email != "a@x" {
		t.Fatalf("stale entity write applied: %q", email)
	}
}

func TestAttributesSkipNulls(t *testing.T) {
	db, d := entityAttrs(t, map[string]any{"nulls": "skip", "fields": []any{"department", "pin"}})
	write(t, d, domain.Record{"username": "bob", "v": int64(1), "department": "IT", "pin": nil})
	if got := attributes(t, db, "bob"); len(got) != 1 || got["department"] != "IT" {
		t.Fatalf("bob=%v", got)
	}
}

func TestMultiTableBatchIsAtomic(t *testing.T) {
	db, d := entityAttrs(t, nil)
	// The attribute insert for "carol" fails after both entities were written
	// in the same transaction: nothing may be committed.
	if _, err := db.Exec(`CREATE TRIGGER reject_carol BEFORE INSERT ON user_attribute
		WHEN NEW.username = 'carol' BEGIN SELECT RAISE(ABORT, 'rejected'); END`); err != nil {
		t.Fatal(err)
	}
	err := d.Write(context.Background(), domain.WriteBatch{Records: []domain.Record{
		{"username": "dave", "v": int64(1), "department": "Ops"},
		{"username": "carol", "v": int64(1), "department": "Ops"},
	}})
	if err == nil {
		t.Fatal("want error")
	}
	if n := testutil.CountRows(t, db, "user_entity"); n != 0 {
		t.Fatalf("entity rows committed without their attributes: %d", n)
	}
}

func TestMultiTableConfigValidation(t *testing.T) {
	_, bc := setup(t)
	entity := map[string]any{"table": "dst", "columns": map[string]any{"order_id": "id"}, "conflict_keys": []any{"order_id"}}
	bad := map[string]map[string]any{
		"both single and tables": {"connection": "dw", "table": "dst", "tables": []any{entity}},
		"duplicate table":        {"connection": "dw", "tables": []any{entity, entity}},
		"name not in keys": {"connection": "dw", "tables": []any{map[string]any{
			"table": "attrs", "columns": map[string]any{"id": "id"}, "conflict_keys": []any{"id"},
			"attributes": map[string]any{"fields": []any{"a"}},
		}}},
		"no attribute fields": {"connection": "dw", "tables": []any{map[string]any{
			"table": "attrs", "columns": map[string]any{"id": "id"}, "conflict_keys": []any{"id", "name"},
			"attributes": map[string]any{},
		}}},
		"name column mapped twice": {"connection": "dw", "tables": []any{map[string]any{
			"table": "attrs", "columns": map[string]any{"id": "id", "name": "x"}, "conflict_keys": []any{"id", "name"},
			"attributes": map[string]any{"fields": []any{"a"}},
		}}},
		"bad nulls": {"connection": "dw", "tables": []any{map[string]any{
			"table": "attrs", "columns": map[string]any{"id": "id"}, "conflict_keys": []any{"id", "name"},
			"attributes": map[string]any{"fields": []any{"a"}, "nulls": "drop"},
		}}},
	}
	for name, raw := range bad {
		if _, err := rdbmsdest.New(bc, raw); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	// Empty single-table shapes (as the console sends them) don't conflict with tables.
	if _, err := rdbmsdest.New(bc, map[string]any{"connection": "dw", "columns": map[string]any{}, "conflict_keys": []any{}, "tables": []any{entity}}); err != nil {
		t.Fatalf("empty single-table options: %v", err)
	}
}

// Static values fill columns the record doesn't carry, and can be part of
// composite keys shared by an entity table and its attribute table.
func TestStaticValuesAndCompositeKeys(t *testing.T) {
	db, _, err := sqldb.Open("sqlite", testutil.SQLiteDSN(t)+"&_pragma=foreign_keys(1)", sqldb.PoolConfig{MaxOpenConns: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	testutil.Exec(t, db,
		`CREATE TABLE user_entity (id INTEGER NOT NULL, tenant_id TEXT NOT NULL, username TEXT, user_type TEXT,
			priority INTEGER, PRIMARY KEY (id, tenant_id))`,
		`CREATE TABLE user_attribute (user_id INTEGER NOT NULL, tenant_id TEXT NOT NULL, name TEXT NOT NULL, value TEXT,
			PRIMARY KEY (user_id, tenant_id, name),
			FOREIGN KEY (user_id, tenant_id) REFERENCES user_entity (id, tenant_id))`)
	bc := ports.BuildContext{Connections: testutil.Conns{"dw": {Name: "dw", Dialect: "sqlite", DB: db}}}
	newTenant := func(tenant string) ports.Destination {
		d, err := rdbmsdest.New(bc, map[string]any{
			"connection": "dw",
			"tables": []any{
				map[string]any{
					"table":         "user_entity",
					"columns":       map[string]any{"id": "id", "username": "username"},
					"values":        map[string]any{"tenant_id": tenant, "user_type": "STUDENT", "priority": 3},
					"conflict_keys": []any{"id", "tenant_id"},
				},
				map[string]any{
					"table":         "user_attribute",
					"columns":       map[string]any{"user_id": "id"},
					"values":        map[string]any{"tenant_id": tenant},
					"attributes":    map[string]any{"fields": []any{"dept"}},
					"conflict_keys": []any{"user_id", "tenant_id", "name"},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	// The same source ids in two tenants don't collide.
	write(t, newTenant("MyTenantId"), domain.Record{"id": int64(1), "username": "alice", "dept": "Ops"})
	write(t, newTenant("OtherTenant"), domain.Record{"id": int64(1), "username": "alice2", "dept": "IT"})
	write(t, newTenant("MyTenantId"), domain.Record{"id": int64(1), "username": "alice", "dept": "HR"})

	var userType, username string
	var priority int
	if err := db.QueryRow(`SELECT user_type, username, priority FROM user_entity WHERE id = 1 AND tenant_id = 'MyTenantId'`).
		Scan(&userType, &username, &priority); err != nil {
		t.Fatal(err)
	}
	if userType != "STUDENT" || username != "alice" || priority != 3 {
		t.Fatalf("user_type=%q username=%q priority=%d", userType, username, priority)
	}
	if n := testutil.CountRows(t, db, "user_entity"); n != 2 {
		t.Fatalf("entities=%d", n)
	}
	var dept string
	_ = db.QueryRow(`SELECT value FROM user_attribute WHERE user_id = 1 AND tenant_id = 'MyTenantId' AND name = 'dept'`).Scan(&dept)
	if dept != "HR" {
		t.Fatalf("dept=%q", dept)
	}
	if n := testutil.CountRows(t, db, "user_attribute"); n != 2 {
		t.Fatalf("attributes=%d", n)
	}
}

func TestStaticValuesValidation(t *testing.T) {
	_, bc := setup(t)
	base := func(values map[string]any) map[string]any {
		return map[string]any{"connection": "dw", "table": "dst", "conflict_keys": []any{"order_id"},
			"columns": map[string]any{"order_id": "id"}, "values": values}
	}
	bad := map[string]map[string]any{
		"also mapped":   base(map[string]any{"order_id": 1}),
		"bad column":    base(map[string]any{"a;b": 1}),
		"list value":    base(map[string]any{"meta": []any{1, 2}}),
		"map value":     base(map[string]any{"meta": map[string]any{"a": 1}}),
		"run key clash": {"connection": "dw", "table": "dst", "conflict_keys": []any{"order_id"}, "columns": map[string]any{"order_id": "id"}, "values": map[string]any{"etl_run": "x"}, "run_key_column": "etl_run"},
	}
	for name, raw := range bad {
		if _, err := rdbmsdest.New(bc, raw); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	if _, err := rdbmsdest.New(bc, base(map[string]any{"meta": "static", "version": nil})); err != nil {
		t.Fatalf("valid values: %v", err)
	}
}
