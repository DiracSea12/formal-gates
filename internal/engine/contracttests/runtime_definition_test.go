package contracttests

import (
	"testing"

	"formal-gates/internal/engine/compiler"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/worker"
)

// runtimeContracts binds a definition to the engine's actual handlers, codecs,
// operations and result contracts without running them.
func runtimeContracts(cd *compiler.CompiledDefinition, registry *compiler.Registry) error {
	if err := compiler.ValidateCompiled(cd, registry); err != nil {
		return err
	}
	if err := protocol.ValidateRuntimeDefinition(cd, registry); err != nil {
		return err
	}
	return worker.ValidateDefinition(cd)
}

// The built-in definition is the only one a run binds to, so it must be fully
// implemented by this binary.
func TestCurrentDefinitionHasRuntimeImplementations(t *testing.T) {
	cd, err := compiler.Compile(definition.Workflow(), definition.Registry())
	if err != nil {
		t.Fatal(err)
	}
	if err := runtimeContracts(cd, definition.Registry()); err != nil {
		t.Fatal(err)
	}
}

func TestDeclaredReferencesStillRequireActualRuntimeContracts(t *testing.T) {
	for _, kind := range []string{"handler", "codec", "operation"} {
		t.Run(kind, func(t *testing.T) {
			original, err := compiler.Compile(definition.Workflow(), definition.Registry())
			if err != nil {
				t.Fatal(err)
			}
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
			if err := runtimeContracts(original, registry); err == nil {
				t.Fatal("unimplemented runtime contract accepted")
			}
		})
	}
}
