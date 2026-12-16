package transform

import (
	"errors"
	"fmt"
	"sort"

	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/platform/confutil"
	"github.com/xiidea/eztl/internal/ports"
)

type selectConfig struct {
	Fields  []string `yaml:"fields"`  // keep only these
	Exclude []string `yaml:"exclude"` // or drop these
}

// NewSelect builds a projection: `fields` keeps only the listed fields,
// `exclude` drops the listed fields.
func NewSelect(_ ports.BuildContext, raw map[string]any) (ports.Transformer, error) {
	var c selectConfig
	if err := confutil.Decode(raw, &c); err != nil {
		return nil, err
	}
	if (len(c.Fields) == 0) == (len(c.Exclude) == 0) {
		return nil, errors.New("set exactly one of fields or exclude")
	}
	if len(c.Fields) > 0 {
		keep := make(map[string]struct{}, len(c.Fields))
		for _, f := range c.Fields {
			keep[f] = struct{}{}
		}
		return Func(func(r domain.Record) (bool, error) {
			for k := range r {
				if _, ok := keep[k]; !ok {
					delete(r, k)
				}
			}
			return true, nil
		}), nil
	}
	excl := c.Exclude
	return Func(func(r domain.Record) (bool, error) {
		for _, k := range excl {
			delete(r, k)
		}
		return true, nil
	}), nil
}

type renameConfig struct {
	Mapping map[string]string `yaml:"mapping"` // old -> new
}

// NewRename renames fields. Swaps (a->b, b->a) are handled correctly because
// all values are read before any are written.
func NewRename(_ ports.BuildContext, raw map[string]any) (ports.Transformer, error) {
	var c renameConfig
	if err := confutil.Decode(raw, &c); err != nil {
		return nil, err
	}
	if len(c.Mapping) == 0 {
		return nil, errors.New("mapping is required")
	}
	seen := map[string]string{}
	olds := make([]string, 0, len(c.Mapping))
	for from, to := range c.Mapping {
		if from == "" || to == "" {
			return nil, errors.New("mapping keys and values must be non-empty")
		}
		if prev, dup := seen[to]; dup {
			return nil, fmt.Errorf("fields %q and %q both rename to %q", prev, from, to)
		}
		seen[to] = from
		olds = append(olds, from)
	}
	sort.Strings(olds)
	mapping := c.Mapping
	return Func(func(r domain.Record) (bool, error) {
		type kv struct {
			k string
			v any
		}
		moved := make([]kv, 0, len(olds))
		for _, from := range olds {
			if v, ok := r[from]; ok {
				moved = append(moved, kv{mapping[from], v})
				delete(r, from)
			}
		}
		for _, m := range moved {
			r[m.k] = m.v
		}
		return true, nil
	}), nil
}
