package admin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/xiidea/eztl/internal/adapters/sqldb"
	"github.com/xiidea/eztl/internal/app"
	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/definitions"
	"github.com/xiidea/eztl/internal/service"
)

type connectionDTO struct {
	Name        string          `json:"name"`
	Type        string          `json:"type"`
	Description string          `json:"description"`
	Config      map[string]any  `json:"config"`  // non-secret settings, config-file field names
	Secrets     map[string]bool `json:"secrets"` // secret field -> a value is stored
	Version     int64           `json:"version"`
	CreatedAt   time.Time       `json:"createdAt"`
	CreatedBy   string          `json:"createdBy"`
	UpdatedAt   time.Time       `json:"updatedAt"`
	UpdatedBy   string          `json:"updatedBy"`
	UsedBy      []string        `json:"usedBy"`
	Managed     string          `json:"managed"`  // "database" | "file" (read-only, from the worker config)
	ReadOnly    bool            `json:"readOnly"` // source-only (always true for http)
}

func connDTO(rec definitions.ConnectionRecord, usedBy []string) connectionDTO {
	cc := rec.Config
	for _, p := range config.SecretPaths {
		cc.SetSecret(p, "")
	}
	cc.Description = ""
	doc, _ := definitions.ToDoc(cc)
	secrets := map[string]bool{}
	for _, p := range rec.SecretsSet {
		secrets[p] = true
	}
	if usedBy == nil {
		usedBy = []string{}
	}
	return connectionDTO{Name: rec.Name, Type: rec.Config.Kind(), Description: rec.Description, Config: doc, Secrets: secrets,
		Version: rec.Version, CreatedAt: rec.CreatedAt, CreatedBy: rec.CreatedBy, UpdatedAt: rec.UpdatedAt,
		UpdatedBy: rec.UpdatedBy, UsedBy: usedBy, Managed: "database", ReadOnly: rec.Config.IsReadOnly()}
}

// connectionUsage maps connection name -> pipeline ids referencing it.
func (s *Server) connectionUsage(ctx context.Context) (map[string][]string, error) {
	pipes, err := s.repo.ListPipelines(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, p := range pipes {
		for _, opts := range []map[string]any{p.Spec.Source.Options, p.Spec.Destination.Options} {
			if name, ok := opts["connection"].(string); ok {
				out[name] = append(out[name], p.ID)
			}
		}
	}
	return out, nil
}

func (s *Server) listConnections(w http.ResponseWriter, r *http.Request) {
	recs, err := s.repo.ListConnections(r.Context(), false)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	usage, err := s.connectionUsage(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := []connectionDTO{}
	for _, rec := range recs {
		out = append(out, connDTO(rec, usage[rec.Name]))
	}
	// Worker-file connections are listed read-only so pipelines can be pointed
	// at them (e.g. a warehouse defined next to the state store).
	names := make([]string, 0, len(s.cfg.Connections))
	for n := range s.cfg.Connections {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		cc := s.cfg.Connections[n]
		if n == s.cfg.Store.Connection {
			continue // the state store is not a pipeline connection
		}
		d := connDTO(definitions.ConnectionRecord{Name: n, Config: cc, Description: cc.Description}, usage[n])
		d.Managed = "file"
		out = append(out, d)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getConnection(w http.ResponseWriter, r *http.Request) {
	rec, err := s.repo.GetConnection(r.Context(), r.PathValue("name"), false)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	usage, err := s.connectionUsage(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("ETag", etag(rec.Version))
	writeJSON(w, http.StatusOK, connDTO(rec, usage[rec.Name]))
}

type connectionRequest struct {
	Name         string         `json:"name"`
	Description  string         `json:"description"`
	Config       map[string]any `json:"config"`
	ClearSecrets []string       `json:"clearSecrets"`
}

// parseConnection decodes and validates a connection; stored lists secret
// fields that already have a value (they count as present for validation).
func parseConnection(name string, req connectionRequest, stored []string) (config.ConnectionConfig, error) {
	var cc config.ConnectionConfig
	if req.Config == nil {
		return cc, invalid("config is required")
	}
	if err := definitions.FromDoc(req.Config, &cc); err != nil {
		return cc, invalid(err.Error())
	}
	cc.Description = req.Description
	cc.Normalize()
	for _, p := range req.ClearSecrets {
		if !contains(config.SecretPaths, p) {
			return cc, invalid(fmt.Sprintf("clearSecrets: unknown secret field %q", p))
		}
	}
	check := cc
	for _, p := range stored {
		if check.Secret(p) == "" && !contains(req.ClearSecrets, p) {
			check.SetSecret(p, "(stored)")
		}
	}
	if err := service.ValidateConnection(name, check); err != nil {
		return cc, invalid("invalid connection", config.Problem{Field: "config", Message: err.Error()})
	}
	return cc, nil
}

func (s *Server) createConnection(w http.ResponseWriter, r *http.Request) {
	var req connectionRequest
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if _, fileOwned := s.cfg.Connections[req.Name]; fileOwned {
		s.fail(w, r, invalid(fmt.Sprintf("%q is defined in the worker config file", req.Name)))
		return
	}
	cc, err := parseConnection(req.Name, req, nil)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	rec, err := s.repo.CreateConnection(r.Context(), req.Name, req.Description, cc, principal(r.Context()).Username)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("ETag", etag(rec.Version))
	w.Header().Set("Location", "/api/v1/connections/"+rec.Name)
	writeJSON(w, http.StatusCreated, connDTO(rec, nil))
}

func (s *Server) updateConnection(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var req connectionRequest
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if req.Name != "" && req.Name != name {
		s.fail(w, r, invalid("connections cannot be renamed"))
		return
	}
	version, err := ifMatch(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	cur, err := s.repo.GetConnection(r.Context(), name, false)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	cc, err := parseConnection(name, req, cur.SecretsSet)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	broken, err := s.svc.DependentProblems(r.Context(), name, cc)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if len(broken) > 0 {
		var probs []config.Problem
		for id, msg := range broken {
			probs = append(probs, config.Problem{Field: "pipeline:" + id, Message: msg})
		}
		sort.Slice(probs, func(i, j int) bool { return probs[i].Field < probs[j].Field })
		writeProblem(w, r, http.StatusConflict, "conflict",
			"This change would break pipelines that use the connection; update them first.", probs...)
		return
	}
	rec, err := s.repo.UpdateConnection(r.Context(), name, req.Description, cc, req.ClearSecrets, version, principal(r.Context()).Username)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	usage, _ := s.connectionUsage(r.Context())
	w.Header().Set("ETag", etag(rec.Version))
	writeJSON(w, http.StatusOK, connDTO(rec, usage[name]))
}

func (s *Server) deleteConnection(w http.ResponseWriter, r *http.Request) {
	version, err := ifMatch(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.repo.DeleteConnection(r.Context(), r.PathValue("name"), version, principal(r.Context()).Username); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type testResult struct {
	OK        bool   `json:"ok"`
	LatencyMs int64  `json:"latencyMs"`
	Detail    string `json:"detail"`
}

func (s *Server) testConnection(w http.ResponseWriter, r *http.Request) {
	rec, err := s.repo.GetConnection(r.Context(), r.PathValue("name"), true)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, probe(r.Context(), rec.Name, rec.Config))
}

// testConnectionDraft tests unsaved settings; blank secrets of an existing
// connection (by name) fall back to the stored values.
func (s *Server) testConnectionDraft(w http.ResponseWriter, r *http.Request) {
	var req connectionRequest
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	var stored []string
	var cur definitions.ConnectionRecord
	if req.Name != "" {
		var err error
		cur, err = s.repo.GetConnection(r.Context(), req.Name, true)
		if err != nil && !errors.Is(err, definitions.ErrNotFound) {
			s.fail(w, r, err)
			return
		}
		stored = cur.SecretsSet
	}
	name := req.Name
	if name == "" {
		name = "draft"
	}
	cc, err := parseConnection(name, req, stored)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for _, p := range stored {
		if cc.Secret(p) == "" && !contains(req.ClearSecrets, p) {
			cc.SetSecret(p, cur.Config.Secret(p))
		}
	}
	writeJSON(w, http.StatusOK, probe(r.Context(), name, cc))
}

// probe checks reachability: a DB ping + SELECT 1, or one GET of the base URL.
func probe(ctx context.Context, name string, cc config.ConnectionConfig) testResult {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	start := time.Now()
	res := func(ok bool, detail string) testResult {
		return testResult{OK: ok, LatencyMs: time.Since(start).Milliseconds(), Detail: detail}
	}
	if cc.IsSQL() {
		dsn := cc.DSN
		if cc.ReadOnly { // test exactly what workers will open
			var err error
			if dsn, err = sqldb.ReadOnlyDSN(cc.Kind(), dsn); err != nil {
				return res(false, err.Error())
			}
		}
		db, _, err := sqldb.Open(cc.Kind(), dsn, sqldb.PoolConfig{MaxOpenConns: 1, MaxIdleConns: 0})
		if err != nil {
			return res(false, err.Error())
		}
		defer db.Close()
		var one int
		if err := db.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
			return res(false, "connect/query failed: "+err.Error())
		}
		if cc.ReadOnly {
			return res(true, "connected read-only; SELECT 1 succeeded")
		}
		return res(true, "connected; SELECT 1 succeeded")
	}
	hc, tr, err := app.OpenHTTP(name, cc)
	if err != nil {
		return res(false, err.Error())
	}
	defer tr.CloseIdleConnections()
	u := *hc.BaseURL
	q := u.Query()
	for k, vs := range hc.Query {
		q[k] = vs
	}
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return res(false, err.Error())
	}
	req.Header = hc.Headers.Clone()
	resp, err := hc.Client.Do(req)
	if err != nil {
		return res(false, "request failed: "+err.Error())
	}
	resp.Body.Close()
	detail := fmt.Sprintf("GET %s%s -> HTTP %d", u.Host, u.Path, resp.StatusCode)
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return res(false, detail+" (check the credentials)")
	case resp.StatusCode >= 500:
		return res(false, detail)
	}
	// 2xx-4xx (other than auth) proves reachability; many APIs 404 their root.
	return res(true, detail)
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}
