// Package definitions stores connection and pipeline definitions in the state
// database (the admin API's source of truth) and serves them to workers.
//
// Definitions are kept in their YAML-compatible document form (durations as
// "30s", adapter options inline), serialised as JSON. Decoding always goes
// through the same strict YAML decoder as config files, so a definition saved
// through the API is interpreted exactly like the same definition in a file.
package definitions

import (
	"bytes"
	"encoding/json"
	"fmt"

	"gopkg.in/yaml.v3"
)

// ToDoc converts a config struct into its YAML-shaped document form.
func ToDoc(v any) (map[string]any, error) {
	b, err := yaml.Marshal(v)
	if err != nil {
		return nil, err
	}
	out := map[string]any{}
	if err := yaml.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return normalize(out).(map[string]any), nil
}

// FromDoc strictly decodes a document into out (unknown keys are errors).
func FromDoc(doc map[string]any, out any) error {
	b, err := yaml.Marshal(doc)
	if err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("invalid definition: %w", err)
	}
	return nil
}

// DocJSON / DocFromJSON are the storage encoding.
func DocJSON(doc map[string]any) (string, error) {
	b, err := json.Marshal(doc)
	return string(b), err
}

func DocFromJSON(s string) (map[string]any, error) {
	doc := map[string]any{}
	if err := json.Unmarshal([]byte(s), &doc); err != nil {
		return nil, err
	}
	return doc, nil
}

// normalize turns yaml's map[any]any (nested) into JSON-compatible maps.
func normalize(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			x[k] = normalize(e)
		}
		return x
	case map[any]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			m[fmt.Sprint(k)] = normalize(e)
		}
		return m
	case []any:
		for i, e := range x {
			x[i] = normalize(e)
		}
	}
	return v
}
