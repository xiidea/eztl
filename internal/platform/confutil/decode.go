// Package confutil decodes free-form adapter config maps into typed structs.
package confutil

import (
	"bytes"
	"fmt"

	"gopkg.in/yaml.v3"
)

// Decode strictly decodes raw into out (unknown keys are errors). Durations
// accept Go syntax such as "500ms" or "1m30s".
func Decode(raw map[string]any, out any) error {
	if raw == nil {
		raw = map[string]any{}
	}
	b, err := yaml.Marshal(raw)
	if err != nil {
		return fmt.Errorf("re-encode config: %w", err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(out); err != nil {
		return fmt.Errorf("invalid config: %w", err)
	}
	return nil
}
