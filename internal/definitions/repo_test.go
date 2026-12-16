package definitions_test

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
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

func TestSecretHeadersAndQueryAreEncrypted(t *testing.T) {
	for _, ns := range testutil.Stores(t) {
		t.Run(ns.Name, func(t *testing.T) {
			repo := definitions.NewRepo(ns.Store, keyring(t))
			cc := config.ConnectionConfig{Type: "http", BaseURL: "https://api.example.com",
				SecretHeaders: map[string]string{"X-Api-Key": "hdr-secret-1"},
				SecretQuery:   map[string]string{"api_key": "qry-secret-2", "sig": "qry-secret-3"}}
			cc.Normalize()
			rec, err := repo.CreateConnection(ctx, "keys", "", cc, "a")
			if err != nil {
				t.Fatal(err)
			}
			want := "[secret_headers.X-Api-Key secret_query.api_key secret_query.sig]"
			if fmt.Sprint(rec.SecretsSet) != want || rec.Config.SecretHeaders != nil {
				t.Fatalf("secrets set %v, config %+v", rec.SecretsSet, rec.Config)
			}
			var cfg, sec string
			_ = ns.DB.QueryRow(`SELECT config, secrets FROM `+ns.Store.Prefix()+`connections WHERE name = 'keys'`).Scan(&cfg, &sec)
			for _, plain := range []string{"hdr-secret-1", "qry-secret-2", "qry-secret-3"} {
				if strings.Contains(cfg, plain) || strings.Contains(sec, plain) {
					t.Fatalf("plaintext %q stored", plain)
				}
			}
			// Omitting entries keeps them; clearing removes only the named one.
			upd := config.ConnectionConfig{Type: "http", BaseURL: "https://api.example.com/v2"}
			upd.Normalize()
			if _, err := repo.UpdateConnection(ctx, "keys", "", upd, []string{"secret_query.sig"}, 0, "b"); err != nil {
				t.Fatal(err)
			}
			full, _ := repo.GetConnection(ctx, "keys", true)
			if full.Config.SecretHeaders["X-Api-Key"] != "hdr-secret-1" || full.Config.SecretQuery["api_key"] != "qry-secret-2" {
				t.Fatalf("kept entries: %+v", full.Config)
			}
			if _, still := full.Config.SecretQuery["sig"]; still {
				t.Fatal("cleared entry still present")
			}
		})
	}
}

func TestNamedSecrets(t *testing.T) {
	for _, ns := range testutil.Stores(t) {
		t.Run(ns.Name, func(t *testing.T) {
			repo := definitions.NewRepo(ns.Store, keyring(t))
			rec, err := repo.CreateSecret(ctx, "pii-salt", "salt for email hashes", "pepper-1", "alice")
			if err != nil || rec.Version != 1 {
				t.Fatalf("create: %+v %v", rec, err)
			}
			var raw string
			_ = ns.DB.QueryRow(`SELECT value FROM ` + ns.Store.Prefix() + `secrets WHERE name = 'pii-salt'`).Scan(&raw)
			if strings.Contains(raw, "pepper-1") {
				t.Fatal("secret stored in plain text")
			}
			if _, err := repo.CreateSecret(ctx, "pii-salt", "", "x", "a"); !errors.Is(err, definitions.ErrExists) {
				t.Fatalf("duplicate: %v", err)
			}

			p := pipeline("hashing", "crm")
			p.Transforms = []config.PluginConfig{{Type: "mask", Options: map[string]any{"fields": []any{"email"}, "strategy": "hash", "salt": "${secret:pii-salt}"}}}
			if got := definitions.SecretRefs(p); fmt.Sprint(got) != "[pii-salt]" {
				t.Fatalf("refs %v", got)
			}
			values, err := repo.SecretValues(ctx)
			if err != nil || values["pii-salt"] != "pepper-1" {
				t.Fatalf("values %v %v", values, err)
			}
			resolved, err := definitions.ResolveSecretRefs(p, values)
			if err != nil || resolved.Transforms[0].Options["salt"] != "pepper-1" || p.Transforms[0].Options["salt"] != "${secret:pii-salt}" {
				t.Fatalf("resolve must substitute on a copy: %v / %v (%v)", resolved.Transforms[0].Options, p.Transforms[0].Options, err)
			}
			if _, err := definitions.ResolveSecretRefs(p, map[string]string{}); err == nil || !strings.Contains(err.Error(), "pii-salt") {
				t.Fatalf("missing secret: %v", err)
			}

			// Referenced: cannot be deleted. Rotation bumps the definitions revision.
			_, _ = repo.CreateConnection(ctx, "crm", "", httpConn("t"), "a")
			if _, err := repo.CreatePipeline(ctx, p, "", "a"); err != nil {
				t.Fatal(err)
			}
			if err := repo.DeleteSecret(ctx, "pii-salt", 0, "a"); !errors.Is(err, definitions.ErrInUse) {
				t.Fatalf("delete in use: %v", err)
			}
			rev, _ := repo.Revision(ctx)
			if rec, err = repo.UpdateSecret(ctx, "pii-salt", "rotated", "pepper-2", 1, "bob"); err != nil || rec.Version != 2 {
				t.Fatalf("rotate: %+v %v", rec, err)
			}
			if rev2, _ := repo.Revision(ctx); rev2 <= rev {
				t.Fatal("rotation must bump the revision so workers reload")
			}
			snap, err := definitions.DatabaseSource{Repo: repo}.Load(ctx)
			if err != nil || len(snap.Pipelines) != 1 || snap.Pipelines[0].Transforms[0].Options["salt"] != "pepper-2" {
				t.Fatalf("snapshot must resolve the rotated value: %+v %v", snap.Pipelines, err)
			}
			// A pipeline with an unknown reference is skipped and reported, not fatal.
			p2 := pipeline("broken", "crm")
			p2.Source.Options["path"] = "/x?k=${secret:nope}"
			if _, err := repo.CreatePipeline(ctx, p2, "", "a"); err != nil {
				t.Fatal(err)
			}
			snap, _ = definitions.DatabaseSource{Repo: repo}.Load(ctx)
			if len(snap.Pipelines) != 1 || !strings.Contains(snap.Errors["pipeline:broken"], "nope") {
				t.Fatalf("unknown secret must skip the pipeline: %+v", snap.Errors)
			}
		})
	}
}
