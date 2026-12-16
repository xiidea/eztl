package definitions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/xiidea/eztl/internal/adapters/sqldb"
	"github.com/xiidea/eztl/internal/config"
	"github.com/xiidea/eztl/internal/platform/secrets"
)

// SecretRecord is a named secret's metadata. The value is never part of it.
type SecretRecord struct {
	Name        string    `json:"name"`
	Description string    `json:"description"`
	Version     int64     `json:"version"`
	CreatedAt   time.Time `json:"createdAt"`
	CreatedBy   string    `json:"createdBy"`
	UpdatedAt   time.Time `json:"updatedAt"`
	UpdatedBy   string    `json:"updatedBy"`
}

// secretRefRe matches ${secret:name} references in pipeline specs. It never
// collides with ${ENV} interpolation, which requires an identifier then '}' or ':-'.
var secretRefRe = regexp.MustCompile(`\$\{secret:([a-z0-9][a-z0-9_-]{0,62})\}`)

// SecretRef renders a reference to a named secret.
func SecretRef(name string) string { return "${secret:" + name + "}" }

func secretAAD(name string) string { return "secret:" + name }

const secretCols = `name, description, version, created_at, created_by, updated_at, updated_by`

func scanSecret(scan func(...any) error) (SecretRecord, error) {
	var s SecretRecord
	var created, updated int64
	err := scan(&s.Name, &s.Description, &s.Version, &created, &s.CreatedBy, &updated, &s.UpdatedBy)
	s.CreatedAt, s.UpdatedAt = ms(created), ms(updated)
	return s, err
}

// ListSecrets returns metadata of all named secrets, ordered by name.
func (r *Repo) ListSecrets(ctx context.Context) ([]SecretRecord, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+secretCols+` FROM `+r.t("secrets")+` ORDER BY name`)
	if err != nil {
		return nil, sqldb.Classify(err)
	}
	defer rows.Close()
	out := []SecretRecord{}
	for rows.Next() {
		s, err := scanSecret(rows.Scan)
		if err != nil {
			return nil, sqldb.Classify(err)
		}
		out = append(out, s)
	}
	return out, sqldb.Classify(rows.Err())
}

// GetSecret returns one secret's metadata.
func (r *Repo) GetSecret(ctx context.Context, name string) (SecretRecord, error) {
	s, err := scanSecret(r.db.QueryRowContext(ctx, r.q(`SELECT `+secretCols+` FROM `+r.t("secrets")+` WHERE name = ?`), name).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return s, ErrNotFound
	}
	return s, sqldb.Classify(err)
}

func (r *Repo) sealValue(name, value string) (string, error) {
	if r.keys == nil {
		return "", ErrNoKey
	}
	sealed, err := r.keys.Seal(value, secretAAD(name))
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(sealed)
	return string(b), err
}

// CreateSecret stores a new named secret.
func (r *Repo) CreateSecret(ctx context.Context, name, description, value, actor string) (SecretRecord, error) {
	if !config.ValidName(name) {
		return SecretRecord{}, fmt.Errorf("invalid secret name %q", name)
	}
	if value == "" {
		return SecretRecord{}, errors.New("a value is required")
	}
	sealed, err := r.sealValue(name, value)
	if err != nil {
		return SecretRecord{}, err
	}
	err = r.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, r.q(`INSERT INTO `+r.t("secrets")+` (name, description, value, version, created_at, created_by, updated_at, updated_by)
VALUES (?, ?, ?, 1, `+r.now()+`, ?, `+r.now()+`, ?)`), name, description, sealed, actor, actor)
		if err != nil {
			if isUnique(err) {
				return ErrExists
			}
			return sqldb.Classify(err)
		}
		return r.Audit(ctx, tx, actor, "secret.create", "secret", name, map[string]any{"version": 1})
	})
	if err != nil {
		return SecretRecord{}, err
	}
	return r.GetSecret(ctx, name)
}

// UpdateSecret changes the description and, when value is non-empty, rotates
// the value. Bumping the definitions revision makes workers reload pipelines
// that reference it.
func (r *Repo) UpdateSecret(ctx context.Context, name, description, value string, expectVersion int64, actor string) (SecretRecord, error) {
	err := r.tx(ctx, func(tx *sql.Tx) error {
		var cur int64
		err := tx.QueryRowContext(ctx, r.q(`SELECT version FROM `+r.t("secrets")+` WHERE name = ?`), name).Scan(&cur)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return sqldb.Classify(err)
		}
		if expectVersion != 0 && cur != expectVersion {
			return ErrConflict
		}
		set, args := "description = ?", []any{description}
		if value != "" {
			sealed, err := r.sealValue(name, value)
			if err != nil {
				return err
			}
			set, args = set+", value = ?", append(args, sealed)
		}
		args = append(args, actor, name, cur)
		res, err := tx.ExecContext(ctx, r.q(`UPDATE `+r.t("secrets")+` SET `+set+`, version = version + 1, updated_at = `+r.now()+`, updated_by = ?
WHERE name = ? AND version = ?`), args...)
		if err != nil {
			return sqldb.Classify(err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrConflict
		}
		return r.Audit(ctx, tx, actor, "secret.update", "secret", name, map[string]any{"version": cur + 1, "rotated": value != ""})
	})
	if err != nil {
		return SecretRecord{}, err
	}
	return r.GetSecret(ctx, name)
}

// DeleteSecret removes a secret no pipeline references.
func (r *Repo) DeleteSecret(ctx context.Context, name string, expectVersion int64, actor string) error {
	return r.tx(ctx, func(tx *sql.Tx) error {
		users, err := r.secretUsersTx(ctx, tx, name)
		if err != nil {
			return err
		}
		if len(users) > 0 {
			return fmt.Errorf("%w: referenced by pipelines %v", ErrInUse, users)
		}
		q, args := `DELETE FROM `+r.t("secrets")+` WHERE name = ?`, []any{name}
		if expectVersion != 0 {
			q, args = q+` AND version = ?`, append(args, expectVersion)
		}
		res, err := tx.ExecContext(ctx, r.q(q), args...)
		if err != nil {
			return sqldb.Classify(err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			if _, err := r.GetSecret(ctx, name); errors.Is(err, ErrNotFound) {
				return ErrNotFound
			}
			return ErrConflict
		}
		return r.Audit(ctx, tx, actor, "secret.delete", "secret", name, nil)
	})
}

// SecretUsage maps secret name -> pipeline ids referencing it.
func (r *Repo) SecretUsage(ctx context.Context) (map[string][]string, error) {
	pipes, err := r.ListPipelines(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, p := range pipes {
		for _, name := range SecretRefs(p.Spec) {
			out[name] = append(out[name], p.ID)
		}
	}
	return out, nil
}

func (r *Repo) secretUsersTx(ctx context.Context, tx *sql.Tx, name string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, spec FROM `+r.t("pipelines")+` ORDER BY id`)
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
		if strings.Contains(spec, SecretRef(name)) {
			out = append(out, id)
		}
	}
	return out, sqldb.Classify(rows.Err())
}

// SecretValues decrypts every named secret (workers, validation, preview).
func (r *Repo) SecretValues(ctx context.Context) (map[string]string, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT name, value FROM `+r.t("secrets"))
	if err != nil {
		return nil, sqldb.Classify(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var name, raw string
		if err := rows.Scan(&name, &raw); err != nil {
			return nil, sqldb.Classify(err)
		}
		if r.keys == nil {
			return nil, ErrNoKey
		}
		var sealed secrets.Sealed
		if err := json.Unmarshal([]byte(raw), &sealed); err != nil {
			return nil, fmt.Errorf("secret %s: %w", name, err)
		}
		v, err := r.keys.Open(sealed, secretAAD(name))
		if err != nil {
			return nil, fmt.Errorf("secret %s: %w", name, err)
		}
		out[name] = v
	}
	return out, sqldb.Classify(rows.Err())
}

// SecretRefs lists the named secrets a pipeline references, sorted.
func SecretRefs(p config.PipelineConfig) []string {
	seen := map[string]bool{}
	var walk func(any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			for _, m := range secretRefRe.FindAllStringSubmatch(x, -1) {
				seen[m[1]] = true
			}
		case map[string]any:
			for _, e := range x {
				walk(e)
			}
		case []any:
			for _, e := range x {
				walk(e)
			}
		}
	}
	walk(p.Source.Options)
	walk(p.Destination.Options)
	for _, t := range p.Transforms {
		walk(t.Options)
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// ResolveSecretRefs returns a copy of p with every ${secret:name} replaced by
// its value. The stored spec is never modified.
func ResolveSecretRefs(p config.PipelineConfig, values map[string]string) (config.PipelineConfig, error) {
	var missing []string
	var resolve func(any) any
	resolve = func(v any) any {
		switch x := v.(type) {
		case string:
			return secretRefRe.ReplaceAllStringFunc(x, func(ref string) string {
				name := secretRefRe.FindStringSubmatch(ref)[1]
				val, ok := values[name]
				if !ok {
					missing = append(missing, name)
				}
				return val
			})
		case map[string]any:
			out := make(map[string]any, len(x))
			for k, e := range x {
				out[k] = resolve(e)
			}
			return out
		case []any:
			out := make([]any, len(x))
			for i, e := range x {
				out[i] = resolve(e)
			}
			return out
		}
		return v
	}
	p.Source.Options = resolve(p.Source.Options).(map[string]any)
	p.Destination.Options = resolve(p.Destination.Options).(map[string]any)
	ts := make([]config.PluginConfig, len(p.Transforms))
	for i, t := range p.Transforms {
		t.Options = resolve(t.Options).(map[string]any)
		ts[i] = t
	}
	p.Transforms = ts
	if len(missing) > 0 {
		sort.Strings(missing)
		return p, fmt.Errorf("unknown secret(s) %s; create them under Secrets", strings.Join(dedupe(missing), ", "))
	}
	return p, nil
}

func dedupe(xs []string) []string {
	var out []string
	for i, x := range xs {
		if i == 0 || x != xs[i-1] {
			out = append(out, x)
		}
	}
	return out
}
