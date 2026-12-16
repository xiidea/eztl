package restsource_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiidea/eztl/internal/adapters/source/restsource"
	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/ports"
)

func items(from, to int) []map[string]any {
	var out []map[string]any
	for i := from; i < to; i++ {
		out = append(out, map[string]any{"id": i, "price": float64(i) + 0.25})
	}
	return out
}

func collect(t *testing.T, src ports.Source, from domain.Cursor) ([]domain.Record, []domain.Cursor, error) {
	t.Helper()
	st, err := src.Open(context.Background(), from)
	if err != nil {
		t.Fatal(err)
	}
	var recs []domain.Record
	var curs []domain.Cursor
	for {
		b, err := st.Next(context.Background())
		if errors.Is(err, io.EOF) {
			return recs, curs, nil
		}
		if err != nil {
			return recs, curs, err
		}
		recs = append(recs, b.Records...)
		curs = append(curs, b.Cursor)
	}
}

func newSource(t *testing.T, raw map[string]any) ports.Source {
	t.Helper()
	s, err := restsource.New(ports.BuildContext{BatchSize: 10}, raw)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestPagePaginationWithAuthAndRecordsPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer s3cret" || r.URL.Query().Get("status") != "open" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		size, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		start := (page - 1) * size
		end := min(start+size, 23)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"items": items(start, max(start, end))}})
	}))
	defer srv.Close()
	src := newSource(t, map[string]any{
		"url": srv.URL, "query": map[string]any{"status": "open"},
		"auth":         map[string]any{"type": "bearer", "token": "s3cret"},
		"records_path": "data.items",
		"pagination":   map[string]any{"type": "page", "page_param": "page", "size_param": "per_page", "page_size": 10},
	})
	recs, curs, err := collect(t, src, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 23 || len(curs) != 3 {
		t.Fatalf("records=%d pages=%d", len(recs), len(curs))
	}
	if recs[22]["id"] != int64(22) || recs[0]["price"] != 0.25 {
		t.Fatalf("json numbers not normalised: %#v", recs[22])
	}
	// Resume within the run from the checkpoint after page 1.
	rest, _, err := collect(t, src, curs[0])
	if err != nil || len(rest) != 13 || rest[0]["id"] != int64(10) {
		t.Fatalf("resume: n=%d err=%v", len(rest), err)
	}
}

func TestCursorPagination(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		after, _ := strconv.Atoi(r.URL.Query().Get("after"))
		end := min(after+10, 25)
		next := any(nil)
		if end < 25 {
			next = strconv.Itoa(end)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"results": items(after, end), "meta": map[string]any{"next": next}})
	}))
	defer srv.Close()
	src := newSource(t, map[string]any{
		"url": srv.URL, "records_path": "results",
		"pagination": map[string]any{"type": "cursor", "cursor_param": "after", "cursor_path": "meta.next"},
	})
	recs, _, err := collect(t, src, "")
	if err != nil || len(recs) != 25 {
		t.Fatalf("records=%d err=%v", len(recs), err)
	}
}

func TestRateLimitedTooManyRequestsIsRetryableWithRetryAfter(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_ = json.NewEncoder(w).Encode(items(0, 3))
	}))
	defer srv.Close()
	src := newSource(t, map[string]any{"url": srv.URL})
	st, _ := src.Open(context.Background(), "")
	_, err := st.Next(context.Background())
	retry, after := domain.Classify(err)
	if !retry || after != 7*time.Second {
		t.Fatalf("retry=%v after=%v err=%v", retry, after, err)
	}
	// Position did not advance: the retried call returns the data.
	b, err := st.Next(context.Background())
	if err != nil || len(b.Records) != 3 {
		t.Fatalf("after retry: %v %v", b, err)
	}
	if _, err := st.Next(context.Background()); !errors.Is(err, io.EOF) {
		t.Fatalf("want EOF, got %v", err)
	}
}

func TestClientErrorsArePermanent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"bad filter"}`, http.StatusBadRequest)
	}))
	defer srv.Close()
	_, _, err := collect(t, newSource(t, map[string]any{"url": srv.URL}), "")
	if ok, _ := domain.Classify(err); err == nil || ok {
		t.Fatalf("want permanent, got %v", err)
	}
}

func TestClientSideRateLimit(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		off, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		_ = json.NewEncoder(w).Encode(items(off, min(off+1, 6)))
	}))
	defer srv.Close()
	src := newSource(t, map[string]any{
		"url": srv.URL, "rate_limit": map[string]any{"qps": 20, "burst": 1},
		"pagination": map[string]any{"type": "offset", "offset_param": "offset", "page_size": 1},
	})
	start := time.Now()
	recs, _, err := collect(t, src, "")
	if err != nil || len(recs) != 6 {
		t.Fatal(err, len(recs))
	}
	// 7 requests (6 pages + empty) at 20 qps with burst 1 => >= 300ms.
	if el := time.Since(start); el < 280*time.Millisecond {
		t.Fatalf("rate limit not applied: %d calls in %s", calls.Load(), el)
	}
}

func TestMaxResponseBytes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(items(0, 1000))
	}))
	defer srv.Close()
	_, _, err := collect(t, newSource(t, map[string]any{"url": srv.URL, "max_response_bytes": 1024}), "")
	if ok, _ := domain.Classify(err); err == nil || ok {
		t.Fatalf("want permanent size error, got %v", err)
	}
}

func TestConfigValidation(t *testing.T) {
	bad := []map[string]any{
		{"url": "not a url"},
		{"url": "ftp://x"},
		{"url": "http://x", "method": "DELETE"},
		{"url": "http://x", "pagination": map[string]any{"type": "page"}},
		{"url": "http://x", "pagination": map[string]any{"type": "cursor", "cursor_param": "c"}},
		{"url": "http://x", "auth": map[string]any{"type": "bearer"}},
		{"url": "http://x", "bogus": true},
	}
	for i, raw := range bad {
		if _, err := restsource.New(ports.BuildContext{BatchSize: 10}, raw); err == nil {
			t.Errorf("case %d: expected error", i)
		}
	}
}

type fakeConns map[string]ports.HTTPConn

func (f fakeConns) SQL(string) (ports.SQLConn, error) { return ports.SQLConn{}, errors.New("no sql") }
func (f fakeConns) HTTP(n string) (ports.HTTPConn, error) {
	c, ok := f[n]
	if !ok {
		return c, errors.New("unknown")
	}
	return c, nil
}

type countingLimiter struct{ n atomic.Int32 }

func (c *countingLimiter) Wait(context.Context) error { c.n.Add(1); return nil }

func TestHTTPConnection(t *testing.T) {
	var seen *http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r
		_ = json.NewEncoder(w).Encode(items(0, 2))
	}))
	defer srv.Close()
	base, _ := url.Parse(srv.URL + "/api/v2")
	lim := &countingLimiter{}
	conn := ports.HTTPConn{
		Name: "crm", BaseURL: base, Client: srv.Client(), Timeout: time.Second, Limiter: lim,
		Headers: http.Header{"Authorization": {"Bearer conn-token"}, "X-Client": {"eztl"}},
		Query:   url.Values{"tenant": {"7"}},
	}
	bc := ports.BuildContext{BatchSize: 10, Connections: fakeConns{"crm": conn}}
	newSrc := func(raw map[string]any) ports.Source {
		s, err := restsource.New(bc, raw)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	a := newSrc(map[string]any{"connection": "crm", "path": "/items?status=open", "headers": map[string]any{"X-Client": "override"}})
	b := newSrc(map[string]any{"connection": "crm", "path": "orders"})

	recs, _, err := collect(t, a, "")
	if err != nil || len(recs) != 2 {
		t.Fatalf("a: %v %v", recs, err)
	}
	if seen.URL.Path != "/api/v2/items" || seen.URL.Query().Get("status") != "open" || seen.URL.Query().Get("tenant") != "7" {
		t.Fatalf("url: %s", seen.URL)
	}
	if seen.Header.Get("Authorization") != "Bearer conn-token" || seen.Header.Get("X-Client") != "override" {
		t.Fatalf("headers: %v", seen.Header)
	}
	if _, _, err := collect(t, b, ""); err != nil || seen.URL.Path != "/api/v2/orders" {
		t.Fatalf("b: %s %v", seen.URL, err)
	}
	if lim.n.Load() != 2 {
		t.Fatalf("both sources must share the connection limiter, got %d waits", lim.n.Load())
	}

	for i, raw := range []map[string]any{
		{"connection": "crm", "url": "http://x"},
		{"connection": "crm", "path": "/x", "auth": map[string]any{"type": "bearer", "token": "t"}},
		{"connection": "crm", "path": "https://evil.example/x"},
		{"connection": "nope", "path": "/x"},
		{"url": "http://x", "path": "/x"},
	} {
		if _, err := restsource.New(bc, raw); err == nil {
			t.Errorf("case %d: expected error", i)
		}
	}
}
