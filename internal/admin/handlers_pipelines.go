package admin

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/xiidea/eztl/internal/adapters/store/sqlstore"
	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/definitions"
	"github.com/xiidea/eztl/internal/schedule"
)

type pipelineDTO struct {
	ID          string                  `json:"id"`
	Description string                  `json:"description"`
	Enabled     bool                    `json:"enabled"`
	Version     int64                   `json:"version"`
	Spec        map[string]any          `json:"spec"`
	Schedule    string                  `json:"schedule"`
	NextRunAt   *time.Time              `json:"nextRunAt,omitempty"`
	LastRun     *sqlstore.RunView       `json:"lastRun,omitempty"`
	Lease       *sqlstore.LeaseView     `json:"lease,omitempty"` // set while a replica is running it
	Stats24h    *sqlstore.PipelineStats `json:"stats24h,omitempty"`
	CreatedAt   time.Time               `json:"createdAt"`
	CreatedBy   string                  `json:"createdBy"`
	UpdatedAt   time.Time               `json:"updatedAt"`
	UpdatedBy   string                  `json:"updatedBy"`
}

// status is the per-pipeline runtime context shared by list and detail.
type status struct {
	latest map[string]sqlstore.RunView
	leases map[string]sqlstore.LeaseView
	stats  map[string]*sqlstore.PipelineStats
}

func (s *Server) loadStatus(ctx context.Context) (status, error) {
	var st status
	var err error
	if st.latest, err = s.store.LatestRuns(ctx); err != nil {
		return st, err
	}
	if st.leases, err = s.store.LiveLeases(ctx); err != nil {
		return st, err
	}
	st.stats, err = s.store.RunStats(ctx, time.Now().Add(-24*time.Hour))
	return st, err
}

func specDoc(p config.PipelineConfig) map[string]any {
	doc, _ := definitions.ToDoc(p)
	delete(doc, "id")
	delete(doc, "enabled")
	delete(doc, "description")
	return doc
}

func pipeDTO(rec definitions.PipelineRecord, st status) pipelineDTO {
	d := pipelineDTO{ID: rec.ID, Description: rec.Description, Enabled: rec.Enabled, Version: rec.Version,
		Spec: specDoc(rec.Spec), CreatedAt: rec.CreatedAt, CreatedBy: rec.CreatedBy, UpdatedAt: rec.UpdatedAt, UpdatedBy: rec.UpdatedBy}
	if sch, err := schedule.Parse(rec.Spec.Schedule.Cron, rec.Spec.Schedule.Interval, rec.Spec.Schedule.Timezone); err == nil {
		d.Schedule = sch.String()
		if rec.Enabled {
			next := sch.Next(time.Now())
			d.NextRunAt = &next
		}
	}
	if r, ok := st.latest[rec.ID]; ok {
		d.LastRun = &r
	}
	if l, ok := st.leases[rec.ID]; ok {
		d.Lease = &l
	}
	if ps, ok := st.stats[rec.ID]; ok {
		d.Stats24h = ps
	}
	return d
}

func (s *Server) listPipelines(w http.ResponseWriter, r *http.Request) {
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
	out := []pipelineDTO{}
	for _, rec := range recs {
		out = append(out, pipeDTO(rec, st))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getPipeline(w http.ResponseWriter, r *http.Request) {
	rec, err := s.repo.GetPipeline(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	st, err := s.loadStatus(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("ETag", etag(rec.Version))
	writeJSON(w, http.StatusOK, pipeDTO(rec, st))
}

type pipelineRequest struct {
	ID          string         `json:"id"`
	Description string         `json:"description"`
	Enabled     *bool          `json:"enabled"`
	Spec        map[string]any `json:"spec"`
}

// parsePipeline decodes and statically validates a pipeline definition.
func parsePipeline(id string, req pipelineRequest) (config.PipelineConfig, error) {
	var pc config.PipelineConfig
	if req.Spec == nil {
		return pc, invalid("spec is required")
	}
	if err := definitions.FromDoc(req.Spec, &pc); err != nil {
		return pc, invalid(err.Error())
	}
	pc.ID, pc.Description = id, req.Description
	enabled := req.Enabled == nil || *req.Enabled
	pc.Enabled = &enabled
	pc.ApplyDefaults()
	if probs := pc.Problems(); len(probs) > 0 {
		return pc, invalid("invalid pipeline", probs...)
	}
	return pc, nil
}

// checkPipeline adds deep validation: the pipeline is built through the real
// adapter factories against the real connections (without connecting).
func (s *Server) checkPipeline(ctx context.Context, id string, req pipelineRequest) (config.PipelineConfig, error) {
	pc, err := parsePipeline(id, req)
	if err != nil {
		return pc, err
	}
	if err := s.svc.ValidatePipeline(ctx, pc, nil); err != nil {
		return pc, invalid("invalid pipeline", config.Problem{Field: "spec", Message: err.Error()})
	}
	return pc, nil
}

func (s *Server) createPipeline(w http.ResponseWriter, r *http.Request) {
	var req pipelineRequest
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	pc, err := s.checkPipeline(r.Context(), req.ID, req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	rec, err := s.repo.CreatePipeline(r.Context(), pc, pc.Description, principal(r.Context()).Username)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("ETag", etag(rec.Version))
	w.Header().Set("Location", "/api/v1/pipelines/"+rec.ID)
	writeJSON(w, http.StatusCreated, pipeDTO(rec, status{}))
}

func (s *Server) updatePipeline(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req pipelineRequest
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if req.ID != "" && req.ID != id {
		s.fail(w, r, invalid("pipelines cannot be renamed; create a new one (run history and checkpoints are keyed by id)"))
		return
	}
	version, err := ifMatch(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	pc, err := s.checkPipeline(r.Context(), id, req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	rec, err := s.repo.UpdatePipeline(r.Context(), pc, pc.Description, version, principal(r.Context()).Username)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	st, _ := s.loadStatus(r.Context())
	w.Header().Set("ETag", etag(rec.Version))
	writeJSON(w, http.StatusOK, pipeDTO(rec, st))
}

func (s *Server) deletePipeline(w http.ResponseWriter, r *http.Request) {
	version, err := ifMatch(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.repo.DeletePipeline(r.Context(), r.PathValue("id"), version, principal(r.Context()).Username); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type validationResponse struct {
	Valid    bool             `json:"valid"`
	Problems []config.Problem `json:"problems"`
}

// validatePipeline is a dry run of create/update: 200 with problems, never 422.
func (s *Server) validatePipeline(w http.ResponseWriter, r *http.Request) {
	var req pipelineRequest
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	id := req.ID
	if id == "" {
		id = "draft"
	}
	_, err := s.checkPipeline(r.Context(), id, req)
	var ve *validationError
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, validationResponse{Valid: true, Problems: []config.Problem{}})
	case errors.As(err, &ve):
		probs := ve.errs
		if len(probs) == 0 {
			probs = []config.Problem{{Message: ve.msg}}
		}
		writeJSON(w, http.StatusOK, validationResponse{Valid: false, Problems: probs})
	default:
		s.fail(w, r, err)
	}
}

// previewPipeline samples the first source batch through the transforms of a
// stored pipeline (id only) or an unsaved draft (spec). Nothing is written.
func (s *Server) previewPipeline(w http.ResponseWriter, r *http.Request) {
	var req pipelineRequest
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	var pc config.PipelineConfig
	if req.Spec == nil {
		rec, err := s.repo.GetPipeline(r.Context(), req.ID)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		pc = rec.Spec
	} else {
		id := req.ID
		if id == "" {
			id = "preview"
		}
		var err error
		if pc, err = s.checkPipeline(r.Context(), id, req); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	res, err := s.svc.Preview(ctx, pc, queryInt(r, "limit", 20))
	if err != nil {
		writeProblem(w, r, http.StatusUnprocessableEntity, "preview-failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) enablePipeline(enabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		version, err := ifMatch(r)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		rec, err := s.repo.SetPipelineEnabled(r.Context(), r.PathValue("id"), enabled, version, principal(r.Context()).Username)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		st, _ := s.loadStatus(r.Context())
		w.Header().Set("ETag", etag(rec.Version))
		writeJSON(w, http.StatusOK, pipeDTO(rec, st))
	}
}

func (s *Server) triggerRun(w http.ResponseWriter, r *http.Request) {
	rec, err := s.repo.GetPipeline(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !rec.Enabled {
		writeProblem(w, r, http.StatusConflict, "pipeline-disabled", "Disabled pipelines are not loaded by any worker; enable it first.")
		return
	}
	actor := principal(r.Context()).Username
	id, err := s.store.CreateRunRequest(r.Context(), rec.ID, actor, time.Now())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	_ = s.repo.Audit(r.Context(), nil, actor, "pipeline.run_requested", "pipeline", rec.ID, map[string]any{"requestId": id})
	v, _, err := s.store.GetRunRequest(r.Context(), id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Location", "/api/v1/run-requests/"+id)
	writeJSON(w, http.StatusAccepted, v)
}

func (s *Server) getRunRequest(w http.ResponseWriter, r *http.Request) {
	v, found, err := s.store.GetRunRequest(r.Context(), r.PathValue("id"))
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

type checkpointDTO struct {
	PipelineID   string    `json:"pipelineId"`
	RunKey       string    `json:"runKey"`
	Cursor       string    `json:"cursor"`
	FencingToken int64     `json:"fencingToken"`
	UpdatedAt    time.Time `json:"updatedAt"`
}

func (s *Server) getCheckpoint(w http.ResponseWriter, r *http.Request) {
	cp, found, err := s.store.LoadCheckpoint(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if !found {
		s.fail(w, r, definitions.ErrNotFound)
		return
	}
	writeJSON(w, http.StatusOK, checkpointDTO{PipelineID: cp.PipelineID, RunKey: cp.RunKey, Cursor: string(cp.Cursor),
		FencingToken: cp.FencingToken, UpdatedAt: cp.UpdatedAt})
}

// resetCheckpoint makes the next run start from the beginning (full reload).
func (s *Server) resetCheckpoint(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	deleted, err := s.store.DeleteCheckpoint(r.Context(), id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if deleted {
		_ = s.repo.Audit(r.Context(), nil, principal(r.Context()).Username, "pipeline.checkpoint_reset", "pipeline", id, nil)
	}
	w.WriteHeader(http.StatusNoContent)
}
