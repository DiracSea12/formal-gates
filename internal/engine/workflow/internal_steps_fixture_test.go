package workflow

import (
	"formal-gates/internal/engine/definition"
)

// Entry nodes check registered state; other fixture nodes exercise dependent protocol work.
func fixtureInternalSteps() map[definition.HandlerID]InternalStep {
	bindings := map[definition.HandlerID]InternalStep{
		"engine.entry.parse": {Runner: definition.RunnerEngineLocal, Run: entryRegistered},
	}
	for _, id := range []definition.HandlerID{"engine.test.prep", "engine.test.parse", "engine.cost.parse", "engine.funnel.parse", "engine.fan.slice", "engine.fan.join", "engine.report.cost"} {
		bindings[id] = InternalStep{Runner: definition.RunnerEngineLocal, Run: func(*State, definition.CompiledStep) (bool, error) { return true, nil }}
	}
	return bindings
}
