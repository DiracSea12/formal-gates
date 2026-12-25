package workflow

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
)

func executionState(t *testing.T) (*fixtureEngine, *State, ExecutionRef) {
	t.Helper()
	view, err := NewPlanningState("test", PhaseIntakeRegistered)
	if err != nil {
		t.Fatal(err)
	}
	s := newRunState(*view)
	s.RunID, s.RunProvider = "run", "native"
	s.TaskMessages = map[string]TaskMessage{}
	task := TaskKey{Node: "work", Step: "work.agent"}
	s.setTaskStatus(task, TaskIssued)
	choice := ExecutionChoice{Provider: "native", Model: "chosen-model"}
	attempt := Attempt{IssuedAction: IssuedAction{ActionID: "action", Task: task, Step: task.Step}, ID: "attempt", Business: true, MaxAttempts: 3, Choice: &choice, Material: &WorkerMaterial{ActionID: "action", AttemptID: "attempt", Path: "original-material", Digest: "original-digest"}}
	s.storeAttempt(attempt, false)
	ref := appendExecution(t, s, task, "first")
	e := &fixtureEngine{Engine: &Engine{cfg: Config{Definition: &definition.CompiledDefinition{}}}}
	return e, s, ref
}

func appendExecution(t *testing.T, s *State, task TaskKey, id string) ExecutionRef {
	t.Helper()
	attempt, ok := s.CurrentAttempt(task)
	if !ok {
		t.Fatal("fixture has no current attempt")
	}
	ref := ExecutionRef{RunID: s.RunID, Task: task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: id}
	attempt.Executions = append(attempt.Executions, Execution{ID: id, ClaimRevision: 1, RequestDigest: "request:" + id, Locator: "locator:" + id})
	s.Attempts[attempt.ID] = attempt
	return ref
}

func executionFact(ref ExecutionRef, kind ExecutionObservationKind, cause ExecutionEndCause) ExecutionObservation {
	handle, _ := json.Marshal(struct{ Native string }{ref.ExecutionID})
	return ExecutionObservation{Ref: ref, RequestDigest: "request:" + ref.ExecutionID, EventID: string(kind) + ":" + ref.ExecutionID, Source: "original:" + ref.ExecutionID, Kind: kind, Cause: cause, Reference: NativeHandle{Provider: "native", Payload: handle}, Reason: "original native observation"}
}

func acceptExecutionFact(t *testing.T, e *fixtureEngine, s *State, fact ExecutionObservation) {
	t.Helper()
	event, err := NewExecutionObservationEvent(fact)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := e.admitExecutionObservation(event, s, 2, time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
}

func TestExecutionExternalStopsPreserveAttemptAndBudget(t *testing.T) {
	e, s, ref := executionState(t)
	original := s.Attempts[ref.AttemptID]
	for i := 0; i < 5; i++ {
		acceptExecutionFact(t, e, s, executionFact(ref, ExecutionStarted, ""))
		acceptExecutionFact(t, e, s, executionFact(ref, ExecutionEnded, ExecutionInterrupted))
		if err := e.advanceExecutions(s, uint64(i+3), Observation{}); err != nil {
			t.Fatal(err)
		}
		attempt, execution, err := s.Execution(ref)
		if err != nil || execution.RetiredReason == "" || attempt.ID != original.ID || attempt.ActionID != original.ActionID || attempt.BusinessFailures != 0 || attempt.Generation != original.Generation || !reflect.DeepEqual(attempt.Material, original.Material) || !reflect.DeepEqual(attempt.Choice, original.Choice) {
			t.Fatalf("external loss changed its business obligation: %+v / %+v / %v", attempt, execution, err)
		}
		ref = appendExecution(t, s, ref.Task, fmt.Sprintf("replacement-%d", i))
	}
	acceptExecutionFact(t, e, s, executionFact(ref, ExecutionEnded, ExecutionCompleted))
	if err := e.advanceExecutions(s, 20, Observation{}); err != nil {
		t.Fatal(err)
	}
	attempt := s.Attempts[ref.AttemptID]
	if !attempt.Ended || attempt.BusinessFailures != 1 || len(attempt.Executions) != 6 || len(s.PendingActions()) != 0 {
		t.Fatalf("normal completion without a result did not consume one business failure: %+v", attempt)
	}
}

func TestExecutionUnknownAndStopAcknowledgementDoNotProveTermination(t *testing.T) {
	e, s, ref := executionState(t)
	acceptExecutionFact(t, e, s, executionFact(ref, ExecutionStarted, ""))
	unknown := executionFact(ref, ExecutionUnobservable, "")
	unknown.Reference = NativeHandle{}
	acceptExecutionFact(t, e, s, unknown)
	intent, err := e.agentHostIntent(s, HostActionTerminateAgent, "action", ref.ExecutionID, "stop", "request", 4)
	if err != nil {
		t.Fatal(err)
	}
	s.PendingHostActions[intent.ActionID] = intent
	accepted := executionFact(ref, ExecutionStopAccepted, "")
	accepted.ControlRequestID = intent.ActionID
	acceptExecutionFact(t, e, s, accepted)
	if err := e.advanceExecutions(s, 5, Observation{}); err != nil {
		t.Fatal(err)
	}
	attempt, execution, _ := s.Execution(ref)
	if attempt.ExecutionStopped() || execution.Termination() != nil || execution.RetiredReason != "" || execution.Observed.Kind != ExecutionUnobservable || execution.Reference.Provider != "native" {
		t.Fatalf("missing observation was treated as a stop: %+v", execution)
	}
}

func TestExecutionCreationFailureSurvivesDelayedObservationErrors(t *testing.T) {
	for _, kind := range []ExecutionObservationKind{ExecutionStartFailed, ExecutionNotStarted} {
		t.Run(string(kind), func(t *testing.T) {
			e, state, ref := executionState(t)
			refusal := executionFact(ref, kind, "")
			refusal.Reference = NativeHandle{}
			acceptExecutionFact(t, e, state, refusal)
			for _, uncertain := range []ExecutionObservationKind{ExecutionUnobservable, ExecutionStartUncertain} {
				errorFact := executionFact(ref, uncertain, "")
				errorFact.Reference = NativeHandle{}
				acceptExecutionFact(t, e, state, errorFact)
				attempt, execution, err := state.Execution(ref)
				if err != nil || !attempt.ExecutionStopped() || !reflect.DeepEqual(execution.Observed, &refusal) || execution.Termination() != nil || execution.Reference.Provider != "" {
					t.Fatal("delayed observation erased definitive creation refusal", attempt, execution, err)
				}
			}
		})
	}
}

func TestExecutionOperationErrorsPreserveWriterAndOriginalRequests(t *testing.T) {
	e, s, ref := executionState(t)
	started := executionFact(ref, ExecutionStarted, "")
	acceptExecutionFact(t, e, s, started)
	s.TaskMessages["message"] = TaskMessage{ID: "message", Execution: ref, Status: taskMessageSending, Text: "original text"}
	send := executionFact(ref, ExecutionOperationError, "")
	send.Operation, send.MessageID, send.Reason, send.Source = ExecutionSend, "message", "native send did not return a delivery receipt", "original-send-error"
	acceptExecutionFact(t, e, s, send)
	message := s.TaskMessages["message"]
	if message.Status != taskMessageUnknown || message.Read || message.Reason != send.Reason || message.Source != send.Source {
		t.Fatalf("send error lost its original message fact: %+v", message)
	}
	intent, err := e.agentHostIntent(s, HostActionTerminateAgent, "action", ref.ExecutionID, "stop", "request", 4)
	if err != nil {
		t.Fatal(err)
	}
	s.PendingHostActions[intent.ActionID] = intent
	attempt, execution, _ := s.Execution(ref)
	execution.StopRequestID = "request"
	s.updateExecution(attempt, execution)
	stop := executionFact(ref, ExecutionOperationError, "")
	stop.Operation, stop.ControlRequestID, stop.Reason, stop.Source = ExecutionStop, intent.ActionID, "original native stop failure", "original-stop-error"
	acceptExecutionFact(t, e, s, stop)
	acceptExecutionFact(t, e, s, stop)
	_, execution, _ = s.Execution(ref)
	failures := s.HostActionFailures[intent.ActionID]
	if !reflect.DeepEqual(execution.Observed, &started) || execution.StopRequestID != "request" || execution.Termination() != nil || len(failures) != 1 || failures[0].Reason != stop.Reason || failures[0].Source != stop.Source || s.PendingHostActions[intent.ActionID].ActionID != intent.ActionID {
		t.Fatalf("operation error changed writer or control authority: %+v / %+v", execution, failures)
	}
	accepted := executionFact(ref, ExecutionMessageAccepted, "")
	accepted.MessageID = "message"
	acceptExecutionFact(t, e, s, accepted)
	acceptExecutionFact(t, e, s, send)
	if s.TaskMessages["message"].Status != taskMessageAccepted || s.TaskMessages["message"].Source != accepted.Source {
		t.Fatal("later invocation error revoked original delivery acceptance")
	}
	stop.ControlRequestID = "another-control"
	event, err := NewExecutionObservationEvent(stop)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := e.admitExecutionObservation(event, s, 8, time.Unix(1, 0)); err == nil {
		t.Fatal("stop error acquired another request's authority")
	}
}

func TestExecutionDeliveryAcknowledgementDoesNotConfirmRead(t *testing.T) {
	for _, nativeID := range []string{"original-delivery", ""} {
		e, s, ref := executionState(t)
		acceptExecutionFact(t, e, s, executionFact(ref, ExecutionStarted, ""))
		s.TaskMessages["message"] = TaskMessage{ID: "message", Execution: ref, Status: taskMessageSending, Text: "original text"}
		fact := executionFact(ref, ExecutionMessageAccepted, "")
		fact.MessageID, fact.DeliveryID = "message", nativeID
		acceptExecutionFact(t, e, s, fact)
		message := s.TaskMessages["message"]
		_, execution, _ := s.Execution(ref)
		if message.Read || message.Status != taskMessageAccepted || message.DeliveryID != nativeID || message.Source != fact.Source || execution.Observed.Kind != ExecutionStarted {
			t.Fatalf("native Send changed the worker read or lifecycle fact: %+v / %+v", message, execution)
		}
		fact.Source = ""
		if err := fact.Validate(); err == nil {
			t.Fatal("message success without the original acceptance source was admitted")
		}
	}
}

func TestExecutionResultsRemainBoundToTheirExactWriter(t *testing.T) {
	e, s, original := executionState(t)
	acceptExecutionFact(t, e, s, executionFact(original, ExecutionEnded, ExecutionInterrupted))
	if err := e.advanceExecutions(s, 2, Observation{}); err != nil {
		t.Fatal(err)
	}
	current := appendExecution(t, s, original.Task, "replacement")
	old := &WorkerResultPayload{Execution: original, ActionID: "action", Provider: "native", Outcome: OutcomePass, PayloadDigest: "old-payload"}
	accepted, _, err := e.admitWorkerResultRecord(s, "action", old, "old-result", "", 2, 3, Observation{})
	if err != nil || accepted.Status != "OBSOLETE_EXECUTION" || len(s.ObsoleteResults["action"]) != 1 || len(s.StagedResults) != 0 {
		t.Fatalf("old writer affected the current result: %+v %v", accepted, err)
	}
	result := *old
	result.Execution, result.PayloadDigest = current, "current-payload"
	accepted, _, err = e.admitWorkerResultRecord(s, "action", &result, "current-result", "", 3, 4, Observation{})
	if err != nil || accepted.Status != "STAGED" || s.StagedResults[current.ExecutionID].Execution != current {
		t.Fatalf("current result was not durably staged by execution: %+v %v", accepted, err)
	}
	result.Execution = ExecutionRef{}
	if _, _, err := e.admitWorkerResultRecord(s, "action", &result, "unbound-result", "", 4, 5, Observation{}); err == nil {
		t.Fatal("action-only result acquired execution qualification")
	}
}

func TestExecutionCallbackAndRereadUseSameAdmission(t *testing.T) {
	e, callback, ref := executionState(t)
	_, reread, _ := executionState(t)
	fact := executionFact(ref, ExecutionStarted, "")
	acceptExecutionFact(t, e, callback, fact)
	observing := e.observing(fixtureObservation{Executions: []ExecutionObservation{fact}})
	if changed, err := observing.admitObservedFacts(reread, 2); err != nil || !changed {
		t.Fatal(changed, err)
	}
	if !reflect.DeepEqual(callback.Attempts, reread.Attempts) || !reflect.DeepEqual(callback.Tasks, reread.Tasks) {
		t.Fatal("reread and callback produced different execution control")
	}
	if changed, err := observing.admitObservedFacts(reread, 3); err != nil || changed {
		t.Fatal("equal original event was not idempotent", changed, err)
	}
	fact.Reason = "different original payload"
	observing = e.observing(fixtureObservation{Executions: []ExecutionObservation{fact}})
	if _, err := observing.admitObservedFacts(reread, 4); err == nil {
		t.Fatal("same event identity accepted a different original fact")
	}
}

func TestExecutionStateHasOneTaskAndAttemptIndex(t *testing.T) {
	_, s, ref := executionState(t)
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"pendingActions"`, `"endedAttempts"`, `"spawnReceipts"`} {
		if strings.Contains(string(raw), field) {
			t.Fatalf("state persisted a second execution index: %s", field)
		}
	}
	var restored State
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	if got, ok := restored.ExecutionRef(ref.Task); !ok || got != ref || len(restored.Attempts) != 1 || len(restored.PendingActions()) != 1 {
		t.Fatalf("current execution was lost across state persistence: %+v", restored)
	}
}

func TestExecutionCostsUseOriginalExecutionAndRetainKnownUsage(t *testing.T) {
	e, s, first := executionState(t)
	acceptExecutionFact(t, e, s, executionFact(first, ExecutionEnded, ExecutionInterrupted))
	if err := e.advanceExecutions(s, 2, Observation{}); err != nil {
		t.Fatal(err)
	}
	second := appendExecution(t, s, first.Task, "second")
	firstSource := CostSourceRef{Execution: first, RunID: s.RunID, ActionID: "action", Provider: "native"}
	secondSource := CostSourceRef{Execution: second, RunID: s.RunID, ActionID: "action", Provider: "native"}
	input := fixtureObservation{Costs: map[CostSourceRef]ResolvedCostSource{
		firstSource:  {State: CostSourceReady, Usage: TokenUsage{InputCacheMissTokens: 7, OutputTokens: 2}},
		secondSource: {State: CostSourceUnavailable, Reason: "native usage not exposed"},
	}}
	for i := 0; i < 2; i++ {
		if err := e.observing(input).recordExecutionCosts(s, 3); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.Cost.Dispatches) != 2 || s.Cost.TotalInputTokens != 7 || s.Cost.OutputTokens != 2 || s.Cost.Dispatches[second.ExecutionID].Source != CostUnavailable {
		t.Fatalf("usage was doubled or unknown was fabricated as measured zero: %+v", s.Cost)
	}
	input.Costs[firstSource] = ResolvedCostSource{State: CostSourceUnavailable, Reason: "original source became unreadable"}
	if err := e.observing(input).recordExecutionCosts(s, 4); err != nil {
		t.Fatal(err)
	}
	if s.Cost.TotalInputTokens != 7 || s.Cost.OutputTokens != 2 {
		t.Fatal("unavailable source erased measured usage", s.Cost)
	}
}
