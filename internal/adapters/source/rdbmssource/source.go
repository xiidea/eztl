// Package rdbmssource extracts rows from a SQL database using keyset
// (incremental, recommended) or offset pagination.
package rdbmssource

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/xiidea/eztl/internal/adapters/sqldb"
	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/platform/confutil"
	"github.com/xiidea/eztl/internal/platform/ratelimit"
	"github.com/xiidea/eztl/internal/ports"
)

// Config is the YAML shape of an rdbms source.
type Config struct {
	Connection   string           `yaml:"connection"`
	Table        string           `yaml:"table"`
	Columns      []string         `yaml:"columns"` // empty = *
	Where        string           `yaml:"where"`   // trusted static SQL predicate (operator-controlled config)
	Mode         string           `yaml:"mode"`    // keyset (default) | offset
	KeyColumns   []string         `yaml:"key_columns"`
	BatchSize    int              `yaml:"batch_size"`
	QueryTimeout time.Duration    `yaml:"query_timeout"`
	RateLimit    ratelimit.Config `yaml:"rate_limit"`   // queries per second
	CursorScope  string           `yaml:"cursor_scope"` // pipeline | run (defaults: keyset=pipeline, offset=run)
}

// Source implements ports.Source.
type Source struct {
	db        *sql.DB
	d         sqldb.Dialect
	cfg       Config
	scope     domain.CursorScope
	limiter   *ratelimit.Limiter
	selectSQL string
}

// New is the registry factory.
func New(bc ports.BuildContext, raw map[string]any) (ports.Source, error) {
	var c Config
	if err := confutil.Decode(raw, &c); err != nil {
		return nil, err
	}
	if c.BatchSize == 0 {
		c.BatchSize = bc.BatchSize
	}
	if c.Mode == "" {
		c.Mode = "keyset"
	}
	if c.QueryTimeout == 0 {
		c.QueryTimeout = 60 * time.Second
	}
	if err := validate(c); err != nil {
		return nil, err
	}
	if bc.Connections == nil {
		return nil, errors.New("no connection provider")
	}
	conn, err := bc.Connections.SQL(c.Connection)
	if err != nil {
		return nil, err
	}
	d, err := sqldb.DialectFor(conn.Dialect)
	if err != nil {
		return nil, err
	}
	s := &Source{db: conn.DB, d: d, cfg: c, limiter: ratelimit.New(c.RateLimit)}
	switch c.CursorScope {
	case "pipeline":
		s.scope = domain.ScopePipeline
	case "run":
		s.scope = domain.ScopeRun
	default:
		s.scope = domain.ScopePipeline
		if c.Mode == "offset" {
			s.scope = domain.ScopeRun
		}
	}
	s.selectSQL = s.buildSelectList()
	return s, nil
}

func validate(c Config) error {
	var errs []error
	if c.Connection == "" {
		errs = append(errs, errors.New("connection is required"))
	}
	if !sqldb.ValidIdent(c.Table) {
		errs = append(errs, fmt.Errorf("invalid table %q", c.Table))
	}
	for _, col := range c.Columns {
		if !sqldb.ValidIdent(col) || strings.Contains(col, ".") {
			errs = append(errs, fmt.Errorf("invalid column %q", col))
		}
	}
	if len(c.KeyColumns) == 0 {
		errs = append(errs, errors.New("key_columns is required (unique, ordered key; e.g. [id] or [updated_at, id])"))
	}
	for _, col := range c.KeyColumns {
		if !sqldb.ValidIdent(col) || strings.Contains(col, ".") {
			errs = append(errs, fmt.Errorf("invalid key column %q", col))
		}
	}
	if c.Mode != "keyset" && c.Mode != "offset" {
		errs = append(errs, fmt.Errorf("mode must be keyset|offset, got %q", c.Mode))
	}
	if c.BatchSize < 1 || c.BatchSize > 100_000 {
		errs = append(errs, fmt.Errorf("batch_size must be in [1,100000], got %d", c.BatchSize))
	}
	if c.CursorScope != "" && c.CursorScope != "pipeline" && c.CursorScope != "run" {
		errs = append(errs, fmt.Errorf("cursor_scope must be pipeline|run, got %q", c.CursorScope))
	}
	if strings.Contains(c.Where, ";") {
		errs = append(errs, errors.New("where must be a single predicate (no ';')"))
	}
	if err := c.RateLimit.Validate(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (s *Source) buildSelectList() string {
	if len(s.cfg.Columns) == 0 {
		return "*"
	}
	cols := append([]string{}, s.cfg.Columns...)
	for _, k := range s.cfg.KeyColumns {
		found := false
		for _, c := range cols {
			if c == k {
				found = true
				break
			}
		}
		if !found {
			cols = append(cols, k) // keys must be read to build the next cursor
		}
	}
	q := make([]string, len(cols))
	for i, c := range cols {
		q[i] = s.d.QuoteIdent(c)
	}
	return strings.Join(q, ", ")
}

// CursorScope implements ports.Source.
func (s *Source) CursorScope() domain.CursorScope { return s.scope }

// position is the JSON cursor: keyset keys or numeric offset.
type position struct {
	keys   []any
	offset int64
}

func (s *Source) decode(c domain.Cursor) (position, error) {
	if c == "" {
		return position{}, nil
	}
	if s.cfg.Mode == "offset" {
		n, err := strconv.ParseInt(string(c), 10, 64)
		if err != nil {
			return position{}, domain.Permanent(fmt.Errorf("bad offset cursor %q: %w", c, err))
		}
		return position{offset: n}, nil
	}
	keys, err := sqldb.DecodeValues(string(c))
	if err != nil {
		return position{}, domain.Permanent(err)
	}
	if len(keys) != len(s.cfg.KeyColumns) {
		return position{}, domain.Permanent(fmt.Errorf("cursor has %d keys, config has %d key_columns", len(keys), len(s.cfg.KeyColumns)))
	}
	return position{keys: keys}, nil
}

// Open implements ports.Source.
func (s *Source) Open(_ context.Context, from domain.Cursor) (ports.Stream, error) {
	pos, err := s.decode(from)
	if err != nil {
		return nil, err
	}
	return &stream{s: s, pos: pos}, nil
}

type stream struct {
	s    *Source
	pos  position
	done bool
}

func (st *stream) Close() error { return nil }

func (st *stream) query() (string, []any) {
	s := st.s
	var where []string
	var args []any
	n := 0
	ph := func() string { n++; return s.d.Placeholder(n) }
	if s.cfg.Where != "" {
		where = append(where, "("+s.cfg.Where+")")
	}
	keys := make([]string, len(s.cfg.KeyColumns))
	for i, k := range s.cfg.KeyColumns {
		keys[i] = s.d.QuoteIdent(k)
	}
	if s.cfg.Mode == "keyset" && st.pos.keys != nil {
		phs := make([]string, len(keys))
		for i := range keys {
			phs[i] = ph()
		}
		if len(keys) == 1 {
			where = append(where, keys[0]+" > "+phs[0])
		} else {
			where = append(where, "("+strings.Join(keys, ", ")+") > ("+strings.Join(phs, ", ")+")")
		}
		args = append(args, st.pos.keys...)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "SELECT %s FROM %s", s.selectSQL, s.d.QuoteIdent(s.cfg.Table))
	if len(where) > 0 {
		b.WriteString(" WHERE " + strings.Join(where, " AND "))
	}
	b.WriteString(" ORDER BY " + strings.Join(keys, ", "))
	fmt.Fprintf(&b, " LIMIT %d", s.cfg.BatchSize)
	if s.cfg.Mode == "offset" && st.pos.offset > 0 {
		fmt.Fprintf(&b, " OFFSET %d", st.pos.offset)
	}
	return b.String(), args
}

// Next implements ports.Stream. Position only advances on success.
func (st *stream) Next(ctx context.Context) (domain.Batch, error) {
	if st.done {
		return domain.Batch{}, io.EOF
	}
	s := st.s
	if err := s.limiter.Wait(ctx); err != nil {
		return domain.Batch{}, err
	}
	qctx, cancel := context.WithTimeout(ctx, s.cfg.QueryTimeout)
	defer cancel()
	q, args := st.query()
	rows, err := s.db.QueryContext(qctx, q, args...)
	if err != nil {
		return domain.Batch{}, sqldb.Classify(fmt.Errorf("query %s: %w", s.cfg.Table, err))
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return domain.Batch{}, sqldb.Classify(err)
	}
	keyIdx, err := s.keyIndexes(cols)
	if err != nil {
		return domain.Batch{}, err
	}
	records := make([]domain.Record, 0, s.cfg.BatchSize)
	var lastKeys []any
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return domain.Batch{}, sqldb.Classify(err)
		}
		rec := make(domain.Record, len(cols))
		for i, c := range cols {
			v := vals[i]
			if b, ok := v.([]byte); ok {
				v = string(b)
			}
			rec[c] = v
		}
		records = append(records, rec)
		lastKeys = make([]any, len(keyIdx))
		for i, idx := range keyIdx {
			lastKeys[i] = rec[cols[idx]]
			// A NULL key would become the cursor, and `(k) > (NULL)` matches
			// nothing: the pipeline would silently stall forever. Fail loudly.
			if lastKeys[i] == nil && s.cfg.Mode == "keyset" {
				return domain.Batch{}, domain.Permanent(fmt.Errorf(
					"key column %q is NULL in %s; keyset key_columns must be NOT NULL (backfill or exclude NULLs via where)",
					s.cfg.KeyColumns[i], s.cfg.Table))
			}
		}
	}
	if err := rows.Err(); err != nil {
		return domain.Batch{}, sqldb.Classify(err)
	}
	if len(records) == 0 {
		st.done = true
		return domain.Batch{}, io.EOF
	}

	next := st.pos
	var cursor string
	if s.cfg.Mode == "offset" {
		next.offset += int64(len(records))
		cursor = strconv.FormatInt(next.offset, 10)
	} else {
		next.keys = lastKeys
		if cursor, err = sqldb.EncodeValues(lastKeys); err != nil {
			return domain.Batch{}, domain.Permanent(err)
		}
	}
	st.pos = next
	if len(records) < s.cfg.BatchSize {
		st.done = true
	}
	return domain.Batch{Records: records, Cursor: domain.Cursor(cursor)}, nil
}

func (s *Source) keyIndexes(cols []string) ([]int, error) {
	idx := make([]int, len(s.cfg.KeyColumns))
	for i, k := range s.cfg.KeyColumns {
		idx[i] = -1
		for j, c := range cols {
			if strings.EqualFold(c, k) {
				idx[i] = j
				break
			}
		}
		if idx[i] < 0 {
			return nil, domain.Permanent(fmt.Errorf("key column %q not in result set %v", k, cols))
		}
	}
	return idx, nil
}
