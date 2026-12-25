package workflow

import (
	"reflect"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
)

func TestWorkerSubmissionKeepsOriginalContextAfterContinuation(t *testing.T) {
	t.Parallel()
	_, state, original := executionState(t)
	first := workerResultRecord(&WorkerResultPayload{ActionID: "action", Execution: original, Provider: "native", PayloadDigest: "original-body", SourceResult: "original-predecessor", Validation: &ValidationResult{Status: "CONTINUE", Development: &DevelopmentEvidence{RemainingWork: "original remaining work"}}})
	state.RecoverableResults["action"] = []WorkerResult{first}
	replacement := appendExecution(t, state, original.Task, "replacement")
	later := workerResultRecord(&WorkerResultPayload{ActionID: "action", Execution: replacement, Provider: "native", PayloadDigest: "later-body", SourceResult: first.Digest, Validation: &ValidationResult{Status: "PASS"}})
	state.Results["action"] = later
	for _, storage := range []string{"recoverable", "staged", "rejected", "obsolete"} {
		t.Run(storage, func(t *testing.T) {
			state.RecoverableResults["action"] = nil
			delete(state.StagedResults, original.ExecutionID)
			delete(state.RejectedResults, "action")
			delete(state.ObsoleteResults, "action")
			switch storage {
			case "recoverable":
				state.RecoverableResults["action"] = []WorkerResult{first}
			case "staged":
				state.StagedResults[original.ExecutionID] = first
			case "rejected":
				state.RejectedResults["action"] = RejectedResult{Payload: first}
			case "obsolete":
				state.ObsoleteResults["action"] = []WorkerResult{first}
			}
			actual, found := state.WorkerSubmission(original, first.PayloadDigest, first.SourceResult)
			if !found || !reflect.DeepEqual(actual, first) {
				t.Fatal("replay lost the originally decoded context", actual)
			}
			if _, found := state.WorkerSubmission(replacement, first.PayloadDigest, first.SourceResult); found {
				t.Fatal("old submission crossed the physical replacement")
			}
			if _, found := state.WorkerSubmission(original, first.PayloadDigest, later.SourceResult); found {
				t.Fatal("later context requalified an old native submission")
			}
			if actual, found := state.WorkerSubmission(replacement, later.PayloadDigest, later.SourceResult); !found || !reflect.DeepEqual(actual, later) {
				t.Fatal("original replay displaced the current result")
			}
		})
	}
}

func TestQAContextNamesTheLatestAcceptedCheckpoint(t *testing.T) {
	t.Parallel()
	for _, handler := range []definition.HandlerID{definition.HandlerQADesign, definition.HandlerQAExecution} {
		t.Run(string(handler), func(t *testing.T) {
			key := TaskKey{Node: "qa", Step: "work", Scope: "1:BLACKBOX:original"}
			pending := PendingAction{ActionID: "current-action", Task: key}
			definition := &definition.CompiledDefinition{Steps: []definition.CompiledStep{{Header: definition.CompiledHeader{ID: key.Step}, Payload: definition.CompiledAgentStep{Handler: handler}}}}
			state := &State{RunID: "run", DispatchBindings: map[string]WorkBinding{pending.ActionID: {Task: key, RequirementRevision: "original"}}, Validation: &Validation{Sets: map[qa.ReviewKind]*CaseSet{}}, RecoverableResults: map[string][]WorkerResult{}}
			if input := state.validationInputFixture(pending, definition); input.SourceResult != "" {
				t.Fatal("first submission was assigned an invented predecessor")
			}
			for _, digest := range []string{"first-checkpoint", "second-checkpoint"} {
				state.RecoverableResults[pending.ActionID] = append(state.RecoverableResults[pending.ActionID], WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: pending.ActionID, Validation: &ValidationResult{Binding: state.DispatchBindings[pending.ActionID], Checkpoint: true}}, Digest: digest})
				input := state.validationInputFixture(pending, definition)
				if input.SourceResult != digest || input.Binding != state.DispatchBindings[pending.ActionID] {
					t.Fatal("checkpoint context lost its original predecessor or obligation", input)
				}
			}
			state.RecoverableResults["other-action"] = []WorkerResult{{Digest: "unrelated-checkpoint"}}
			if input := state.validationInputFixture(pending, definition); input.SourceResult != "second-checkpoint" {
				t.Fatal("another obligation replaced the current checkpoint source")
			}
		})
	}
}
