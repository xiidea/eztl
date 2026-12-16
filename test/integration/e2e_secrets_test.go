package integration

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/xiidea/eztl/internal/app"
	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/platform/secrets"
	"github.com/xiidea/eztl/internal/service"
	"github.com/xiidea/eztl/internal/testutil"
)

func hmacHex(key, msg string) string {
	m := hmac.New(sha256.New, []byte(key))
	m.Write([]byte(msg))
	return hex.EncodeToString(m.Sum(nil))
}

// Secret headers/query reach the API, ${secret:...} references are resolved
// by the worker (never stored resolved), and rotating a secret hot-reloads.
func TestE2E_SecretHeadersAndNamedSecrets(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "hdr-key" || r.URL.Query().Get("sig") != "qry-sig" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 1, "email": "a@example.com"}, {"id": 2, "email": "b@example.com"}})
	}))
	defer api.Close()

	dir := t.TempDir()
	wh := openFile(t, filepath.Join(dir, "wh.db"))
	testutil.Exec(t, wh, `CREATE TABLE people (id INTEGER PRIMARY KEY, email_hash TEXT)`)
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	keys, _ := secrets.NewKeyring("k1", map[string][]byte{"k1": k})
	env := map[string]string{"STATE_DSN": testutil.SQLiteDSNAt(filepath.Join(dir, "state.db")), "ETL_INSTANCE_ID": "w1"}
	cfg, err := config.Parse([]byte(dbWorkerYAML), func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	if err != nil {
		t.Fatal(err)
	}
	a, err := app.New(cfg, app.DefaultRegistry(), testutil.Logger(), app.Options{Keys: keys})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.WaitForStore(ctx); err != nil {
		t.Fatal(err)
	}

	// Definitions as the API would store them.
	repo := a.Repo
	svc := &service.Service{Repo: repo, Registry: app.DefaultRegistry(), FileConns: cfg.Connections, Log: testutil.Logger()}
	apiConn := config.ConnectionConfig{Type: "http", BaseURL: api.URL,
		SecretHeaders: map[string]string{"X-Api-Key": "hdr-key"}, SecretQuery: map[string]string{"sig": "qry-sig"}}
	apiConn.Normalize()
	whConn := config.ConnectionConfig{Type: "sqlite", DSN: testutil.SQLiteDSNAt(filepath.Join(dir, "wh.db"))}
	whConn.Normalize()
	for name, c := range map[string]config.ConnectionConfig{"api": apiConn, "wh": whConn} {
		if _, err := repo.CreateConnection(ctx, name, "", c, "test"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repo.CreateSecret(ctx, "pii-salt", "", "salt-v1", "test"); err != nil {
		t.Fatal(err)
	}
	pc := config.PipelineConfig{
		ID:       "people",
		Schedule: config.ScheduleConfig{Interval: time.Second},
		Source:   config.PluginConfig{Type: "rest", Options: map[string]any{"connection": "api", "path": "/people"}},
		Transforms: []config.PluginConfig{{Type: "mask", Options: map[string]any{
			"fields": []any{"email"}, "strategy": "hash", "salt": "${secret:pii-salt}"}}},
		Destination: config.PluginConfig{Type: "rdbms", Options: map[string]any{"connection": "wh", "table": "people",
			"columns": map[string]any{"id": "id", "email_hash": "email"}, "conflict_keys": []any{"id"}}},
	}
	pc.ApplyDefaults()
	if err := svc.ValidatePipeline(ctx, pc, nil); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if _, err := repo.CreatePipeline(ctx, pc, "", "test"); err != nil {
		t.Fatal(err)
	}
	stored, _ := repo.GetPipeline(ctx, "people")
	if stored.Spec.Transforms[0].Options["salt"] != "${secret:pii-salt}" {
		t.Fatal("the stored spec must keep the reference, not the value")
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); defer a.Close(); _ = a.Run(ctx, false) }()

	hashOf := func(id int) string {
		var h string
		_ = wh.QueryRow(`SELECT email_hash FROM people WHERE id = ?`, id).Scan(&h)
		return h
	}
	waitFor(t, 15*time.Second, "rows hashed with the named secret", func() (bool, error) {
		return hashOf(1) == hmacHex("salt-v1", "a@example.com"), nil
	})

	// Rotation: workers reload and new runs hash with the new value.
	if _, err := repo.UpdateSecret(ctx, "pii-salt", "", "salt-v2", 0, "test"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 15*time.Second, "rotated secret in effect", func() (bool, error) {
		return hashOf(2) == hmacHex("salt-v2", "b@example.com"), nil
	})
	cancel()
	wg.Wait()
}
