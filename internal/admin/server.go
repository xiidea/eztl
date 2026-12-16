// Package admin is the management REST API (`eztl admin`): connections,
// pipelines, runs, system status, local users and audit, behind local and/or
// OIDC authentication. It shares only the state database with workers.
package admin

import (
	"context"
	_ "embed"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/xiidea/eztl/internal/adapters/store/sqlstore"
	"github.com/xiidea/eztl/internal/admin/auth"
	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/definitions"
	"github.com/xiidea/eztl/internal/platform/secrets"
	"github.com/xiidea/eztl/internal/service"
)

//go:embed openapi.yaml
var openAPISpec []byte

// Deps are the server's collaborators.
type Deps struct {
	Config  *config.Config
	Store   *sqlstore.Store
	Repo    *definitions.Repo
	Service *service.Service
	Users   *auth.Users
	Auth    *auth.Authenticator
	Keys    *secrets.Keyring // nil when no encryption key is configured
	Log     *slog.Logger
	Version string
}

// Server is the admin API.
type Server struct {
	Deps
	cfg       *config.Config
	store     *sqlstore.Store
	repo      *definitions.Repo
	svc       *service.Service
	users     *auth.Users
	auth      *auth.Authenticator
	log       *slog.Logger
	startedAt time.Time
	handler   http.Handler
}

// New builds the server and its routes.
func New(d Deps) *Server {
	s := &Server{Deps: d, cfg: d.Config, store: d.Store, repo: d.Repo, svc: d.Service, users: d.Users,
		auth: d.Auth, log: logAttrs(d.Log), startedAt: time.Now()}
	s.handler = s.routes()
	return s
}

// Handler exposes the HTTP handler (tests mount it on httptest).
func (s *Server) Handler() http.Handler { return s.handler }

const (
	smallBody  = 1 << 20  // 1 MiB
	importBody = 10 << 20 // 10 MiB
)

func (s *Server) routes() http.Handler {
	api := http.NewServeMux()
	R, O, M, S := auth.LevelRead, auth.LevelOperate, auth.LevelManage, auth.LevelSuper

	// Identity
	api.HandleFunc("GET /api/v1/auth/me", s.require(auth.LevelNone, s.me))
	api.HandleFunc("GET /api/v1/local-users", s.require(S, s.listUsers))
	api.HandleFunc("POST /api/v1/local-users", s.require(S, limitBody(smallBody, s.createUser)))
	api.HandleFunc("GET /api/v1/local-users/{id}", s.require(S, s.getUser))
	api.HandleFunc("PUT /api/v1/local-users/{id}", s.require(S, limitBody(smallBody, s.updateUser)))
	api.HandleFunc("DELETE /api/v1/local-users/{id}", s.require(S, s.deleteUser))
	// Own password: any authenticated local account; others' only SUPER_ADMIN (checked inside).
	api.HandleFunc("PUT /api/v1/local-users/{id}/password", limitBody(smallBody, s.changePassword))

	// Connections
	api.HandleFunc("GET /api/v1/connections", s.require(R, s.listConnections))
	api.HandleFunc("POST /api/v1/connections", s.require(M, limitBody(smallBody, s.createConnection)))
	api.HandleFunc("POST /api/v1/connections/test", s.require(M, limitBody(smallBody, s.testConnectionDraft)))
	api.HandleFunc("GET /api/v1/connections/{name}", s.require(R, s.getConnection))
	api.HandleFunc("PUT /api/v1/connections/{name}", s.require(M, limitBody(smallBody, s.updateConnection)))
	api.HandleFunc("DELETE /api/v1/connections/{name}", s.require(M, s.deleteConnection))
	api.HandleFunc("POST /api/v1/connections/{name}/test", s.require(M, s.testConnection))

	// Named secrets (values are write-only)
	api.HandleFunc("GET /api/v1/secrets", s.require(R, s.listSecrets))
	api.HandleFunc("POST /api/v1/secrets", s.require(M, limitBody(smallBody, s.createSecret)))
	api.HandleFunc("GET /api/v1/secrets/{name}", s.require(R, s.getSecret))
	api.HandleFunc("PUT /api/v1/secrets/{name}", s.require(M, limitBody(smallBody, s.updateSecret)))
	api.HandleFunc("DELETE /api/v1/secrets/{name}", s.require(M, s.deleteSecret))

	// Pipelines
	api.HandleFunc("GET /api/v1/pipelines", s.require(R, s.listPipelines))
	api.HandleFunc("POST /api/v1/pipelines", s.require(M, limitBody(smallBody, s.createPipeline)))
	api.HandleFunc("POST /api/v1/pipelines/validate", s.require(R, limitBody(smallBody, s.validatePipeline)))
	api.HandleFunc("POST /api/v1/pipelines/preview", s.require(M, limitBody(smallBody, s.previewPipeline)))
	api.HandleFunc("GET /api/v1/pipelines/{id}", s.require(R, s.getPipeline))
	api.HandleFunc("PUT /api/v1/pipelines/{id}", s.require(M, limitBody(smallBody, s.updatePipeline)))
	api.HandleFunc("DELETE /api/v1/pipelines/{id}", s.require(M, s.deletePipeline))
	api.HandleFunc("POST /api/v1/pipelines/{id}/enable", s.require(O, s.enablePipeline(true)))
	api.HandleFunc("POST /api/v1/pipelines/{id}/disable", s.require(O, s.enablePipeline(false)))
	api.HandleFunc("POST /api/v1/pipelines/{id}/runs", s.require(O, s.triggerRun))
	api.HandleFunc("GET /api/v1/pipelines/{id}/checkpoint", s.require(R, s.getCheckpoint))
	api.HandleFunc("DELETE /api/v1/pipelines/{id}/checkpoint", s.require(M, s.resetCheckpoint))
	api.HandleFunc("GET /api/v1/run-requests/{id}", s.require(R, s.getRunRequest))

	// Runs, status, audit
	api.HandleFunc("GET /api/v1/runs", s.require(R, s.listRuns))
	api.HandleFunc("GET /api/v1/runs/{runKey}", s.require(R, s.getRun))
	api.HandleFunc("GET /api/v1/dashboard", s.require(R, s.dashboard))
	api.HandleFunc("GET /api/v1/instances", s.require(R, s.instances))
	api.HandleFunc("GET /api/v1/system/info", s.require(R, s.systemInfo))
	api.HandleFunc("GET /api/v1/audit", s.require(M, s.listAudit))
	api.HandleFunc("GET /api/v1/export", s.require(M, s.export))
	api.HandleFunc("POST /api/v1/import", s.require(M, limitBody(importBody, s.importDefinitions)))

	root := http.NewServeMux()
	// Unauthenticated: what a sign-in page needs before it has a token.
	root.HandleFunc("GET /api/v1/auth/methods", s.methods)
	root.HandleFunc("POST /api/v1/auth/login", limitBody(smallBody, s.login))
	root.HandleFunc("GET /api/v1/openapi.yaml", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write(openAPISpec)
	})
	root.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	root.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := s.store.Ping(ctx); err != nil {
			http.Error(w, "state store unreachable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	root.Handle("/api/", s.authenticated(api))
	return s.base(s.cors(root))
}

// Run serves until ctx is cancelled, then shuts down gracefully.
func (s *Server) Run(ctx context.Context) error {
	srv := &http.Server{
		Addr: s.cfg.Admin.HTTPAddr, Handler: s.handler,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second,
		// Preview and connection tests can take a while; everything else is fast.
		WriteTimeout: 90 * time.Second, IdleTimeout: 120 * time.Second,
	}
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return err
	}
	s.log.Info("admin API listening", "addr", ln.Addr().String())
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(sctx)
	}
}
