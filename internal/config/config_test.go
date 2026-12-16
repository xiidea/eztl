package config_test

import (
	"os"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/xiidea/eztl/internal/config"
)

const valid = `
# comments may mention ${NOT_SET} without failing
engine:
  instance_id: pod-a
  tick_interval: 2s
store:
  connection: state
  lease_ttl: 20s
connections:
  state:
    driver: postgres
    dsn: "${STATE_DSN}"
    max_open_conns: ${STATE_MAX_CONNS:-7}
pipelines:
  - id: orders-sync
    schedule: { cron: "*/5 * * * *", timezone: "UTC" }
    batch: { size: 250 }
    source:
      type: rdbms
      connection: state
      table: public.orders
      key_columns: [id]
    transforms:
      - type: rename
        mapping: { amt: amount }
    destination:
      type: rdbms
      connection: state
      table: analytics.orders
      columns: { id: id }
      conflict_keys: [id]
`

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestParseValidWithInterpolationAndDefaults(t *testing.T) {
	cfg, err := config.Parse([]byte(valid), env(map[string]string{"STATE_DSN": "postgres://u:p@db/etl"}))
	if err != nil {
		t.Fatal(err)
	}
	c := cfg.Connections["state"]
	if c.DSN != "postgres://u:p@db/etl" || c.MaxOpenConns != 7 || c.MaxIdleConns != 5 {
		t.Fatalf("connection: %+v", c)
	}
	p := cfg.Pipelines[0]
	if p.Batch.Size != 250 || p.Batch.Buffer != 4 || p.MaxAttempts != 3 || p.MisfireGrace != 15*time.Minute {
		t.Fatalf("pipeline defaults: %+v", p)
	}
	if p.Source.Type != "rdbms" || p.Source.Options["table"] != "public.orders" {
		t.Fatalf("plugin options: %+v", p.Source)
	}
	if p.Transforms[0].Options["mapping"].(map[string]any)["amt"] != "amount" {
		t.Fatalf("transform options: %+v", p.Transforms[0])
	}
	if cfg.Engine.TickJitter != 400*time.Millisecond || p.Retry.MaxAttempts != 5 {
		t.Fatalf("engine defaults: %+v", cfg.Engine)
	}
}

func TestMissingEnvIsAnError(t *testing.T) {
	_, err := config.Parse([]byte(valid), env(nil))
	if err == nil || !strings.Contains(err.Error(), "STATE_DSN") {
		t.Fatalf("got %v", err)
	}
}

func TestEnvOverrides(t *testing.T) {
	cfg, err := config.Parse([]byte(valid), env(map[string]string{
		"STATE_DSN":               "x",
		"ETL_CONN_STATE_DSN":      "postgres://override",
		"ETL_INSTANCE_ID":         "pod-z",
		"ETL_MAX_CONCURRENT_RUNS": "9",
		"ETL_LEASE_TTL":           "45s",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Connections["state"].DSN != "postgres://override" || cfg.Engine.InstanceID != "pod-z" ||
		cfg.Engine.MaxConcurrentRuns != 9 || cfg.Store.LeaseTTL != 45*time.Second {
		t.Fatalf("overrides not applied: %+v %+v", cfg.Engine, cfg.Store)
	}
	if _, err := config.Parse([]byte(valid), env(map[string]string{"STATE_DSN": "x", "ETL_LEASE_TTL": "soon"})); err == nil {
		t.Fatal("expected bad duration error")
	}
}

func TestDollarEscape(t *testing.T) {
	doc := strings.Replace(valid, `table: analytics.orders`, `table: analytics.orders
      run_key_column: "$$weird"`, 1)
	cfg, err := config.Parse([]byte(doc), env(map[string]string{"STATE_DSN": "x"}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Pipelines[0].Destination.Options["run_key_column"] != "$weird" {
		t.Fatalf("got %v", cfg.Pipelines[0].Destination.Options["run_key_column"])
	}
}

func TestValidationReportsAllErrors(t *testing.T) {
	doc := `
engine: { instance_id: a, tick_interval: 10ms, log_level: loud }
store: { connection: missing, lease_ttl: 1s }
connections:
  db: { driver: oracle, dsn: "" }
pipelines:
  - id: Bad_ID
    schedule: { cron: "* * * * *", interval: 1m }
    source: { type: "" }
    destination: { type: rdbms }
  - id: dup
    schedule: { interval: 1m }
    batch: { size: 1000000 }
    source: { type: rdbms }
    destination: { type: rdbms }
  - id: dup
    schedule: { cron: "bogus" }
    source: { type: rdbms }
    destination: { type: rdbms }
`
	_, err := config.Parse([]byte(doc), env(nil))
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{
		"engine.tick_interval", "engine.log_level", "store.connection", "store.lease_ttl",
		"connections.db: type must be postgres, sqlite or http", "pipelines[Bad_ID].id", "exactly one of cron or interval",
		"source.type", "batch.size", "duplicate pipeline id", "bogus",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
}

func TestUnknownKeysRejected(t *testing.T) {
	doc := strings.Replace(valid, "tick_interval: 2s", "tick_interval: 2s\n  tick_intreval: 3s", 1)
	if _, err := config.Parse([]byte(doc), env(map[string]string{"STATE_DSN": "x"})); err == nil {
		t.Fatal("expected unknown field error")
	}
}

// secretsOnly supplies secrets; everything else must have a usable default.
func secretsOnly(k string) (string, bool) {
	if strings.HasSuffix(k, "_DSN") || strings.HasSuffix(k, "_TOKEN") || strings.HasSuffix(k, "_SALT") || strings.HasSuffix(k, "_PASSWORD") {
		return "placeholder-" + strings.ToLower(k), true
	}
	return "", false
}

func TestExampleConfigsParse(t *testing.T) {
	for _, f := range []string{"../../configs/example.yaml", "../../configs/local-sqlite.yaml", "../../deploy/docker/config.yaml"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := config.Parse(b, secretsOnly); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}

	// The config embedded in the Kubernetes ConfigMap must be valid too.
	b, err := os.ReadFile("../../deploy/k8s/configmap.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var cm struct {
		Data map[string]string `yaml:"data"`
	}
	if err := yaml.Unmarshal(b, &cm); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Parse([]byte(cm.Data["config.yaml"]), secretsOnly); err != nil {
		t.Errorf("configmap.yaml: %v", err)
	}

	// Shipped definition files must parse and pass static validation.
	demo, err := os.ReadFile("../../deploy/docker/demo-definitions.yaml")
	if err != nil {
		t.Fatal(err)
	}
	withPassword := func(k string) (string, bool) {
		if k == "ETL_DB_PASSWORD" {
			return "pw", true
		}
		return secretsOnly(k)
	}
	for name, data := range map[string]string{"demo-definitions.yaml": string(demo), "configmap definitions.yaml": cm.Data["definitions.yaml"]} {
		defs, err := config.ParseDefinitions([]byte(data), withPassword)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		for n, c := range defs.Connections {
			if err := c.Validate(); err != nil {
				t.Errorf("%s connection %s: %v", name, n, err)
			}
		}
		for _, p := range defs.Pipelines {
			if err := p.Validate(); err != nil {
				t.Errorf("%s pipeline %s: %v", name, p.ID, err)
			}
		}
	}
}

func TestInterpolationFileFallback(t *testing.T) {
	path := t.TempDir() + "/pw"
	if err := os.WriteFile(path, []byte("s3cr3t\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc := strings.Replace(valid, `dsn: "${STATE_DSN}"`, `dsn: "postgres://etl:${DB_PASSWORD}@db/etl"`, 1)
	cfg, err := config.Parse([]byte(doc), env(map[string]string{"DB_PASSWORD_FILE": path}))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Connections["state"].DSN; got != "postgres://etl:s3cr3t@db/etl" {
		t.Fatalf("dsn %q", got)
	}
	if _, err := config.Parse([]byte(doc), env(map[string]string{"DB_PASSWORD_FILE": "/nonexistent"})); err == nil || !strings.Contains(err.Error(), "DB_PASSWORD") {
		t.Fatalf("unreadable file must count as unset: %v", err)
	}
}

func TestReadOnlyConnections(t *testing.T) {
	h := config.ConnectionConfig{Type: "http", BaseURL: "https://x"}
	pg := config.ConnectionConfig{Type: "postgres", DSN: "x"}
	ro := config.ConnectionConfig{Type: "postgres", DSN: "x", ReadOnly: true}
	if !h.IsReadOnly() || pg.IsReadOnly() || !ro.IsReadOnly() {
		t.Fatal("http is always read-only; sql only when flagged")
	}
	doc := strings.Replace(valid, "    max_open_conns: ${STATE_MAX_CONNS:-7}", "    max_open_conns: 7\n    read_only: true", 1)
	if _, err := config.Parse([]byte(doc), env(map[string]string{"STATE_DSN": "x"})); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("read-only state store must be rejected: %v", err)
	}
}
