package executor

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	"gopkg.in/yaml.v3"
)

// LoadGuardrails reads guardrails.yaml on top of the defaults. A missing
// file yields the defaults (dry-run on).
func LoadGuardrails(path string) (Guardrails, error) {
	g := DefaultGuardrails()
	if path == "" {
		return g, nil
	}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return g, nil
	}
	if err != nil {
		return g, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&g); err != nil && !errors.Is(err, io.EOF) {
		return g, fmt.Errorf("%s: %w", path, err)
	}
	return g, g.Validate()
}
