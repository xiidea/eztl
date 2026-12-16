// Package restsource extracts JSON records from paginated HTTP APIs with
// rate limiting, Retry-After aware error classification and bounded reads.
package restsource

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/platform/confutil"
	"github.com/xiidea/eztl/internal/platform/ratelimit"
	"github.com/xiidea/eztl/internal/ports"
)

// Config is the YAML shape of a rest source.
type Config struct {
	// Connection names an http connection (base URL, auth, default headers,
	// shared rate limit); Path is appended to its base URL. Alternatively set
	// URL (and Auth) inline.
	Connection       string            `yaml:"connection"`
	Path             string            `yaml:"path"`
	URL              string            `yaml:"url"`
	Method           string            `yaml:"method"` // GET (default) | POST
	Headers          map[string]string `yaml:"headers"`
	Query            map[string]string `yaml:"query"`
	Body             string            `yaml:"body"` // static body for POST
	Auth             AuthConfig        `yaml:"auth"`
	RecordsPath      string            `yaml:"records_path"` // dot path to the array; "" = response root
	Pagination       Pagination        `yaml:"pagination"`
	Timeout          time.Duration     `yaml:"timeout"`
	RateLimit        ratelimit.Config  `yaml:"rate_limit"`
	MaxPages         int               `yaml:"max_pages"`          // safety cap per run (0 = unlimited)
	MaxResponseBytes int64             `yaml:"max_response_bytes"` // default 32 MiB
}

// AuthConfig supports common schemes; secrets should come from ${ENV}.
type AuthConfig struct {
	Type     string `yaml:"type"` // "" | bearer | basic | header
	Token    string `yaml:"token"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	Header   string `yaml:"header"`
	Value    string `yaml:"value"`
}

// Pagination selects the paging strategy.
type Pagination struct {
	Type        string `yaml:"type"` // none (default) | page | offset | cursor
	PageSize    int    `yaml:"page_size"`
	SizeParam   string `yaml:"size_param"`   // e.g. "per_page" / "limit"
	PageParam   string `yaml:"page_param"`   // page: e.g. "page"
	StartPage   int    `yaml:"start_page"`   // page: default 1
	OffsetParam string `yaml:"offset_param"` // offset: e.g. "offset"
	CursorParam string `yaml:"cursor_param"` // cursor: request param carrying the cursor
	CursorPath  string `yaml:"cursor_path"`  // cursor: dot path of the next cursor in the response
}

// Source implements ports.Source.
type Source struct {
	cfg     Config
	client  *http.Client
	limiter *ratelimit.Limiter
	base    *url.URL
	// From the http connection (empty for inline sources).
	connLimiter interface{ Wait(context.Context) error }
	connHeaders http.Header
	connQuery   url.Values
}

// New is the registry factory.
func New(bc ports.BuildContext, raw map[string]any) (ports.Source, error) {
	var c Config
	if err := confutil.Decode(raw, &c); err != nil {
		return nil, err
	}
	src := &Source{client: bc.HTTPClient}
	if c.Connection != "" {
		if c.URL != "" || c.Auth.Type != "" {
			return nil, errors.New("with connection, set path instead of url, and configure auth on the connection")
		}
		if bc.Connections == nil {
			return nil, errors.New("no connection provider")
		}
		hc, err := bc.Connections.HTTP(c.Connection)
		if err != nil {
			return nil, err
		}
		full, err := joinPath(hc.BaseURL, c.Path)
		if err != nil {
			return nil, err
		}
		c.URL = full
		if c.Timeout == 0 {
			c.Timeout = hc.Timeout
		}
		src.client, src.connLimiter, src.connHeaders, src.connQuery = hc.Client, hc.Limiter, hc.Headers, hc.Query
	} else if c.Path != "" {
		return nil, errors.New("path requires connection; use url for inline sources")
	}
	applyDefaults(&c, bc.BatchSize)
	u, err := validate(c)
	if err != nil {
		return nil, err
	}
	if src.client == nil {
		src.client = &http.Client{}
	}
	src.cfg, src.base, src.limiter = c, u, ratelimit.New(c.RateLimit)
	return src, nil
}

// joinPath appends path (which may carry its own query) to base.
func joinPath(base *url.URL, path string) (string, error) {
	p, err := url.Parse(path)
	if err != nil {
		return "", fmt.Errorf("invalid path %q: %w", path, err)
	}
	if p.IsAbs() || p.Host != "" {
		return "", fmt.Errorf("path %q must be relative to the connection's base_url", path)
	}
	u := base.JoinPath(p.Path)
	q := u.Query()
	for k, vs := range p.Query() {
		for _, v := range vs {
			q.Add(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func applyDefaults(c *Config, batch int) {
	if c.Method == "" {
		c.Method = http.MethodGet
	}
	c.Method = strings.ToUpper(c.Method)
	if c.Pagination.Type == "" {
		c.Pagination.Type = "none"
	}
	if c.Pagination.PageSize == 0 {
		c.Pagination.PageSize = batch
	}
	if c.Pagination.Type == "page" && c.Pagination.StartPage == 0 {
		c.Pagination.StartPage = 1
	}
	if c.Timeout == 0 {
		c.Timeout = 30 * time.Second
	}
	if c.MaxResponseBytes == 0 {
		c.MaxResponseBytes = 32 << 20
	}
}

func validate(c Config) (*url.URL, error) {
	var errs []error
	u, err := url.Parse(c.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		errs = append(errs, fmt.Errorf("url must be an absolute http(s) URL, got %q", c.URL))
	}
	if c.Method != http.MethodGet && c.Method != http.MethodPost {
		errs = append(errs, fmt.Errorf("method must be GET or POST, got %q", c.Method))
	}
	p := c.Pagination
	switch p.Type {
	case "none":
	case "page":
		if p.PageParam == "" {
			errs = append(errs, errors.New("pagination.page_param is required for page pagination"))
		}
	case "offset":
		if p.OffsetParam == "" {
			errs = append(errs, errors.New("pagination.offset_param is required for offset pagination"))
		}
	case "cursor":
		if p.CursorParam == "" || p.CursorPath == "" {
			errs = append(errs, errors.New("pagination.cursor_param and cursor_path are required for cursor pagination"))
		}
	default:
		errs = append(errs, fmt.Errorf("pagination.type must be none|page|offset|cursor, got %q", p.Type))
	}
	if p.PageSize < 1 {
		errs = append(errs, errors.New("pagination.page_size must be >= 1"))
	}
	switch c.Auth.Type {
	case "":
	case "bearer":
		if c.Auth.Token == "" {
			errs = append(errs, errors.New("auth.token is required for bearer auth"))
		}
	case "basic":
		if c.Auth.Username == "" {
			errs = append(errs, errors.New("auth.username is required for basic auth"))
		}
	case "header":
		if c.Auth.Header == "" {
			errs = append(errs, errors.New("auth.header is required for header auth"))
		}
	default:
		errs = append(errs, fmt.Errorf("auth.type must be bearer|basic|header, got %q", c.Auth.Type))
	}
	if c.Timeout < 0 || c.MaxPages < 0 || c.MaxResponseBytes < 0 {
		errs = append(errs, errors.New("timeout, max_pages and max_response_bytes must be >= 0"))
	}
	if err := c.RateLimit.Validate(); err != nil {
		errs = append(errs, err)
	}
	return u, errors.Join(errs...)
}

// CursorScope implements ports.Source. API page positions are only
// meaningful within the run that produced them.
func (s *Source) CursorScope() domain.CursorScope { return domain.ScopeRun }

// position is the JSON cursor persisted in checkpoints.
type position struct {
	Page   int    `json:"page,omitempty"`
	Offset int64  `json:"offset,omitempty"`
	Cursor string `json:"cursor,omitempty"`
	Done   bool   `json:"done,omitempty"`
	Pages  int    `json:"pages,omitempty"`
}

// Open implements ports.Source.
func (s *Source) Open(_ context.Context, from domain.Cursor) (ports.Stream, error) {
	pos := position{Page: s.cfg.Pagination.StartPage}
	if from != "" {
		if err := json.Unmarshal([]byte(from), &pos); err != nil {
			return nil, domain.Permanent(fmt.Errorf("bad rest cursor: %w", err))
		}
	}
	return &stream{s: s, pos: pos}, nil
}

type stream struct {
	s   *Source
	pos position
}

func (st *stream) Close() error { return nil }

// Next implements ports.Stream. The position only advances on success.
func (st *stream) Next(ctx context.Context) (domain.Batch, error) {
	s, p := st.s, st.s.cfg.Pagination
	if st.pos.Done || (s.cfg.MaxPages > 0 && st.pos.Pages >= s.cfg.MaxPages) {
		return domain.Batch{}, io.EOF
	}
	if s.connLimiter != nil {
		if err := s.connLimiter.Wait(ctx); err != nil {
			return domain.Batch{}, err
		}
	}
	if err := s.limiter.Wait(ctx); err != nil {
		return domain.Batch{}, err
	}
	body, err := st.fetch(ctx)
	if err != nil {
		return domain.Batch{}, err
	}
	recs, err := extractRecords(body, s.cfg.RecordsPath)
	if err != nil {
		return domain.Batch{}, domain.Permanent(err)
	}

	next := st.pos
	next.Pages++
	switch p.Type {
	case "none":
		next.Done = true
	case "page":
		next.Page++
		next.Done = len(recs) < p.PageSize
	case "offset":
		next.Offset += int64(len(recs))
		next.Done = len(recs) < p.PageSize
	case "cursor":
		c, _ := lookup(body, p.CursorPath)
		next.Cursor = scalarString(c)
		next.Done = next.Cursor == "" || len(recs) == 0
	}
	if len(recs) == 0 {
		next.Done = true
	}
	cur, err := json.Marshal(next)
	if err != nil {
		return domain.Batch{}, domain.Permanent(err)
	}
	st.pos = next
	if len(recs) == 0 {
		return domain.Batch{}, io.EOF
	}
	return domain.Batch{Records: recs, Cursor: domain.Cursor(cur)}, nil
}

func (st *stream) fetch(ctx context.Context) (any, error) {
	s, p := st.s, st.s.cfg.Pagination
	u := *s.base
	q := u.Query()
	for k, vs := range s.connQuery {
		q[k] = append([]string(nil), vs...)
	}
	for k, v := range s.cfg.Query {
		q.Set(k, v)
	}
	if p.SizeParam != "" && p.Type != "none" {
		q.Set(p.SizeParam, strconv.Itoa(p.PageSize))
	}
	switch p.Type {
	case "page":
		q.Set(p.PageParam, strconv.Itoa(st.pos.Page))
	case "offset":
		q.Set(p.OffsetParam, strconv.FormatInt(st.pos.Offset, 10))
	case "cursor":
		if st.pos.Cursor != "" {
			q.Set(p.CursorParam, st.pos.Cursor)
		}
	}
	u.RawQuery = q.Encode()

	rctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	var reqBody io.Reader
	if s.cfg.Body != "" {
		reqBody = bytes.NewBufferString(s.cfg.Body)
	}
	req, err := http.NewRequestWithContext(rctx, s.cfg.Method, u.String(), reqBody)
	if err != nil {
		return nil, domain.Permanent(err)
	}
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, vs := range s.connHeaders {
		req.Header[k] = append([]string(nil), vs...)
	}
	for k, v := range s.cfg.Headers {
		req.Header.Set(k, v)
	}
	switch a := s.cfg.Auth; a.Type {
	case "bearer":
		req.Header.Set("Authorization", "Bearer "+a.Token)
	case "basic":
		req.SetBasicAuth(a.Username, a.Password)
	case "header":
		req.Header.Set(a.Header, a.Value)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, domain.Retryable(fmt.Errorf("%s %s: %w", s.cfg.Method, redact(u), err), 0)
	}
	defer resp.Body.Close()
	limited := io.LimitReader(resp.Body, s.cfg.MaxResponseBytes+1)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		snippet, _ := io.ReadAll(io.LimitReader(limited, 512))
		err := fmt.Errorf("%s %s: HTTP %d: %s", s.cfg.Method, redact(u), resp.StatusCode, strings.TrimSpace(string(snippet)))
		switch resp.StatusCode {
		case http.StatusTooManyRequests, http.StatusRequestTimeout, http.StatusInternalServerError,
			http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return nil, domain.Retryable(err, parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()))
		}
		return nil, domain.Permanent(err)
	}
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, domain.Retryable(fmt.Errorf("read body: %w", err), 0)
	}
	if int64(len(data)) > s.cfg.MaxResponseBytes {
		return nil, domain.Permanent(fmt.Errorf("response exceeds max_response_bytes (%d); lower page_size", s.cfg.MaxResponseBytes))
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var body any
	if err := dec.Decode(&body); err != nil {
		return nil, domain.Permanent(fmt.Errorf("decode JSON: %w", err))
	}
	return body, nil
}

// parseRetryAfter accepts delta-seconds or an HTTP-date.
func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := t.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

func redact(u url.URL) string {
	u.RawQuery = ""
	u.User = nil
	return u.String()
}

// lookup walks a dot path ("data.items") through decoded JSON objects.
func lookup(v any, path string) (any, bool) {
	if path == "" {
		return v, true
	}
	for _, part := range strings.Split(path, ".") {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, false
		}
		if v, ok = m[part]; !ok {
			return nil, false
		}
	}
	return v, true
}

func extractRecords(body any, path string) ([]domain.Record, error) {
	v, ok := lookup(body, path)
	if !ok {
		return nil, fmt.Errorf("records_path %q not found in response", path)
	}
	if v == nil {
		return nil, nil
	}
	arr, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("records_path %q is %T, want array", path, v)
	}
	out := make([]domain.Record, 0, len(arr))
	for i, item := range arr {
		obj, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("record %d is %T, want object", i, item)
		}
		rec := make(domain.Record, len(obj))
		for k, val := range obj {
			rec[k] = normalize(val)
		}
		out = append(out, rec)
	}
	return out, nil
}

// normalize turns json.Number into int64 or float64, recursively.
func normalize(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		f, _ := x.Float64()
		return f
	case map[string]any:
		for k, e := range x {
			x[k] = normalize(e)
		}
	case []any:
		for i, e := range x {
			x[i] = normalize(e)
		}
	}
	return v
}

func scalarString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	}
	return fmt.Sprint(v)
}
