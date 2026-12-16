package admin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/xiidea/eztl/internal/adapters/store/sqlstore"
	"github.com/xiidea/eztl/internal/admin/auth"
	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/definitions"
)

const problemBase = "https://github.com/xiidea/eztl/blob/main/docs/admin/api.md#"

// problem is an RFC 9457 problem detail.
type problem struct {
	Type     string           `json:"type"`
	Title    string           `json:"title"`
	Status   int              `json:"status"`
	Detail   string           `json:"detail,omitempty"`
	Instance string           `json:"instance,omitempty"`
	Errors   []config.Problem `json:"errors,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeProblem(w http.ResponseWriter, r *http.Request, status int, kind, detail string, errs ...config.Problem) {
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Bearer realm="eztl"`)
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(problem{
		Type: problemBase + kind, Title: http.StatusText(status), Status: status,
		Detail: detail, Instance: r.URL.Path, Errors: errs,
	})
}

// validationError carries field-level problems (422).
type validationError struct {
	msg  string
	errs []config.Problem
}

func (v *validationError) Error() string { return v.msg }

func invalid(msg string, errs ...config.Problem) error { return &validationError{msg: msg, errs: errs} }

// fail maps an error to a response. Unknown errors become a generic 500 and
// are logged with the request id; their text never reaches the client.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	var ve *validationError
	switch {
	case errors.As(err, &ve):
		writeProblem(w, r, http.StatusUnprocessableEntity, "validation", ve.msg, ve.errs...)
	case errors.Is(err, definitions.ErrNotFound), errors.Is(err, auth.ErrUserNotFound):
		writeProblem(w, r, http.StatusNotFound, "not-found", "The resource does not exist.")
	case errors.Is(err, definitions.ErrConflict):
		writeProblem(w, r, http.StatusConflict, "version-conflict", err.Error())
	case errors.Is(err, definitions.ErrExists), errors.Is(err, auth.ErrUsernameTaken):
		writeProblem(w, r, http.StatusConflict, "exists", err.Error())
	case errors.Is(err, definitions.ErrInUse), errors.Is(err, sqlstore.ErrBusy), errors.Is(err, auth.ErrLastSuperAdmin):
		writeProblem(w, r, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, auth.ErrWeakPassword), errors.Is(err, auth.ErrBadUsername):
		writeProblem(w, r, http.StatusUnprocessableEntity, "validation", err.Error())
	case errors.Is(err, definitions.ErrNoKey):
		writeProblem(w, r, http.StatusServiceUnavailable, "encryption-key-missing",
			"Secrets cannot be stored or read: no encryption key is configured on the server (ETL_CRYPTO_KEY).")
	case errors.Is(err, context.DeadlineExceeded):
		writeProblem(w, r, http.StatusGatewayTimeout, "timeout", "The operation timed out.")
	default:
		s.log.Error("request failed", "request_id", requestID(r.Context()), "path", r.URL.Path, "err", err)
		writeProblem(w, r, http.StatusInternalServerError, "internal", "Internal error. Reference: "+requestID(r.Context()))
	}
}

// decode reads a JSON body strictly (unknown fields are errors).
func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return invalid("A JSON request body is required.")
		}
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return invalid("Request body too large.")
		}
		return invalid("Malformed JSON: " + err.Error())
	}
	return nil
}

func etag(version int64) string { return `"v` + strconv.FormatInt(version, 10) + `"` }

// ifMatch returns the version in an If-Match header (0 when absent = no check).
func ifMatch(r *http.Request) (int64, error) {
	h := strings.TrimSpace(r.Header.Get("If-Match"))
	if h == "" || h == "*" {
		return 0, nil
	}
	h = strings.TrimPrefix(h, "W/")
	h = strings.Trim(h, `"`)
	v, err := strconv.ParseInt(strings.TrimPrefix(h, "v"), 10, 64)
	if err != nil || v <= 0 {
		return 0, invalid("If-Match must be an ETag returned by this API, e.g. \"v3\".")
	}
	return v, nil
}

func queryInt(r *http.Request, key string, def int) int {
	if v, err := strconv.Atoi(r.URL.Query().Get(key)); err == nil {
		return v
	}
	return def
}

func queryTime(r *http.Request, key string) (time.Time, error) {
	v := r.URL.Query().Get(key)
	if v == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return t, invalid(fmt.Sprintf("%s must be an RFC 3339 time", key))
	}
	return t, nil
}

// ---- middleware ------------------------------------------------------------

type ctxKey int

const (
	keyRequestID ctxKey = iota
	keyPrincipal
)

func requestID(ctx context.Context) string { s, _ := ctx.Value(keyRequestID).(string); return s }

func principal(ctx context.Context) auth.Principal {
	p, _ := ctx.Value(keyPrincipal).(auth.Principal)
	return p
}

func newRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) { s.status = code; s.ResponseWriter.WriteHeader(code) }

// base adds request ids, security headers, logging and panic recovery.
func (s *Server) base(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := newRequestID()
		ctx := context.WithValue(r.Context(), keyRequestID, id)
		r = r.WithContext(ctx)
		w.Header().Set("X-Request-Id", id)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		defer func() {
			if v := recover(); v != nil {
				s.log.Error("panic in handler", "request_id", id, "panic", v)
				writeProblem(rec, r, http.StatusInternalServerError, "internal", "Internal error. Reference: "+id)
			}
			p := principal(r.Context())
			s.log.Info("request", "request_id", id, "method", r.Method, "path", r.URL.Path, "status", rec.status,
				"duration_ms", time.Since(start).Milliseconds(), "user", p.Username)
		}()
		next.ServeHTTP(rec, r)
	})
}

// cors allows the console's origin(s). Credentials are bearer tokens, never
// cookies, so there is no CSRF surface and no Allow-Credentials.
func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && slices.Contains(s.cfg.Admin.CORSOrigins, origin) {
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", origin)
			h.Add("Vary", "Origin")
			h.Set("Access-Control-Expose-Headers", "ETag, Location, X-Request-Id")
			if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
				h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE")
				h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, If-Match")
				h.Set("Access-Control-Max-Age", "600")
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// authenticated verifies the bearer token and confines accounts that must
// change their password to doing exactly that (enforced here, not in the
// console: the token works just as well with curl).
func (s *Server) authenticated(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || raw == "" {
			writeProblem(w, r, http.StatusUnauthorized, "unauthenticated", "A bearer token is required.")
			return
		}
		p, err := s.auth.Verify(r.Context(), strings.TrimSpace(raw))
		switch {
		case errors.Is(err, auth.ErrSessionRevoked):
			writeProblem(w, r, http.StatusUnauthorized, "session-revoked", err.Error())
			return
		case err != nil:
			writeProblem(w, r, http.StatusUnauthorized, "unauthenticated", "The access token is missing, invalid or expired.")
			return
		}
		if p.MustChangePassword && !isOwnPasswordChange(r, p) && !(r.Method == http.MethodGet && r.URL.Path == "/api/v1/auth/me") {
			writeProblem(w, r, http.StatusForbidden, "password-change-required",
				"This account must change its password before it can do anything else.")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), keyPrincipal, p)))
	})
}

func isOwnPasswordChange(r *http.Request, p auth.Principal) bool {
	return r.Method == http.MethodPut && p.LocalUserID != "" &&
		r.URL.Path == "/api/v1/local-users/"+p.LocalUserID+"/password"
}

// require wraps a handler with a minimum role level.
func (s *Server) require(level auth.Level, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p := principal(r.Context())
		if !p.Can(level) {
			msg := "Your roles do not allow this action."
			if p.Level() == auth.LevelNone {
				msg = "Your account has no Easy ETL role. Ask an administrator to grant one."
			}
			writeProblem(w, r, http.StatusForbidden, "forbidden", msg)
			return
		}
		h(w, r)
	}
}

// clientIP is the direct peer address (proxies' X-Forwarded-For is not
// trusted: it is client-controlled unless a known proxy strips it).
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func limitBody(n int64, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, n)
		h(w, r)
	}
}

func logAttrs(l *slog.Logger) *slog.Logger { return l.With("component", "admin") }
