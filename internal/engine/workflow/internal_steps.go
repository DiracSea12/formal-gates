package workflow

import (
	"fmt"
	"maps"

	"formal-gates/internal/engine/definition"
)

// InternalStep runs a deterministic state transformation or checks an existing
// business fact inside the engine's Store transaction. Run must not perform
// external effects: those belong to HostAction intent/receipt handling. A false
// result must leave State unchanged and leaves the step open; an error rejects
// the whole transaction. State and CompiledStep carry run identity, business facts, inputs and dependency identity.
// Local steps use this path during ordinary commits and recovery.
type InternalStep struct {
	Runner definition.RunnerKind
	Run    func(*State, definition.CompiledStep) (bool, error)
}

const reviewResultPredicate definition.PredicateID = "pred.review.post"

// ValidateDefinitionConditions binds the closed condition references to the
// typed worker-result contract; other condition implementations are unavailable.
func ValidateDefinitionConditions(cd *definition.CompiledDefinition) error {
	for _, step := range cd.Steps {
		_, agent := step.Payload.(definition.CompiledAgentStep)
		if len(step.IO.Preconditions) != 0 || !agent && len(step.IO.Postconditions) != 0 || agent && len(step.IO.Postconditions) == 0 {
			return &definition.Error{Class: definition.FailureBlockedBug, Msg: fmt.Sprintf("protocol: step %s predicate position has no implementation", step.Header.ID)}
		}
		for _, ref := range step.IO.Postconditions {
			if ref.ID != reviewResultPredicate || ref.Negated {
				return &definition.Error{Class: definition.FailureBlockedBug, Msg: fmt.Sprintf("protocol: step %s predicate %q (negated=%t) has no implementation", step.Header.ID, ref.ID, ref.Negated)}
			}
		}
	}
	return nil
}

func internalStepHandler(step definition.CompiledStep) definition.HandlerID {
	switch payload := step.Payload.(type) {
	case definition.CompiledLocalStep:
		return payload.Handler
	}
	return ""
}

func bindInternalSteps(cd *definition.CompiledDefinition, registry *definition.Registry, supplied map[definition.HandlerID]InternalStep) (map[definition.HandlerID]InternalStep, error) {
	bindings := map[definition.HandlerID]InternalStep{
		"engine.entry.registered": {Runner: definition.RunnerEngineLocal, Run: entryRegistered},
		"engine.children.prepare": {Runner: definition.RunnerEngineLocal, Run: childrenCreated},
		"engine.children.publish": {Runner: definition.RunnerEngineLocal, Run: childrenCreated},
	}
	maps.Copy(bindings, supplied)
	for _, step := range cd.Steps {
		if p, ok := step.Payload.(definition.CompiledHostActionStep); ok {
			if p.Boundary == definition.BoundaryExternalCapability && !nativeOperation(p.Operation) {
				return nil, fmt.Errorf("step %q operation %q has no native implementation", step.Header.ID, p.Operation)
			}
			if _, err := decodeAdapterPayload(p.Schema, false, map[string]any{}); err != nil {
				return nil, err
			}
		}
		id := internalStepHandler(step)
		if id == "" {
			continue
		}
		binding, ok := bindings[id]
		if !ok || binding.Run == nil {
			return nil, fmt.Errorf("protocol: internal handler %q has no implementation", id)
		}
		runner, err := registry.ResolveHandler(id)
		if err != nil {
			return nil, err
		}
		if binding.Runner != runner || binding.Runner != step.Header.Runner {
			return nil, fmt.Errorf("protocol: internal handler %q runner %q does not match %q", id, binding.Runner, step.Header.Runner)
		}
	}
	return bindings, nil
}

// Entry registration is the current transaction's initialized State value.
func entryRegistered(s *State, _ definition.CompiledStep) (bool, error) {
	return s.RunProvider != "", nil
}

func childrenCreated(s *State, step definition.CompiledStep) (bool, error) {
	return s.creationStepSettled(step.Header.ID), nil
}
