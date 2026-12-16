package admin

import (
	"net/http"

	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/definitions"
)

func validSecretName(n string) bool { return config.ValidName(n) }

// secretDTO never carries the value: secrets are write-only.
type secretDTO struct {
	definitions.SecretRecord
	Reference string   `json:"reference"` // what to put in a pipeline spec
	UsedBy    []string `json:"usedBy"`
}

func toSecretDTO(s definitions.SecretRecord, usedBy []string) secretDTO {
	if usedBy == nil {
		usedBy = []string{}
	}
	return secretDTO{SecretRecord: s, Reference: definitions.SecretRef(s.Name), UsedBy: usedBy}
}

func (s *Server) listSecrets(w http.ResponseWriter, r *http.Request) {
	recs, err := s.repo.ListSecrets(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	usage, err := s.repo.SecretUsage(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := make([]secretDTO, 0, len(recs))
	for _, rec := range recs {
		out = append(out, toSecretDTO(rec, usage[rec.Name]))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getSecret(w http.ResponseWriter, r *http.Request) {
	rec, err := s.repo.GetSecret(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	usage, _ := s.repo.SecretUsage(r.Context())
	w.Header().Set("ETag", etag(rec.Version))
	writeJSON(w, http.StatusOK, toSecretDTO(rec, usage[rec.Name]))
}

type secretRequest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Value       string `json:"value"`
}

func (s *Server) createSecret(w http.ResponseWriter, r *http.Request) {
	var req secretRequest
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if !validSecretName(req.Name) || req.Value == "" {
		s.fail(w, r, invalid("name (lowercase letters, digits, '-', '_') and value are required"))
		return
	}
	rec, err := s.repo.CreateSecret(r.Context(), req.Name, req.Description, req.Value, principal(r.Context()).Username)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("ETag", etag(rec.Version))
	w.Header().Set("Location", "/api/v1/secrets/"+rec.Name)
	writeJSON(w, http.StatusCreated, toSecretDTO(rec, nil))
}

// updateSecret changes the description and rotates the value when one is
// given (omit or leave value empty to keep it). Workers reload pipelines that
// reference the secret.
func (s *Server) updateSecret(w http.ResponseWriter, r *http.Request) {
	var req secretRequest
	if err := decode(r, &req); err != nil {
		s.fail(w, r, err)
		return
	}
	if req.Name != "" && req.Name != r.PathValue("name") {
		s.fail(w, r, invalid("secrets cannot be renamed"))
		return
	}
	version, err := ifMatch(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	rec, err := s.repo.UpdateSecret(r.Context(), r.PathValue("name"), req.Description, req.Value, version, principal(r.Context()).Username)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	usage, _ := s.repo.SecretUsage(r.Context())
	w.Header().Set("ETag", etag(rec.Version))
	writeJSON(w, http.StatusOK, toSecretDTO(rec, usage[rec.Name]))
}

func (s *Server) deleteSecret(w http.ResponseWriter, r *http.Request) {
	version, err := ifMatch(r)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if err := s.repo.DeleteSecret(r.Context(), r.PathValue("name"), version, principal(r.Context()).Username); err != nil {
		s.fail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
