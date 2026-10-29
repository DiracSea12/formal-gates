package protocol

import (
	"fmt"

	"formal-gates/internal/engine/authoring"
	"formal-gates/internal/engine/compiler"
)

func (e *Engine) validateDefinitionBindings(state *State) error {
	if state.DefinitionVersion != e.cfg.Definition.Version {
		return fmt.Errorf("state definition %q differs from adopted definition %q", state.DefinitionVersion, e.cfg.Definition.Version)
	}
	if !state.Phase.Valid() {
		return fmt.Errorf("unsupported run phase %q", state.Phase)
	}
	steps := make(map[authoring.StepID]compiler.CompiledStep, len(e.cfg.Definition.Steps))
	for _, step := range e.cfg.Definition.Steps {
		steps[step.Header.ID] = step
	}
	for _, id := range state.Completed {
		if _, ok := steps[id]; !ok {
			return fmt.Errorf("completed step %q is absent from the adopted definition", id)
		}
	}
	for task := range state.Tasks {
		if _, ok := steps[task.Step]; !ok {
			return fmt.Errorf("task step %q is absent from the adopted definition", task.Step)
		}
	}
	for id, pending := range state.PendingActions {
		step, ok := steps[pending.Task.Step]
		if !ok {
			return fmt.Errorf("pending action %q step %q is unavailable", id, pending.Task.Step)
		}
		if _, ok := step.Payload.(compiler.CompiledAgentStep); !ok {
			return fmt.Errorf("pending worker %q has no agent contract", id)
		}
	}
	for id, intent := range state.PendingHostActions {
		switch intent.Operation {
		case HostActionExecuteAdapterOperation:
			if intent.Adapter == nil {
				return fmt.Errorf("pending adapter %q has no contract", id)
			}
			schema, err := e.schemaForOperation(intent.Adapter.Operation)
			if err != nil {
				return err
			}
			if schema != intent.Adapter.Schema {
				return fmt.Errorf("pending adapter %q schema %q differs from adopted operation schema %q", id, intent.Adapter.Schema, schema)
			}
			if err := validateAdapterPayload(schema, "adapter parameters", intent.Adapter.Params); err != nil {
				return err
			}
		case HostActionResumeAgent:
			if intent.Resume == nil {
				return fmt.Errorf("pending resume %q has no original target", id)
			}
		case HostActionTerminateAgent:
			if intent.Terminate == nil {
				return fmt.Errorf("pending termination %q has no original target", id)
			}
		default:
			return fmt.Errorf("pending action %q has unsupported operation %q", id, intent.Operation)
		}
	}
	return nil
}
