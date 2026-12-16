package admin

import (
	"errors"
	"net/http"
	"strings"

	"github.com/xiidea/eztl/internal/admin/auth"
)

type methodsResponse struct {
	auth.Methods
	ServerVersion string `json:"serverVersion"`
}

func (s *Server) methods(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, methodsResponse{Methods: s.auth.Methods(), ServerVersion: s.Version})
}

type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var req loginRequest
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if strings.TrimSpace(req.Username) == "" || req.Password == "" {
		s.fail(w, r, invalid("username and password are required"))
		return
	}
	tok, err := s.auth.Login(r.Context(), req.Username, req.Password, clientIP(r))
	switch {
	case errors.Is(err, auth.ErrRateLimited):
		w.Header().Set("Retry-After", "20")
		writeProblem(w, r, http.StatusTooManyRequests, "rate-limited", err.Error())
	case errors.Is(err, auth.ErrInvalidCredentials), errors.Is(err, auth.ErrLocalDisabled):
		_ = s.repo.Audit(r.Context(), nil, strings.ToLower(req.Username), "auth.login_failed", "user", strings.ToLower(req.Username),
			map[string]any{"ip": clientIP(r)})
		writeProblem(w, r, http.StatusUnauthorized, "invalid-credentials", auth.ErrInvalidCredentials.Error())
	case err != nil:
		s.fail(w, r, err)
	default:
		writeJSON(w, http.StatusOK, tok)
	}
}

func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	p := principal(r.Context())
	writeJSON(w, http.StatusOK, struct {
		auth.Principal
		Level string `json:"level"`
	}{p, levelName(p.Level())})
}

func levelName(l auth.Level) string {
	return [...]string{"none", "read", "operate", "manage", "super"}[l]
}

func (s *Server) listUsers(w http.ResponseWriter, r *http.Request) {
	users, err := s.users.List(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if users == nil {
		users = []auth.User{}
	}
	writeJSON(w, http.StatusOK, users)
}

func (s *Server) getUser(w http.ResponseWriter, r *http.Request) {
	u, err := s.users.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, u)
}

type userRequest struct {
	Username    string   `json:"username"`
	Password    string   `json:"password"`
	DisplayName string   `json:"displayName"`
	Email       string   `json:"email"`
	Roles       []string `json:"roles"`
	Enabled     *bool    `json:"enabled"`
}

func parseRoles(names []string) ([]auth.Role, error) {
	var out []auth.Role
	for _, n := range names {
		r, ok := auth.ParseRole(n)
		if !ok {
			return nil, invalid("unknown role " + n + " (SUPER_ADMIN, ADMIN, OPERATOR, READ_ONLY)")
		}
		out = append(out, r)
	}
	return out, nil
}

func (s *Server) createUser(w http.ResponseWriter, r *http.Request) {
	var req userRequest
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	roles, err := parseRoles(req.Roles)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	enabled := req.Enabled == nil || *req.Enabled
	actor := principal(r.Context()).Username
	// Accounts created by an administrator must replace the password they were
	// given: the administrator knows it.
	u, err := s.users.Create(r.Context(), auth.NewUser{Username: req.Username, Password: req.Password,
		DisplayName: req.DisplayName, Email: req.Email, Roles: roles, Enabled: enabled, MustChangePassword: true}, actor)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	_ = s.repo.Audit(r.Context(), nil, actor, "user.create", "user", u.Username, map[string]any{"roles": u.Roles})
	w.Header().Set("Location", "/api/v1/local-users/"+u.ID)
	writeJSON(w, http.StatusCreated, u)
}

func (s *Server) updateUser(w http.ResponseWriter, r *http.Request) {
	var req userRequest
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if req.Password != "" || req.Username != "" {
		s.fail(w, r, invalid("username cannot be changed; use the password endpoint for passwords"))
		return
	}
	roles, err := parseRoles(req.Roles)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	enabled := req.Enabled == nil || *req.Enabled
	u, err := s.users.Update(r.Context(), r.PathValue("id"), auth.UserUpdate{
		DisplayName: req.DisplayName, Email: req.Email, Roles: roles, Enabled: enabled})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	_ = s.repo.Audit(r.Context(), nil, principal(r.Context()).Username, "user.update", "user", u.Username,
		map[string]any{"roles": u.Roles, "enabled": u.Enabled})
	writeJSON(w, http.StatusOK, u)
}

func (s *Server) deleteUser(w http.ResponseWriter, r *http.Request) {
	u, err := s.users.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.users.Delete(r.Context(), u.ID); err != nil {
		s.fail(w, r, err)
		return
	}
	_ = s.repo.Audit(r.Context(), nil, principal(r.Context()).Username, "user.delete", "user", u.Username, nil)
	w.WriteHeader(http.StatusNoContent)
}

type passwordRequest struct {
	CurrentPassword string `json:"currentPassword"`
	NewPassword     string `json:"newPassword"`
}

// changePassword: an account changes its own password (current one required,
// returns a fresh token because the change revokes every existing one), or a
// SUPER_ADMIN resets someone else's (no current password; forces a change).
func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) {
	p := principal(r.Context())
	id := r.PathValue("id")
	self := p.LocalUserID != "" && p.LocalUserID == id
	if !self && !p.Can(auth.LevelSuper) {
		writeProblem(w, r, http.StatusForbidden, "forbidden", "Only a SUPER_ADMIN may reset another account's password.")
		return
	}
	var req passwordRequest
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if self {
		if err := s.users.CheckPassword(r.Context(), id, req.CurrentPassword); err != nil {
			if errors.Is(err, auth.ErrInvalidCredentials) {
				s.fail(w, r, invalid("the current password is incorrect"))
				return
			}
			s.fail(w, r, err)
			return
		}
		if req.CurrentPassword == req.NewPassword {
			s.fail(w, r, invalid("the new password must differ from the current one"))
			return
		}
	}
	u, err := s.users.SetPassword(r.Context(), id, req.NewPassword, !self)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	action := "user.password_reset"
	if self {
		action = "user.password_change"
	}
	_ = s.repo.Audit(r.Context(), nil, p.Username, action, "user", u.Username, nil)
	if !self {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	tok, err := s.auth.Issue(u)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, tok)
}
