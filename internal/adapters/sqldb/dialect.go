// Package sqldb contains shared SQL plumbing: dialects, safe identifier
// quoting, statement building, error classification and cursor encoding.
package sqldb

import (
	"database/sql"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // registers "pgx"
	_ "modernc.org/sqlite"             // registers "sqlite" (pure Go, CGO-free)
)

// ConflictMode selects how inserts treat existing keys.
type ConflictMode string

const (
	ModeInsert       ConflictMode = "insert"        // plain insert; duplicates fail
	ModeInsertIgnore ConflictMode = "insert_ignore" // ON CONFLICT DO NOTHING
	ModeUpsert       ConflictMode = "upsert"        // ON CONFLICT DO UPDATE
)

// InsertSpec describes a multi-row insert statement.
type InsertSpec struct {
	Table         string
	Columns       []string
	Rows          int
	Mode          ConflictMode
	ConflictKeys  []string
	UpdateColumns []string
	// VersionColumn, when set, makes upserts monotonic: an existing row is only
	// overwritten by a row with a greater-or-equal version.
	VersionColumn string
}

// Dialect isolates SQL differences between databases. Adding MySQL means
// implementing this interface (ON DUPLICATE KEY UPDATE, `?` placeholders).
type Dialect interface {
	Name() string
	DriverName() string
	Placeholder(n int) string // 1-based
	Rebind(query string) string
	QuoteIdent(ident string) string
	NowMillisExpr() string
	MaxParams() int
	BuildInsert(spec InsertSpec) string
}

// DialectFor resolves a configured driver name.
func DialectFor(name string) (Dialect, error) {
	switch strings.ToLower(name) {
	case "postgres", "postgresql", "pgx":
		return postgres{}, nil
	case "sqlite", "sqlite3":
		return sqlite{}, nil
	default:
		return nil, fmt.Errorf("unsupported SQL dialect %q (supported: postgres, sqlite)", name)
	}
}

// PoolConfig bounds connection usage so a pipeline can't exhaust a database.
type PoolConfig struct {
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
}

// Open opens a pooled handle (lazily connecting) with explicit pool limits.
func Open(dialect, dsn string, pool PoolConfig) (*sql.DB, Dialect, error) {
	d, err := DialectFor(dialect)
	if err != nil {
		return nil, nil, err
	}
	db, err := sql.Open(d.DriverName(), dsn)
	if err != nil {
		return nil, nil, err
	}
	db.SetMaxOpenConns(pool.MaxOpenConns)
	db.SetMaxIdleConns(pool.MaxIdleConns)
	db.SetConnMaxLifetime(pool.ConnMaxLifetime)
	db.SetConnMaxIdleTime(pool.ConnMaxIdleTime)
	return db, d, nil
}

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)?$`)

// ValidIdent reports whether s is a plain (optionally schema-qualified)
// identifier. Config-supplied identifiers are validated before being quoted.
func ValidIdent(s string) bool { return identRe.MatchString(s) }

func quoteIdent(s string) string {
	parts := strings.Split(s, ".")
	for i, p := range parts {
		parts[i] = `"` + strings.ReplaceAll(p, `"`, `""`) + `"`
	}
	return strings.Join(parts, ".")
}

func rebindDollar(q string) string {
	var b strings.Builder
	n := 0
	for _, r := range q {
		if r == '?' {
			n++
			b.WriteString("$" + strconv.Itoa(n))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func quoteList(d Dialect, cols []string) string {
	q := make([]string, len(cols))
	for i, c := range cols {
		q[i] = d.QuoteIdent(c)
	}
	return strings.Join(q, ", ")
}

// buildInsert renders the shared INSERT ... VALUES ... ON CONFLICT form that
// both PostgreSQL and SQLite (3.24+) accept. targetRef is how the existing row
// is referenced in the upsert WHERE clause.
func buildInsert(d Dialect, s InsertSpec, tableClause, targetRef string) string {
	var b strings.Builder
	b.WriteString("INSERT INTO ")
	b.WriteString(tableClause)
	b.WriteString(" (")
	b.WriteString(quoteList(d, s.Columns))
	b.WriteString(") VALUES ")
	p := 1
	for r := 0; r < s.Rows; r++ {
		if r > 0 {
			b.WriteString(", ")
		}
		b.WriteByte('(')
		for c := range s.Columns {
			if c > 0 {
				b.WriteString(", ")
			}
			b.WriteString(d.Placeholder(p))
			p++
		}
		b.WriteByte(')')
	}
	switch s.Mode {
	case ModeInsertIgnore:
		b.WriteString(" ON CONFLICT")
		if len(s.ConflictKeys) > 0 {
			b.WriteString(" (" + quoteList(d, s.ConflictKeys) + ")")
		}
		b.WriteString(" DO NOTHING")
	case ModeUpsert:
		b.WriteString(" ON CONFLICT (" + quoteList(d, s.ConflictKeys) + ")")
		if len(s.UpdateColumns) == 0 {
			b.WriteString(" DO NOTHING")
			break
		}
		b.WriteString(" DO UPDATE SET ")
		for i, c := range s.UpdateColumns {
			if i > 0 {
				b.WriteString(", ")
			}
			qc := d.QuoteIdent(c)
			b.WriteString(qc + " = excluded." + qc)
		}
		if s.VersionColumn != "" {
			v := d.QuoteIdent(s.VersionColumn)
			fmt.Fprintf(&b, " WHERE %s.%s IS NULL OR %s.%s <= excluded.%s", targetRef, v, targetRef, v, v)
		}
	}
	return b.String()
}

type postgres struct{}

func (postgres) Name() string               { return "postgres" }
func (postgres) DriverName() string         { return "pgx" }
func (postgres) Placeholder(n int) string   { return "$" + strconv.Itoa(n) }
func (postgres) Rebind(q string) string     { return rebindDollar(q) }
func (postgres) QuoteIdent(s string) string { return quoteIdent(s) }
func (postgres) MaxParams() int             { return 65535 }
func (postgres) NowMillisExpr() string {
	return "CAST(EXTRACT(EPOCH FROM clock_timestamp()) * 1000 AS BIGINT)"
}
func (d postgres) BuildInsert(s InsertSpec) string {
	return buildInsert(d, s, d.QuoteIdent(s.Table)+" AS t", "t")
}

type sqlite struct{}

func (sqlite) Name() string               { return "sqlite" }
func (sqlite) DriverName() string         { return "sqlite" }
func (sqlite) Placeholder(int) string     { return "?" }
func (sqlite) Rebind(q string) string     { return q }
func (sqlite) QuoteIdent(s string) string { return quoteIdent(s) }
func (sqlite) MaxParams() int             { return 32766 }
func (sqlite) NowMillisExpr() string {
	return "CAST((julianday('now') - 2440587.5) * 86400000 AS INTEGER)"
}
func (d sqlite) BuildInsert(s InsertSpec) string {
	parts := strings.Split(s.Table, ".")
	return buildInsert(d, s, d.QuoteIdent(s.Table), d.QuoteIdent(parts[len(parts)-1]))
}

// ReadOnlyDSN returns a DSN whose sessions cannot write, so a read-only
// connection is enforced by the database itself, not just by Easy ETL:
//
//   - PostgreSQL: default_transaction_read_only=on is sent as a runtime
//     parameter; every transaction (and autocommit statement) is read-only.
//   - SQLite: PRAGMA query_only is set on every pooled connection.
//
// This complements, and does not replace, a database role without write grants.
func ReadOnlyDSN(dialect, dsn string) (string, error) {
	d, err := DialectFor(dialect)
	if err != nil {
		return "", err
	}
	switch d.Name() {
	case "postgres":
		if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
			u, err := url.Parse(dsn)
			if err != nil {
				return "", fmt.Errorf("invalid postgres URL: %w", err)
			}
			q := u.Query()
			q.Set("default_transaction_read_only", "on")
			u.RawQuery = q.Encode()
			return u.String(), nil
		}
		return strings.TrimSpace(dsn) + " default_transaction_read_only=on", nil
	default: // sqlite
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}
		return dsn + sep + "_pragma=query_only(1)", nil
	}
}
