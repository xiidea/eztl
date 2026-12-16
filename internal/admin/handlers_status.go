package admin

import (
	"io"
	"net/http"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/xiidea/eztl/internal/adapters/store/sqlstore"
	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/definitions"
)

type page[T any] struct {
	Items  []T `json:"items"`
	Total  int `json:"total"`
	Limit  int `json:"limit"`
	Offset int `json:"offset"`
}

func (s *Server) listRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, err := queryTime(r, "from")
	if err != nil {
		s.fail(w, r, err)
		return
	}
	to, err := queryTime(r, "to")
	if err != nil {
		s.fail(w, r, err)
		return
	}
	f := sqlstore.RunFilter{PipelineID: q.Get("pipeline"), From: from, To: to,
		Limit: queryInt(r, "limit", 50), Offset: queryInt(r, "offset", 0)}
	if st := q.Get("status"); st != "" {
		f.Statuses = strings.Split(st, ",")
	}
	items, total, err := s.store.ListRuns(r.Context(), f)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page[sqlstore.RunView]{Items: items, Total: total, Limit: f.Limit, Offset: f.Offset})
}

func (s *Server) getRun(w http.ResponseWriter, r *http.Request) {
	v, found, err := s.store.GetRunView(r.Context(), r.PathValue("runKey"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !found {
		s.fail(w, r, definitions.ErrNotFound)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// staleAfter: an instance not seen for this long is shown as stale.
const staleAfter = 60 * time.Second

type instanceDTO struct {
	sqlstore.InstanceInfo
	Stale bool `json:"stale"`
}

func (s *Server) instanceList(r *http.Request) ([]instanceDTO, error) {
	in, err := s.store.Instances(r.Context(), 24*time.Hour)
	if err != nil {
		return nil, err
	}
	out := []instanceDTO{}
	for _, i := range in {
		out = append(out, instanceDTO{InstanceInfo: i, Stale: time.Since(i.LastSeen) > staleAfter})
	}
	return out, nil
}

func (s *Server) instances(w http.ResponseWriter, r *http.Request) {
	out, err := s.instanceList(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

type pipelineHealth struct {
	ID         string     `json:"id"`
	Enabled    bool       `json:"enabled"`
	LastStatus string     `json:"lastStatus,omitempty"`
	LastRunAt  *time.Time `json:"lastRunAt,omitempty"`
	NextRunAt  *time.Time `json:"nextRunAt,omitempty"`
	Running    bool       `json:"running"`
	Runs24h    int        `json:"runs24h"`
	Failed24h  int        `json:"failed24h"`
	Records24h int64      `json:"recordsLoaded24h"`
}

type dashboardDTO struct {
	Pipelines struct {
		Total   int `json:"total"`
		Enabled int `json:"enabled"`
		Running int `json:"running"`
		Failing int `json:"failing"`
	} `json:"pipelines"`
	Runs24h          map[string]int `json:"runs24h"`
	RecordsLoaded24h int64          `json:"recordsLoaded24h"`
	Instances        struct {
		Live  int `json:"live"`
		Stale int `json:"stale"`
	} `json:"instances"`
	Health          []pipelineHealth   `json:"health"`
	RecentFailures  []sqlstore.RunView `json:"recentFailures"`
	PendingRequests int                `json:"pendingRunRequests"`
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request) {
	recs, err := s.repo.ListPipelines(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	st, err := s.loadStatus(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	var d dashboardDTO
	d.Runs24h = map[string]int{}
	d.Health = []pipelineHealth{}
	for _, rec := range recs {
		dto := pipeDTO(rec, st)
		h := pipelineHealth{ID: rec.ID, Enabled: rec.Enabled, NextRunAt: dto.NextRunAt, Running: dto.Lease != nil}
		d.Pipelines.Total++
		if rec.Enabled {
			d.Pipelines.Enabled++
		}
		if h.Running {
			d.Pipelines.Running++
		}
		if dto.LastRun != nil {
			h.LastStatus = dto.LastRun.Status
			at := dto.LastRun.ScheduledAt
			h.LastRunAt = &at
			if dto.LastRun.Status == "failed" {
				d.Pipelines.Failing++
			}
		}
		if ps := dto.Stats24h; ps != nil {
			for status, n := range ps.ByStatus {
				h.Runs24h += n
				d.Runs24h[status] += n
			}
			h.Failed24h = ps.ByStatus["failed"]
			h.Records24h = ps.RecordsOut
			d.RecordsLoaded24h += ps.RecordsOut
		}
		d.Health = append(d.Health, h)
	}
	sort.SliceStable(d.Health, func(i, j int) bool { // failing first, then by id
		fi, fj := d.Health[i].LastStatus == "failed", d.Health[j].LastStatus == "failed"
		if fi != fj {
			return fi
		}
		return d.Health[i].ID < d.Health[j].ID
	})
	if d.RecentFailures, _, err = s.store.ListRuns(r.Context(), sqlstore.RunFilter{Statuses: []string{"failed"}, Limit: 10}); err != nil {
		s.fail(w, r, err)
		return
	}
	insts, err := s.instanceList(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	for _, i := range insts {
		if i.Stale {
			d.Instances.Stale++
		} else {
			d.Instances.Live++
		}
	}
	if pending, err := s.store.PendingRunRequests(r.Context(), 1000); err == nil {
		d.PendingRequests = len(pending)
	}
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) systemInfo(w http.ResponseWriter, r *http.Request) {
	rev, err := s.repo.Revision(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	conns, _ := s.repo.ListConnections(r.Context(), false)
	pipes, _ := s.repo.ListPipelines(r.Context())
	users, _ := s.users.Count(r.Context())
	info := map[string]any{
		"version": s.Version, "go": runtime.Version(), "os": runtime.GOOS, "arch": runtime.GOARCH,
		"startedAt": s.startedAt.UTC(), "now": time.Now().UTC(),
		"store":       map[string]any{"dialect": s.store.Dialect().Name(), "tablePrefix": s.store.Prefix(), "schemaVersion": sqlstore.SchemaVersion()},
		"definitions": map[string]any{"revision": rev, "connections": len(conns), "pipelines": len(pipes)},
		"auth":        s.auth.Methods(),
		"localUsers":  users,
		"encryption":  map[string]any{"configured": s.Keys != nil, "currentKeyId": keyID(s.Deps)},
	}
	writeJSON(w, http.StatusOK, info)
}

func keyID(d Deps) string {
	if d.Keys == nil {
		return ""
	}
	return d.Keys.Current()
}

func (s *Server) listAudit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := sqlstore.AuditFilter{Actor: q.Get("actor"), TargetType: q.Get("targetType"), TargetID: q.Get("targetId"),
		Limit: queryInt(r, "limit", 50), Offset: queryInt(r, "offset", 0)}
	items, total, err := s.store.ListAudit(r.Context(), f)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page[sqlstore.AuditEntry]{Items: items, Total: total, Limit: f.Limit, Offset: f.Offset})
}

func (s *Server) export(w http.ResponseWriter, r *http.Request) {
	b, err := s.svc.Export(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("Content-Disposition", `attachment; filename="eztl-definitions.yaml"`)
	_, _ = w.Write(b)
}

// importDefinitions accepts YAML (a worker config or an export). ${VAR}
// references are not expanded here: the server's environment is not the
// caller's, so secrets must be filled in explicitly or already be stored.
func (s *Server) importDefinitions(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		s.fail(w, r, invalid("could not read the request body"))
		return
	}
	noEnv := func(string) (string, bool) { return "", false }
	defs, err := config.ParseDefinitions(data, noEnv)
	if err != nil {
		s.fail(w, r, invalid(err.Error()))
		return
	}
	dryRun := r.URL.Query().Get("dryRun") == "true"
	res, err := s.svc.Import(r.Context(), defs, principal(r.Context()).Username, dryRun)
	if err != nil && len(res.Problems) > 0 {
		var probs []config.Problem
		for k, v := range res.Problems {
			probs = append(probs, config.Problem{Field: k, Message: v})
		}
		sort.Slice(probs, func(i, j int) bool { return probs[i].Field < probs[j].Field })
		s.fail(w, r, invalid("import rejected; nothing was written", probs...))
		return
	}
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
