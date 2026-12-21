// Package schema holds the JSON Schema of a code bundle's manifest, arena-bundle.json (arena plan P2.8 D3, D25,
// T01), and checks a manifest against it. It is what a service that must never open a bundle checks a declared
// manifest with (arena's artifacts, D1, TM2, TM8): it imports no archive, compression or process package, and reads
// nothing but the JSON it is given. The agent's reader checks the real manifest with bundle.ParseManifest, which
// this schema follows.
package schema

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// JSON is manifest.schema.json.
//
//go:embed manifest.schema.json
var JSON []byte

// MaxBytes is the largest manifest a reader takes (the bundle format's limit, D25).
const MaxBytes = 64 << 10

var compiled = sync.OnceValues(func() (*jsonschema.Schema, error) {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(JSON))
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("manifest.schema.json", doc); err != nil {
		return nil, err
	}
	return c.Compile("manifest.schema.json")
})

// Check checks a manifest's JSON against the schema: one JSON object, at most MaxBytes, nothing after it.
func Check(manifest []byte) error {
	if len(manifest) > MaxBytes {
		return fmt.Errorf("manifest: %d bytes, at most %d", len(manifest), MaxBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(manifest))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("manifest: %w", err)
	}
	if dec.More() {
		return fmt.Errorf("manifest: data after the object")
	}
	if _, err := dec.Token(); err == nil {
		return fmt.Errorf("manifest: data after the object")
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(manifest))
	if err != nil {
		return fmt.Errorf("manifest: %w", err)
	}
	s, err := compiled()
	if err != nil {
		return fmt.Errorf("manifest schema: %w", err)
	}
	if err := s.Validate(doc); err != nil {
		return fmt.Errorf("manifest: %w", err)
	}
	return nil
}
