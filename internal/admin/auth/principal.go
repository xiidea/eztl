// Package auth authenticates admin API callers: local accounts (bcrypt +
// HS256 tokens minted here) and/or an OIDC provider (e.g. Keycloak). Both kinds
// of token carry the same Keycloak-shaped claims, so everything downstream
// reads one Principal regardless of who signed the caller in.
package auth

import (
	"slices"
	"strings"
)

// Role is a global role. There are no per-object grants.
type Role string

const (
	RoleSuperAdmin Role = "SUPER_ADMIN" // everything, including local users
	RoleAdmin      Role = "ADMIN"       // manage connections and pipelines
	RoleOperator   Role = "OPERATOR"    // enable/disable, trigger runs
	RoleReadOnly   Role = "READ_ONLY"   // view; also a ceiling over any other role
)

// AllRoles in descending privilege.
var AllRoles = []Role{RoleSuperAdmin, RoleAdmin, RoleOperator, RoleReadOnly}

// ParseRole accepts a known role name (case-insensitive).
func ParseRole(s string) (Role, bool) {
	r := Role(strings.ToUpper(strings.TrimSpace(s)))
	return r, slices.Contains(AllRoles, r)
}

// Level is what a request needs.
type Level int

const (
	LevelNone Level = iota
	LevelRead
	LevelOperate
	LevelManage
	LevelSuper
)

// Provider names who authenticated the caller.
const (
	ProviderLocal = "local"
	ProviderOIDC  = "oidc"
)

// Principal is an authenticated caller.
type Principal struct {
	Subject            string   `json:"subject"` // "local:<id>" or the OIDC sub
	Username           string   `json:"username"`
	Name               string   `json:"name,omitempty"`
	Email              string   `json:"email,omitempty"`
	Roles              []Role   `json:"roles"`
	Groups             []string `json:"groups,omitempty"`
	Provider           string   `json:"provider"`
	MustChangePassword bool     `json:"mustChangePassword"`
	LocalUserID        string   `json:"localUserId,omitempty"`
}

// Level is the highest level the roles grant. READ_ONLY caps everything at
// read: a token carrying it can never change anything, whatever else it holds.
func (p Principal) Level() Level {
	lvl := LevelNone
	for _, r := range p.Roles {
		switch r {
		case RoleSuperAdmin:
			lvl = max(lvl, LevelSuper)
		case RoleAdmin:
			lvl = max(lvl, LevelManage)
		case RoleOperator:
			lvl = max(lvl, LevelOperate)
		case RoleReadOnly:
			lvl = max(lvl, LevelRead)
		}
	}
	if slices.Contains(p.Roles, RoleReadOnly) {
		lvl = min(lvl, LevelRead)
	}
	return lvl
}

// Can reports whether the principal reaches level l.
func (p Principal) Can(l Level) bool { return p.Level() >= l }

// rolesFrom keeps only known roles, de-duplicated and ordered.
func rolesFrom(names ...[]string) []Role {
	var out []Role
	for _, list := range names {
		for _, n := range list {
			if r, ok := ParseRole(n); ok && !slices.Contains(out, r) {
				out = append(out, r)
			}
		}
	}
	slices.SortFunc(out, func(a, b Role) int { return slices.Index(AllRoles, a) - slices.Index(AllRoles, b) })
	return out
}
