package sqldb_test

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/xiidea/eztl/internal/adapters/sqldb"
	"github.com/xiidea/eztl/internal/domain"
)

func TestBuildInsertPostgresUpsertWithVersion(t *testing.T) {
	d, _ := sqldb.DialectFor("postgres")
	q := d.BuildInsert(sqldb.InsertSpec{
		Table: "analytics.orders", Columns: []string{"id", "amount", "version"}, Rows: 2,
		Mode: sqldb.ModeUpsert, ConflictKeys: []string{"id"}, UpdateColumns: []string{"amount", "version"}, VersionColumn: "version",
	})
	want := `INSERT INTO "analytics"."orders" AS t ("id", "amount", "version") VALUES ($1, $2, $3), ($4, $5, $6)` +
		` ON CONFLICT ("id") DO UPDATE SET "amount" = excluded."amount", "version" = excluded."version"` +
		` WHERE t."version" IS NULL OR t."version" <= excluded."version"`
	if q != want {
		t.Fatalf("got:\n%s\nwant:\n%s", q, want)
	}
}

func TestBuildInsertSQLiteModes(t *testing.T) {
	d, _ := sqldb.DialectFor("sqlite")
	ins := d.BuildInsert(sqldb.InsertSpec{Table: "t", Columns: []string{"a"}, Rows: 1, Mode: sqldb.ModeInsert})
	if ins != `INSERT INTO "t" ("a") VALUES (?)` {
		t.Fatal(ins)
	}
	ign := d.BuildInsert(sqldb.InsertSpec{Table: "t", Columns: []string{"a"}, Rows: 1, Mode: sqldb.ModeInsertIgnore, ConflictKeys: []string{"a"}})
	if !strings.HasSuffix(ign, `ON CONFLICT ("a") DO NOTHING`) {
		t.Fatal(ign)
	}
}

func TestQuoteAndValidIdent(t *testing.T) {
	for _, ok := range []string{"orders", "public.orders", "_x1"} {
		if !sqldb.ValidIdent(ok) {
			t.Errorf("%q should be valid", ok)
		}
	}
	for _, bad := range []string{"", "1x", "a;drop table x", `a"b`, "a.b.c", "a b"} {
		if sqldb.ValidIdent(bad) {
			t.Errorf("%q should be invalid", bad)
		}
	}
	d, _ := sqldb.DialectFor("postgres")
	if got := d.Rebind("a = ? AND b = ?"); got != "a = $1 AND b = $2" {
		t.Fatal(got)
	}
}

func TestKeyCodecRoundTrip(t *testing.T) {
	ts := time.Date(2026, 12, 16, 10, 0, 0, 123456000, time.UTC)
	in := []any{int64(9007199254740993), "abc", ts, 1.5, true, nil, []byte{1, 2}}
	s, err := sqldb.EncodeValues(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := sqldb.DecodeValues(s)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in[:6], out[:6]) || !reflect.DeepEqual(out[6], []byte{1, 2}) {
		t.Fatalf("round trip mismatch:\n%#v\n%#v", in, out)
	}
	if _, err := sqldb.EncodeValues([]any{struct{}{}}); err == nil {
		t.Fatal("expected unsupported type error")
	}
}

func TestClassify(t *testing.T) {
	retryable := []error{
		&pgconn.PgError{Code: "40P01"}, &pgconn.PgError{Code: "40001"}, &pgconn.PgError{Code: "08006"},
		&pgconn.PgError{Code: "53300"}, driver.ErrBadConn, errors.New("database is locked (5) (SQLITE_BUSY)"),
		context.DeadlineExceeded,
	}
	for _, e := range retryable {
		if ok, _ := domain.Classify(sqldb.Classify(e)); !ok {
			t.Errorf("%v should be retryable", e)
		}
	}
	permanent := []error{&pgconn.PgError{Code: "42P01"}, &pgconn.PgError{Code: "23505"}, errors.New("no such table: x")}
	for _, e := range permanent {
		if ok, _ := domain.Classify(sqldb.Classify(e)); ok {
			t.Errorf("%v should be permanent", e)
		}
	}
	if err := sqldb.Classify(fmt.Errorf("wrapped: %w", context.Canceled)); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
