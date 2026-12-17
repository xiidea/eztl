// Package config loads, interpolates, defaults and validates the declarative
// engine configuration.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/xiidea/eztl/internal/adapters/sqldb"
	"github.com/xiidea/eztl/internal/platform/retry"
)

// Config is the root document.
type Config struct {
	Engine      EngineConfig                `yaml:"engine"`
	Store       StoreConfig                 `yaml:"store"`
	Connections map[string]ConnectionConfig `yaml:"connections"`
	Pipelines   []PipelineConfig            `yaml:"pipelines"`
	Definitions DefinitionsConfig           `yaml:"definitions"`
	Admin       AdminConfig                 `yaml:"admin"`
	Auth        AuthConfig                  `yaml:"auth"`
}

// AdminConfig configures `eztl admin` (the management API).
type AdminConfig struct {
	HTTPAddr    string   `yaml:"http_addr"`
	CORSOrigins []string `yaml:"cors_origins"` // browser origins allowed to call the API (the console)
}

// AuthConfig configures admin API authentication. Either or both methods may
// be enabled; tokens from both carry the same Keycloak-shaped claims.
type AuthConfig struct {
	LocalEnabled      bool          `yaml:"local_enabled"`
	JWTSecret         string        `yaml:"jwt_secret"` // signs local tokens; >= 32 bytes, identical on every admin replica
	TokenTTL          time.Duration `yaml:"token_ttl"`
	BootstrapUsername string        `yaml:"bootstrap_username"`
	BootstrapPassword string        `yaml:"bootstrap_password"`

	OIDCEnabled  bool   `yaml:"oidc_enabled"`
	OIDCIssuer   string `yaml:"oidc_issuer"`    // as it appears in tokens' iss
	OIDCClientID string `yaml:"oidc_client_id"` // console client: required audience and client-role source
	OIDCJWKSURL  string `yaml:"oidc_jwks_url"`  // optional: fetch keys here instead of via discovery
}

// Definition sources.
const (
	DefinitionsFile     = "file"
	DefinitionsDatabase = "database"
)

// DefinitionsConfig selects where connections and pipelines come from.
// "file" (default) uses this YAML; "database" uses the definitions managed by
// the admin API, hot-reloaded every poll_interval. Connections in this file
// (at least the state store) are always available in both modes.
type DefinitionsConfig struct {
	Source       string        `yaml:"source"`
	PollInterval time.Duration `yaml:"poll_interval"`
}

// EngineConfig tunes the process.
type EngineConfig struct {
	InstanceID        string        `yaml:"instance_id"` // default: $POD_NAME / hostname
	HTTPAddr          string        `yaml:"http_addr"`
	LogLevel          string        `yaml:"log_level"`
	TickInterval      time.Duration `yaml:"tick_interval"`
	TickJitter        time.Duration `yaml:"tick_jitter"`
	MaxConcurrentRuns int           `yaml:"max_concurrent_runs"`
	ShutdownTimeout   time.Duration `yaml:"shutdown_timeout"` // keep < terminationGracePeriodSeconds
	StartupTimeout    time.Duration `yaml:"startup_timeout"`  // wait for the state store at boot
}

// StoreConfig selects the lease/run/checkpoint store.
type StoreConfig struct {
	Connection  string        `yaml:"connection"`
	TablePrefix string        `yaml:"table_prefix"`
	LeaseTTL    time.Duration `yaml:"lease_ttl"`
	AutoMigrate *bool         `yaml:"auto_migrate"`
}

// PipelineConfig declares one ETL pipeline.
type PipelineConfig struct {
	ID            string         `yaml:"id"`
	Description   string         `yaml:"description,omitempty"`
	Enabled       *bool          `yaml:"enabled"`
	Schedule      ScheduleConfig `yaml:"schedule"`
	MisfireGrace  time.Duration  `yaml:"misfire_grace"`
	MaxAttempts   int            `yaml:"max_attempts"`
	RunTimeout    time.Duration  `yaml:"run_timeout"`
	RunRetryDelay time.Duration  `yaml:"run_retry_delay"`
	Batch         BatchConfig    `yaml:"batch"`
	Retry         retry.Policy   `yaml:"retry"`
	Source        PluginConfig   `yaml:"source"`
	Transforms    []PluginConfig `yaml:"transforms"`
	Destination   PluginConfig   `yaml:"destination"`
}

// IsEnabled defaults to true.
func (p PipelineConfig) IsEnabled() bool { return p.Enabled == nil || *p.Enabled }

// ScheduleConfig: exactly one of Cron / Interval.
type ScheduleConfig struct {
	Cron     string        `yaml:"cron,omitempty"`
	Interval time.Duration `yaml:"interval,omitempty"`
	Timezone string        `yaml:"timezone,omitempty"`
}

// BatchConfig bounds memory and parallelism of a run.
type BatchConfig struct {
	Size             int `yaml:"size"`
	Buffer           int `yaml:"buffer"`
	TransformWorkers int `yaml:"transform_workers"`
	LoadWorkers      int `yaml:"load_workers"`
}

// PluginConfig selects an adapter by type; remaining keys are its options.
type PluginConfig struct {
	Type    string         `yaml:"type"`
	Options map[string]any `yaml:",inline"`
}

// Load reads, interpolates, overrides, defaults and validates a config file.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return Parse(b, os.LookupEnv)
}

// Parse is Load without the file read; lookup resolves environment variables.
func Parse(data []byte, lookup func(string) (string, bool)) (*Config, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if err := interpolate(&root, lookup); err != nil {
		return nil, err
	}
	expanded, err := yaml.Marshal(&root)
	if err != nil {
		return nil, fmt.Errorf("re-encode config: %w", err)
	}
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(expanded))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}
	if err := applyEnvOverrides(&cfg, lookup); err != nil {
		return nil, err
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

var envRe = regexp.MustCompile(`\$\$|\$\{([A-Za-z_][A-Za-z0-9_]*)(:-([^}]*))?\}`)

// interpolate expands ${VAR} / ${VAR:-default} in scalar values only (never
// in comments or keys). `$$` escapes a literal `$`. Unset variables without a
// default are a hard error so secrets are never silently empty.
func interpolate(n *yaml.Node, lookup func(string) (string, bool)) error {
	lookup = withFileFallback(lookup)
	var missing []string
	var walk func(*yaml.Node)
	walk = func(n *yaml.Node) {
		if n.Kind == yaml.ScalarNode && strings.Contains(n.Value, "$") {
			orig := n.Value
			n.Value = envRe.ReplaceAllStringFunc(n.Value, func(m string) string {
				if m == "$$" {
					return "$"
				}
				sub := envRe.FindStringSubmatch(m)
				if v, ok := lookup(sub[1]); ok {
					return v
				}
				if sub[2] != "" {
					return sub[3]
				}
				missing = append(missing, sub[1])
				return ""
			})
			if n.Value != orig && n.Style == 0 {
				n.Tag = "" // plain scalars re-resolve (e.g. "${N:-10}" -> int)
			}
		}
		for i, c := range n.Content {
			if n.Kind == yaml.MappingNode && i%2 == 0 {
				continue // keys
			}
			walk(c)
		}
	}
	walk(n)
	if len(missing) > 0 {
		return fmt.Errorf("config references unset environment variables: %s", strings.Join(missing, ", "))
	}
	return nil
}

// withFileFallback resolves ${VAR} from the file named by VAR_FILE when VAR
// itself is unset (the Docker/Kubernetes secret-file convention), so secrets
// can be mounted as files instead of living in the environment.
func withFileFallback(lookup func(string) (string, bool)) func(string) (string, bool) {
	return func(key string) (string, bool) {
		if v, ok := lookup(key); ok {
			return v, true
		}
		path, ok := lookup(key + "_FILE")
		if !ok || path == "" {
			return "", false
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return "", false
		}
		return strings.TrimRight(string(b), "\r\n"), true
	}
}

// applyEnvOverrides applies well-known ETL_* variables on top of the file.
func applyEnvOverrides(c *Config, lookup func(string) (string, bool)) error {
	var errs []error
	str := func(key string, dst *string) {
		if v, ok := lookup(key); ok && v != "" {
			*dst = v
		}
	}
	dur := func(key string, dst *time.Duration) {
		if v, ok := lookup(key); ok && v != "" {
			d, err := time.ParseDuration(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", key, err))
				return
			}
			*dst = d
		}
	}
	num := func(key string, dst *int) {
		if v, ok := lookup(key); ok && v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", key, err))
				return
			}
			*dst = n
		}
	}
	if c.Engine.InstanceID == "" {
		str("POD_NAME", &c.Engine.InstanceID)
	}
	str("ETL_INSTANCE_ID", &c.Engine.InstanceID)
	str("ETL_HTTP_ADDR", &c.Engine.HTTPAddr)
	str("ETL_LOG_LEVEL", &c.Engine.LogLevel)
	dur("ETL_TICK_INTERVAL", &c.Engine.TickInterval)
	num("ETL_MAX_CONCURRENT_RUNS", &c.Engine.MaxConcurrentRuns)
	dur("ETL_SHUTDOWN_TIMEOUT", &c.Engine.ShutdownTimeout)
	dur("ETL_LEASE_TTL", &c.Store.LeaseTTL)
	str("ETL_ADMIN_HTTP_ADDR", &c.Admin.HTTPAddr)
	if v, ok := lookup("ETL_ADMIN_CORS_ORIGINS"); ok && v != "" {
		c.Admin.CORSOrigins = strings.Split(v, ",")
	}
	boolean := func(key string, dst *bool) {
		if v, ok := lookup(key); ok && v != "" {
			b, err := strconv.ParseBool(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", key, err))
				return
			}
			*dst = b
		}
	}
	secret := func(key string, dst *string) {
		str(key, dst)
		if path, ok := lookup(key + "_FILE"); ok && path != "" {
			b, err := os.ReadFile(path)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s_FILE: %w", key, err))
				return
			}
			*dst = strings.TrimSpace(string(b))
		}
	}
	boolean("ETL_AUTH_LOCAL_ENABLED", &c.Auth.LocalEnabled)
	secret("ETL_AUTH_JWT_SECRET", &c.Auth.JWTSecret)
	dur("ETL_AUTH_TOKEN_TTL", &c.Auth.TokenTTL)
	str("ETL_AUTH_BOOTSTRAP_USERNAME", &c.Auth.BootstrapUsername)
	secret("ETL_AUTH_BOOTSTRAP_PASSWORD", &c.Auth.BootstrapPassword)
	boolean("ETL_AUTH_OIDC_ENABLED", &c.Auth.OIDCEnabled)
	str("ETL_AUTH_OIDC_ISSUER", &c.Auth.OIDCIssuer)
	str("ETL_AUTH_OIDC_CLIENT_ID", &c.Auth.OIDCClientID)
	str("ETL_AUTH_OIDC_JWKS_URL", &c.Auth.OIDCJWKSURL)
	for name, conn := range c.Connections {
		if !conn.IsSQL() {
			continue
		}
		key := "ETL_CONN_" + strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(name)) + "_DSN"
		str(key, &conn.DSN)
		c.Connections[name] = conn
	}
	return errors.Join(errs...)
}

// ApplyDefaults fills unset fields with production-safe defaults.
func (c *Config) ApplyDefaults() {
	e := &c.Engine
	if e.InstanceID == "" {
		if h, err := os.Hostname(); err == nil {
			e.InstanceID = h
		}
	}
	setStr(&e.HTTPAddr, ":8080")
	setStr(&e.LogLevel, "info")
	setDur(&e.TickInterval, 5*time.Second)
	setDur(&e.ShutdownTimeout, 45*time.Second)
	setDur(&e.StartupTimeout, 60*time.Second)
	setInt(&e.MaxConcurrentRuns, 4)
	if e.TickJitter == 0 {
		e.TickJitter = e.TickInterval / 5
	}
	setStr(&c.Store.TablePrefix, "etl_")
	setDur(&c.Store.LeaseTTL, 30*time.Second)
	if c.Store.AutoMigrate == nil {
		t := true
		c.Store.AutoMigrate = &t
	}
	for name, conn := range c.Connections {
		conn.Normalize()
		c.Connections[name] = conn
	}
	for i := range c.Pipelines {
		c.Pipelines[i].ApplyDefaults()
	}
	setStr(&c.Admin.HTTPAddr, ":8090")
	setDur(&c.Auth.TokenTTL, 8*time.Hour)
	setStr(&c.Definitions.Source, DefinitionsFile)
	setDur(&c.Definitions.PollInterval, 5*time.Second)
}

// Validate reports every problem at once.
func (c *Config) Validate() error {
	var errs []error
	add := func(path string, format string, args ...any) {
		errs = append(errs, fmt.Errorf("%s: %s", path, fmt.Sprintf(format, args...)))
	}
	e := c.Engine
	if e.InstanceID == "" {
		add("engine.instance_id", "is required (or set POD_NAME / ETL_INSTANCE_ID)")
	}
	if e.TickInterval < 100*time.Millisecond {
		add("engine.tick_interval", "must be >= 100ms, got %s", e.TickInterval)
	}
	if e.TickJitter < 0 || e.TickJitter >= e.TickInterval {
		add("engine.tick_jitter", "must be in [0, tick_interval)")
	}
	if e.MaxConcurrentRuns < 1 || e.MaxConcurrentRuns > 256 {
		add("engine.max_concurrent_runs", "must be in [1,256], got %d", e.MaxConcurrentRuns)
	}
	if e.ShutdownTimeout <= 0 || e.StartupTimeout <= 0 {
		add("engine", "shutdown_timeout and startup_timeout must be > 0")
	}
	switch strings.ToLower(e.LogLevel) {
	case "debug", "info", "warn", "error":
	default:
		add("engine.log_level", "must be debug|info|warn|error, got %q", e.LogLevel)
	}

	if _, ok := c.Connections[c.Store.Connection]; !ok {
		add("store.connection", "%q is not defined under connections", c.Store.Connection)
	}
	if c.Store.LeaseTTL < 3*time.Second {
		add("store.lease_ttl", "must be >= 3s, got %s", c.Store.LeaseTTL)
	}
	if !sqldb.ValidIdent(c.Store.TablePrefix+"x") || strings.Contains(c.Store.TablePrefix, ".") {
		add("store.table_prefix", "invalid %q", c.Store.TablePrefix)
	}

	for name, conn := range c.Connections {
		path := "connections." + name
		if !ValidName(name) {
			add(path, "name must match %s", connNameRe)
		}
		if err := conn.Validate(); err != nil {
			add(path, "%v", err)
		}
	}
	if sc, ok := c.Connections[c.Store.Connection]; ok && !sc.IsSQL() {
		add("store.connection", "%q must be a database connection", c.Store.Connection)
	} else if ok && sc.ReadOnly {
		add("store.connection", "%q is read-only; the state store needs write access", c.Store.Connection)
	}

	seen := map[string]bool{}
	for i, p := range c.Pipelines {
		path := fmt.Sprintf("pipelines[%d]", i)
		if p.ID != "" {
			path = fmt.Sprintf("pipelines[%s]", p.ID)
		}
		if seen[p.ID] {
			add(path+".id", "duplicate pipeline id")
		}
		seen[p.ID] = true
		for _, pr := range p.Problems() {
			add(path+pr.fieldPath(), "%s", pr.Message)
		}
	}
	switch c.Definitions.Source {
	case DefinitionsFile:
	case DefinitionsDatabase:
		if len(c.Pipelines) > 0 {
			add("pipelines", "must be empty when definitions.source is database; load them with `eztl import`")
		}
	default:
		add("definitions.source", "must be file or database, got %q", c.Definitions.Source)
	}
	if c.Definitions.PollInterval < 500*time.Millisecond {
		add("definitions.poll_interval", "must be >= 500ms")
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("invalid configuration:\n%w", err)
	}
	return nil
}

func setStr(p *string, v string) {
	if *p == "" {
		*p = v
	}
}
func setDur(p *time.Duration, v time.Duration) {
	if *p == 0 {
		*p = v
	}
}
func setInt(p *int, v int) {
	if *p == 0 {
		*p = v
	}
}

// Definitions is the importable subset of a config document.
type Definitions struct {
	Secrets     map[string]SecretDefinition `yaml:"secrets,omitempty"`
	Connections map[string]ConnectionConfig `yaml:"connections,omitempty"`
	Pipelines   []PipelineConfig            `yaml:"pipelines,omitempty"`
}

// SecretDefinition is a named secret in a definitions file. Value is usually
// "${ENV_VAR}"; an empty value keeps the stored one (exports never carry values).
type SecretDefinition struct {
	Description string `yaml:"description,omitempty"`
	Value       string `yaml:"value,omitempty"`
}

// ValidateAdmin checks the sections only `eztl admin` needs. It fails fast
// rather than starting a server nobody can sign in to.
func (c *Config) ValidateAdmin() error {
	var errs []error
	a := c.Auth
	if !a.LocalEnabled && !a.OIDCEnabled {
		errs = append(errs, errors.New("auth: enable local_enabled and/or oidc_enabled; nobody could sign in otherwise"))
	}
	if a.LocalEnabled && len(a.JWTSecret) < 32 {
		errs = append(errs, errors.New("auth.jwt_secret must be at least 32 bytes when local auth is enabled (openssl rand -base64 48)"))
	}
	if a.TokenTTL < time.Minute || a.TokenTTL > 7*24*time.Hour {
		errs = append(errs, errors.New("auth.token_ttl must be between 1m and 168h"))
	}
	if a.OIDCEnabled && (a.OIDCIssuer == "" || a.OIDCClientID == "") {
		errs = append(errs, errors.New("auth.oidc_issuer and auth.oidc_client_id are required when OIDC is enabled"))
	}
	if (a.BootstrapUsername == "") != (a.BootstrapPassword == "") {
		errs = append(errs, errors.New("auth.bootstrap_username and bootstrap_password must be set together"))
	}
	if c.Admin.HTTPAddr == "" {
		errs = append(errs, errors.New("admin.http_addr is required"))
	}
	return errors.Join(errs...)
}

// ParseDefinitions reads only `connections:` and `pipelines:` from a YAML
// document (a full worker config or an export), interpolating ${ENV} and
// applying defaults. Other top-level sections are ignored; unknown keys inside
// connections/pipelines are errors. Validation is left to the caller.
func ParseDefinitions(data []byte, lookup func(string) (string, bool)) (*Definitions, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, fmt.Errorf("parse definitions: %w", err)
	}
	if err := interpolate(&root, lookup); err != nil {
		return nil, err
	}
	var top map[string]yaml.Node
	if len(root.Content) > 0 {
		if err := root.Content[0].Decode(&top); err != nil {
			return nil, fmt.Errorf("parse definitions: %w", err)
		}
	}
	subset := map[string]*yaml.Node{}
	for _, k := range []string{"secrets", "connections", "pipelines"} {
		if n, ok := top[k]; ok {
			subset[k] = &n
		}
	}
	b, err := yaml.Marshal(subset)
	if err != nil {
		return nil, err
	}
	var d Definitions
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&d); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("decode definitions: %w", err)
	}
	for n, c := range d.Connections {
		c.Normalize()
		d.Connections[n] = c
	}
	for i := range d.Pipelines {
		d.Pipelines[i].ApplyDefaults()
	}
	return &d, nil
}
