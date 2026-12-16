package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/time/rate"

	"github.com/xiidea/eztl/internal/config"
)

// LocalIssuer is the iss of tokens minted by this service.
const LocalIssuer = "eztl-local"

// localAudience is the aud of local tokens; checked on verification so a token
// minted for something else with the same secret is refused.
const localAudience = "eztl-admin"

// Authentication errors. ErrInvalidCredentials is the only login failure ever
// returned, whatever the cause (no such user, disabled, wrong password).
var (
	ErrInvalidCredentials = errors.New("invalid username or password")
	ErrUnauthenticated    = errors.New("missing or invalid access token")
	ErrSessionRevoked     = errors.New("this session is no longer valid; sign in again")
	ErrRateLimited        = errors.New("too many sign-in attempts; try again later")
	ErrLocalDisabled      = errors.New("local authentication is not enabled")
)

// Methods describes what the sign-in page should offer.
type Methods struct {
	LocalEnabled bool   `json:"localEnabled"`
	OIDCEnabled  bool   `json:"oidcEnabled"`
	OIDCIssuer   string `json:"oidcIssuer,omitempty"`
	OIDCClientID string `json:"oidcClientId,omitempty"`
}

// Token is an issued local access token.
type Token struct {
	AccessToken      string    `json:"accessToken"`
	TokenType        string    `json:"tokenType"`
	ExpiresInSeconds int64     `json:"expiresInSeconds"`
	ExpiresAt        time.Time `json:"expiresAt"`
}

// Authenticator verifies tokens from every enabled issuer and signs in local
// accounts.
type Authenticator struct {
	cfg   config.AuthConfig
	users *Users
	oidc  *oidc.IDTokenVerifier
	log   *slog.Logger
	now   func() time.Time

	mu       sync.Mutex
	attempts map[string]*rate.Limiter
	// dummyHash makes a sign-in for a missing user cost the same as a real one,
	// so response time does not reveal which usernames exist.
	dummyHash []byte
}

// New builds an authenticator. With OIDC enabled it performs discovery (or
// uses the configured JWKS URL) eagerly, retrying until ctx expires, so a wrong
// issuer stops the server at start instead of failing the first request.
func New(ctx context.Context, cfg config.AuthConfig, users *Users, log *slog.Logger) (*Authenticator, error) {
	a := &Authenticator{cfg: cfg, users: users, log: log, now: time.Now, attempts: map[string]*rate.Limiter{}}
	h, err := bcrypt.GenerateFromPassword([]byte("timing-equaliser-not-a-password"), users.Cost)
	if err != nil {
		return nil, err
	}
	a.dummyHash = h
	if cfg.OIDCEnabled {
		vcfg := &oidc.Config{ClientID: cfg.OIDCClientID}
		if cfg.OIDCJWKSURL != "" {
			keys := oidc.NewRemoteKeySet(context.WithoutCancel(ctx), cfg.OIDCJWKSURL)
			a.oidc = oidc.NewVerifier(cfg.OIDCIssuer, keys, vcfg)
		} else {
			var provider *oidc.Provider
			for {
				provider, err = oidc.NewProvider(context.WithoutCancel(ctx), cfg.OIDCIssuer)
				if err == nil {
					break
				}
				log.Warn("OIDC discovery failed; retrying", "issuer", cfg.OIDCIssuer, "err", err)
				select {
				case <-ctx.Done():
					return nil, fmt.Errorf("OIDC discovery for %s: %w", cfg.OIDCIssuer, err)
				case <-time.After(2 * time.Second):
				}
			}
			a.oidc = provider.Verifier(vcfg)
		}
		log.Info("accepting OIDC tokens", "issuer", cfg.OIDCIssuer, "client_id", cfg.OIDCClientID)
	}
	if cfg.LocalEnabled {
		log.Info("accepting locally issued tokens", "issuer", LocalIssuer)
	}
	return a, nil
}

// Methods reports the enabled sign-in methods.
func (a *Authenticator) Methods() Methods {
	m := Methods{LocalEnabled: a.cfg.LocalEnabled, OIDCEnabled: a.cfg.OIDCEnabled}
	if a.cfg.OIDCEnabled {
		m.OIDCIssuer, m.OIDCClientID = a.cfg.OIDCIssuer, a.cfg.OIDCClientID
	}
	return m
}

// localClaims mirror Keycloak's access-token claims.
type localClaims struct {
	jwt.RegisteredClaims
	PreferredUsername  string              `json:"preferred_username"`
	Name               string              `json:"name,omitempty"`
	Email              string              `json:"email,omitempty"`
	RealmAccess        map[string][]string `json:"realm_access"`
	Groups             []string            `json:"groups"`
	MustChangePassword bool                `json:"must_change_password"`
	TokenVersion       int64               `json:"ver"`
}

// Issue mints a local token for u.
func (a *Authenticator) Issue(u User) (Token, error) {
	now := a.now()
	exp := now.Add(a.cfg.TokenTTL)
	c := localClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer: LocalIssuer, Subject: u.Subject(), Audience: jwt.ClaimStrings{localAudience},
			IssuedAt: jwt.NewNumericDate(now), NotBefore: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(exp),
		},
		PreferredUsername: u.Username, Name: u.DisplayName, Email: u.Email,
		RealmAccess:        map[string][]string{"roles": toStrings(u.Roles)},
		Groups:             []string{},
		MustChangePassword: u.MustChangePassword,
		TokenVersion:       u.tokenVersion,
	}
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString([]byte(a.cfg.JWTSecret))
	if err != nil {
		return Token{}, fmt.Errorf("sign token: %T", err) // never echo key material
	}
	return Token{AccessToken: s, TokenType: "Bearer", ExpiresInSeconds: int64(a.cfg.TokenTTL.Seconds()), ExpiresAt: exp.UTC()}, nil
}

// Login checks a username and password. Every failure looks the same.
func (a *Authenticator) Login(ctx context.Context, username, password, clientIP string) (Token, error) {
	if !a.cfg.LocalEnabled {
		return Token{}, ErrLocalDisabled
	}
	if !a.allow(strings.ToLower(username) + "|" + clientIP) {
		return Token{}, ErrRateLimited
	}
	u, err := a.users.GetByUsername(ctx, username)
	if errors.Is(err, ErrUserNotFound) {
		_ = bcrypt.CompareHashAndPassword(a.dummyHash, []byte(password))
		return Token{}, ErrInvalidCredentials
	}
	if err != nil {
		return Token{}, err
	}
	if bcrypt.CompareHashAndPassword([]byte(u.passwordHash), []byte(password)) != nil || !u.Enabled {
		return Token{}, ErrInvalidCredentials
	}
	return a.Issue(u)
}

// allow applies a per (username, client) token bucket: 5 quick attempts, then
// one every 20 seconds. In-memory per replica, which bounds online guessing
// without a shared store.
func (a *Authenticator) allow(key string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.attempts) > 10_000 { // crude bound against key flooding
		a.attempts = map[string]*rate.Limiter{}
	}
	l, ok := a.attempts[key]
	if !ok {
		l = rate.NewLimiter(rate.Every(20*time.Second), 5)
		a.attempts[key] = l
	}
	return l.Allow()
}

// Verify authenticates a bearer token. The verifier is chosen by the token's
// (unverified) iss claim — safe because iss only selects which key checks the
// signature, never what the token may do.
func (a *Authenticator) Verify(ctx context.Context, raw string) (Principal, error) {
	var unverified jwt.RegisteredClaims
	if _, _, err := jwt.NewParser().ParseUnverified(raw, &unverified); err != nil {
		return Principal{}, ErrUnauthenticated
	}
	switch {
	case unverified.Issuer == LocalIssuer && a.cfg.LocalEnabled:
		return a.verifyLocal(ctx, raw)
	case a.oidc != nil && unverified.Issuer == a.cfg.OIDCIssuer:
		return a.verifyOIDC(ctx, raw)
	}
	return Principal{}, ErrUnauthenticated
}

func (a *Authenticator) verifyLocal(ctx context.Context, raw string) (Principal, error) {
	var c localClaims
	_, err := jwt.ParseWithClaims(raw, &c, func(*jwt.Token) (any, error) { return []byte(a.cfg.JWTSecret), nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer(LocalIssuer), jwt.WithAudience(localAudience),
		jwt.WithExpirationRequired(), jwt.WithLeeway(30*time.Second), jwt.WithTimeFunc(a.now))
	if err != nil {
		return Principal{}, ErrUnauthenticated
	}
	id, ok := strings.CutPrefix(c.Subject, "local:")
	if !ok {
		return Principal{}, ErrUnauthenticated
	}
	// Revocation: disabling, deleting, re-privileging or a password change
	// bumps the account's token version, ending every token issued before it.
	u, err := a.users.Get(ctx, id)
	if errors.Is(err, ErrUserNotFound) || (err == nil && (!u.Enabled || u.tokenVersion != c.TokenVersion)) {
		return Principal{}, ErrSessionRevoked
	}
	if err != nil {
		return Principal{}, err
	}
	return Principal{
		Subject: c.Subject, Username: u.Username, Name: u.DisplayName, Email: u.Email,
		Roles: u.Roles, Provider: ProviderLocal, MustChangePassword: u.MustChangePassword, // current state, not the claim
		LocalUserID: u.ID,
	}, nil
}

type oidcClaims struct {
	PreferredUsername string                              `json:"preferred_username"`
	Name              string                              `json:"name"`
	Email             string                              `json:"email"`
	RealmAccess       struct{ Roles []string }            `json:"realm_access"`
	ResourceAccess    map[string]struct{ Roles []string } `json:"resource_access"`
	Groups            []string                            `json:"groups"`
}

func (a *Authenticator) verifyOIDC(ctx context.Context, raw string) (Principal, error) {
	tok, err := a.oidc.Verify(ctx, raw)
	if err != nil {
		return Principal{}, ErrUnauthenticated
	}
	var c oidcClaims
	if err := tok.Claims(&c); err != nil {
		return Principal{}, ErrUnauthenticated
	}
	// Realm roles plus the console client's own roles; other clients' roles grant nothing.
	roles := rolesFrom(c.RealmAccess.Roles, c.ResourceAccess[a.cfg.OIDCClientID].Roles)
	username := c.PreferredUsername
	if username == "" {
		username = c.Email
	}
	if username == "" {
		username = tok.Subject
	}
	return Principal{
		Subject: tok.Subject, Username: username, Name: c.Name, Email: c.Email,
		Roles: roles, Groups: c.Groups, Provider: ProviderOIDC,
	}, nil
}
