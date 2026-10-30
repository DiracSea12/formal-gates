package facade

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/compiler"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/encoder"
	"formal-gates/internal/engine/persistence"
)

func (f *Facade) ensureDefinitionPayload() error {
	if len(f.definitionPayload) == 0 {
		payload, err := encoder.Encode(f.definition)
		if err != nil {
			return err
		}
		if encoder.Digest(payload) != f.envelope.DefinitionDigest {
			return unsupported("definition payload", f.envelope.DefinitionDigest, encoder.Digest(payload))
		}
		f.definitionPayload = payload
	}
	path := filepath.Join(f.stateDir, "workflow.json")
	stored, err := os.ReadFile(path)
	if err == nil {
		if !bytes.Equal(stored, f.definitionPayload) {
			return unsupported("definition payload", f.envelope.DefinitionDigest, encoder.Digest(stored))
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if len(f.definitionPayload) == 0 || encoder.Digest(f.definitionPayload) != f.envelope.DefinitionDigest {
		return unsupported("definition payload", f.envelope.DefinitionDigest, "unavailable")
	}
	return f.admission.write(func() error { return writeFileAtomic(path, f.definitionPayload, 0600) })
}

func currentDefinitionPayload() ([]byte, error) {
	compiled, err := compiler.Compile(definition.Workflow(), definition.Registry())
	if err != nil {
		return nil, err
	}
	return encoder.Encode(compiled)
}

// ReadRuleDefinition reads the original rule payload for auxiliary consumers.
// It grants no installation admission or workflow write authority.
func ReadRuleDefinition(stateDirectory string) (*compiler.CompiledDefinition, error) {
	env, err := originalEnvelope(stateDirectory)
	if err != nil {
		return nil, err
	}
	resolved, err := resolveDefinitionPayload(stateDirectory, env)
	return resolved.Definition, err
}

func originalEnvelope(stateDir string) (Envelope, error) {
	data, err := atomicfile.ReadFile(filepath.Join(stateDir, "state.json"))
	if err == nil {
		var env Envelope
		err = json.Unmarshal(data, &env)
		return env, err
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return Envelope{}, err
	}
	for _, name := range []string{"terminal-summary.json", terminalIntentName} {
		data, err = atomicfile.ReadFile(filepath.Join(stateDir, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return Envelope{}, err
		}
		var summary struct {
			Envelope Envelope `json:"envelope"`
		}
		err = json.Unmarshal(data, &summary)
		return summary.Envelope, err
	}
	return Envelope{}, err
}

// ruleDefinition is a run's workflow rules and their encoded bytes.
type ruleDefinition struct {
	Definition *compiler.CompiledDefinition
	Payload    []byte
}

// resolveDefinitionPayload binds a run to the built-in definition, the only
// one this binary implements: its envelope and any stored rules must match it
// exactly. Contract tests prove the built-in definition is fully implemented.
func resolveDefinitionPayload(stateDir string, env Envelope) (ruleDefinition, error) {
	if env.Writer != persistence.Writer {
		return ruleDefinition{}, unsupported("writer", persistence.Writer, env.Writer)
	}
	if env.WorkflowDefinitionVersion != definition.WorkflowDefinitionVersion {
		return ruleDefinition{}, unsupported("workflowDefinitionVersion", definition.WorkflowDefinitionVersion, env.WorkflowDefinitionVersion)
	}
	current, err := currentDefinitionPayload()
	if err != nil {
		return ruleDefinition{}, err
	}
	if digest := encoder.Digest(current); env.DefinitionDigest != definition.WorkflowDefinitionDigest || env.DefinitionDigest != digest {
		return ruleDefinition{}, unsupported("definitionDigest", digest, env.DefinitionDigest)
	}
	stored, err := os.ReadFile(filepath.Join(stateDir, "workflow.json"))
	if err == nil && !bytes.Equal(stored, current) {
		return ruleDefinition{}, unsupported("definition payload", env.DefinitionDigest, encoder.Digest(stored))
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return ruleDefinition{}, err
	}
	compiled, err := encoder.Decode(current)
	return ruleDefinition{Definition: compiled, Payload: current}, err
}

// checkStateFormat reads a run's state content with its format's reader.
func checkStateFormat(schema string, content []byte, read func([]byte) error) error {
	if schema != encoder.StateSchemaVersion {
		return unsupported("stateSchemaVersion", encoder.StateSchemaVersion, schema)
	}
	if err := read(content); err != nil {
		return fmt.Errorf("UNSUPPORTED_RUN_VERSION: state format %q: %w", schema, err)
	}
	return nil
}
