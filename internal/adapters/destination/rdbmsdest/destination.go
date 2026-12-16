// Package rdbmsdest loads records into a SQL table using chunked multi-row
// INSERT / INSERT .. ON CONFLICT statements inside one transaction per batch.
package rdbmsdest

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/xiidea/eztl/internal/adapters/sqldb"
	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/platform/confutil"
	"github.com/xiidea/eztl/internal/platform/ratelimit"
	"github.com/xiidea/eztl/internal/ports"
)

// Config is the YAML shape of an rdbms destination.
type Config struct {
	Connection string `yaml:"connection"`
	Table      string `yaml:"table"`
	// Columns maps destination column -> record field. Missing fields load NULL.
	Columns       map[string]string `yaml:"columns"`
	Mode          string            `yaml:"mode"`           // upsert (default) | insert_ignore | insert
	ConflictKeys  []string          `yaml:"conflict_keys"`  // destination columns with a unique constraint
	UpdateColumns []string          `yaml:"update_columns"` // default: all mapped non-key columns
	// VersionColumn makes upserts monotonic (only newer-or-equal versions win),
	// which keeps replays and parallel/out-of-order loads safe.
	VersionColumn string `yaml:"version_column"`
	// RunKeyColumn, if set, stores the run_key for lineage/auditing.
	RunKeyColumn     string           `yaml:"run_key_column"`
	ChunkSize        int              `yaml:"chunk_size"` // rows per statement (default 500)
	StatementTimeout time.Duration    `yaml:"statement_timeout"`
	RateLimit        ratelimit.Config `yaml:"rate_limit"` // transactions per second
}

// Destination implements ports.Destination.
type Destination struct {
	db       *sql.DB
	d        sqldb.Dialect
	cfg      Config
	columns  []string // sorted destination columns (incl. run key column)
	fields   []string // parallel record fields ("" for run key column)
	keyIdx   []int
	limiter  *ratelimit.Limiter
	mode     sqldb.ConflictMode
	update   []string
	stmtMu   sync.Mutex
	stmtByN  map[int]string
	rowLimit int
}

// New is the registry factory.
func New(bc ports.BuildContext, raw map[string]any) (ports.Destination, error) {
	var c Config
	if err := confutil.Decode(raw, &c); err != nil {
		return nil, err
	}
	if c.Mode == "" {
		c.Mode = string(sqldb.ModeUpsert)
	}
	if c.ChunkSize == 0 {
		c.ChunkSize = 500
	}
	if c.StatementTimeout == 0 {
		c.StatementTimeout = 60 * time.Second
	}
	if bc.Connections == nil {
		return nil, errors.New("no connection provider")
	}
	conn, err := bc.Connections.SQL(c.Connection)
	if err != nil {
		return nil, err
	}
	if conn.ReadOnly {
		return nil, fmt.Errorf("connection %q is read-only and can only be used as a source", c.Connection)
	}
	d, err := sqldb.DialectFor(conn.Dialect)
	if err != nil {
		return nil, err
	}
	dst := &Destination{db: conn.DB, d: d, cfg: c, limiter: ratelimit.New(c.RateLimit), mode: sqldb.ConflictMode(c.Mode), stmtByN: map[int]string{}}
	if err := dst.init(); err != nil {
		return nil, err
	}
	return dst, nil
}

func (dst *Destination) init() error {
	c := dst.cfg
	var errs []error
	if c.Connection == "" {
		errs = append(errs, errors.New("connection is required"))
	}
	if !sqldb.ValidIdent(c.Table) {
		errs = append(errs, fmt.Errorf("invalid table %q", c.Table))
	}
	if len(c.Columns) == 0 {
		errs = append(errs, errors.New("columns mapping (column: field) is required"))
	}
	isCol := func(s string) bool { return sqldb.ValidIdent(s) && !strings.Contains(s, ".") }
	for col, field := range c.Columns {
		if !isCol(col) {
			errs = append(errs, fmt.Errorf("invalid column %q", col))
		}
		if field == "" {
			errs = append(errs, fmt.Errorf("column %q: field must be non-empty", col))
		}
		dst.columns = append(dst.columns, col)
	}
	sort.Strings(dst.columns)
	for _, col := range dst.columns {
		dst.fields = append(dst.fields, c.Columns[col])
	}
	if c.RunKeyColumn != "" {
		if !isCol(c.RunKeyColumn) {
			errs = append(errs, fmt.Errorf("invalid run_key_column %q", c.RunKeyColumn))
		} else if _, dup := c.Columns[c.RunKeyColumn]; dup {
			errs = append(errs, fmt.Errorf("run_key_column %q is also mapped in columns", c.RunKeyColumn))
		}
		dst.columns = append(dst.columns, c.RunKeyColumn)
		dst.fields = append(dst.fields, "")
	}
	colPos := map[string]int{}
	for i, col := range dst.columns {
		colPos[col] = i
	}
	switch dst.mode {
	case sqldb.ModeInsert:
	case sqldb.ModeInsertIgnore, sqldb.ModeUpsert:
		if len(c.ConflictKeys) == 0 {
			errs = append(errs, fmt.Errorf("conflict_keys are required for mode %s", dst.mode))
		}
	default:
		errs = append(errs, fmt.Errorf("mode must be upsert|insert_ignore|insert, got %q", c.Mode))
	}
	for _, k := range c.ConflictKeys {
		i, ok := colPos[k]
		if !ok {
			errs = append(errs, fmt.Errorf("conflict key %q must be a mapped column", k))
			continue
		}
		dst.keyIdx = append(dst.keyIdx, i)
	}
	if dst.mode == sqldb.ModeUpsert {
		dst.update = c.UpdateColumns
		if len(dst.update) == 0 {
			for _, col := range dst.columns {
				if !containsStr(c.ConflictKeys, col) {
					dst.update = append(dst.update, col)
				}
			}
		}
		for _, u := range dst.update {
			if _, ok := colPos[u]; !ok {
				errs = append(errs, fmt.Errorf("update column %q must be a mapped column", u))
			}
		}
	}
	if c.VersionColumn != "" {
		if dst.mode != sqldb.ModeUpsert {
			errs = append(errs, errors.New("version_column requires mode upsert"))
		}
		if _, ok := colPos[c.VersionColumn]; !ok {
			errs = append(errs, fmt.Errorf("version_column %q must be a mapped column", c.VersionColumn))
		}
	}
	if c.ChunkSize < 1 {
		errs = append(errs, errors.New("chunk_size must be >= 1"))
	}
	if err := c.RateLimit.Validate(); err != nil {
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	dst.rowLimit = min(c.ChunkSize, dst.d.MaxParams()/len(dst.columns))
	return nil
}

func (dst *Destination) stmt(rows int) string {
	dst.stmtMu.Lock()
	defer dst.stmtMu.Unlock()
	if q, ok := dst.stmtByN[rows]; ok {
		return q
	}
	q := dst.d.BuildInsert(sqldb.InsertSpec{
		Table: dst.cfg.Table, Columns: dst.columns, Rows: rows, Mode: dst.mode,
		ConflictKeys: dst.cfg.ConflictKeys, UpdateColumns: dst.update, VersionColumn: dst.cfg.VersionColumn,
	})
	dst.stmtByN[rows] = q
	return q
}

// Write implements ports.Destination. One transaction per batch: either the
// whole batch is visible or none of it, so a checkpoint is never ahead of data.
func (dst *Destination) Write(ctx context.Context, wb domain.WriteBatch) error {
	rows, err := dst.rows(wb)
	if err != nil {
		return domain.Permanent(err)
	}
	if len(rows) == 0 {
		return nil
	}
	if err := dst.limiter.Wait(ctx); err != nil {
		return err
	}
	tctx, cancel := context.WithTimeout(ctx, dst.cfg.StatementTimeout)
	defer cancel()
	tx, err := dst.db.BeginTx(tctx, nil)
	if err != nil {
		return sqldb.Classify(fmt.Errorf("begin: %w", err))
	}
	defer tx.Rollback() //nolint:errcheck // no-op after commit
	for start := 0; start < len(rows); start += dst.rowLimit {
		end := min(start+dst.rowLimit, len(rows))
		chunk := rows[start:end]
		args := make([]any, 0, len(chunk)*len(dst.columns))
		for _, r := range chunk {
			args = append(args, r...)
		}
		if _, err := tx.ExecContext(tctx, dst.stmt(len(chunk)), args...); err != nil {
			return sqldb.Classify(fmt.Errorf("insert into %s: %w", dst.cfg.Table, err))
		}
	}
	if err := tx.Commit(); err != nil {
		return sqldb.Classify(fmt.Errorf("commit: %w", err))
	}
	return nil
}

// rows projects records to column order and de-duplicates by conflict key
// (last occurrence wins) — PostgreSQL rejects a statement that would update
// the same row twice.
func (dst *Destination) rows(wb domain.WriteBatch) ([][]any, error) {
	out := make([][]any, 0, len(wb.Records))
	var seen map[string]int
	if len(dst.keyIdx) > 0 {
		seen = make(map[string]int, len(wb.Records))
	}
	for _, rec := range wb.Records {
		row := make([]any, len(dst.columns))
		for i, f := range dst.fields {
			if f == "" {
				row[i] = wb.RunKey
				continue
			}
			v, err := dbValue(rec[f])
			if err != nil {
				return nil, fmt.Errorf("field %q: %w", f, err)
			}
			row[i] = v
		}
		if seen == nil {
			out = append(out, row)
			continue
		}
		var kb strings.Builder
		for _, i := range dst.keyIdx {
			if row[i] == nil {
				return nil, fmt.Errorf("conflict key %q is null", dst.columns[i])
			}
			fmt.Fprintf(&kb, "%T:%v\x1f", row[i], row[i])
		}
		k := kb.String()
		if pos, dup := seen[k]; dup {
			out[pos] = row
			continue
		}
		seen[k] = len(out)
		out = append(out, row)
	}
	return out, nil
}

// dbValue converts record values into driver-friendly values; nested
// objects/arrays are stored as JSON text.
func dbValue(v any) (any, error) {
	switch x := v.(type) {
	case nil, string, int64, float64, bool, time.Time, []byte:
		return x, nil
	case int:
		return int64(x), nil
	case int32:
		return int64(x), nil
	case float32:
		return float64(x), nil
	case json.Number:
		return x.String(), nil
	case map[string]any, []any:
		b, err := json.Marshal(x)
		if err != nil {
			return nil, err
		}
		return string(b), nil
	}
	return fmt.Sprint(v), nil
}

func containsStr(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}
