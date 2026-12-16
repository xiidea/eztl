// Package service holds definition-management use cases shared by the admin
// API and the CLI: validation, import and export.
package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"

	"gopkg.in/yaml.v3"

	"github.com/xiidea/eztl/internal/app"
	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/definitions"
	"github.com/xiidea/eztl/internal/registry"
)

// Service manages definitions.
type Service struct {
	Repo      *definitions.Repo
	Registry  *registry.Set
	FileConns map[string]config.ConnectionConfig // connections owned by the worker config file
	Log       *slog.Logger
}

// Connections returns every connection a pipeline may reference (file +
// database, secrets decrypted) with extra overriding by name.
func (s *Service) Connections(ctx context.Context, extra map[string]config.ConnectionConfig) (map[string]config.ConnectionConfig, error) {
	out := map[string]config.ConnectionConfig{}
	recs, err := s.Repo.ListConnections(ctx, false)
	if err != nil {
		return nil, err
	}
	for _, r := range recs {
		full, err := s.Repo.GetConnection(ctx, r.Name, true)
		if err != nil {
			// Undecryptable (e.g. key missing): still known by name for validation.
			full = r
		}
		out[r.Name] = full.Config
	}
	for n, c := range s.FileConns {
		out[n] = c
	}
	for n, c := range extra {
		out[n] = c
	}
	return out, nil
}

// ValidateConnection checks a connection definition.
func ValidateConnection(name string, cc config.ConnectionConfig) error {
	if !config.ValidName(name) {
		return fmt.Errorf("name must be lowercase letters, digits, '-' or '_' (max 63), got %q", name)
	}
	return cc.Validate()
}

// ValidatePipeline deep-validates a pipeline against the known connections
// (plus extra, e.g. connections being imported in the same batch).
func (s *Service) ValidatePipeline(ctx context.Context, pc config.PipelineConfig, extra map[string]config.ConnectionConfig) error {
	if err := PolicyProblems(pc); err != nil {
		return err
	}
	resolved, err := s.resolve(ctx, pc)
	if err != nil {
		return err
	}
	conns, err := s.Connections(ctx, extra)
	if err != nil {
		return err
	}
	return app.ValidatePipeline(s.Registry, conns, resolved, s.Log)
}

// resolve substitutes ${secret:name} references with their stored values.
func (s *Service) resolve(ctx context.Context, pc config.PipelineConfig) (config.PipelineConfig, error) {
	return s.resolveWith(ctx, pc, nil)
}

// resolveWith is resolve with extra (not yet stored) secret values taking precedence.
func (s *Service) resolveWith(ctx context.Context, pc config.PipelineConfig, extra map[string]string) (config.PipelineConfig, error) {
	if len(definitions.SecretRefs(pc)) == 0 {
		return pc, nil
	}
	values, err := s.Repo.SecretValues(ctx)
	if err != nil {
		return pc, err
	}
	for k, v := range extra {
		values[k] = v
	}
	return definitions.ResolveSecretRefs(pc, values)
}

// PolicyProblems rejects the two ways a credential would otherwise be stored
// in plain text inside a database-managed pipeline spec (which the API returns
// to readers): inline REST credentials and a literal mask salt.
func PolicyProblems(pc config.PipelineConfig) error {
	var errs []error
	if pc.Source.Type == "rest" {
		if _, inline := pc.Source.Options["auth"]; inline {
			errs = append(errs, errors.New("source.auth: inline credentials are not stored in pipelines; "+
				"create an http connection with the credentials and set source.connection"))
		}
	}
	for i, t := range pc.Transforms {
		if t.Type != "mask" {
			continue
		}
		if salt, ok := t.Options["salt"].(string); ok && salt != "" && !isSingleSecretRef(salt) {
			errs = append(errs, fmt.Errorf("transforms[%d].salt: store the salt as a secret and reference it, e.g. %s",
				i, definitions.SecretRef("pii-salt")))
		}
	}
	return errors.Join(errs...)
}

func isSingleSecretRef(s string) bool {
	refs := definitions.SecretRefs(config.PipelineConfig{Source: config.PluginConfig{Options: map[string]any{"v": s}}})
	return len(refs) == 1 && s == definitions.SecretRef(refs[0])
}

// ImportResult reports what an import did (or would do, for a dry run).
type ImportResult struct {
	Created  []string          `json:"created"`
	Updated  []string          `json:"updated"`
	Skipped  map[string]string `json:"skipped,omitempty"`
	Problems map[string]string `json:"problems,omitempty"`
	DryRun   bool              `json:"dryRun"`
}

// Import upserts connections (by name) then pipelines (by id). Everything is
// validated first; if anything is invalid nothing is written. Secrets left
// empty on an existing connection keep their stored value.
func (s *Service) Import(ctx context.Context, defs *config.Definitions, actor string, dryRun bool) (ImportResult, error) {
	res := ImportResult{Skipped: map[string]string{}, Problems: map[string]string{}, DryRun: dryRun}

	// Named secrets first: pipelines in the same import may reference them.
	storedSecrets := map[string]bool{}
	if recs, err := s.Repo.ListSecrets(ctx); err == nil {
		for _, r := range recs {
			storedSecrets[r.Name] = true
		}
	} else {
		return res, err
	}
	newSecretValues := map[string]string{}
	for name, sd := range defs.Secrets {
		switch {
		case !config.ValidName(name):
			res.Problems["secret:"+name] = "invalid name (lowercase letters, digits, '-', '_')"
		case sd.Value == "" && !storedSecrets[name]:
			res.Problems["secret:"+name] = "a value is required for a new secret (e.g. value: \"${MY_ENV_VAR}\")"
		case sd.Value != "":
			newSecretValues[name] = sd.Value
		}
	}

	conns := map[string]config.ConnectionConfig{}
	for name, cc := range defs.Connections {
		if _, owned := s.FileConns[name]; owned {
			res.Skipped["connection:"+name] = "defined in the worker config file"
			continue
		}
		conns[name] = cc
	}
	existingConns := map[string]definitions.ConnectionRecord{}
	if recs, err := s.Repo.ListConnections(ctx, false); err == nil {
		for _, r := range recs {
			existingConns[r.Name] = r
		}
	} else {
		return res, err
	}
	for name, cc := range conns {
		check := cc
		if old, ok := existingConns[name]; ok {
			for _, p := range old.SecretsSet { // kept secrets count as present
				if check.Secret(p) == "" {
					check.SetSecret(p, "(stored)")
				}
			}
		}
		if err := ValidateConnection(name, check); err != nil {
			res.Problems["connection:"+name] = err.Error()
		}
	}
	allConns, err := s.Connections(ctx, conns)
	if err != nil {
		return res, err
	}
	seen := map[string]bool{}
	for _, pc := range defs.Pipelines {
		key := "pipeline:" + pc.ID
		if seen[pc.ID] {
			res.Problems[key] = "duplicate pipeline id in import"
			continue
		}
		seen[pc.ID] = true
		if err := PolicyProblems(pc); err != nil {
			res.Problems[key] = err.Error()
			continue
		}
		resolved, err := s.resolveWith(ctx, pc, newSecretValues)
		if err != nil {
			res.Problems[key] = err.Error()
			continue
		}
		if err := app.ValidatePipeline(s.Registry, allConns, resolved, s.Log); err != nil {
			res.Problems[key] = err.Error()
		}
	}
	// Stored pipelines outside this import must keep working with the imported
	// connections (e.g. a connection becoming read-only under a destination).
	if stored, err := s.Repo.ListPipelines(ctx); err == nil {
		for _, p := range stored {
			if seen[p.ID] {
				continue
			}
			for name := range conns {
				if usesConnection(p.Spec, name) {
					spec, err := s.resolve(ctx, p.Spec)
					if err == nil {
						err = app.ValidatePipeline(s.Registry, allConns, spec, s.Log)
					}
					if err != nil {
						res.Problems["pipeline:"+p.ID] = "would break: " + err.Error()
					}
					break
				}
			}
		}
	} else {
		return res, err
	}
	if len(res.Problems) > 0 {
		return res, errors.New("import rejected: fix the reported problems")
	}

	secretNames := make([]string, 0, len(defs.Secrets))
	for n := range defs.Secrets {
		secretNames = append(secretNames, n)
	}
	sort.Strings(secretNames)
	for _, name := range secretNames {
		sd := defs.Secrets[name]
		if storedSecrets[name] {
			res.Updated = append(res.Updated, "secret:"+name)
			if !dryRun {
				cur, err := s.Repo.GetSecret(ctx, name)
				if err != nil {
					return res, err
				}
				desc := sd.Description
				if desc == "" {
					desc = cur.Description
				}
				if _, err := s.Repo.UpdateSecret(ctx, name, desc, sd.Value, 0, actor); err != nil {
					return res, fmt.Errorf("secret %s: %w", name, err)
				}
			}
			continue
		}
		res.Created = append(res.Created, "secret:"+name)
		if !dryRun {
			if _, err := s.Repo.CreateSecret(ctx, name, sd.Description, sd.Value, actor); err != nil {
				return res, fmt.Errorf("secret %s: %w", name, err)
			}
		}
	}

	names := make([]string, 0, len(conns))
	for n := range conns {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		cc := conns[name]
		if _, ok := existingConns[name]; ok {
			res.Updated = append(res.Updated, "connection:"+name)
			if !dryRun {
				if _, err := s.Repo.UpdateConnection(ctx, name, cc.Description, cc, nil, 0, actor); err != nil {
					return res, fmt.Errorf("connection %s: %w", name, err)
				}
			}
			continue
		}
		res.Created = append(res.Created, "connection:"+name)
		if !dryRun {
			if _, err := s.Repo.CreateConnection(ctx, name, cc.Description, cc, actor); err != nil {
				return res, fmt.Errorf("connection %s: %w", name, err)
			}
		}
	}
	for _, pc := range defs.Pipelines {
		_, err := s.Repo.GetPipeline(ctx, pc.ID)
		switch {
		case err == nil:
			res.Updated = append(res.Updated, "pipeline:"+pc.ID)
			if !dryRun {
				if _, err := s.Repo.UpdatePipeline(ctx, pc, pc.Description, 0, actor); err != nil {
					return res, fmt.Errorf("pipeline %s: %w", pc.ID, err)
				}
			}
		case errors.Is(err, definitions.ErrNotFound):
			res.Created = append(res.Created, "pipeline:"+pc.ID)
			if !dryRun {
				if _, err := s.Repo.CreatePipeline(ctx, pc, pc.Description, actor); err != nil {
					return res, fmt.Errorf("pipeline %s: %w", pc.ID, err)
				}
			}
		default:
			return res, err
		}
	}
	if !dryRun {
		_ = s.Repo.Audit(ctx, nil, actor, "definitions.import", "definitions", "*",
			map[string]any{"created": res.Created, "updated": res.Updated})
	}
	return res, nil
}

// Export renders all database definitions as YAML importable with
// `eztl import`. Secrets are never exported: re-importing into an existing
// database keeps the stored values; for a new database, add them back as
// ${ENV_VAR} references.
func (s *Service) Export(ctx context.Context) ([]byte, error) {
	out := config.Definitions{Connections: map[string]config.ConnectionConfig{}}
	recs, err := s.Repo.ListConnections(ctx, false)
	if err != nil {
		return nil, err
	}
	for _, r := range recs {
		c := r.Config
		c.Description = r.Description
		out.Connections[r.Name] = c
	}
	pipes, err := s.Repo.ListPipelines(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range pipes {
		out.Pipelines = append(out.Pipelines, p.Spec)
	}
	header := "# Easy ETL definitions export. Secrets are omitted: existing values are kept on\n" +
		"# re-import; for a fresh database add them back, e.g. token: \"${CRM_TOKEN}\".\n"
	secrets, err := s.Repo.ListSecrets(ctx)
	if err != nil {
		return nil, err
	}
	if len(secrets) > 0 {
		// Names and descriptions only: values never leave the server.
		header += "# Named secrets are listed without values: re-import keeps the stored ones; for a\n" +
			"# fresh database set value: \"${ENV_VAR}\" and run `eztl import`.\n"
		out.Secrets = map[string]config.SecretDefinition{}
		for _, sec := range secrets {
			out.Secrets[sec.Name] = config.SecretDefinition{Description: sec.Description}
		}
	}
	b, err := yaml.Marshal(out)
	return append([]byte(header), b...), err
}

// Preview samples what a pipeline would load (see app.Preview).
func (s *Service) Preview(ctx context.Context, pc config.PipelineConfig, limit int) (app.PreviewResult, error) {
	resolved, err := s.resolve(ctx, pc)
	if err != nil {
		return app.PreviewResult{}, err
	}
	conns, err := s.Connections(ctx, nil)
	if err != nil {
		return app.PreviewResult{}, err
	}
	return app.Preview(ctx, s.Registry, conns, resolved, limit, s.Log)
}

// DependentProblems re-validates every stored pipeline that references the
// connection `name`, as if the connection had the settings cc. It reports the
// pipelines the change would break (e.g. marking a destination read-only).
func (s *Service) DependentProblems(ctx context.Context, name string, cc config.ConnectionConfig) (map[string]string, error) {
	pipes, err := s.Repo.ListPipelines(ctx)
	if err != nil {
		return nil, err
	}
	conns, err := s.Connections(ctx, map[string]config.ConnectionConfig{name: cc})
	if err != nil {
		return nil, err
	}
	problems := map[string]string{}
	for _, p := range pipes {
		if !usesConnection(p.Spec, name) {
			continue
		}
		spec, err := s.resolve(ctx, p.Spec)
		if err != nil {
			problems[p.ID] = err.Error()
			continue
		}
		if err := app.ValidatePipeline(s.Registry, conns, spec, s.Log); err != nil {
			problems[p.ID] = err.Error()
		}
	}
	return problems, nil
}

func usesConnection(p config.PipelineConfig, name string) bool {
	for _, opts := range []map[string]any{p.Source.Options, p.Destination.Options} {
		if c, ok := opts["connection"].(string); ok && c == name {
			return true
		}
	}
	return false
}
