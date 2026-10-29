package facade

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/compatibility"
	"formal-gates/internal/engine/compiler"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/encoder"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/worker"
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

func resolveDefinitionPayload(stateDir string, env Envelope) (compatibility.Resolved, error) {
	if env.Writer != persistence.Writer {
		return compatibility.Resolved{}, unsupported("writer", persistence.Writer, env.Writer)
	}
	if env.WorkflowDefinitionVersion != definition.WorkflowDefinitionVersion {
		return compatibility.Resolved{}, unsupported("workflowDefinitionVersion", definition.WorkflowDefinitionVersion, env.WorkflowDefinitionVersion)
	}
	if env.DefinitionDigest != definition.WorkflowDefinitionDigest {
		return compatibility.Resolved{}, unsupported("definitionDigest", definition.WorkflowDefinitionDigest, env.DefinitionDigest)
	}
	current, err := currentDefinitionPayload()
	if err != nil {
		return compatibility.Resolved{}, err
	}
	payload, err := os.ReadFile(filepath.Join(stateDir, "workflow.json"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return compatibility.Resolved{}, err
	}
	return compatibility.Resolve(compatibility.Definition{Version: env.WorkflowDefinitionVersion, Digest: env.DefinitionDigest, Payload: payload, Current: current}, definition.Registry(), func(cd *compiler.CompiledDefinition) error {
		if err := protocol.ValidateRuntimeDefinition(cd, definition.Registry()); err != nil {
			return err
		}
		return worker.ValidateDefinition(cd)
	})
}
