package compatibility_test

import (
	"bytes"
	"strings"
	"testing"

	"formal-gates/internal/engine/authoring"
	"formal-gates/internal/engine/compatibility"
	"formal-gates/internal/engine/compiler"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/encoder"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/worker"
)

func definitionFixture(t *testing.T) (*compiler.CompiledDefinition, []byte) {
	t.Helper()
	cd, err := compiler.Compile(definition.Workflow(), definition.Registry())
	if err != nil {
		t.Fatal(err)
	}
	data, err := encoder.Encode(cd)
	if err != nil {
		t.Fatal(err)
	}
	return cd, data
}

func runtimeSupport(cd *compiler.CompiledDefinition) error {
	if err := protocol.ValidateRuntimeDefinition(cd, definition.Registry()); err != nil {
		return err
	}
	return worker.ValidateDefinition(cd)
}

func TestDifferentDefinitionPayloadIsRejected(t *testing.T) {
	original, current := definitionFixture(t)
	original.Version = "original-rule-label"
	for i := range original.Steps {
		original.Steps[i].Header.DefinitionVersion = original.Version
	}
	for _, step := range original.Steps {
		if _, ok := step.Payload.(compiler.CompiledLocalStep); ok {
			extra := step
			extra.Header.ID = "entry.extra"
			extra.Header.Ordinal = len(original.Steps) + 1
			extra.Header.Dependencies = []authoring.StepID{step.Header.ID}
			original.Steps = append(original.Steps, extra)
			break
		}
	}
	payload, err := encoder.Encode(original)
	if err != nil {
		t.Fatal(err)
	}
	_, err = compatibility.Resolve(compatibility.Definition{Version: string(original.Version), Digest: encoder.Digest(payload), Payload: payload, Current: current}, definition.Registry(), runtimeSupport)
	if err == nil || !strings.Contains(err.Error(), "UNSUPPORTED_RUN_VERSION") {
		t.Fatal("different original graph was accepted", err)
	}
	if _, err := compatibility.Resolve(compatibility.Definition{Version: string(original.Version), Digest: encoder.Digest(payload), Current: current}, definition.Registry(), runtimeSupport); err == nil || !strings.Contains(err.Error(), "UNSUPPORTED_RUN_VERSION") {
		t.Fatal("different graph was reconstructed", err)
	}
}

func TestDifferentDefinitionVersionIsNotProjected(t *testing.T) {
	original, current := definitionFixture(t)
	original.Version = "original-rule-label"
	for i := range original.Steps {
		original.Steps[i].Header.DefinitionVersion = original.Version
	}
	payload, err := encoder.Encode(original)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := compatibility.Resolve(compatibility.Definition{Version: string(original.Version), Digest: encoder.Digest(payload), Current: current}, definition.Registry(), runtimeSupport); err == nil || !strings.Contains(err.Error(), "UNSUPPORTED_RUN_VERSION") {
		t.Fatal("different version was projected", err)
	}
}

func TestDeclaredReferencesStillRequireActualRuntimeContracts(t *testing.T) {
	for _, kind := range []string{"handler", "codec", "operation", "unknown-field"} {
		t.Run(kind, func(t *testing.T) {
			original, _ := definitionFixture(t)
			registry := definition.Registry()
			for i := range original.Steps {
				step := &original.Steps[i]
				if agent, ok := step.Payload.(compiler.CompiledAgentStep); ok {
					if kind == "handler" {
						agent.Handler = "engine.unimplemented"
						step.Payload = agent
						_ = registry.RegisterHandler(agent.Handler, step.Header.Runner)
						break
					}
					if kind == "codec" {
						step.IO.InputCodec = "codec.unimplemented"
						_ = registry.RegisterCodec(step.IO.InputCodec)
						break
					}
				}
				if host, ok := step.Payload.(compiler.CompiledHostActionStep); ok && kind == "operation" {
					host.Operation = "op.unimplemented"
					step.Payload = host
					_ = registry.RegisterOperation(host.Operation)
					break
				}
			}
			payload, err := encoder.Encode(original)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "unknown-field" {
				payload = bytes.Replace(payload, []byte(`"version":`), []byte(`"unknownRule":true,"version":`), 1)
			}
			_, err = compatibility.Resolve(compatibility.Definition{Version: string(original.Version), Digest: encoder.Digest(payload), Payload: payload, Current: payload}, registry, runtimeSupport)
			if err == nil || !strings.Contains(err.Error(), "UNSUPPORTED_RUN_VERSION") {
				t.Fatal("unimplemented runtime contract accepted", err)
			}
		})
	}
}
