package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
)

func (f *Application) ensureDefinitionPayload() error {
	if len(f.definitionPayload) == 0 {
		payload, err := definition.Encode(f.definition)
		if err != nil {
			return err
		}
		if definition.Digest(payload) != f.envelope.DefinitionDigest {
			return unsupported("definition payload", f.envelope.DefinitionDigest, definition.Digest(payload))
		}
		f.definitionPayload = payload
	}
	path := filepath.Join(f.stateDir, "workflow.json")
	stored, err := os.ReadFile(path)
	if err == nil {
		if !bytes.Equal(stored, f.definitionPayload) {
			return unsupported("definition payload", f.envelope.DefinitionDigest, definition.Digest(stored))
		}
		return nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if len(f.definitionPayload) == 0 || definition.Digest(f.definitionPayload) != f.envelope.DefinitionDigest {
		return unsupported("definition payload", f.envelope.DefinitionDigest, "unavailable")
	}
	return f.admission.write(func() error { return writeFileAtomic(path, f.definitionPayload, 0600) })
}

func originalEnvelope(stateDir string) (Envelope, error) {
	path, data, err := readRunEvidence(stateDir, true)
	if err != nil {
		return Envelope{}, err
	}
	if filepath.Base(path) == "state.json" {
		var env Envelope
		err = json.Unmarshal(data, &env)
		return env, err
	}
	var summary struct {
		Envelope Envelope `json:"envelope"`
	}
	err = json.Unmarshal(data, &summary)
	return summary.Envelope, err
}

// ruleDefinition is a run's workflow rules and their encoded bytes.
type ruleDefinition struct {
	Definition *definition.CompiledDefinition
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
	compiled, err := definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
	if err != nil {
		return ruleDefinition{}, err
	}
	current, err := definition.Encode(compiled)
	if err != nil {
		return ruleDefinition{}, err
	}
	if digest := definition.Digest(current); env.DefinitionDigest != definition.WorkflowDefinitionDigest || env.DefinitionDigest != digest {
		return ruleDefinition{}, unsupported("definitionDigest", digest, env.DefinitionDigest)
	}
	stored, err := os.ReadFile(filepath.Join(stateDir, "workflow.json"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return ruleDefinition{}, err
	}
	if err == nil && !bytes.Equal(stored, current) {
		return ruleDefinition{}, unsupported("definition payload", env.DefinitionDigest, definition.Digest(stored))
	}
	return ruleDefinition{Definition: compiled, Payload: current}, nil
}

func checkStateFormat(schema string, err error) error {
	if err != nil {
		return fmt.Errorf("%s: state format %q: %w", persistence.UnsupportedRunVersionCode, schema, err)
	}
	return nil
}
