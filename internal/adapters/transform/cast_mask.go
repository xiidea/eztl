package transform

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/xiidea/eztl/internal/domain"
	"github.com/xiidea/eztl/internal/platform/confutil"
	"github.com/xiidea/eztl/internal/ports"
)

type castConfig struct {
	Fields  map[string]fieldCast `yaml:"fields"`
	OnError string               `yaml:"on_error"` // fail (default) | null | skip (drop record)
}

type fieldCast struct {
	Type    string `yaml:"type"`    // string | int | float | bool | time
	Default any    `yaml:"default"` // applied when the field is missing or null
	Layout  string `yaml:"layout"`  // time: Go layout, "unix" or "unix_ms"
}

type caster struct {
	field string
	spec  fieldCast
	conv  func(any) (any, error)
	def   any
}

// NewCast coerces field types and fills defaults.
func NewCast(_ ports.BuildContext, raw map[string]any) (ports.Transformer, error) {
	var c castConfig
	if err := confutil.Decode(raw, &c); err != nil {
		return nil, err
	}
	if len(c.Fields) == 0 {
		return nil, errors.New("fields is required")
	}
	if c.OnError == "" {
		c.OnError = "fail"
	}
	if c.OnError != "fail" && c.OnError != "null" && c.OnError != "skip" {
		return nil, fmt.Errorf("on_error must be fail|null|skip, got %q", c.OnError)
	}
	names := make([]string, 0, len(c.Fields))
	for n := range c.Fields {
		names = append(names, n)
	}
	sort.Strings(names)
	casters := make([]caster, 0, len(names))
	for _, n := range names {
		spec := c.Fields[n]
		conv, err := converter(spec)
		if err != nil {
			return nil, fmt.Errorf("fields.%s: %w", n, err)
		}
		cs := caster{field: n, spec: spec, conv: conv}
		if spec.Default != nil {
			if cs.def, err = conv(spec.Default); err != nil {
				return nil, fmt.Errorf("fields.%s.default: %w", n, err)
			}
		}
		casters = append(casters, cs)
	}
	onErr := c.OnError
	return Func(func(r domain.Record) (bool, error) {
		for _, cs := range casters {
			v, ok := r[cs.field]
			if !ok || v == nil {
				if cs.def != nil {
					r[cs.field] = cs.def
				}
				continue
			}
			out, err := cs.conv(v)
			if err != nil {
				switch onErr {
				case "null":
					r[cs.field] = cs.def
					continue
				case "skip":
					return false, nil
				}
				return false, fmt.Errorf("cast %s to %s: %w", cs.field, cs.spec.Type, err)
			}
			r[cs.field] = out
		}
		return true, nil
	}), nil
}

func converter(spec fieldCast) (func(any) (any, error), error) {
	switch strings.ToLower(spec.Type) {
	case "string":
		return func(v any) (any, error) { return toString(v), nil }, nil
	case "int", "integer":
		return func(v any) (any, error) { return toInt(v) }, nil
	case "float", "double", "number":
		return func(v any) (any, error) { return toFloat(v) }, nil
	case "bool", "boolean":
		return func(v any) (any, error) { return toBool(v) }, nil
	case "time", "timestamp":
		layout := spec.Layout
		return func(v any) (any, error) {
			t, err := toTime(v, layout)
			if err != nil {
				return nil, err
			}
			return t.UTC().Truncate(time.Microsecond), nil
		}, nil
	}
	return nil, fmt.Errorf("unknown type %q (string|int|float|bool|time)", spec.Type)
}

type maskConfig struct {
	Fields      []string `yaml:"fields"`
	Strategy    string   `yaml:"strategy"`    // redact (default) | hash | partial
	Replacement string   `yaml:"replacement"` // redact: replacement text (default "****")
	Salt        string   `yaml:"salt"`        // hash: HMAC-SHA256 key (recommended; supply via env)
	KeepLast    int      `yaml:"keep_last"`   // partial: visible trailing characters (default 4)
}

// NewMask redacts, hashes (deterministic, joinable) or partially masks fields.
func NewMask(_ ports.BuildContext, raw map[string]any) (ports.Transformer, error) {
	var c maskConfig
	if err := confutil.Decode(raw, &c); err != nil {
		return nil, err
	}
	if len(c.Fields) == 0 {
		return nil, errors.New("fields is required")
	}
	if c.Replacement == "" {
		c.Replacement = "****"
	}
	if c.KeepLast == 0 {
		c.KeepLast = 4
	}
	var fn func(string) string
	switch c.Strategy {
	case "", "redact":
		fn = func(string) string { return c.Replacement }
	case "hash":
		salt := []byte(c.Salt)
		fn = func(s string) string {
			if len(salt) == 0 {
				sum := sha256.Sum256([]byte(s))
				return hex.EncodeToString(sum[:])
			}
			m := hmac.New(sha256.New, salt)
			m.Write([]byte(s))
			return hex.EncodeToString(m.Sum(nil))
		}
	case "partial":
		keep := c.KeepLast
		fn = func(s string) string {
			rs := []rune(s)
			if len(rs) <= keep {
				return strings.Repeat("*", len(rs))
			}
			return strings.Repeat("*", len(rs)-keep) + string(rs[len(rs)-keep:])
		}
	default:
		return nil, fmt.Errorf("strategy must be redact|hash|partial, got %q", c.Strategy)
	}
	fields := c.Fields
	return Func(func(r domain.Record) (bool, error) {
		for _, f := range fields {
			if v, ok := r[f]; ok && v != nil {
				r[f] = fn(toString(v))
			}
		}
		return true, nil
	}), nil
}
