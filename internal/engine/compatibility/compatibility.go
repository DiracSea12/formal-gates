// Package compatibility resolves original rule payloads against executable
// contracts. It has no I/O, installation authority, writer or scheduler.
package compatibility

import (
	"fmt"

	"formal-gates/internal/engine/compiler"
	"formal-gates/internal/engine/encoder"
)

type Definition struct {
	Version string
	Digest  string
	Payload []byte
	Current []byte
}

type Resolved struct {
	Definition *compiler.CompiledDefinition
	Payload    []byte
}

func unsupported(format string, values ...any) error {
	return fmt.Errorf("UNSUPPORTED_RUN_VERSION: "+format, values...)
}

// Resolve validates an original payload against the current exact definition.
func Resolve(input Definition, registry *compiler.Registry, validate func(*compiler.CompiledDefinition) error) (Resolved, error) {
	if validate == nil {
		return Resolved{}, unsupported("runtime contract verifier is unavailable")
	}
	current, err := encoder.Decode(input.Current)
	if err != nil {
		return Resolved{}, unsupported("current definition reader: %v", err)
	}
	if input.Version != string(current.Version) || input.Digest != encoder.Digest(input.Current) {
		return Resolved{}, unsupported("definition does not match the current runtime")
	}
	payload := input.Payload
	if len(payload) == 0 {
		payload = input.Current
	}
	if input.Digest == "" || encoder.Digest(payload) != input.Digest {
		return Resolved{}, unsupported("original definition payload is unavailable or does not match %s", input.Digest)
	}
	original, err := encoder.Decode(payload)
	if err != nil {
		return Resolved{}, unsupported("original definition reader: %v", err)
	}
	if string(original.Version) != input.Version {
		return Resolved{}, unsupported("original definition version %q differs from its envelope %q", original.Version, input.Version)
	}
	if err := compiler.ValidateCompiled(original, registry); err != nil {
		return Resolved{}, unsupported("original definition capability: %v", err)
	}
	if err := validate(original); err != nil {
		return Resolved{}, unsupported("runtime definition capability: %v", err)
	}
	return Resolved{Definition: original, Payload: append([]byte(nil), payload...)}, nil
}

// CheckState delegates format and business interpretation to its existing
// owner. Missing readers are concrete capability gaps, not release labels.
func CheckState(schema string, raw []byte, readers map[string]func([]byte) error) error {
	reader := readers[schema]
	if reader == nil {
		return unsupported("state format %q has no reader", schema)
	}
	if err := reader(raw); err != nil {
		return unsupported("state format %q: %v", schema, err)
	}
	return nil
}
