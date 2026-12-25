package app

import (
	"encoding/json"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func hookExecutionFixture(t *testing.T, state *workflow.State, action, identity, handler, provider string) workflow.ExecutionRef {
	t.Helper()
	compiled, err := definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range compiled.Steps {
		agent, ok := step.Payload.(definition.CompiledAgentStep)
		if !ok || agent.Handler != definition.HandlerID(handler) {
			continue
		}
		task := workflow.TaskKey{Node: step.Header.NodeID, Step: step.Header.ID}
		id := "attempt:" + action
		descriptor, err := host.Lookup(provider)
		if err != nil {
			t.Fatal(err)
		}
		payload, _ := json.Marshal(host.Invocation{Provider: descriptor.ID, Session: identity, Parent: state.OwnerSession})
		state.Tasks[task] = workflow.Task{Status: workflow.TaskRunning, Generation: 1, AttemptID: id}
		state.Attempts[id] = workflow.Attempt{ID: id, Generation: 1, IssuedAction: workflow.IssuedAction{ActionID: action, Task: task, Step: step.Header.ID}, Executions: []workflow.Execution{{ID: "execution:" + action, ClaimRevision: 1, Parent: state.OwnerSession, Reference: workflow.NativeHandle{Provider: descriptor.ID, Payload: payload}}}}
		return workflow.ExecutionRef{RunID: state.RunID, Task: task, Generation: 1, AttemptID: id, ExecutionID: "execution:" + action}
	}
	t.Fatalf("fixture handler %s not found", handler)
	return workflow.ExecutionRef{}
}
