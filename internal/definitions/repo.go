package definitions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/xiidea/eztl/internal/adapters/sqldb"
	"github.com/xiidea/eztl/internal/adapters/store/sqlstore"
	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/platform/secrets"
)

var (
	ErrNotFound = errors.New("not found")
	ErrExists   = errors.New("already exists")
	ErrConflict = errors.New("version conflict: the definition was changed by someone else")
	ErrInUse    = errors.New("in use")
	ErrNoKey    = errors.New("no encryption key configured (set ETL_CRYPTO_KEY)")
)

// ConnectionRecord is a stored connection.
type ConnectionRecord struct {
	Name        string
	Description string
	Config      config.ConnectionConfig // secrets populated only when loaded WithSecrets
	SecretsSet  []string                // secret paths that have a stored value
	Version     int64
	CreatedAt   time.Time
	CreatedBy   string
	UpdatedAt   time.Time
	UpdatedBy   string
}

// PipelineRecord is a stored pipeline.
type PipelineRecord struct {
	ID          string
	Enabled     bool
	Description string
	Spec        config.PipelineConfig
	Version     int64
	CreatedAt   time.Time
	CreatedBy   string
	UpdatedAt   time.Time
	UpdatedBy   string
}

// Repo is the definitions repository on the state database.
type Repo struct {
	db     *sql.DB
	d      sqldb.Dialect
	prefix string
	keys   *secrets.Keyring // may be nil: secrets can then be neither written nor read
}

// NewRepo shares the state store's handle, dialect and prefix.
func NewRepo(st *sqlstore.Store, keys *secrets.Keyring) *Repo {
	return &Repo{db: st.DB(), d: st.Dialect(), prefix: st.Prefix(), keys: keys}
}

func (r *Repo) t(n string) string  { return r.prefix + n }
func (r *Repo) q(s string) string  { return r.d.Rebind(s) }
func (r *Repo) now() string        { return r.d.NowMillisExpr() }
func aad(name, path string) string { return "connection:" + name + ":" + path }
func ms(v int64) time.Time         { return time.UnixMilli(v).UTC() }

// Revision is the definitions change counter workers poll.
func (r *Repo) Revision(ctx context.Context) (int64, error) {
	var rev int64
	err := r.db.QueryRowContext(ctx, `SELECT revision FROM `+r.t("definitions_revision")+` WHERE id = 1`).Scan(&rev)
	return rev, sqldb.Classify(err)
}

// tx runs fn in a transaction that also bumps the revision and writes audit.
func (r *Repo) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return sqldb.Classify(err)
	}
	defer tx.Rollback() //nolint:errcheck
	if err := fn(tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE `+r.t("definitions_revision")+` SET revision = revision + 1 WHERE id = 1`); err != nil {
		return sqldb.Classify(err)
	}
	return sqldb.Classify(tx.Commit())
}

// Audit records an action (in tx when given). detail must never hold secrets.
func (r *Repo) Audit(ctx context.Context, tx *sql.Tx, actor, action, targetType, targetID string, detail map[string]any) error {
	b, _ := json.Marshal(detail)
	q := r.q(`INSERT INTO ` + r.t("audit_log") + ` (id, at, actor, action, target_type, target_id, detail) VALUES (?, ` + r.now() + `, ?, ?, ?, ?, ?)`)
	args := []any{sqlstore.NewID(), actor, action, targetType, targetID, string(b)}
	var err error
	if tx != nil {
		_, err = tx.ExecContext(ctx, q, args...)
	} else {
		_, err = r.db.ExecContext(ctx, q, args...)
	}
	return sqldb.Classify(err)
}

// ---- connections -----------------------------------------------------------

// sealSecrets splits a connection into its non-secret document and sealed
// secrets. existing supplies values for secrets left empty (kept on update);
// clear lists secret paths to remove.
func (r *Repo) sealSecrets(name string, cc config.ConnectionConfig, existing map[string]secrets.Sealed, clear []string) (map[string]any, map[string]secrets.Sealed, error) {
	sealed := map[string]secrets.Sealed{}
	// Every secret field present now, plus every one already stored: a stored
	// entry the caller omitted is kept unless it is explicitly cleared.
	paths := cc.SecretFields()
	for p := range existing {
		if !contains(paths, p) {
			paths = append(paths, p)
		}
	}
	for _, p := range paths {
		v := cc.Secret(p)
		switch {
		case v != "":
			if r.keys == nil {
				return nil, nil, ErrNoKey
			}
			s, err := r.keys.Seal(v, aad(name, p))
			if err != nil {
				return nil, nil, err
			}
			sealed[p] = s
		case !contains(clear, p):
			if old, ok := existing[p]; ok {
				sealed[p] = old
			}
		}
	}
	doc, err := ToDoc(cc.WithoutSecrets())
	return doc, sealed, err
}

func (r *Repo) scanConnection(scan func(...any) error, withSecrets bool) (ConnectionRecord, map[string]secrets.Sealed, error) {
	var rec ConnectionRecord
	var typ, cfg, sec string
	var created, updated int64
	if err := scan(&rec.Name, &typ, &rec.Description, &cfg, &sec, &rec.Version, &created, &rec.CreatedBy, &updated, &rec.UpdatedBy); err != nil {
		return rec, nil, err
	}
	rec.CreatedAt, rec.UpdatedAt = ms(created), ms(updated)
	doc, err := DocFromJSON(cfg)
	if err != nil {
		return rec, nil, err
	}
	if err := FromDoc(doc, &rec.Config); err != nil {
		return rec, nil, err
	}
	sealed := map[string]secrets.Sealed{}
	if err := json.Unmarshal([]byte(sec), &sealed); err != nil {
		return rec, nil, err
	}
	for p := range sealed {
		rec.SecretsSet = append(rec.SecretsSet, p)
	}
	sort.Strings(rec.SecretsSet)
	if withSecrets {
		for p, s := range sealed {
			if r.keys == nil {
				return rec, nil, fmt.Errorf("connection %s: %w", rec.Name, ErrNoKey)
			}
			v, err := r.keys.Open(s, aad(rec.Name, p))
			if err != nil {
				return rec, nil, fmt.Errorf("connection %s secret %s: %w", rec.Name, p, err)
			}
			rec.Config.SetSecret(p, v)
		}
	}
	rec.Config.Normalize()
	return rec, sealed, nil
}

const connCols = `name, type, description, config, secrets, version, created_at, created_by, updated_at, updated_by`

// ListConnections returns all connections ordered by name.
func (r *Repo) ListConnections(ctx context.Context, withSecrets bool) ([]ConnectionRecord, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+connCols+` FROM `+r.t("connections")+` ORDER BY name`)
	if err != nil {
		return nil, sqldb.Classify(err)
	}
	defer rows.Close()
	var out []ConnectionRecord
	for rows.Next() {
		rec, _, err := r.scanConnection(rows.Scan, withSecrets)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, sqldb.Classify(rows.Err())
}

// GetConnection returns one connection.
func (r *Repo) GetConnection(ctx context.Context, name string, withSecrets bool) (ConnectionRecord, error) {
	row := r.db.QueryRowContext(ctx, r.q(`SELECT `+connCols+` FROM `+r.t("connections")+` WHERE name = ?`), name)
	rec, _, err := r.scanConnection(row.Scan, withSecrets)
	if errors.Is(err, sql.ErrNoRows) {
		return rec, ErrNotFound
	}
	return rec, err
}

// CreateConnection stores a new connection (cc normalised and validated by the caller).
func (r *Repo) CreateConnection(ctx context.Context, name, description string, cc config.ConnectionConfig, actor string) (ConnectionRecord, error) {
	doc, sealed, err := r.sealSecrets(name, cc, nil, nil)
	if err != nil {
		return ConnectionRecord{}, err
	}
	cfgJSON, _ := DocJSON(doc)
	secJSON, _ := json.Marshal(sealed)
	err = r.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, r.q(`INSERT INTO `+r.t("connections")+` (`+connCols+`)
VALUES (?, ?, ?, ?, ?, 1, `+r.now()+`, ?, `+r.now()+`, ?)`), name, cc.Kind(), description, cfgJSON, string(secJSON), actor, actor)
		if err != nil {
			if isUnique(err) {
				return ErrExists
			}
			return sqldb.Classify(err)
		}
		return r.Audit(ctx, tx, actor, "connection.create", "connection", name, map[string]any{"version": 1, "type": cc.Kind(), "secrets": keysOf(sealed)})
	})
	if err != nil {
		return ConnectionRecord{}, err
	}
	return r.GetConnection(ctx, name, false)
}

// UpdateConnection replaces a connection. Secrets left empty in cc keep their
// stored value; paths in clearSecrets are removed. expectVersion guards
// against lost updates (0 = no check).
func (r *Repo) UpdateConnection(ctx context.Context, name, description string, cc config.ConnectionConfig, clearSecrets []string, expectVersion int64, actor string) (ConnectionRecord, error) {
	err := r.tx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, r.q(`SELECT `+connCols+` FROM `+r.t("connections")+` WHERE name = ?`), name)
		old, sealedOld, err := r.scanConnection(row.Scan, false)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if expectVersion != 0 && old.Version != expectVersion {
			return ErrConflict
		}
		doc, sealed, err := r.sealSecrets(name, cc, sealedOld, clearSecrets)
		if err != nil {
			return err
		}
		cfgJSON, _ := DocJSON(doc)
		secJSON, _ := json.Marshal(sealed)
		res, err := tx.ExecContext(ctx, r.q(`UPDATE `+r.t("connections")+` SET type = ?, description = ?, config = ?, secrets = ?,
  version = version + 1, updated_at = `+r.now()+`, updated_by = ? WHERE name = ? AND version = ?`),
			cc.Kind(), description, cfgJSON, string(secJSON), actor, name, old.Version)
		if err != nil {
			return sqldb.Classify(err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrConflict
		}
		return r.Audit(ctx, tx, actor, "connection.update", "connection", name, map[string]any{
			"version": old.Version + 1, "secretsChanged": changedSecrets(cc, clearSecrets)})
	})
	if err != nil {
		return ConnectionRecord{}, err
	}
	return r.GetConnection(ctx, name, false)
}

// DeleteConnection removes a connection unless a pipeline references it.
func (r *Repo) DeleteConnection(ctx context.Context, name string, expectVersion int64, actor string) error {
	return r.tx(ctx, func(tx *sql.Tx) error {
		users, err := r.pipelinesUsing(ctx, tx, name)
		if err != nil {
			return err
		}
		if len(users) > 0 {
			return fmt.Errorf("%w: referenced by pipelines %v", ErrInUse, users)
		}
		q := `DELETE FROM ` + r.t("connections") + ` WHERE name = ?`
		args := []any{name}
		if expectVersion != 0 {
			q += ` AND version = ?`
			args = append(args, expectVersion)
		}
		res, err := tx.ExecContext(ctx, r.q(q), args...)
		if err != nil {
			return sqldb.Classify(err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			if _, err := r.GetConnection(ctx, name, false); errors.Is(err, ErrNotFound) {
				return ErrNotFound
			}
			return ErrConflict
		}
		return r.Audit(ctx, tx, actor, "connection.delete", "connection", name, nil)
	})
}

// pipelinesUsing lists pipeline ids whose source/destination use connection name.
func (r *Repo) pipelinesUsing(ctx context.Context, tx *sql.Tx, name string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, spec FROM `+r.t("pipelines"))
	if err != nil {
		return nil, sqldb.Classify(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, spec string
		if err := rows.Scan(&id, &spec); err != nil {
			return nil, sqldb.Classify(err)
		}
		doc, err := DocFromJSON(spec)
		if err != nil {
			continue
		}
		for _, k := range []string{"source", "destination"} {
			if m, ok := doc[k].(map[string]any); ok && m["connection"] == name {
				out = append(out, id)
				break
			}
		}
	}
	return out, sqldb.Classify(rows.Err())
}

// ---- pipelines -------------------------------------------------------------

const pipeCols = `id, enabled, description, spec, version, created_at, created_by, updated_at, updated_by`

func scanPipeline(scan func(...any) error) (PipelineRecord, error) {
	var rec PipelineRecord
	var spec string
	var created, updated int64
	if err := scan(&rec.ID, &rec.Enabled, &rec.Description, &spec, &rec.Version, &created, &rec.CreatedBy, &updated, &rec.UpdatedBy); err != nil {
		return rec, err
	}
	rec.CreatedAt, rec.UpdatedAt = ms(created), ms(updated)
	doc, err := DocFromJSON(spec)
	if err != nil {
		return rec, err
	}
	if err := FromDoc(doc, &rec.Spec); err != nil {
		return rec, fmt.Errorf("pipeline %s: %w", rec.ID, err)
	}
	rec.Spec.ID = rec.ID
	rec.Spec.Description = rec.Description
	enabled := rec.Enabled
	rec.Spec.Enabled = &enabled
	rec.Spec.ApplyDefaults()
	return rec, nil
}

// specJSON stores the spec without id/enabled (those are columns).
func specJSON(p config.PipelineConfig) (string, error) {
	p.ID, p.Enabled, p.Description = "", nil, ""
	doc, err := ToDoc(p)
	if err != nil {
		return "", err
	}
	delete(doc, "id")
	delete(doc, "enabled")
	delete(doc, "description")
	return DocJSON(doc)
}

// ListPipelines returns all pipelines ordered by id.
func (r *Repo) ListPipelines(ctx context.Context) ([]PipelineRecord, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+pipeCols+` FROM `+r.t("pipelines")+` ORDER BY id`)
	if err != nil {
		return nil, sqldb.Classify(err)
	}
	defer rows.Close()
	var out []PipelineRecord
	for rows.Next() {
		rec, err := scanPipeline(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, sqldb.Classify(rows.Err())
}

// GetPipeline returns one pipeline.
func (r *Repo) GetPipeline(ctx context.Context, id string) (PipelineRecord, error) {
	rec, err := scanPipeline(r.db.QueryRowContext(ctx, r.q(`SELECT `+pipeCols+` FROM `+r.t("pipelines")+` WHERE id = ?`), id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return rec, ErrNotFound
	}
	return rec, err
}

// CreatePipeline stores a new pipeline (validated by the caller).
func (r *Repo) CreatePipeline(ctx context.Context, p config.PipelineConfig, description, actor string) (PipelineRecord, error) {
	spec, err := specJSON(p)
	if err != nil {
		return PipelineRecord{}, err
	}
	err = r.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, r.q(`INSERT INTO `+r.t("pipelines")+` (`+pipeCols+`)
VALUES (?, ?, ?, ?, 1, `+r.now()+`, ?, `+r.now()+`, ?)`), p.ID, p.IsEnabled(), description, spec, actor, actor)
		if err != nil {
			if isUnique(err) {
				return ErrExists
			}
			return sqldb.Classify(err)
		}
		return r.Audit(ctx, tx, actor, "pipeline.create", "pipeline", p.ID, map[string]any{"version": 1, "enabled": p.IsEnabled()})
	})
	if err != nil {
		return PipelineRecord{}, err
	}
	return r.GetPipeline(ctx, p.ID)
}

// UpdatePipeline replaces a pipeline's spec, enabled flag and description.
func (r *Repo) UpdatePipeline(ctx context.Context, p config.PipelineConfig, description string, expectVersion int64, actor string) (PipelineRecord, error) {
	spec, err := specJSON(p)
	if err != nil {
		return PipelineRecord{}, err
	}
	err = r.tx(ctx, func(tx *sql.Tx) error {
		return r.updatePipelineTx(ctx, tx, p.ID, &spec, p.IsEnabled(), &description, expectVersion, actor, "pipeline.update")
	})
	if err != nil {
		return PipelineRecord{}, err
	}
	return r.GetPipeline(ctx, p.ID)
}

// SetPipelineEnabled toggles a pipeline without touching its spec.
func (r *Repo) SetPipelineEnabled(ctx context.Context, id string, enabled bool, expectVersion int64, actor string) (PipelineRecord, error) {
	action := "pipeline.disable"
	if enabled {
		action = "pipeline.enable"
	}
	err := r.tx(ctx, func(tx *sql.Tx) error {
		return r.updatePipelineTx(ctx, tx, id, nil, enabled, nil, expectVersion, actor, action)
	})
	if err != nil {
		return PipelineRecord{}, err
	}
	return r.GetPipeline(ctx, id)
}

func (r *Repo) updatePipelineTx(ctx context.Context, tx *sql.Tx, id string, spec *string, enabled bool, description *string, expectVersion int64, actor, action string) error {
	var cur int64
	err := tx.QueryRowContext(ctx, r.q(`SELECT version FROM `+r.t("pipelines")+` WHERE id = ?`), id).Scan(&cur)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return sqldb.Classify(err)
	}
	if expectVersion != 0 && cur != expectVersion {
		return ErrConflict
	}
	set := []string{"enabled = ?", "version = version + 1", "updated_at = " + r.now(), "updated_by = ?"}
	args := []any{enabled, actor}
	if spec != nil {
		set = append(set, "spec = ?")
		args = append(args, *spec)
	}
	if description != nil {
		set = append(set, "description = ?")
		args = append(args, *description)
	}
	args = append(args, id, cur)
	res, err := tx.ExecContext(ctx, r.q(`UPDATE `+r.t("pipelines")+` SET `+strings.Join(set, ", ")+` WHERE id = ? AND version = ?`), args...)
	if err != nil {
		return sqldb.Classify(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrConflict
	}
	return r.Audit(ctx, tx, actor, action, "pipeline", id, map[string]any{"version": cur + 1, "enabled": enabled})
}

// DeletePipeline removes a pipeline definition (its run history and
// checkpoint are kept, so re-creating the id resumes incremental sync).
func (r *Repo) DeletePipeline(ctx context.Context, id string, expectVersion int64, actor string) error {
	return r.tx(ctx, func(tx *sql.Tx) error {
		q := `DELETE FROM ` + r.t("pipelines") + ` WHERE id = ?`
		args := []any{id}
		if expectVersion != 0 {
			q += ` AND version = ?`
			args = append(args, expectVersion)
		}
		res, err := tx.ExecContext(ctx, r.q(q), args...)
		if err != nil {
			return sqldb.Classify(err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			if _, err := r.GetPipeline(ctx, id); errors.Is(err, ErrNotFound) {
				return ErrNotFound
			}
			return ErrConflict
		}
		return r.Audit(ctx, tx, actor, "pipeline.delete", "pipeline", id, nil)
	})
}

// ---- helpers ---------------------------------------------------------------

func isUnique(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique") || strings.Contains(msg, "duplicate key") || strings.Contains(msg, "23505")
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func keysOf(m map[string]secrets.Sealed) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func changedSecrets(cc config.ConnectionConfig, cleared []string) []string {
	var out []string
	for _, p := range cc.SecretFields() {
		if cc.Secret(p) != "" {
			out = append(out, p)
		}
	}
	for _, p := range cleared {
		if !contains(out, p) {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}
