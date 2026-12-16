package auth_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/xiidea/eztl/internal/admin/auth"
	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/testutil"
)

var ctx = context.Background()

const secret = "0123456789abcdef0123456789abcdef-test"

func setup(t *testing.T) (*auth.Authenticator, *auth.Users) {
	t.Helper()
	users := auth.NewUsers(testutil.SQLiteStore(t).Store)
	users.Cost = bcrypt.MinCost
	a, err := auth.New(ctx, config.AuthConfig{LocalEnabled: true, JWTSecret: secret, TokenTTL: time.Hour}, users, testutil.Logger())
	if err != nil {
		t.Fatal(err)
	}
	return a, users
}

func create(t *testing.T, users *auth.Users, name string, roles ...auth.Role) auth.User {
	t.Helper()
	u, err := users.Create(ctx, auth.NewUser{Username: name, Password: "correct horse battery", Roles: roles, Enabled: true}, "test")
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestRoleLevels(t *testing.T) {
	cases := []struct {
		roles []auth.Role
		want  auth.Level
	}{
		{nil, auth.LevelNone},
		{[]auth.Role{auth.RoleReadOnly}, auth.LevelRead},
		{[]auth.Role{auth.RoleOperator}, auth.LevelOperate},
		{[]auth.Role{auth.RoleAdmin}, auth.LevelManage},
		{[]auth.Role{auth.RoleSuperAdmin}, auth.LevelSuper},
		{[]auth.Role{auth.RoleSuperAdmin, auth.RoleReadOnly}, auth.LevelRead}, // ceiling
	}
	for _, c := range cases {
		if got := (auth.Principal{Roles: c.roles}).Level(); got != c.want {
			t.Errorf("%v: level %d, want %d", c.roles, got, c.want)
		}
	}
}

func TestLoginAndVerify(t *testing.T) {
	a, users := setup(t)
	u := create(t, users, "Alice", auth.RoleAdmin)
	if u.Username != "alice" {
		t.Fatalf("usernames are case-insensitive: %q", u.Username)
	}
	tok, err := a.Login(ctx, "ALICE", "correct horse battery", "1.2.3.4")
	if err != nil {
		t.Fatal(err)
	}
	p, err := a.Verify(ctx, tok.AccessToken)
	if err != nil || p.Username != "alice" || p.Provider != auth.ProviderLocal || !p.Can(auth.LevelManage) || p.Can(auth.LevelSuper) {
		t.Fatalf("principal %+v %v", p, err)
	}
	for _, c := range []struct{ user, pw string }{{"alice", "wrong password!!"}, {"nobody", "correct horse battery"}} {
		if _, err := a.Login(ctx, c.user, c.pw, "5.6.7.8"); !errors.Is(err, auth.ErrInvalidCredentials) {
			t.Fatalf("%v: %v", c, err)
		}
	}
	// Tampered token / wrong key / foreign issuer.
	parts := strings.Split(tok.AccessToken, ".")
	if _, err := a.Verify(ctx, parts[0]+"."+parts[1]+"x."+parts[2]); err == nil {
		t.Fatal("tampered token accepted")
	}
	forged, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"iss": auth.LocalIssuer, "sub": u.Subject(),
		"aud": "eztl-admin", "exp": time.Now().Add(time.Hour).Unix(), "ver": 1}).SignedString([]byte("another-secret-that-is-long-enough!!"))
	if _, err := a.Verify(ctx, forged); err == nil {
		t.Fatal("token signed with another key accepted")
	}
	none, _ := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{"iss": auth.LocalIssuer, "sub": u.Subject()}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if _, err := a.Verify(ctx, none); err == nil {
		t.Fatal("alg=none accepted")
	}
}

func TestRevocation(t *testing.T) {
	a, users := setup(t)
	create(t, users, "root", auth.RoleSuperAdmin)
	u := create(t, users, "bob", auth.RoleAdmin)
	tok, _ := a.Login(ctx, "bob", "correct horse battery", "ip")

	// Profile-only edit keeps the session.
	if _, err := users.Update(ctx, u.ID, auth.UserUpdate{DisplayName: "Bob", Roles: u.Roles, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Verify(ctx, tok.AccessToken); err != nil {
		t.Fatalf("profile edit must not revoke: %v", err)
	}
	// Role change revokes.
	if _, err := users.Update(ctx, u.ID, auth.UserUpdate{Roles: []auth.Role{auth.RoleReadOnly}, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Verify(ctx, tok.AccessToken); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Fatalf("role change must revoke, got %v", err)
	}
	// Password change revokes, the new token works.
	tok, _ = a.Login(ctx, "bob", "correct horse battery", "ip")
	u2, err := users.SetPassword(ctx, u.ID, "another long passphrase", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.Verify(ctx, tok.AccessToken); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Fatalf("password change must revoke, got %v", err)
	}
	fresh, _ := a.Issue(u2)
	if _, err := a.Verify(ctx, fresh.AccessToken); err != nil {
		t.Fatalf("token issued after the change must work: %v", err)
	}
	// Disable revokes and blocks login with the same generic error.
	_, _ = users.Update(ctx, u.ID, auth.UserUpdate{Roles: u2.Roles, Enabled: false})
	if _, err := a.Verify(ctx, fresh.AccessToken); !errors.Is(err, auth.ErrSessionRevoked) {
		t.Fatal("disable must revoke")
	}
	if _, err := a.Login(ctx, "bob", "another long passphrase", "ip2"); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Fatalf("disabled login: %v", err)
	}
}

func TestPasswordPolicyLastSuperAdminAndBootstrap(t *testing.T) {
	_, users := setup(t)
	if _, err := users.Create(ctx, auth.NewUser{Username: "x", Password: "short", Enabled: true}, "t"); !errors.Is(err, auth.ErrWeakPassword) {
		t.Fatalf("weak: %v", err)
	}
	if _, err := users.Create(ctx, auth.NewUser{Username: "carol", Password: "carol-is-my-password", Enabled: true}, "t"); !errors.Is(err, auth.ErrWeakPassword) {
		t.Fatalf("contains username: %v", err)
	}
	created, err := users.Bootstrap(ctx, "admin", "bootstrap-password-123")
	if err != nil || !created {
		t.Fatalf("bootstrap: %v %v", created, err)
	}
	if again, _ := users.Bootstrap(ctx, "admin2", "bootstrap-password-123"); again {
		t.Fatal("bootstrap must only run on an empty user table")
	}
	admin, _ := users.GetByUsername(ctx, "admin")
	if !admin.MustChangePassword || admin.Roles[0] != auth.RoleSuperAdmin {
		t.Fatalf("bootstrap account: %+v", admin)
	}
	if err := users.Delete(ctx, admin.ID); !errors.Is(err, auth.ErrLastSuperAdmin) {
		t.Fatalf("delete last super: %v", err)
	}
	if _, err := users.Update(ctx, admin.ID, auth.UserUpdate{Roles: []auth.Role{auth.RoleAdmin}, Enabled: true}); !errors.Is(err, auth.ErrLastSuperAdmin) {
		t.Fatalf("demote last super: %v", err)
	}
	second := create(t, users, "second", auth.RoleSuperAdmin)
	if err := users.Delete(ctx, admin.ID); err != nil {
		t.Fatalf("delete with another super present: %v", err)
	}
	if _, err := users.Get(ctx, admin.ID); !errors.Is(err, auth.ErrUserNotFound) {
		t.Fatal("not deleted")
	}
	_ = second
}

func TestLoginRateLimit(t *testing.T) {
	a, users := setup(t)
	create(t, users, "dave", auth.RoleAdmin)
	var limited bool
	for range 8 {
		if _, err := a.Login(ctx, "dave", "wrong password!!", "9.9.9.9"); errors.Is(err, auth.ErrRateLimited) {
			limited = true
		}
	}
	if !limited {
		t.Fatal("repeated failures must be rate limited")
	}
	if _, err := a.Login(ctx, "dave", "correct horse battery", "8.8.8.8"); err != nil {
		t.Fatalf("other clients unaffected: %v", err)
	}
}

// fakeIssuer serves OIDC discovery and a JWKS for an RSA key.
func fakeIssuer(t *testing.T) (*httptest.Server, *rsa.PrivateKey) {
	t.Helper()
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{"issuer": srv.URL, "jwks_uri": srv.URL + "/jwks",
				"authorization_endpoint": srv.URL + "/auth", "token_endpoint": srv.URL + "/token",
				"id_token_signing_alg_values_supported": []string{"RS256"}})
		case "/jwks":
			b64 := base64.RawURLEncoding.EncodeToString
			_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{
				"kty": "RSA", "kid": "k1", "alg": "RS256", "use": "sig",
				"n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes())}}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, key
}

func TestOIDC(t *testing.T) {
	srv, key := fakeIssuer(t)
	users := auth.NewUsers(testutil.SQLiteStore(t).Store)
	users.Cost = bcrypt.MinCost
	a, err := auth.New(ctx, config.AuthConfig{OIDCEnabled: true, OIDCIssuer: srv.URL, OIDCClientID: "eztl-console", TokenTTL: time.Hour}, users, testutil.Logger())
	if err != nil {
		t.Fatal(err)
	}
	sign := func(claims jwt.MapClaims) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tok.Header["kid"] = "k1"
		s, _ := tok.SignedString(key)
		return s
	}
	base := func() jwt.MapClaims {
		return jwt.MapClaims{"iss": srv.URL, "sub": "kc-123", "aud": []string{"eztl-console", "account"},
			"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "preferred_username": "erin",
			"realm_access":    map[string]any{"roles": []string{"OPERATOR", "offline_access"}},
			"resource_access": map[string]any{"eztl-console": map[string]any{"roles": []string{"ADMIN"}}, "other": map[string]any{"roles": []string{"SUPER_ADMIN"}}}}
	}
	p, err := a.Verify(ctx, sign(base()))
	if err != nil {
		t.Fatal(err)
	}
	if p.Provider != auth.ProviderOIDC || p.Username != "erin" || p.Level() != auth.LevelManage {
		t.Fatalf("principal %+v (other clients' roles must not count)", p)
	}
	wrongAud := base()
	wrongAud["aud"] = "account"
	if _, err := a.Verify(ctx, sign(wrongAud)); err == nil {
		t.Fatal("token for another audience accepted")
	}
	expired := base()
	expired["exp"] = time.Now().Add(-time.Hour).Unix()
	if _, err := a.Verify(ctx, sign(expired)); err == nil {
		t.Fatal("expired token accepted")
	}
	// A local-issuer token is refused when local auth is off.
	local, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"iss": auth.LocalIssuer}).SignedString([]byte(secret))
	if _, err := a.Verify(ctx, local); err == nil {
		t.Fatal("local token accepted with local auth disabled")
	}
}
