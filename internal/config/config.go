// Package config loads, interpolates, defaults and validates the declarative
// engine configuration.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/xiidea/eztl/internal/adapters/sqldb"
	"github.com/xiidea/eztl/internal/platform/retry"
	"github.com/xiidea/eztl/internal/schedule"
)

// Config is the root document.
type Config struct {
	Engine      EngineConfig                `yaml:"engine"`
	Store       StoreConfig                 `yaml:"store"`
	Connections map[string]ConnectionConfig `yaml:"connections"`
	Pipelines   []PipelineConfig            `yaml:"pipelines"`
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

// ConnectionConfig is a named, pooled SQL connection shared by adapters.
type ConnectionConfig struct {
	Driver          string        `yaml:"driver"` // postgres | sqlite
	DSN             string        `yaml:"dsn"`
	MaxOpenConns    int           `yaml:"max_open_conns"`
	MaxIdleConns    int           `yaml:"max_idle_conns"`
	ConnMaxLifetime time.Duration `yaml:"conn_max_lifetime"`
	ConnMaxIdleTime time.Duration `yaml:"conn_max_idle_time"`
}

// PipelineConfig declares one ETL pipeline.
type PipelineConfig struct {
	ID            string         `yaml:"id"`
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
	Cron     string        `yaml:"cron"`
	Interval time.Duration `yaml:"interval"`
	Timezone string        `yaml:"timezone"`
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
	for name, conn := range c.Connections {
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
		setInt(&conn.MaxOpenConns, 10)
		if conn.MaxIdleConns == 0 {
			conn.MaxIdleConns = min(5, conn.MaxOpenConns)
		}
		setDur(&conn.ConnMaxLifetime, 30*time.Minute)
		setDur(&conn.ConnMaxIdleTime, 5*time.Minute)
		c.Connections[name] = conn
	}
	for i := range c.Pipelines {
		p := &c.Pipelines[i]
		setInt(&p.MaxAttempts, 3)
		setDur(&p.RunTimeout, time.Hour)
		setDur(&p.RunRetryDelay, 30*time.Second)
		if p.MisfireGrace == 0 {
			p.MisfireGrace = 15 * time.Minute
			if p.Schedule.Interval > 0 {
				p.MisfireGrace = p.Schedule.Interval
			}
		}
		setInt(&p.Batch.Size, 500)
		setInt(&p.Batch.Buffer, 4)
		setInt(&p.Batch.TransformWorkers, 1)
		setInt(&p.Batch.LoadWorkers, 1)
		p.Retry = p.Retry.WithDefaults()
	}
}

var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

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
		if _, err := sqldb.DialectFor(conn.Driver); err != nil {
			add(path+".driver", "%v", err)
		}
		if conn.DSN == "" {
			add(path+".dsn", "is required")
		}
		if conn.MaxOpenConns < 1 || conn.MaxOpenConns > 1000 {
			add(path+".max_open_conns", "must be in [1,1000], got %d", conn.MaxOpenConns)
		}
		if conn.MaxIdleConns < 0 || conn.MaxIdleConns > conn.MaxOpenConns {
			add(path+".max_idle_conns", "must be in [0,max_open_conns], got %d", conn.MaxIdleConns)
		}
		if conn.ConnMaxLifetime < 0 || conn.ConnMaxIdleTime < 0 {
			add(path, "conn lifetimes must be >= 0")
		}
	}

	seen := map[string]bool{}
	for i, p := range c.Pipelines {
		path := fmt.Sprintf("pipelines[%d]", i)
		if p.ID != "" {
			path = fmt.Sprintf("pipelines[%s]", p.ID)
		}
		if !idRe.MatchString(p.ID) {
			add(path+".id", "must match %s, got %q", idRe, p.ID)
		}
		if seen[p.ID] {
			add(path+".id", "duplicate pipeline id")
		}
		seen[p.ID] = true
		if _, err := schedule.Parse(p.Schedule.Cron, p.Schedule.Interval, p.Schedule.Timezone); err != nil {
			add(path+".schedule", "%v", err)
		}
		if p.MisfireGrace < 0 || p.RunTimeout <= 0 || p.RunRetryDelay < 0 {
			add(path, "misfire_grace/run_retry_delay must be >= 0 and run_timeout > 0")
		}
		if p.MaxAttempts < 1 || p.MaxAttempts > 100 {
			add(path+".max_attempts", "must be in [1,100], got %d", p.MaxAttempts)
		}
		b := p.Batch
		if b.Size < 1 || b.Size > 100_000 {
			add(path+".batch.size", "must be in [1,100000], got %d", b.Size)
		}
		if b.Buffer < 1 || b.Buffer > 1024 {
			add(path+".batch.buffer", "must be in [1,1024], got %d", b.Buffer)
		}
		if b.TransformWorkers < 1 || b.TransformWorkers > 64 || b.LoadWorkers < 1 || b.LoadWorkers > 64 {
			add(path+".batch", "transform_workers and load_workers must be in [1,64]")
		}
		if err := p.Retry.Validate(); err != nil {
			add(path+".retry", "%v", err)
		}
		if p.Source.Type == "" {
			add(path+".source.type", "is required")
		}
		if p.Destination.Type == "" {
			add(path+".destination.type", "is required")
		}
		for j, t := range p.Transforms {
			if t.Type == "" {
				add(fmt.Sprintf("%s.transforms[%d].type", path, j), "is required")
			}
		}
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
