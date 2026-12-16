package auth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"

	"github.com/xiidea/eztl/internal/adapters/sqldb"
	"github.com/xiidea/eztl/internal/adapters/store/sqlstore"
)

// Local-user errors.
var (
	ErrUserNotFound   = errors.New("user not found")
	ErrUsernameTaken  = errors.New("username already exists")
	ErrLastSuperAdmin = errors.New("the last enabled SUPER_ADMIN cannot be removed, disabled or demoted; create another administrator first")
	ErrWeakPassword   = errors.New("password must be at least 12 characters and must not contain the username")
	ErrBadUsername    = errors.New("username must be 1-128 characters without spaces, ':' or '/'")
)

// User is a local account.
type User struct {
	ID                 string    `json:"id"`
	Username           string    `json:"username"`
	DisplayName        string    `json:"displayName"`
	Email              string    `json:"email"`
	Roles              []Role    `json:"roles"`
	Enabled            bool      `json:"enabled"`
	MustChangePassword bool      `json:"mustChangePassword"`
	CreatedAt          time.Time `json:"createdAt"`
	CreatedBy          string    `json:"createdBy"`
	UpdatedAt          time.Time `json:"updatedAt"`
	passwordHash       string
	tokenVersion       int64
}

// Subject is the namespaced token subject, so a local id can never collide
// with an OIDC subject and inherit somebody else's identity.
func (u User) Subject() string { return "local:" + u.ID }

// bcryptCost balances brute-force resistance against login latency.
const bcryptCost = 12

func hashPassword(pw string, cost int) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(pw), cost)
	return string(b), err
}

// CheckPasswordPolicy enforces a minimal password policy.
func CheckPasswordPolicy(username, pw string) error {
	if utf8.RuneCountInString(pw) < 12 || len(pw) > 72 ||
		(username != "" && strings.Contains(strings.ToLower(pw), strings.ToLower(username))) {
		return ErrWeakPassword
	}
	return nil
}

// Users is the local account store (state database).
type Users struct {
	db     *sql.DB
	d      sqldb.Dialect
	prefix string
	// Cost is the bcrypt cost (default 12). Tests lower it; never lower it in production.
	Cost int
}

// NewUsers shares the state store's handle.
func NewUsers(st *sqlstore.Store) *Users {
	return &Users{db: st.DB(), d: st.Dialect(), prefix: st.Prefix(), Cost: bcryptCost}
}

const userCols = `id, username, password_hash, display_name, email, roles, enabled, must_change_password, token_version, created_at, created_by, updated_at`

func (s *Users) t() string { return s.prefix + "users" }

func scanUser(scan func(...any) error) (User, error) {
	var u User
	var roles string
	var created, updated int64
	err := scan(&u.ID, &u.Username, &u.passwordHash, &u.DisplayName, &u.Email, &roles, &u.Enabled,
		&u.MustChangePassword, &u.tokenVersion, &created, &u.CreatedBy, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrUserNotFound
	}
	if err != nil {
		return u, sqldb.Classify(err)
	}
	var names []string
	_ = json.Unmarshal([]byte(roles), &names)
	u.Roles = rolesFrom(names)
	u.CreatedAt, u.UpdatedAt = time.UnixMilli(created).UTC(), time.UnixMilli(updated).UTC()
	return u, nil
}

// Count returns the number of local accounts.
func (s *Users) Count(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+s.t()).Scan(&n)
	return n, sqldb.Classify(err)
}

// List returns all accounts ordered by username.
func (s *Users) List(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+userCols+` FROM `+s.t()+` ORDER BY username`)
	if err != nil {
		return nil, sqldb.Classify(err)
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, sqldb.Classify(rows.Err())
}

// Get returns an account by id.
func (s *Users) Get(ctx context.Context, id string) (User, error) {
	return scanUser(s.db.QueryRowContext(ctx, s.d.Rebind(`SELECT `+userCols+` FROM `+s.t()+` WHERE id = ?`), id).Scan)
}

// GetByUsername returns an account by (case-insensitive) username.
func (s *Users) GetByUsername(ctx context.Context, username string) (User, error) {
	return scanUser(s.db.QueryRowContext(ctx, s.d.Rebind(`SELECT `+userCols+` FROM `+s.t()+` WHERE username = ?`),
		strings.ToLower(strings.TrimSpace(username))).Scan)
}

// NewUser is the input for Create.
type NewUser struct {
	Username, Password, DisplayName, Email string
	Roles                                  []Role
	Enabled, MustChangePassword            bool
}

// Create adds an account.
func (s *Users) Create(ctx context.Context, in NewUser, actor string) (User, error) {
	username := strings.ToLower(strings.TrimSpace(in.Username))
	if username == "" || len(username) > 128 || strings.ContainsAny(username, " :/") {
		return User{}, ErrBadUsername
	}
	if err := CheckPasswordPolicy(username, in.Password); err != nil {
		return User{}, err
	}
	hash, err := hashPassword(in.Password, s.Cost)
	if err != nil {
		return User{}, err
	}
	roles, _ := json.Marshal(in.Roles)
	id := sqlstore.NewID()
	now := s.d.NowMillisExpr()
	_, err = s.db.ExecContext(ctx, s.d.Rebind(`INSERT INTO `+s.t()+` (`+userCols+`)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, `+now+`, ?, `+now+`)`),
		id, username, hash, in.DisplayName, in.Email, string(roles), in.Enabled, in.MustChangePassword, actor)
	if err != nil {
		if msg := strings.ToLower(err.Error()); strings.Contains(msg, "unique") || strings.Contains(msg, "duplicate") {
			return User{}, ErrUsernameTaken
		}
		return User{}, sqldb.Classify(err)
	}
	return s.Get(ctx, id)
}

// UserUpdate changes profile, roles and status.
type UserUpdate struct {
	DisplayName, Email string
	Roles              []Role
	Enabled            bool
}

// Update modifies an account. Any change to roles or status invalidates the
// account's live tokens (token version bump).
func (s *Users) Update(ctx context.Context, id string, in UserUpdate) (User, error) {
	return s.mutate(ctx, id, func(tx *sql.Tx, u User) error {
		roles, _ := json.Marshal(in.Roles)
		bump := !sameRoles(u.Roles, in.Roles) || u.Enabled != in.Enabled
		if isSuper(u) && (!in.Enabled || !containsRole(in.Roles, RoleSuperAdmin)) {
			if err := s.guardLastSuper(ctx, tx, u.ID); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, s.d.Rebind(`UPDATE `+s.t()+` SET display_name = ?, email = ?, roles = ?, enabled = ?,
  token_version = token_version + ?, updated_at = `+s.d.NowMillisExpr()+` WHERE id = ?`),
			in.DisplayName, in.Email, string(roles), in.Enabled, boolInt(bump), id)
		return err
	})
}

// SetPassword replaces the password and invalidates every live token of the
// account. mustChange forces another change at next sign-in (admin resets).
func (s *Users) SetPassword(ctx context.Context, id, password string, mustChange bool) (User, error) {
	return s.mutate(ctx, id, func(tx *sql.Tx, u User) error {
		if err := CheckPasswordPolicy(u.Username, password); err != nil {
			return err
		}
		hash, err := hashPassword(password, s.Cost)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, s.d.Rebind(`UPDATE `+s.t()+` SET password_hash = ?, must_change_password = ?,
  token_version = token_version + 1, updated_at = `+s.d.NowMillisExpr()+` WHERE id = ?`), hash, mustChange, id)
		return err
	})
}

// Delete removes an account (never the last enabled SUPER_ADMIN).
func (s *Users) Delete(ctx context.Context, id string) error {
	_, err := s.mutate(ctx, id, func(tx *sql.Tx, u User) error {
		if isSuper(u) {
			if err := s.guardLastSuper(ctx, tx, u.ID); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, s.d.Rebind(`DELETE FROM `+s.t()+` WHERE id = ?`), id)
		return err
	})
	if errors.Is(err, errDeleted) {
		return nil
	}
	return err
}

var errDeleted = errors.New("deleted")

func (s *Users) mutate(ctx context.Context, id string, fn func(*sql.Tx, User) error) (User, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return User{}, sqldb.Classify(err)
	}
	defer tx.Rollback() //nolint:errcheck
	u, err := scanUser(tx.QueryRowContext(ctx, s.d.Rebind(`SELECT `+userCols+` FROM `+s.t()+` WHERE id = ?`), id).Scan)
	if err != nil {
		return User{}, err
	}
	if err := fn(tx, u); err != nil {
		return User{}, err
	}
	if err := tx.Commit(); err != nil {
		return User{}, sqldb.Classify(err)
	}
	u2, err := s.Get(ctx, id)
	if errors.Is(err, ErrUserNotFound) {
		return User{}, errDeleted
	}
	return u2, err
}

// guardLastSuper refuses when no other enabled SUPER_ADMIN would remain.
func (s *Users) guardLastSuper(ctx context.Context, tx *sql.Tx, except string) error {
	rows, err := tx.QueryContext(ctx, s.d.Rebind(`SELECT roles FROM `+s.t()+` WHERE enabled = ? AND id <> ?`), true, except)
	if err != nil {
		return sqldb.Classify(err)
	}
	defer rows.Close()
	for rows.Next() {
		var roles string
		if err := rows.Scan(&roles); err != nil {
			return err
		}
		var names []string
		_ = json.Unmarshal([]byte(roles), &names)
		if containsRole(rolesFrom(names), RoleSuperAdmin) {
			return nil
		}
	}
	return ErrLastSuperAdmin
}

// Bootstrap creates the first SUPER_ADMIN when no local account exists at all
// (never re-creating one an administrator deliberately deleted). The account
// must change its password at first sign-in: the configured one has been
// readable by anything that can read configuration.
func (s *Users) Bootstrap(ctx context.Context, username, password string) (bool, error) {
	if username == "" || password == "" {
		return false, nil
	}
	n, err := s.Count(ctx)
	if err != nil || n > 0 {
		return false, err
	}
	_, err = s.Create(ctx, NewUser{Username: username, Password: password, DisplayName: "Bootstrap administrator",
		Roles: []Role{RoleSuperAdmin}, Enabled: true, MustChangePassword: true}, "system")
	if errors.Is(err, ErrUsernameTaken) {
		return false, nil // another replica won the race
	}
	return err == nil, err
}

func isSuper(u User) bool { return u.Enabled && containsRole(u.Roles, RoleSuperAdmin) }

func containsRole(rs []Role, r Role) bool {
	for _, x := range rs {
		if x == r {
			return true
		}
	}
	return false
}

func sameRoles(a, b []Role) bool {
	a, b = rolesFrom(toStrings(a)), rolesFrom(toStrings(b))
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func toStrings(rs []Role) []string {
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = string(r)
	}
	return out
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// CheckPassword verifies an account's current password.
func (s *Users) CheckPassword(ctx context.Context, id, password string) error {
	u, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if bcrypt.CompareHashAndPassword([]byte(u.passwordHash), []byte(password)) != nil {
		return ErrInvalidCredentials
	}
	return nil
}
