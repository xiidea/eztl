package transform

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/platform/confutil"
	"github.com/xiidea/eztl/internal/ports"
)

type filterConfig struct {
	Mode   string       `yaml:"mode"`   // all (AND, default) | any (OR)
	Action string       `yaml:"action"` // keep (default): keep matching records | drop: drop matching records
	Rules  []ruleConfig `yaml:"rules"`
}

type ruleConfig struct {
	Field  string `yaml:"field"`
	Op     string `yaml:"op"`
	Value  any    `yaml:"value"`
	Values []any  `yaml:"values"`
}

type predicate func(domain.Record) bool

// NewFilter builds a rule-based filter.
//
// Ops: eq, ne, gt, gte, lt, lte, in, not_in, exists, not_exists, is_null,
// not_null, contains, prefix, suffix, regex. Comparisons are type-aware
// (numbers, strings, times); incomparable values never match.
func NewFilter(_ ports.BuildContext, raw map[string]any) (ports.Transformer, error) {
	var c filterConfig
	if err := confutil.Decode(raw, &c); err != nil {
		return nil, err
	}
	if c.Mode == "" {
		c.Mode = "all"
	}
	if c.Action == "" {
		c.Action = "keep"
	}
	if c.Mode != "all" && c.Mode != "any" {
		return nil, fmt.Errorf("mode must be all|any, got %q", c.Mode)
	}
	if c.Action != "keep" && c.Action != "drop" {
		return nil, fmt.Errorf("action must be keep|drop, got %q", c.Action)
	}
	if len(c.Rules) == 0 {
		return nil, errors.New("at least one rule is required")
	}
	preds := make([]predicate, len(c.Rules))
	for i, r := range c.Rules {
		p, err := buildPredicate(r)
		if err != nil {
			return nil, fmt.Errorf("rules[%d]: %w", i, err)
		}
		preds[i] = p
	}
	anyMode := c.Mode == "any"
	keepMatching := c.Action == "keep"
	return Func(func(r domain.Record) (bool, error) {
		match := !anyMode
		for _, p := range preds {
			if p(r) == anyMode {
				match = anyMode
				break
			}
		}
		return match == keepMatching, nil
	}), nil
}

func buildPredicate(r ruleConfig) (predicate, error) {
	if r.Field == "" {
		return nil, errors.New("field is required")
	}
	f := r.Field
	cmp := func(test func(int) bool) predicate {
		return func(rec domain.Record) bool {
			v, ok := rec[f]
			if !ok || v == nil {
				return false
			}
			c, ok := compare(v, r.Value)
			return ok && test(c)
		}
	}
	switch strings.ToLower(r.Op) {
	case "eq":
		return func(rec domain.Record) bool { return equal(rec[f], r.Value) }, nil
	case "ne":
		return func(rec domain.Record) bool { return !equal(rec[f], r.Value) }, nil
	case "gt":
		return cmp(func(c int) bool { return c > 0 }), nil
	case "gte":
		return cmp(func(c int) bool { return c >= 0 }), nil
	case "lt":
		return cmp(func(c int) bool { return c < 0 }), nil
	case "lte":
		return cmp(func(c int) bool { return c <= 0 }), nil
	case "in", "not_in":
		if len(r.Values) == 0 {
			return nil, errors.New("values is required for in/not_in")
		}
		neg := r.Op == "not_in"
		return func(rec domain.Record) bool {
			v := rec[f]
			for _, want := range r.Values {
				if equal(v, want) {
					return !neg
				}
			}
			return neg
		}, nil
	case "exists":
		return func(rec domain.Record) bool { _, ok := rec[f]; return ok }, nil
	case "not_exists":
		return func(rec domain.Record) bool { _, ok := rec[f]; return !ok }, nil
	case "is_null":
		return func(rec domain.Record) bool { return rec[f] == nil }, nil
	case "not_null":
		return func(rec domain.Record) bool { return rec[f] != nil }, nil
	case "contains", "prefix", "suffix":
		s, ok := r.Value.(string)
		if !ok {
			return nil, fmt.Errorf("%s needs a string value", r.Op)
		}
		test := map[string]func(string, string) bool{
			"contains": strings.Contains, "prefix": strings.HasPrefix, "suffix": strings.HasSuffix,
		}[r.Op]
		return func(rec domain.Record) bool {
			v, ok := rec[f]
			return ok && v != nil && test(toString(v), s)
		}, nil
	case "regex":
		s, ok := r.Value.(string)
		if !ok {
			return nil, errors.New("regex needs a string value")
		}
		re, err := regexp.Compile(s)
		if err != nil {
			return nil, fmt.Errorf("regex: %w", err)
		}
		return func(rec domain.Record) bool {
			v, ok := rec[f]
			return ok && v != nil && re.MatchString(toString(v))
		}, nil
	}
	return nil, fmt.Errorf("unknown op %q", r.Op)
}
