package definitions

import (
	"context"
	"fmt"

	"github.com/xiidea/eztl/internal/config"
)

// Snapshot is a consistent set of definitions for workers.
type Snapshot struct {
	Revision    int64
	Connections map[string]config.ConnectionConfig // normalised, secrets decrypted
	Pipelines   []config.PipelineConfig            // enabled pipelines only, defaulted
	// Errors are definitions that could not be loaded (e.g. undecryptable
	// secret, invalid stored spec). They are skipped; everything else loads.
	Errors map[string]string
}

// Source provides definitions to workers.
type Source interface {
	// Revision changes whenever definitions change; cheap to poll.
	Revision(ctx context.Context) (int64, error)
	Load(ctx context.Context) (Snapshot, error)
}

// FileSource serves the definitions of a parsed config file. Its revision
// never changes: file changes need a restart (or ConfigMap rollout).
type FileSource struct{ Cfg *config.Config }

func (f FileSource) Revision(context.Context) (int64, error) { return 1, nil }

func (f FileSource) Load(context.Context) (Snapshot, error) {
	s := Snapshot{Revision: 1, Connections: map[string]config.ConnectionConfig{}, Errors: map[string]string{}}
	for n, c := range f.Cfg.Connections {
		s.Connections[n] = c
	}
	for _, p := range f.Cfg.Pipelines {
		if p.IsEnabled() {
			s.Pipelines = append(s.Pipelines, p)
		}
	}
	return s, nil
}

// DatabaseSource serves definitions from the repository, merged on top of the
// file's connections (which always include the state store). A database
// connection whose name collides with a file connection is ignored.
type DatabaseSource struct {
	Repo      *Repo
	FileConns map[string]config.ConnectionConfig
}

func (d DatabaseSource) Revision(ctx context.Context) (int64, error) { return d.Repo.Revision(ctx) }

func (d DatabaseSource) Load(ctx context.Context) (Snapshot, error) {
	// Read the revision first: a change racing this load bumps it again, so
	// the next poll reloads; we never cache a mixed snapshot as "up to date".
	rev, err := d.Repo.Revision(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	s := Snapshot{Revision: rev, Connections: map[string]config.ConnectionConfig{}, Errors: map[string]string{}}
	for n, c := range d.FileConns {
		s.Connections[n] = c
	}
	conns, err := d.Repo.ListConnections(ctx, false)
	if err != nil {
		return Snapshot{}, err
	}
	for _, c := range conns {
		if _, clash := d.FileConns[c.Name]; clash {
			s.Errors["connection:"+c.Name] = "name is also defined in the worker config file; the file definition wins"
			continue
		}
		full, err := d.Repo.GetConnection(ctx, c.Name, true)
		if err != nil {
			s.Errors["connection:"+c.Name] = err.Error()
			continue
		}
		s.Connections[c.Name] = full.Config
	}
	pipes, err := d.Repo.ListPipelines(ctx)
	if err != nil {
		return Snapshot{}, fmt.Errorf("load pipelines: %w", err)
	}
	var values map[string]string // decrypted lazily, only if a pipeline references a secret
	for _, p := range pipes {
		if !p.Enabled {
			continue
		}
		spec := p.Spec
		if len(SecretRefs(spec)) > 0 {
			if values == nil {
				if values, err = d.Repo.SecretValues(ctx); err != nil {
					s.Errors["pipeline:"+p.ID] = "named secrets unavailable: " + err.Error()
					values = nil
					continue
				}
			}
			if spec, err = ResolveSecretRefs(spec, values); err != nil {
				s.Errors["pipeline:"+p.ID] = err.Error()
				continue
			}
		}
		s.Pipelines = append(s.Pipelines, spec)
	}
	return s, nil
}
