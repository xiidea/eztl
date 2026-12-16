package definitions_test

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/definitions"
	"github.com/xiidea/eztl/internal/platform/secrets"
	"github.com/xiidea/eztl/internal/testutil"
)

var ctx = context.Background()

func keyring(t *testing.T) *secrets.Keyring {
	t.Helper()
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	r, err := secrets.NewKeyring("k1", map[string][]byte{"k1": k})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func httpConn(token string) config.ConnectionConfig {
	c := config.ConnectionConfig{Type: "http", BaseURL: "https://api.example.com/v1",
		Auth: config.HTTPAuth{Type: "bearer", Token: token}, Headers: map[string]string{"X-Client": "eztl"}}
	c.Normalize()
	return c
}

func pipeline(id, conn string) config.PipelineConfig {
	p := config.PipelineConfig{
		ID:       id,
		Schedule: config.ScheduleConfig{Interval: time.Minute},
		Source:   config.PluginConfig{Type: "rest", Options: map[string]any{"connection": conn, "path": "/items"}},
		Destination: config.PluginConfig{Type: "rdbms", Options: map[string]any{
			"connection": "warehouse", "table": "items", "columns": map[string]any{"id": "id"}, "conflict_keys": []any{"id"}}},
	}
	p.ApplyDefaults()
	return p
}

func TestConnectionSecretsAreEncryptedAndWriteOnly(t *testing.T) {
	for _, ns := range testutil.Stores(t) {
		t.Run(ns.Name, func(t *testing.T) {
			repo := definitions.NewRepo(ns.Store, keyring(t))
			rev0, _ := repo.Revision(ctx)
			rec, err := repo.CreateConnection(ctx, "crm", "CRM API", httpConn("tok-123"), "alice")
			if err != nil {
				t.Fatal(err)
			}
			if rec.Version != 1 || rec.Config.Auth.Token != "" || len(rec.SecretsSet) != 1 || rec.SecretsSet[0] != "auth.token" {
				t.Fatalf("created record leaks or misreports secrets: %+v", rec)
			}
			// At rest: neither the config column nor the audit log holds the token.
			var cfg, sec, detail string
			_ = ns.DB.QueryRow(`SELECT config, secrets FROM `+ns.Store.Prefix()+`connections WHERE name = 'crm'`).Scan(&cfg, &sec)
			_ = ns.DB.QueryRow(`SELECT detail FROM ` + ns.Store.Prefix() + `audit_log WHERE target_id = 'crm'`).Scan(&detail)
			for _, s := range []string{cfg, sec, detail} {
				if strings.Contains(s, "tok-123") {
					t.Fatalf("plaintext secret stored: %s", s)
				}
			}
			full, err := repo.GetConnection(ctx, "crm", true)
			if err != nil || full.Config.Auth.Token != "tok-123" || full.Config.Headers["X-Client"] != "eztl" {
				t.Fatalf("decrypted: %+v %v", full.Config, err)
			}

			// Update without a token keeps it; with clear removes it.
			upd := httpConn("")
			upd.Timeout = 5 * time.Second
			rec, err = repo.UpdateConnection(ctx, "crm", "CRM API v2", upd, nil, 1, "bob")
			if err != nil || rec.Version != 2 || rec.UpdatedBy != "bob" {
				t.Fatalf("update: %+v %v", rec, err)
			}
			full, _ = repo.GetConnection(ctx, "crm", true)
			if full.Config.Auth.Token != "tok-123" || full.Config.Timeout != 5*time.Second {
				t.Fatalf("blank secret must keep stored value: %+v", full.Config)
			}
			if _, err := repo.UpdateConnection(ctx, "crm", "", upd, nil, 1, "bob"); !errors.Is(err, definitions.ErrConflict) {
				t.Fatalf("stale version must conflict, got %v", err)
			}
			if _, err := repo.UpdateConnection(ctx, "crm", "", upd, []string{"auth.token"}, 2, "bob"); err != nil {
				t.Fatal(err)
			}
			full, _ = repo.GetConnection(ctx, "crm", true)
			if full.Config.Auth.Token != "" {
				t.Fatal("cleared secret still present")
			}
			if rev, _ := repo.Revision(ctx); rev != rev0+3 {
				t.Fatalf("revision %d, want %d", rev, rev0+3)
			}
			if _, err := repo.CreateConnection(ctx, "crm", "", httpConn("x"), "a"); !errors.Is(err, definitions.ErrExists) {
				t.Fatalf("duplicate: %v", err)
			}
		})
	}
}

func TestSecretsNeedAKey(t *testing.T) {
	repo := definitions.NewRepo(testutil.SQLiteStore(t).Store, nil)
	if _, err := repo.CreateConnection(ctx, "crm", "", httpConn("tok"), "a"); !errors.Is(err, definitions.ErrNoKey) {
		t.Fatalf("got %v", err)
	}
	// Connections without secrets work without a key.
	if _, err := repo.CreateConnection(ctx, "open", "", httpConn(""), "a"); err != nil {
		t.Fatal(err)
	}
}

func TestPipelinesCRUDAndConnectionInUse(t *testing.T) {
	for _, ns := range testutil.Stores(t) {
		t.Run(ns.Name, func(t *testing.T) {
			repo := definitions.NewRepo(ns.Store, keyring(t))
			_, _ = repo.CreateConnection(ctx, "crm", "", httpConn("t"), "a")
			p := pipeline("items-sync", "crm")
			rec, err := repo.CreatePipeline(ctx, p, "Sync items", "alice")
			if err != nil {
				t.Fatal(err)
			}
			if !rec.Enabled || rec.Spec.Schedule.Interval != time.Minute || rec.Spec.Source.Options["path"] != "/items" || rec.Spec.Batch.Size != 500 {
				t.Fatalf("round trip: %+v", rec.Spec)
			}
			if err := repo.DeleteConnection(ctx, "crm", 0, "a"); !errors.Is(err, definitions.ErrInUse) {
				t.Fatalf("connection in use must not be deletable: %v", err)
			}
			rec, err = repo.SetPipelineEnabled(ctx, "items-sync", false, rec.Version, "bob")
			if err != nil || rec.Enabled || rec.Version != 2 {
				t.Fatalf("disable: %+v %v", rec, err)
			}
			src := definitions.DatabaseSource{Repo: repo}
			snap, err := src.Load(ctx)
			if err != nil || len(snap.Pipelines) != 0 || snap.Connections["crm"].Auth.Token != "t" {
				t.Fatalf("snapshot: %+v %v", snap, err)
			}
			p.Batch.Size = 50
			if _, err := repo.UpdatePipeline(ctx, p, "Sync items", 1, "bob"); !errors.Is(err, definitions.ErrConflict) {
				t.Fatalf("stale update: %v", err)
			}
			if _, err := repo.UpdatePipeline(ctx, p, "Sync items", 2, "bob"); err != nil {
				t.Fatal(err)
			}
			snap, _ = src.Load(ctx)
			if len(snap.Pipelines) != 1 || snap.Pipelines[0].Batch.Size != 50 {
				t.Fatalf("update re-enables per spec: %+v", snap.Pipelines)
			}
			if err := repo.DeletePipeline(ctx, "items-sync", 0, "bob"); err != nil {
				t.Fatal(err)
			}
			if err := repo.DeleteConnection(ctx, "crm", 0, "a"); err != nil {
				t.Fatal(err)
			}
			if _, err := repo.GetPipeline(ctx, "items-sync"); !errors.Is(err, definitions.ErrNotFound) {
				t.Fatal(err)
			}
		})
	}
}

func TestDatabaseSourceFileConnectionsWin(t *testing.T) {
	ns := testutil.SQLiteStore(t)
	repo := definitions.NewRepo(ns.Store, keyring(t))
	_, _ = repo.CreateConnection(ctx, "state", "", httpConn(""), "a")
	file := map[string]config.ConnectionConfig{"state": {Type: "sqlite", DSN: "file::memory:"}}
	snap, err := definitions.DatabaseSource{Repo: repo, FileConns: file}.Load(ctx)
	if err != nil || snap.Connections["state"].Type != "sqlite" || snap.Errors["connection:state"] == "" {
		t.Fatalf("snapshot %+v %v", snap, err)
	}
}
