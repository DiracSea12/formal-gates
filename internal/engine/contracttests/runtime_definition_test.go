package contracttests

import (
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

// runtimeContracts binds a definition to the engine's actual handlers, codecs,
// operations and result contracts without running them.
func runtimeContracts(cd *definition.CompiledDefinition, registry *definition.Registry) error {
	if _, err := workflow.New(workflow.Config{Definition: cd, Registry: registry}); err != nil {
		return err
	}
	return worker.ValidateDefinition(cd)
}

// The built-in definition is the only one a run binds to, so it must be fully
// implemented by this binary.
func TestCurrentDefinitionHasRuntimeImplementations(t *testing.T) {
	cd, err := definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
	if err != nil {
		t.Fatal(err)
	}
	if err := runtimeContracts(cd, definition.WorkflowRegistry()); err != nil {
		t.Fatal(err)
	}
}

func TestDeclaredReferencesStillRequireActualRuntimeContracts(t *testing.T) {
	for _, kind := range []string{"handler", "codec", "operation"} {
		t.Run(kind, func(t *testing.T) {
			original, err := definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
			if err != nil {
				t.Fatal(err)
			}
			registry := definition.WorkflowRegistry()
			for i := range original.Steps {
				step := &original.Steps[i]
				if agent, ok := step.Payload.(definition.CompiledAgentStep); ok {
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
				if host, ok := step.Payload.(definition.CompiledHostActionStep); ok && kind == "operation" {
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
