package admin_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/xiidea/eztl/internal/admin"
	"github.com/xiidea/eztl/internal/admin/auth"
	"github.com/xiidea/eztl/internal/app"
	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/definitions"
	"github.com/xiidea/eztl/internal/platform/secrets"
	"github.com/xiidea/eztl/internal/service"
	"github.com/xiidea/eztl/internal/testutil"
)

var ctx = context.Background()

type env struct {
	t     *testing.T
	srv   *httptest.Server
	users *auth.Users
	repo  *definitions.Repo
}

const pw = "correct horse battery staple"

func newEnv(t *testing.T) *env {
	t.Helper()
	ns := testutil.SQLiteStore(t)
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	keys, _ := secrets.NewKeyring("k1", map[string][]byte{"k1": k})
	repo := definitions.NewRepo(ns.Store, keys)
	users := auth.NewUsers(ns.Store)
	users.Cost = bcrypt.MinCost
	cfg := &config.Config{
		Store:       config.StoreConfig{Connection: "state"},
		Connections: map[string]config.ConnectionConfig{"state": {Type: "sqlite", DSN: "x"}},
		Admin:       config.AdminConfig{CORSOrigins: []string{"http://console.test"}},
		Auth:        config.AuthConfig{LocalEnabled: true, JWTSecret: strings.Repeat("s", 40), TokenTTL: time.Hour},
	}
	authn, err := auth.New(ctx, cfg.Auth, users, testutil.Logger())
	if err != nil {
		t.Fatal(err)
	}
	s := admin.New(admin.Deps{Config: cfg, Store: ns.Store, Repo: repo, Users: users, Auth: authn, Keys: keys,
		Log: testutil.Logger(), Version: "test",
		Service: &service.Service{Repo: repo, Registry: app.DefaultRegistry(), FileConns: cfg.Connections, Log: testutil.Logger()}})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return &env{t: t, srv: srv, users: users, repo: repo}
}

type resp struct {
	status int
	header http.Header
	body   []byte
}

func (r resp) json(t *testing.T) map[string]any {
	t.Helper()
	m := map[string]any{}
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatalf("not JSON object (%d): %s", r.status, r.body)
	}
	return m
}

func (e *env) do(method, path, token string, body any, hdr ...string) resp {
	e.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		j, _ := json.Marshal(b)
		rd = bytes.NewReader(j)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return resp{res.StatusCode, res.Header, b}
}

// user creates an active account (no forced password change) and returns a token.
func (e *env) user(name string, roles ...auth.Role) string {
	e.t.Helper()
	if _, err := e.users.Create(ctx, auth.NewUser{Username: name, Password: pw, Roles: roles, Enabled: true}, "test"); err != nil {
		e.t.Fatal(err)
	}
	return e.login(name, pw)
}

func (e *env) login(name, password string) string {
	e.t.Helper()
	r := e.do("POST", "/api/v1/auth/login", "", map[string]any{"username": name, "password": password})
	if r.status != 200 {
		e.t.Fatalf("login %s: %d %s", name, r.status, r.body)
	}
	return r.json(e.t)["accessToken"].(string)
}

func TestAuthFlow(t *testing.T) {
	e := newEnv(t)
	if r := e.do("GET", "/api/v1/auth/methods", "", nil); r.status != 200 || !strings.Contains(string(r.body), `"localEnabled":true`) {
		t.Fatalf("methods: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/api/v1/connections", "", nil); r.status != 401 || r.header.Get("WWW-Authenticate") == "" {
		t.Fatalf("no token: %d", r.status)
	}
	created, _ := e.users.Bootstrap(ctx, "admin", "bootstrap-secret-123")
	if !created {
		t.Fatal("bootstrap")
	}
	a := e.do("POST", "/api/v1/auth/login", "", map[string]any{"username": "admin", "password": "nope-nope-nope"})
	b := e.do("POST", "/api/v1/auth/login", "", map[string]any{"username": "ghost", "password": "nope-nope-nope"})
	if a.status != 401 || b.status != 401 || a.json(t)["detail"] != b.json(t)["detail"] {
		t.Fatal("wrong password and unknown user must be indistinguishable")
	}
	tok := e.login("admin", "bootstrap-secret-123")
	if r := e.do("GET", "/api/v1/connections", tok, nil); r.status != 403 || !strings.Contains(string(r.body), "password-change-required") {
		t.Fatalf("must-change account must be confined: %d %s", r.status, r.body)
	}
	me := e.do("GET", "/api/v1/auth/me", tok, nil).json(t)
	if me["mustChangePassword"] != true || me["level"] != "super" {
		t.Fatalf("me: %v", me)
	}
	id := me["localUserId"].(string)
	if r := e.do("PUT", "/api/v1/local-users/"+id+"/password", tok, map[string]any{"currentPassword": "wrong", "newPassword": pw}); r.status != 422 {
		t.Fatalf("wrong current password: %d", r.status)
	}
	r := e.do("PUT", "/api/v1/local-users/"+id+"/password", tok, map[string]any{"currentPassword": "bootstrap-secret-123", "newPassword": pw})
	if r.status != 200 {
		t.Fatalf("change: %d %s", r.status, r.body)
	}
	fresh := r.json(t)["accessToken"].(string)
	if r := e.do("GET", "/api/v1/connections", fresh, nil); r.status != 200 {
		t.Fatalf("new token: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/api/v1/connections", tok, nil); r.status != 401 || !strings.Contains(string(r.body), "session-revoked") {
		t.Fatalf("old token must be revoked: %d %s", r.status, r.body)
	}
}

func TestRoleMatrix(t *testing.T) {
	e := newEnv(t)
	tokens := map[string]string{
		"none":    e.user("nobody"),
		"read":    e.user("reader", auth.RoleReadOnly),
		"operate": e.user("operator", auth.RoleOperator),
		"manage":  e.user("admin", auth.RoleAdmin),
		"super":   e.user("root", auth.RoleSuperAdmin),
		"readcap": e.user("capped", auth.RoleSuperAdmin, auth.RoleReadOnly),
	}
	order := map[string]int{"none": 0, "read": 1, "readcap": 1, "operate": 2, "manage": 3, "super": 4}
	cases := []struct {
		method, path string
		body         any
		need         int
	}{
		{"GET", "/api/v1/connections", nil, 1},
		{"GET", "/api/v1/dashboard", nil, 1},
		{"POST", "/api/v1/pipelines/nope/enable", nil, 2},
		{"POST", "/api/v1/pipelines/nope/runs", nil, 2},
		{"POST", "/api/v1/connections", map[string]any{}, 3},
		{"GET", "/api/v1/audit", nil, 3},
		{"GET", "/api/v1/local-users", nil, 4},
	}
	for who, tok := range tokens {
		for _, c := range cases {
			r := e.do(c.method, c.path, tok, c.body)
			allowed := order[who] >= c.need
			if allowed == (r.status == 403) {
				t.Errorf("%s %s %s: status %d (allowed=%v)", who, c.method, c.path, r.status, allowed)
			}
		}
	}
}

func TestConnectionsSecretsNeverLeak(t *testing.T) {
	e := newEnv(t)
	tok := e.user("admin", auth.RoleAdmin)
	body := map[string]any{"name": "crm", "description": "CRM", "config": map[string]any{
		"type": "http", "base_url": "https://api.example.com", "timeout": "10s",
		"auth": map[string]any{"type": "bearer", "token": "tok-super-secret"}}}
	r := e.do("POST", "/api/v1/connections", tok, body)
	if r.status != 201 || strings.Contains(string(r.body), "tok-super-secret") {
		t.Fatalf("create: %d %s", r.status, r.body)
	}
	c := r.json(t)
	if c["secrets"].(map[string]any)["auth.token"] != true || r.header.Get("ETag") != `"v1"` {
		t.Fatalf("secret flags / etag: %v %s", c["secrets"], r.header.Get("ETag"))
	}
	for _, path := range []string{"/api/v1/connections", "/api/v1/connections/crm", "/api/v1/export"} {
		if r := e.do("GET", path, tok, nil); r.status != 200 || strings.Contains(string(r.body), "tok-super-secret") {
			t.Fatalf("%s leaks or fails: %d", path, r.status)
		}
	}
	// Update without the token keeps it; a stale If-Match conflicts.
	upd := map[string]any{"description": "CRM v2", "config": map[string]any{"type": "http", "base_url": "https://api.example.com/v2"}}
	if r := e.do("PUT", "/api/v1/connections/crm", tok, upd, "If-Match", `"v7"`); r.status != 409 {
		t.Fatalf("stale If-Match: %d", r.status)
	}
	r = e.do("PUT", "/api/v1/connections/crm", tok, upd, "If-Match", `"v1"`)
	if r.status != 200 || r.json(t)["secrets"].(map[string]any)["auth.token"] != true {
		t.Fatalf("update keeps secret: %d %s", r.status, r.body)
	}
	full, _ := e.repo.GetConnection(ctx, "crm", true)
	if full.Config.Auth.Token != "tok-super-secret" {
		t.Fatal("stored secret lost")
	}
	// Bearer auth without any token (new connection) is invalid.
	bad := map[string]any{"name": "bad", "config": map[string]any{"type": "http", "base_url": "https://x", "auth": map[string]any{"type": "bearer"}}}
	if r := e.do("POST", "/api/v1/connections", tok, bad); r.status != 422 {
		t.Fatalf("missing secret: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/api/v1/connections", tok, map[string]any{"name": "state", "config": map[string]any{"type": "http", "base_url": "https://x"}}); r.status != 422 {
		t.Fatalf("file-owned name: %d", r.status)
	}
}

func TestPipelinesEndToEnd(t *testing.T) {
	e := newEnv(t)
	tok := e.user("admin", auth.RoleAdmin)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Key") != "k" {
			w.WriteHeader(401)
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{{"sku": "A", "price": "1.5"}, {"sku": "B", "price": "2.5"}, {"sku": "C", "price": "x"}})
	}))
	defer api.Close()
	whDSN := testutil.SQLiteDSN(t)
	for _, c := range []map[string]any{
		{"name": "shop", "config": map[string]any{"type": "http", "base_url": api.URL, "auth": map[string]any{"type": "header", "header": "X-Key", "value": "k"}}},
		{"name": "dw", "config": map[string]any{"type": "sqlite", "dsn": whDSN}},
	} {
		if r := e.do("POST", "/api/v1/connections", tok, c); r.status != 201 {
			t.Fatalf("conn: %d %s", r.status, r.body)
		}
	}
	if r := e.do("POST", "/api/v1/connections/shop/test", tok, nil); !strings.Contains(string(r.body), `"ok":true`) {
		t.Fatalf("test conn: %s", r.body)
	}
	spec := map[string]any{
		"schedule":   map[string]any{"interval": "1m"},
		"source":     map[string]any{"type": "rest", "connection": "shop", "path": "/products"},
		"transforms": []any{map[string]any{"type": "cast", "on_error": "skip", "fields": map[string]any{"price": map[string]any{"type": "float"}}}},
		"destination": map[string]any{"type": "rdbms", "connection": "dw", "table": "products",
			"columns": map[string]any{"sku": "sku", "price": "price"}, "conflict_keys": []any{"sku"}},
	}
	// Deep validation: unknown connection is reported, nothing stored.
	badSpec := map[string]any{"schedule": spec["schedule"], "source": map[string]any{"type": "rest", "connection": "missing", "path": "/x"}, "destination": spec["destination"]}
	if r := e.do("POST", "/api/v1/pipelines", tok, map[string]any{"id": "products", "spec": badSpec}); r.status != 422 || !strings.Contains(string(r.body), "missing") {
		t.Fatalf("deep validation: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/api/v1/pipelines/validate", tok, map[string]any{"id": "Bad Id", "spec": spec}); !strings.Contains(string(r.body), `"valid":false`) {
		t.Fatalf("validate: %s", r.body)
	}
	// Preview a draft before saving: transforms applied, nothing written.
	r := e.do("POST", "/api/v1/pipelines/preview", tok, map[string]any{"spec": spec})
	if r.status != 200 {
		t.Fatalf("preview: %d %s", r.status, r.body)
	}
	pv := r.json(t)
	if pv["extracted"].(float64) != 3 || pv["output"].(float64) != 2 {
		t.Fatalf("preview counts: %v", pv)
	}
	r = e.do("POST", "/api/v1/pipelines", tok, map[string]any{"id": "products", "description": "Shop products", "spec": spec})
	if r.status != 201 {
		t.Fatalf("create: %d %s", r.status, r.body)
	}
	p := r.json(t)
	if p["schedule"] != "every 1m0s" || p["nextRunAt"] == nil || p["spec"].(map[string]any)["batch"] == nil {
		t.Fatalf("pipeline dto: %v", p)
	}
	if r := e.do("DELETE", "/api/v1/connections/shop", tok, nil); r.status != 409 {
		t.Fatalf("delete used connection: %d", r.status)
	}
	if r := e.do("POST", "/api/v1/pipelines/products/runs", tok, nil); r.status != 202 || !strings.Contains(string(r.body), `"status":"pending"`) {
		t.Fatalf("trigger: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/api/v1/pipelines/products/disable", tok, nil, "If-Match", `"v1"`); r.status != 200 {
		t.Fatalf("disable: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/api/v1/pipelines/products/runs", tok, nil); r.status != 409 {
		t.Fatalf("trigger disabled: %d", r.status)
	}
	if r := e.do("DELETE", "/api/v1/pipelines/products/checkpoint", tok, nil); r.status != 204 {
		t.Fatalf("reset: %d", r.status)
	}
	for _, path := range []string{"/api/v1/dashboard", "/api/v1/runs?pipeline=products", "/api/v1/instances", "/api/v1/system/info", "/api/v1/audit"} {
		if r := e.do("GET", path, tok, nil); r.status != 200 {
			t.Fatalf("%s: %d %s", path, r.status, r.body)
		}
	}
	audit := string(e.do("GET", "/api/v1/audit?targetType=pipeline", tok, nil).body)
	for _, action := range []string{"pipeline.create", "pipeline.run_requested", "pipeline.disable"} {
		if !strings.Contains(audit, action) {
			t.Errorf("audit missing %s", action)
		}
	}

	// Export -> import round trip (dry run) through the API.
	exp := e.do("GET", "/api/v1/export", tok, nil)
	if exp.status != 200 || !strings.Contains(string(exp.body), "products") {
		t.Fatalf("export: %d", exp.status)
	}
	if r := e.do("POST", "/api/v1/import?dryRun=true", tok, string(exp.body), "Content-Type", "application/yaml"); r.status != 200 || !strings.Contains(string(r.body), `"dryRun":true`) {
		t.Fatalf("import: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/api/v1/import", tok, "pipelines:\n  - id: broken\n", "Content-Type", "application/yaml"); r.status != 422 {
		t.Fatalf("invalid import: %d %s", r.status, r.body)
	}
}

func TestUsersAPI(t *testing.T) {
	e := newEnv(t)
	root := e.user("root", auth.RoleSuperAdmin)
	r := e.do("POST", "/api/v1/local-users", root, map[string]any{"username": "Ops", "password": "short", "roles": []string{"OPERATOR"}})
	if r.status != 422 {
		t.Fatalf("weak password: %d", r.status)
	}
	r = e.do("POST", "/api/v1/local-users", root, map[string]any{"username": "Ops", "password": pw, "roles": []string{"OPERATOR"}})
	if r.status != 201 || r.json(t)["mustChangePassword"] != true {
		t.Fatalf("create: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/api/v1/local-users", root, map[string]any{"username": "ops", "password": pw}); r.status != 409 {
		t.Fatalf("duplicate: %d", r.status)
	}
	me := e.do("GET", "/api/v1/auth/me", root, nil).json(t)
	if r := e.do("DELETE", "/api/v1/local-users/"+me["localUserId"].(string), root, nil); r.status != 409 {
		t.Fatalf("delete last super admin: %d %s", r.status, r.body)
	}
	if r := e.do("GET", "/api/v1/local-users", root, nil); r.status != 200 || strings.Contains(string(r.body), "$2") {
		t.Fatalf("list must not expose hashes: %s", r.body)
	}
}

func TestCORS(t *testing.T) {
	e := newEnv(t)
	pre := func(origin string) http.Header {
		req, _ := http.NewRequest("OPTIONS", e.srv.URL+"/api/v1/connections", nil)
		req.Header.Set("Origin", origin)
		req.Header.Set("Access-Control-Request-Method", "GET")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.Header
	}
	if h := pre("http://console.test"); h.Get("Access-Control-Allow-Origin") != "http://console.test" || !strings.Contains(h.Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Fatalf("allowed origin: %v", h)
	}
	if h := pre("https://evil.example"); h.Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("foreign origin allowed")
	}
}

func TestReadOnlyConnections(t *testing.T) {
	e := newEnv(t)
	tok := e.user("admin", auth.RoleAdmin)
	dsn := testutil.SQLiteDSN(t)
	mk := func(name string, ro bool) {
		r := e.do("POST", "/api/v1/connections", tok, map[string]any{"name": name, "config": map[string]any{"type": "sqlite", "dsn": dsn, "read_only": ro}})
		if r.status != 201 {
			t.Fatalf("create %s: %d %s", name, r.status, r.body)
		}
		if r.json(t)["readOnly"] != ro {
			t.Fatalf("%s readOnly flag: %s", name, r.body)
		}
	}
	mk("src", true)
	mk("dw", false)
	spec := func(src, dst string) map[string]any {
		return map[string]any{
			"schedule":    map[string]any{"interval": "1m"},
			"source":      map[string]any{"type": "rdbms", "connection": src, "table": "a", "key_columns": []any{"id"}},
			"destination": map[string]any{"type": "rdbms", "connection": dst, "table": "b", "columns": map[string]any{"id": "id"}, "conflict_keys": []any{"id"}},
		}
	}
	// Read-only as destination: refused with a clear message.
	if r := e.do("POST", "/api/v1/pipelines", tok, map[string]any{"id": "bad", "spec": spec("dw", "src")}); r.status != 422 || !strings.Contains(string(r.body), "read-only") {
		t.Fatalf("read-only destination: %d %s", r.status, r.body)
	}
	// Read-only as source: fine.
	if r := e.do("POST", "/api/v1/pipelines", tok, map[string]any{"id": "good", "spec": spec("src", "dw")}); r.status != 201 {
		t.Fatalf("read-only source: %d %s", r.status, r.body)
	}
	// Making the destination read-only would break "good": refused, naming it.
	r := e.do("PUT", "/api/v1/connections/dw", tok, map[string]any{"config": map[string]any{"type": "sqlite", "read_only": true}})
	if r.status != 409 || !strings.Contains(string(r.body), "pipeline:good") {
		t.Fatalf("breaking update: %d %s", r.status, r.body)
	}
	// The same via import is rejected too, and nothing is written.
	imp := "connections:\n  dw:\n    type: sqlite\n    dsn: x\n    read_only: true\n"
	if r := e.do("POST", "/api/v1/import", tok, imp, "Content-Type", "application/yaml"); r.status != 422 || !strings.Contains(string(r.body), "would break") {
		t.Fatalf("breaking import: %d %s", r.status, r.body)
	}
	if c := e.do("GET", "/api/v1/connections/dw", tok, nil).json(t); c["readOnly"] != false {
		t.Fatalf("rejected changes must not be stored: %v", c)
	}
}

func TestSecretStorePolicies(t *testing.T) {
	e := newEnv(t)
	tok := e.user("admin", auth.RoleAdmin)
	reader := e.user("reader", auth.RoleReadOnly)
	dsn := testutil.SQLiteDSN(t)
	for _, c := range []map[string]any{
		{"name": "api", "config": map[string]any{"type": "http", "base_url": "https://api.example.com",
			"secret_headers": map[string]any{"X-Api-Key": "hdr-plain-val"}, "secret_query": map[string]any{"sig": "qry-plain-val"}}},
		{"name": "dw", "config": map[string]any{"type": "sqlite", "dsn": dsn}},
	} {
		if r := e.do("POST", "/api/v1/connections", tok, c); r.status != 201 {
			t.Fatalf("create connection: %d %s", r.status, r.body)
		}
	}
	// Named secret: value accepted, never returned.
	r := e.do("POST", "/api/v1/secrets", tok, map[string]any{"name": "pii-salt", "description": "hash salt", "value": "salt-plain-val"})
	if r.status != 201 || r.json(t)["reference"] != "${secret:pii-salt}" {
		t.Fatalf("create secret: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/api/v1/secrets", reader, map[string]any{"name": "x", "value": "y"}); r.status != 403 {
		t.Fatalf("READ_ONLY must not create secrets: %d", r.status)
	}

	spec := func(transforms []any, src map[string]any) map[string]any {
		return map[string]any{
			"schedule": map[string]any{"interval": "1m"}, "source": src, "transforms": transforms,
			"destination": map[string]any{"type": "rdbms", "connection": "dw", "table": "t", "columns": map[string]any{"id": "id"}, "conflict_keys": []any{"id"}},
		}
	}
	restSrc := map[string]any{"type": "rest", "connection": "api", "path": "/items"}
	mask := func(salt string) []any {
		return []any{map[string]any{"type": "mask", "fields": []any{"email"}, "strategy": "hash", "salt": salt}}
	}
	cases := []struct {
		name string
		body map[string]any
		want int
		has  string
	}{
		{"inline rest auth", spec(nil, map[string]any{"type": "rest", "url": "https://x/items", "auth": map[string]any{"type": "bearer", "token": "t"}}), 422, "inline credentials"},
		{"literal salt", spec(mask("plain-salt"), restSrc), 422, "store the salt as a secret"},
		{"unknown secret", spec(mask("${secret:missing}"), restSrc), 422, "missing"},
		{"secret reference", spec(mask("${secret:pii-salt}"), restSrc), 201, ""},
	}
	for i, c := range cases {
		r := e.do("POST", "/api/v1/pipelines", tok, map[string]any{"id": fmt.Sprintf("p%d", i), "spec": c.body})
		if r.status != c.want || !strings.Contains(string(r.body), c.has) {
			t.Errorf("%s: %d %s", c.name, r.status, r.body)
		}
	}
	// Nothing anywhere echoes a secret value.
	for _, path := range []string{"/api/v1/connections", "/api/v1/connections/api", "/api/v1/secrets", "/api/v1/secrets/pii-salt", "/api/v1/pipelines", "/api/v1/export", "/api/v1/audit"} {
		body := string(e.do("GET", path, tok, nil).body)
		for _, plain := range []string{"hdr-plain-val", "qry-plain-val", "salt-plain-val"} {
			if strings.Contains(body, plain) {
				t.Fatalf("%s leaks %q", path, plain)
			}
		}
	}
	if c := e.do("GET", "/api/v1/connections/api", tok, nil).json(t); c["secrets"].(map[string]any)["secret_headers.X-Api-Key"] != true {
		t.Fatalf("secret header not reported as set: %v", c["secrets"])
	}
	if exp := string(e.do("GET", "/api/v1/export", tok, nil).body); !strings.Contains(exp, "secrets:\n    pii-salt:") || !strings.Contains(exp, "${secret:pii-salt}") {
		t.Fatalf("export: %s", exp)
	}
	list := e.do("GET", "/api/v1/secrets", reader, nil)
	if list.status != 200 || !strings.Contains(string(list.body), `"usedBy":["p3"]`) {
		t.Fatalf("list secrets: %d %s", list.status, list.body)
	}
	// In use: cannot delete. Rotation keeps the reference working.
	if r := e.do("DELETE", "/api/v1/secrets/pii-salt", tok, nil); r.status != 409 {
		t.Fatalf("delete in use: %d %s", r.status, r.body)
	}
	if r := e.do("PUT", "/api/v1/secrets/pii-salt", tok, map[string]any{"description": "rotated", "value": "salt-plain-v2"}, "If-Match", `"v1"`); r.status != 200 || r.json(t)["version"] != float64(2) {
		t.Fatalf("rotate: %d %s", r.status, r.body)
	}
}

// A definitions file can carry named secrets; pipelines in the same import may
// reference them. Export lists them without values, and re-importing keeps them.
func TestImportExportSecrets(t *testing.T) {
	e := newEnv(t)
	tok := e.user("admin", auth.RoleAdmin)
	dsn := testutil.SQLiteDSN(t)
	doc := `
secrets:
  pii-salt: { description: salt, value: s3cr3t-salt }
connections:
  dw: { type: sqlite, dsn: "` + dsn + `" }
  api: { type: http, base_url: "https://api.example.com" }
pipelines:
  - id: hashed
    schedule: { interval: 1m }
    source: { type: rest, connection: api, path: /x }
    transforms:
      - { type: mask, fields: [email], strategy: hash, salt: "${secret:pii-salt}" }
    destination: { type: rdbms, connection: dw, table: t, columns: { id: id }, conflict_keys: [id] }
`
	if r := e.do("POST", "/api/v1/import", tok, doc, "Content-Type", "application/yaml"); r.status != 200 || !strings.Contains(string(r.body), "secret:pii-salt") {
		t.Fatalf("import: %d %s", r.status, r.body)
	}
	exp := string(e.do("GET", "/api/v1/export", tok, nil).body)
	if strings.Contains(exp, "s3cr3t-salt") || !strings.Contains(exp, "pii-salt:") {
		t.Fatalf("export must list the secret without its value:\n%s", exp)
	}
	// Re-import of the export into the same database keeps the stored value.
	if r := e.do("POST", "/api/v1/import", tok, exp, "Content-Type", "application/yaml"); r.status != 200 {
		t.Fatalf("re-import: %d %s", r.status, r.body)
	}
	// A new secret without a value is rejected, and nothing is written.
	if r := e.do("POST", "/api/v1/import", tok, "secrets:\n  other: { description: x }\n", "Content-Type", "application/yaml"); r.status != 422 || !strings.Contains(string(r.body), "value is required") {
		t.Fatalf("valueless new secret: %d %s", r.status, r.body)
	}
}
