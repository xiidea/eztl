// Package rdbmsdest loads records into a SQL table using chunked multi-row
// INSERT / INSERT .. ON CONFLICT statements inside one transaction per batch.
package rdbmsdest

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/xiidea/eztl/internal/adapters/sqldb"
	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/platform/confutil"
	"github.com/xiidea/eztl/internal/platform/ratelimit"
	"github.com/xiidea/eztl/internal/ports"
)

// Config is the YAML shape of an rdbms destination. A destination writes to
// one table (the TableConfig fields inline) or, with Tables, to several tables
// on the same connection in one transaction, in the listed order.
type Config struct {
	Connection  string `yaml:"connection"`
	TableConfig `yaml:",inline"`
	// Tables fans every batch out to several tables (e.g. an entity table and
	// its key/value attribute table). Mutually exclusive with the inline table.
	Tables           []TableConfig    `yaml:"tables"`
	ChunkSize        int              `yaml:"chunk_size"` // rows per statement (default 500)
	StatementTimeout time.Duration    `yaml:"statement_timeout"`
	RateLimit        ratelimit.Config `yaml:"rate_limit"` // transactions per second
}

// TableConfig describes how records are written to one table.
type TableConfig struct {
	Table string `yaml:"table"`
	// Columns maps destination column -> record field. Missing fields load NULL.
	Columns map[string]string `yaml:"columns"`
	// Values maps destination column -> static value written on every row
	// (e.g. a tenant id or a type). Values may be conflict keys.
	Values        map[string]any `yaml:"values"`
	Mode          string         `yaml:"mode"`           // upsert (default) | insert_ignore | insert
	ConflictKeys  []string       `yaml:"conflict_keys"`  // destination columns with a unique constraint
	UpdateColumns []string       `yaml:"update_columns"` // default: all mapped non-key columns
	// VersionColumn makes upserts monotonic (only newer-or-equal versions win),
	// which keeps replays and parallel/out-of-order loads safe.
	VersionColumn string `yaml:"version_column"`
	// RunKeyColumn, if set, stores the run_key for lineage/auditing.
	RunKeyColumn string `yaml:"run_key_column"`
	// Attributes writes one row per attribute (name, value) instead of one row
	// per record; Columns are copied onto every attribute row.
	Attributes *AttributesConfig `yaml:"attributes"`
}

// AttributesConfig maps record fields to key/value rows.
type AttributesConfig struct {
	// Fields maps attribute name -> record field. A list means name = field.
	Fields      FieldMap `yaml:"fields"`
	NameColumn  string   `yaml:"name_column"`  // default "name"
	ValueColumn string   `yaml:"value_column"` // default "value"
	// Nulls: keep (default) writes a NULL value, so a cleared attribute
	// overwrites the old one; skip writes no row for it.
	Nulls string `yaml:"nulls"`
}

// FieldMap is attribute name -> record field, written as a map or a list.
type FieldMap map[string]string

// UnmarshalYAML accepts `{name: field}` or `[field, ...]`.
func (m *FieldMap) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.SequenceNode {
		var names []string
		if err := n.Decode(&names); err != nil {
			return err
		}
		*m = make(FieldMap, len(names))
		for _, s := range names {
			(*m)[s] = s
		}
		return nil
	}
	var mm map[string]string
	if err := n.Decode(&mm); err != nil {
		return err
	}
	*m = mm
	return nil
}

// Destination implements ports.Destination.
type Destination struct {
	db      *sql.DB
	d       sqldb.Dialect
	cfg     Config
	targets []*target
	limiter *ratelimit.Limiter
}

// binding says where a destination column's value comes from.
type binding struct {
	kind  int    // bindField | bindConst | bindRunKey | bindAttrName | bindAttrValue
	field string // record field for bindField
	value any    // static value for bindConst
}

const (
	bindField = iota
	bindConst
	bindRunKey
	bindAttrName
	bindAttrValue
)

// target is one destination table with its derived statement shape.
type target struct {
	cfg      TableConfig
	mode     sqldb.ConflictMode
	columns  []string  // sorted mapped columns, then run key / attribute columns
	binds    []binding // parallel to columns
	keyIdx   []int
	update   []string
	attrs    []attr // sorted by name; nil unless Attributes is set
	skipNull bool
	stmtMu   sync.Mutex
	stmtByN  map[int]string
	rowLimit int
}

type attr struct{ name, field string }

// New is the registry factory.
func New(bc ports.BuildContext, raw map[string]any) (ports.Destination, error) {
	var c Config
	if err := confutil.Decode(raw, &c); err != nil {
		return nil, err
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
	if c.Connection == "" {
		return nil, errors.New("connection is required")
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
	dst := &Destination{db: conn.DB, d: d, cfg: c, limiter: ratelimit.New(c.RateLimit)}
	if err := dst.init(); err != nil {
		return nil, err
	}
	return dst, nil
}

func (dst *Destination) init() error {
	c := dst.cfg
	var errs []error
	tables := c.Tables
	if len(tables) > 0 {
		if !c.TableConfig.empty() {
			errs = append(errs, errors.New("use either tables or a single table (table, columns, ...), not both"))
		}
	} else {
		tables = []TableConfig{c.TableConfig}
	}
	if c.ChunkSize < 1 {
		errs = append(errs, errors.New("chunk_size must be >= 1"))
	}
	if err := c.RateLimit.Validate(); err != nil {
		errs = append(errs, err)
	}
	seen := map[string]bool{}
	for i, tc := range tables {
		t, err := newTarget(tc, c.ChunkSize, dst.d)
		if err != nil && len(c.Tables) > 0 {
			err = fmt.Errorf("tables[%d] (%s): %w", i, tc.Table, err)
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if seen[tc.Table] {
			errs = append(errs, fmt.Errorf("tables[%d]: table %q is listed twice", i, tc.Table))
		}
		seen[tc.Table] = true
		dst.targets = append(dst.targets, t)
	}
	return errors.Join(errs...)
}

// empty reports whether no single-table option is set (empty maps and lists
// count as unset, as the console sends them).
func (c TableConfig) empty() bool {
	return c.Table == "" && len(c.Columns) == 0 && len(c.Values) == 0 && c.Mode == "" && len(c.ConflictKeys) == 0 &&
		len(c.UpdateColumns) == 0 && c.VersionColumn == "" && c.RunKeyColumn == "" && c.Attributes == nil
}

func newTarget(c TableConfig, chunkSize int, d sqldb.Dialect) (*target, error) {
	if c.Mode == "" {
		c.Mode = string(sqldb.ModeUpsert)
	}
	t := &target{cfg: c, mode: sqldb.ConflictMode(c.Mode), stmtByN: map[int]string{}}
	var errs []error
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
		t.columns = append(t.columns, col)
	}
	sort.Strings(t.columns)
	for _, col := range t.columns {
		t.binds = append(t.binds, binding{kind: bindField, field: c.Columns[col]})
	}
	for _, col := range slices.Sorted(maps.Keys(c.Values)) {
		if !isCol(col) {
			errs = append(errs, fmt.Errorf("invalid column %q in values", col))
		} else if _, dup := c.Columns[col]; dup {
			errs = append(errs, fmt.Errorf("column %q is both mapped in columns and set in values", col))
		}
		v, err := constValue(c.Values[col])
		if err != nil {
			errs = append(errs, fmt.Errorf("values.%s: %w", col, err))
		}
		t.columns = append(t.columns, col)
		t.binds = append(t.binds, binding{kind: bindConst, value: v})
	}
	extra := func(name, what string, kind int) {
		if !isCol(name) {
			errs = append(errs, fmt.Errorf("invalid %s %q", what, name))
		} else if slices.Contains(t.columns, name) {
			errs = append(errs, fmt.Errorf("%s %q is also mapped in columns or values", what, name))
		}
		t.columns = append(t.columns, name)
		t.binds = append(t.binds, binding{kind: kind})
	}
	if c.RunKeyColumn != "" {
		extra(c.RunKeyColumn, "run_key_column", bindRunKey)
	}
	if a := c.Attributes; a != nil {
		if a.NameColumn == "" {
			a.NameColumn = "name"
		}
		if a.ValueColumn == "" {
			a.ValueColumn = "value"
		}
		extra(a.NameColumn, "attributes.name_column", bindAttrName)
		extra(a.ValueColumn, "attributes.value_column", bindAttrValue)
		if len(a.Fields) == 0 {
			errs = append(errs, errors.New("attributes.fields is required (attribute name: record field, or a list of fields)"))
		}
		for name, field := range a.Fields {
			if name == "" || field == "" {
				errs = append(errs, fmt.Errorf("attributes.fields: empty name or field (%q: %q)", name, field))
			}
			t.attrs = append(t.attrs, attr{name, field})
		}
		slices.SortFunc(t.attrs, func(x, y attr) int { return strings.Compare(x.name, y.name) })
		switch a.Nulls {
		case "", "keep":
		case "skip":
			t.skipNull = true
		default:
			errs = append(errs, fmt.Errorf("attributes.nulls must be keep|skip, got %q", a.Nulls))
		}
		if t.mode != sqldb.ModeInsert && !slices.Contains(c.ConflictKeys, a.NameColumn) {
			errs = append(errs, fmt.Errorf("conflict_keys must include the attribute name column %q (one row per entity and attribute)", a.NameColumn))
		}
	}
	colPos := map[string]int{}
	for i, col := range t.columns {
		colPos[col] = i
	}
	switch t.mode {
	case sqldb.ModeInsert:
	case sqldb.ModeInsertIgnore, sqldb.ModeUpsert:
		if len(c.ConflictKeys) == 0 {
			errs = append(errs, fmt.Errorf("conflict_keys are required for mode %s", t.mode))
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
		t.keyIdx = append(t.keyIdx, i)
	}
	if t.mode == sqldb.ModeUpsert {
		t.update = c.UpdateColumns
		if len(t.update) == 0 {
			for _, col := range t.columns {
				if !slices.Contains(c.ConflictKeys, col) {
					t.update = append(t.update, col)
				}
			}
		}
		for _, u := range t.update {
			if _, ok := colPos[u]; !ok {
				errs = append(errs, fmt.Errorf("update column %q must be a mapped column", u))
			}
		}
	}
	if c.VersionColumn != "" {
		if t.mode != sqldb.ModeUpsert {
			errs = append(errs, errors.New("version_column requires mode upsert"))
		}
		if _, ok := colPos[c.VersionColumn]; !ok {
			errs = append(errs, fmt.Errorf("version_column %q must be a mapped column", c.VersionColumn))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	t.rowLimit = max(1, min(chunkSize, d.MaxParams()/len(t.columns)))
	return t, nil
}

func (t *target) stmt(d sqldb.Dialect, rows int) string {
	t.stmtMu.Lock()
	defer t.stmtMu.Unlock()
	if q, ok := t.stmtByN[rows]; ok {
		return q
	}
	q := d.BuildInsert(sqldb.InsertSpec{
		Table: t.cfg.Table, Columns: t.columns, Rows: rows, Mode: t.mode,
		ConflictKeys: t.cfg.ConflictKeys, UpdateColumns: t.update, VersionColumn: t.cfg.VersionColumn,
	})
	t.stmtByN[rows] = q
	return q
}

// Write implements ports.Destination. One transaction per batch across all
// tables: either the whole batch is visible everywhere or nowhere, so a
// checkpoint is never ahead of data. Tables are written in the listed order,
// so a parent table listed first satisfies foreign keys of later ones.
func (dst *Destination) Write(ctx context.Context, wb domain.WriteBatch) error {
	rowsByTarget := make([][][]any, len(dst.targets))
	total := 0
	for i, t := range dst.targets {
		rows, err := t.rows(wb)
		if err != nil {
			if len(dst.targets) > 1 {
				err = fmt.Errorf("%s: %w", t.cfg.Table, err)
			}
			return domain.Permanent(err)
		}
		rowsByTarget[i] = rows
		total += len(rows)
	}
	if total == 0 {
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
	for i, t := range dst.targets {
		rows := rowsByTarget[i]
		for start := 0; start < len(rows); start += t.rowLimit {
			end := min(start+t.rowLimit, len(rows))
			chunk := rows[start:end]
			args := make([]any, 0, len(chunk)*len(t.columns))
			for _, r := range chunk {
				args = append(args, r...)
			}
			if _, err := tx.ExecContext(tctx, t.stmt(dst.d, len(chunk)), args...); err != nil {
				return sqldb.Classify(fmt.Errorf("insert into %s: %w", t.cfg.Table, err))
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return sqldb.Classify(fmt.Errorf("commit: %w", err))
	}
	return nil
}

// rows projects records to column order (one row per record, or one per
// attribute) and de-duplicates by conflict key (last occurrence wins):
// PostgreSQL rejects a statement that would update the same row twice.
func (t *target) rows(wb domain.WriteBatch) ([][]any, error) {
	n := len(wb.Records)
	if t.attrs != nil {
		n *= len(t.attrs)
	}
	out := make([][]any, 0, n)
	var seen map[string]int
	if len(t.keyIdx) > 0 {
		seen = make(map[string]int, n)
	}
	add := func(row []any) error {
		if seen == nil {
			out = append(out, row)
			return nil
		}
		var kb strings.Builder
		for _, i := range t.keyIdx {
			if row[i] == nil {
				return fmt.Errorf("conflict key %q is null", t.columns[i])
			}
			fmt.Fprintf(&kb, "%T:%v\x1f", row[i], row[i])
		}
		k := kb.String()
		if pos, dup := seen[k]; dup {
			out[pos] = row
			return nil
		}
		seen[k] = len(out)
		out = append(out, row)
		return nil
	}
	for _, rec := range wb.Records {
		base := make([]any, len(t.columns))
		for i, b := range t.binds {
			switch b.kind {
			case bindConst:
				base[i] = b.value
			case bindRunKey:
				base[i] = wb.RunKey
			case bindField:
				v, err := dbValue(rec[b.field])
				if err != nil {
					return nil, fmt.Errorf("field %q: %w", b.field, err)
				}
				base[i] = v
			}
		}
		if t.attrs == nil {
			if err := add(base); err != nil {
				return nil, err
			}
			continue
		}
		for _, a := range t.attrs {
			v, err := attrValue(rec[a.field])
			if err != nil {
				return nil, fmt.Errorf("attribute %q (field %q): %w", a.name, a.field, err)
			}
			if v == nil && t.skipNull {
				continue
			}
			row := slices.Clone(base)
			for i, b := range t.binds {
				switch b.kind {
				case bindAttrName:
					row[i] = a.name
				case bindAttrValue:
					row[i] = v
				}
			}
			if err := add(row); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// constValue validates a static column value: a scalar (string, number,
// bool, time) or null.
func constValue(v any) (any, error) {
	switch v.(type) {
	case map[string]any, []any:
		return nil, errors.New("must be a single value (string, number, bool or null), not a map or list")
	}
	return dbValue(v)
}

// attrValue renders an attribute value as text (the value column is a single
// string column shared by every attribute); nil stays NULL.
func attrValue(v any) (any, error) {
	switch x := v.(type) {
	case nil:
		return nil, nil
	case string:
		return x, nil
	case []byte:
		return string(x), nil
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano), nil
	case bool:
		return strconv.FormatBool(x), nil
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64), nil
	case float32:
		return strconv.FormatFloat(float64(x), 'f', -1, 32), nil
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
