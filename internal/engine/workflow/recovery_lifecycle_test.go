package workflow

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"formal-gates/internal/engine/definition"
)

// observedStoppedWorker submits the exact native termination independently of
// any semantic output. It preserves the original business obligation.
func observedStoppedWorker(t *testing.T, e *fixtureEngine, action string) {
	t.Helper()
	state := e.LoadMustSucceed(t).State
	attempt, known := state.AttemptForAction(action)
	if !known {
		t.Fatal("missing original worker", action)
	}
	execution, exists := attempt.CurrentExecution()
	if !exists || execution.Reference.Provider == "" {
		registered := executionStartedEvent(t, e, EventID("register-stopped:"+action), action, "native:"+action)
		if _, err := e.Submit(registered, fixtureObservation{}); err != nil {
			t.Fatal(err)
		}
		state = e.LoadMustSucceed(t).State
		attempt, _ = state.AttemptForAction(action)
		execution, _ = attempt.CurrentExecution()
	}
	ref := ExecutionRef{RunID: state.RunID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}
	fact := ExecutionObservation{Ref: ref, RequestDigest: execution.RequestDigest, EventID: "interrupted:" + execution.ID, Source: "native-source:" + execution.ID, Kind: ExecutionEnded, Cause: ExecutionInterrupted, Reason: "original native writer was interrupted", Reference: execution.Reference}
	event, err := NewExecutionObservationEvent(fact)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(event, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
}

func TestLostWorkerRedispatchPreservesParallelDutiesAcrossHosts(t *testing.T) {
	for _, provider := range []string{"claude", "codex", "cursor", "devin", "dsh", "zcode", "workbuddy"} {
		t.Run(provider, func(t *testing.T) {
			s := &State{RunID: "parallel-run", TaskMessages: map[string]TaskMessage{}}
			s.Phase = PhaseProductReview
			for index := range 2 {
				task := TaskKey{Node: definition.NodeID(fmt.Sprintf("duty-%d", index)), Step: "review.worker"}
				action := fmt.Sprintf("action-%d", index)
				choice := ExecutionChoice{Provider: provider, Model: "original-model"}
				s.setAttemptFixture(task, Attempt{IssuedAction: IssuedAction{ActionID: action, Task: task}, ID: "attempt-" + action, MaxAttempts: 3, Choice: &choice}, false)
			}
			pending := s.PendingActions()
			e := &fixtureEngine{Engine: &Engine{cfg: Config{Definition: compiledCanonicalWorkflow(t)}}}
			for interruption := range 3 {
				for action, duty := range pending {
					ref := appendExecution(t, s, duty.Task, fmt.Sprintf("execution-%s-%d", action, interruption))
					started := executionFact(ref, ExecutionStarted, "")
					started.Reference.Provider = provider
					acceptExecutionFact(t, e, s, started)
					ended := started
					ended.Kind, ended.Cause, ended.EventID = ExecutionEnded, ExecutionInterrupted, "ended:"+ref.ExecutionID
					acceptExecutionFact(t, e, s, ended)
				}
				if err := e.advanceExecutions(s, uint64(interruption+2), Observation{}); err != nil {
					t.Fatal(err)
				}
				if len(s.PendingHostActions) != 0 || !reflect.DeepEqual(s.PendingActions(), pending) {
					t.Fatal("external loss changed parallel business duties")
				}
				for _, duty := range pending {
					attempt, exists := s.CurrentAttempt(duty.Task)
					execution, current := attempt.CurrentExecution()
					if !exists || !current || attempt.ID != duty.AttemptID || attempt.BusinessFailures != 0 || len(attempt.Executions) != interruption+1 || execution.RetiredReason == "" || execution.Termination().Cause != ExecutionInterrupted || attempt.Choice.Provider != provider {
						t.Fatal("parallel interruption changed another duty or allowance", attempt)
					}
				}
				raw, err := json.Marshal(s)
				if err != nil {
					t.Fatal(err)
				}
				var reopened State
				if err := json.Unmarshal(raw, &reopened); err != nil {
					t.Fatal(err)
				}
				s = &reopened
			}
		})
	}
}
