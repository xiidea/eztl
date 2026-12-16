package app

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/xiidea/eztl/internal/adapters/sqldb"
	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/platform/ratelimit"
	"github.com/xiidea/eztl/internal/ports"
	"github.com/xiidea/eztl/internal/registry"
)

// connHandle is one materialised connection version.
type connHandle struct {
	key  string // name@fingerprint
	name string
	sql  *ports.SQLConn
	http *ports.HTTPConn
	// transport is closed with the handle (idle HTTP connections).
	transport *http.Transport
}

func (h *connHandle) close() {
	if h.sql != nil {
		_ = h.sql.DB.Close()
	}
	if h.transport != nil {
		h.transport.CloseIdleConnections()
	}
}

// connManager owns every pool. Pools are keyed by connection name and a
// fingerprint of its full configuration, so an edited connection gets a fresh
// pool while runs still using the old version keep theirs until they finish.
type connManager struct {
	mu      sync.Mutex
	current map[string]*connHandle // name -> latest version
	all     map[string]*connHandle // key -> handle (current + retired)
}

func newConnManager() *connManager {
	return &connManager{current: map[string]*connHandle{}, all: map[string]*connHandle{}}
}

// fingerprint is a stable hash of a connection's full configuration.
func fingerprint(v any) string {
	b, _ := yaml.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// Sync makes defs the current set, opening handles for new or changed
// connections. Handles of removed/changed connections are kept until GC.
func (m *connManager) Sync(defs map[string]config.ConnectionConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := map[string]*connHandle{}
	for name, cc := range defs {
		key := name + "@" + fingerprint(cc)
		if h, ok := m.all[key]; ok {
			next[name] = h
			continue
		}
		h, err := openHandle(name, key, cc)
		if err != nil {
			return fmt.Errorf("connection %s: %w", name, err)
		}
		m.all[key] = h
		next[name] = h
	}
	m.current = next
	return nil
}

// Current returns the current handle for name.
func (m *connManager) Current(name string) (*connHandle, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	h, ok := m.current[name]
	return h, ok
}

// GC closes handles that are neither current nor referenced by `inUse` keys.
func (m *connManager) GC(inUse map[string]bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	current := map[string]bool{}
	for _, h := range m.current {
		current[h.key] = true
	}
	for key, h := range m.all {
		if !current[key] && !inUse[key] {
			h.close()
			delete(m.all, key)
		}
	}
}

// CloseAll closes every handle.
func (m *connManager) CloseAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, h := range m.all {
		h.close()
		delete(m.all, key)
	}
	m.current = map[string]*connHandle{}
}

// recorder is the ConnectionProvider handed to one pipeline build. It
// records the exact connection versions the pipeline captured, which become
// part of the pipeline's version and keep those pools alive while it runs.
type recorder struct {
	m    *connManager
	used map[string]string // name -> key
}

func (m *connManager) recorder() *recorder { return &recorder{m: m, used: map[string]string{}} }

func (r *recorder) get(name string) (*connHandle, error) {
	h, ok := r.m.Current(name)
	if !ok {
		r.m.mu.Lock()
		names := make([]string, 0, len(r.m.current))
		for n := range r.m.current {
			names = append(names, n)
		}
		r.m.mu.Unlock()
		sort.Strings(names)
		return nil, fmt.Errorf("unknown connection %q (defined: %v)", name, names)
	}
	r.used[name] = h.key
	return h, nil
}

func (r *recorder) SQL(name string) (ports.SQLConn, error) {
	h, err := r.get(name)
	if err != nil {
		return ports.SQLConn{}, err
	}
	if h.sql == nil {
		return ports.SQLConn{}, fmt.Errorf("connection %q is not a database connection", name)
	}
	return *h.sql, nil
}

func (r *recorder) HTTP(name string) (ports.HTTPConn, error) {
	h, err := r.get(name)
	if err != nil {
		return ports.HTTPConn{}, err
	}
	if h.http == nil {
		return ports.HTTPConn{}, fmt.Errorf("connection %q is not an http connection", name)
	}
	return *h.http, nil
}

// keys returns the recorded connection keys, sorted.
func (r *recorder) keys() []string {
	out := make([]string, 0, len(r.used))
	for _, k := range r.used {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func openHandle(name, key string, cc config.ConnectionConfig) (*connHandle, error) {
	h := &connHandle{key: key, name: name}
	if cc.IsSQL() {
		dsn := cc.DSN
		if cc.ReadOnly {
			var err error
			if dsn, err = sqldb.ReadOnlyDSN(cc.Kind(), dsn); err != nil {
				return nil, err
			}
		}
		db, d, err := sqldb.Open(cc.Kind(), dsn, sqldb.PoolConfig{
			MaxOpenConns: cc.MaxOpenConns, MaxIdleConns: cc.MaxIdleConns,
			ConnMaxLifetime: cc.ConnMaxLifetime, ConnMaxIdleTime: cc.ConnMaxIdleTime,
		})
		if err != nil {
			return nil, err
		}
		h.sql = &ports.SQLConn{Name: name, Dialect: d.Name(), DB: db, ReadOnly: cc.ReadOnly}
		return h, nil
	}
	hc, tr, err := OpenHTTP(name, cc)
	if err != nil {
		return nil, err
	}
	h.http, h.transport = &hc, tr
	return h, nil
}

// OpenHTTP resolves an HTTP connection definition (exported for the admin
// API's connection test).
func OpenHTTP(name string, cc config.ConnectionConfig) (ports.HTTPConn, *http.Transport, error) {
	base, err := url.Parse(cc.BaseURL)
	if err != nil {
		return ports.HTTPConn{}, nil, err
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if cc.TLS.CAPEM != "" {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM([]byte(cc.TLS.CAPEM)) {
			return ports.HTTPConn{}, nil, fmt.Errorf("tls.ca_pem contains no valid certificate")
		}
		tlsCfg.RootCAs = pool
	}
	tr := &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		TLSClientConfig:     tlsCfg,
		MaxConnsPerHost:     cc.MaxConnsPerHost,
		MaxIdleConnsPerHost: max(1, cc.MaxConnsPerHost/2),
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	headers := http.Header{}
	for k, v := range cc.Headers {
		headers.Set(k, v)
	}
	switch a := cc.Auth; a.Type {
	case "bearer":
		headers.Set("Authorization", "Bearer "+a.Token)
	case "basic":
		headers.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(a.Username+":"+a.Password)))
	case "header":
		headers.Set(a.Header, a.Value)
	}
	for k, v := range cc.SecretHeaders { // validated not to overlap cc.Headers
		headers.Set(k, v)
	}
	query := url.Values{}
	for k, v := range cc.Query {
		query.Set(k, v)
	}
	for k, v := range cc.SecretQuery {
		query.Set(k, v)
	}
	return ports.HTTPConn{
		Name: name, BaseURL: base, Headers: headers, Query: query, Timeout: cc.Timeout,
		Client:   &http.Client{Transport: tr},
		ReadOnly: true,
		// A nil *Limiter is a valid no-op limiter, so this is never a nil interface call.
		Limiter: ratelimit.New(cc.RateLimit),
	}, tr, nil
}

// ValidatePipeline deep-validates a pipeline definition exactly as a worker
// would build it, against the given connections. Pools are opened lazily and
// closed again, so nothing connects to any database or API.
func ValidatePipeline(reg *registry.Set, conns map[string]config.ConnectionConfig, pc config.PipelineConfig, log *slog.Logger) error {
	if err := pc.Validate(); err != nil {
		return err
	}
	m := newConnManager()
	defer m.CloseAll()
	if err := m.Sync(conns); err != nil {
		return err
	}
	hc := &http.Client{}
	_, err := BuildPipeline(pc, reg, m.recorder(), hc, log)
	return err
}
