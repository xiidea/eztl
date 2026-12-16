package config

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/xiidea/eztl/internal/adapters/sqldb"
	"github.com/xiidea/eztl/internal/platform/ratelimit"
)

// Connection types.
const (
	ConnPostgres = "postgres"
	ConnSQLite   = "sqlite"
	ConnHTTP     = "http"
)

// ConnectionConfig is a named connection shared by sources and destinations:
// a pooled SQL database, or an HTTP API (base URL + auth + limits).
type ConnectionConfig struct {
	Type        string `yaml:"type,omitempty"`   // postgres | sqlite | http
	Driver      string `yaml:"driver,omitempty"` // legacy alias for type (SQL only)
	Description string `yaml:"description,omitempty"`
	// ReadOnly restricts the connection to sources: destinations refuse it, and
	// SQL sessions are opened read-only so the database enforces it too.
	// HTTP connections are always read-only.
	ReadOnly bool `yaml:"read_only,omitempty"`

	// SQL
	DSN             string        `yaml:"dsn,omitempty"` // secret
	MaxOpenConns    int           `yaml:"max_open_conns,omitempty"`
	MaxIdleConns    int           `yaml:"max_idle_conns,omitempty"`
	ConnMaxLifetime time.Duration `yaml:"conn_max_lifetime,omitempty"`
	ConnMaxIdleTime time.Duration `yaml:"conn_max_idle_time,omitempty"`

	// HTTP
	BaseURL         string            `yaml:"base_url,omitempty"`
	Headers         map[string]string `yaml:"headers,omitempty"`
	Query           map[string]string `yaml:"query,omitempty"`
	Auth            HTTPAuth          `yaml:"auth,omitempty"`
	Timeout         time.Duration     `yaml:"timeout,omitempty"`
	RateLimit       ratelimit.Config  `yaml:"rate_limit,omitempty"` // shared by every pipeline using this connection
	MaxConnsPerHost int               `yaml:"max_conns_per_host,omitempty"`
	TLS             HTTPTLS           `yaml:"tls,omitempty"`
}

// HTTPAuth authenticates requests made through an HTTP connection.
type HTTPAuth struct {
	Type     string `yaml:"type,omitempty"`  // "" | bearer | basic | header
	Token    string `yaml:"token,omitempty"` // secret
	Username string `yaml:"username,omitempty"`
	Password string `yaml:"password,omitempty"` // secret
	Header   string `yaml:"header,omitempty"`
	Value    string `yaml:"value,omitempty"` // secret
}

// HTTPTLS customises server verification for private CAs.
type HTTPTLS struct {
	CAPEM string `yaml:"ca_pem,omitempty"` // extra trusted CA certificates (PEM)
}

// SecretPaths are the fields stored encrypted and never returned by the API.
var SecretPaths = []string{"dsn", "auth.token", "auth.password", "auth.value"}

// Secret returns the value of a secret field.
func (c *ConnectionConfig) Secret(path string) string {
	switch path {
	case "dsn":
		return c.DSN
	case "auth.token":
		return c.Auth.Token
	case "auth.password":
		return c.Auth.Password
	case "auth.value":
		return c.Auth.Value
	}
	return ""
}

// SetSecret sets a secret field.
func (c *ConnectionConfig) SetSecret(path, v string) {
	switch path {
	case "dsn":
		c.DSN = v
	case "auth.token":
		c.Auth.Token = v
	case "auth.password":
		c.Auth.Password = v
	case "auth.value":
		c.Auth.Value = v
	}
}

// Kind returns the normalised connection type ("" if unknown).
func (c *ConnectionConfig) Kind() string {
	t := c.Type
	if t == "" {
		t = c.Driver
	}
	if strings.EqualFold(t, ConnHTTP) {
		return ConnHTTP
	}
	if d, err := sqldb.DialectFor(t); err == nil {
		return d.Name()
	}
	return ""
}

// IsSQL reports whether this is a database connection.
func (c *ConnectionConfig) IsSQL() bool { k := c.Kind(); return k == ConnPostgres || k == ConnSQLite }

// IsReadOnly reports whether the connection may only be used as a source.
func (c *ConnectionConfig) IsReadOnly() bool { return c.ReadOnly || c.Kind() == ConnHTTP }

// Normalize fills the type from the legacy driver field and applies defaults.
func (c *ConnectionConfig) Normalize() {
	if k := c.Kind(); k != "" {
		c.Type = k
		c.Driver = ""
	}
	switch {
	case c.IsSQL():
		setInt(&c.MaxOpenConns, 10)
		if c.MaxIdleConns == 0 {
			c.MaxIdleConns = min(5, c.MaxOpenConns)
		}
		setDur(&c.ConnMaxLifetime, 30*time.Minute)
		setDur(&c.ConnMaxIdleTime, 5*time.Minute)
	case c.Type == ConnHTTP:
		setDur(&c.Timeout, 30*time.Second)
		setInt(&c.MaxConnsPerHost, 16)
	}
}

var connNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// ValidName checks a connection name (also used as an API path segment).
func ValidName(name string) bool { return connNameRe.MatchString(name) }

// Validate checks one (normalised) connection.
func (c *ConnectionConfig) Validate() error {
	var errs []error
	add := func(f string, a ...any) { errs = append(errs, fmt.Errorf(f, a...)) }
	switch {
	case c.IsSQL():
		if c.DSN == "" {
			add("dsn is required")
		}
		if c.MaxOpenConns < 1 || c.MaxOpenConns > 1000 {
			add("max_open_conns must be in [1,1000], got %d", c.MaxOpenConns)
		}
		if c.MaxIdleConns < 0 || c.MaxIdleConns > c.MaxOpenConns {
			add("max_idle_conns must be in [0,max_open_conns], got %d", c.MaxIdleConns)
		}
		if c.ConnMaxLifetime < 0 || c.ConnMaxIdleTime < 0 {
			add("conn lifetimes must be >= 0")
		}
		if c.BaseURL != "" || c.Auth.Type != "" {
			add("base_url/auth only apply to http connections")
		}
	case c.Type == ConnHTTP:
		u, err := url.Parse(c.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			add("base_url must be an absolute http(s) URL, got %q", c.BaseURL)
		} else if u.User != nil {
			add("base_url must not contain credentials; use auth")
		}
		if err := c.Auth.validate(); err != nil {
			errs = append(errs, err)
		}
		if c.Timeout < 0 || c.MaxConnsPerHost < 0 || c.MaxConnsPerHost > 1000 {
			add("timeout must be >= 0 and max_conns_per_host in [0,1000]")
		}
		if err := c.RateLimit.Validate(); err != nil {
			errs = append(errs, err)
		}
		if c.TLS.CAPEM != "" && !x509.NewCertPool().AppendCertsFromPEM([]byte(c.TLS.CAPEM)) {
			add("tls.ca_pem contains no valid PEM certificate")
		}
		if c.DSN != "" {
			add("dsn only applies to database connections")
		}
	default:
		add("type must be postgres, sqlite or http, got %q", firstNonEmpty(c.Type, c.Driver))
	}
	return errors.Join(errs...)
}

func (a HTTPAuth) validate() error {
	switch a.Type {
	case "":
		return nil
	case "bearer":
		if a.Token == "" {
			return errors.New("auth.token is required for bearer auth")
		}
	case "basic":
		if a.Username == "" {
			return errors.New("auth.username is required for basic auth")
		}
	case "header":
		if a.Header == "" {
			return errors.New("auth.header is required for header auth")
		}
	default:
		return fmt.Errorf("auth.type must be bearer, basic or header, got %q", a.Type)
	}
	return nil
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
