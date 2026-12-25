package workflow

import (
	"encoding/json"
	"testing"
)

// Fixture mutations install issued domain facts without involving a native host.
func (s *State) setAttemptFixture(task TaskKey, attempt Attempt, ended bool) {
	if s.Tasks == nil {
		s.Tasks = map[TaskKey]Task{}
	}
	attempt.Task = task
	if attempt.ActionID == "" {
		attempt.ActionID = "action:" + task.String()
	}
	if attempt.ID == "" {
		attempt.ID = "attempt:" + attempt.ActionID
	}
	if attempt.Step == "" {
		attempt.Step = task.Step
	}
	for id, existing := range s.Attempts {
		if id != attempt.ID && existing.ActionID == attempt.ActionID {
			delete(s.Attempts, id)
		}
	}
	s.storeAttempt(attempt, ended)
}

func (s *State) setAttemptsFixture(attempts map[TaskKey]Attempt, ended bool) {
	for task := range s.currentAttempts(ended) {
		s.releaseAttempt(task, ended)
	}
	for task, attempt := range attempts {
		s.setAttemptFixture(task, attempt, ended)
	}
}

func (s *State) setPendingFixture(action string, pending PendingAction) {
	attempt, _ := s.CurrentAttempt(pending.Task)
	attempt.IssuedAction = IssuedAction{ActionID: action, Task: pending.Task, Step: pending.Task.Step}
	if pending.AttemptID != "" {
		attempt.ID = pending.AttemptID
	}
	attempt.ReviewSeries = pending.ReviewSeries
	s.setAttemptFixture(pending.Task, attempt, false)
}

func (s *State) setPendingActionsFixture(pending map[string]PendingAction) {
	for task := range s.ActiveAttempts() {
		s.releaseAttempt(task, false)
	}
	for action, value := range pending {
		s.setPendingFixture(action, value)
	}
}

func (s *State) removePendingFixture(action string) {
	if attempt, found := s.AttemptForAction(action); found {
		s.releaseAttempt(attempt.Task, false)
	}
}

func (s *State) setExecutionFixture(action string, fact ExecutionObservation) {
	attempt, found := s.AttemptForAction(action)
	if !found {
		s.setPendingFixture(action, PendingAction{ActionID: action, Task: fact.Ref.Task})
		attempt, _ = s.AttemptForAction(action)
	}
	if s.RunID == "" {
		s.RunID = "fixture-run"
	}
	choice, known := s.ActionExecutionChoice(action)
	if !known {
		choice = ExecutionChoice{Provider: fact.Reference.Provider}
	}
	attempt.Choice = &choice
	ref := ExecutionRef{RunID: s.RunID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: "execution:" + attempt.ID}
	fact.Ref, fact.RequestDigest, fact.EventID, fact.Source = ref, "sha256:fixture-request", "event:"+action, "fixture:"+action
	execution := Execution{ID: ref.ExecutionID, ClaimRevision: 1, RequestDigest: fact.RequestDigest, Locator: "fixture:" + action, Reference: fact.Reference, Observed: &fact}
	attempt.Executions = []Execution{execution}
	s.Attempts[attempt.ID] = attempt
}

func nativeHandleFixture(provider, identity string) NativeHandle {
	payload, _ := json.Marshal(struct {
		Identity string `json:"identity"`
	}{identity})
	return NativeHandle{Provider: provider, Payload: payload}
}

func executionForAction(t *testing.T, s *State, action string) Execution {
	t.Helper()
	attempt, known := s.AttemptForAction(action)
	execution, exists := attempt.CurrentExecution()
	if !known || !exists {
		t.Fatal("fixture has no original execution", action)
	}
	return execution
}

func executionStartedEvent(t *testing.T, engine *fixtureEngine, id EventID, action, native string) Event {
	t.Helper()
	state, attempt, execution := claimExecutionFixture(t, engine, action)
	ref := ExecutionRef{RunID: state.RunID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}
	handle, _ := json.Marshal(struct{ Native string }{native})
	event, err := NewExecutionObservationEvent(ExecutionObservation{Ref: ref, RequestDigest: execution.RequestDigest, EventID: string(id), Source: "native-source:" + native, Kind: ExecutionStarted, Reference: NativeHandle{Provider: attempt.Choice.Provider, Payload: handle}})
	if err != nil {
		t.Fatal(err)
	}
	return event
}

// claimExecutionFixture installs a synthetic issued native request. Registration
// and native completion remain separate observations supplied by each test.
func claimExecutionFixture(t *testing.T, engine *fixtureEngine, action string) (*State, Attempt, Execution) {
	t.Helper()
	revision, state, err := engine.load()
	if err != nil {
		t.Fatal(err)
	}
	attempt, exists := state.AttemptForAction(action)
	if !exists {
		t.Fatal("native fixture requires an issued action", action)
	}
	execution, exists := attempt.CurrentExecution()
	if !exists {
		state.setExecutionFixture(action, ExecutionObservation{Kind: ExecutionStartUncertain, Reason: "original start acknowledgement unavailable"})
		if _, err := engine.seedState(state, revision, fixtureObservation{}); err != nil {
			t.Fatal(err)
		}
		attempt, _ = state.AttemptForAction(action)
		execution, _ = attempt.CurrentExecution()
	}
	if execution.ClaimRevision == 0 {
		choice, _ := state.ActionExecutionChoice(action)
		attempt.Choice = &choice
		execution.ClaimRevision, execution.RequestDigest = revision+1, "request:"+execution.ID
		state.updateExecution(attempt, execution)
		if _, err := engine.seedState(state, revision, fixtureObservation{}); err != nil {
			t.Fatal(err)
		}
	}
	return state, attempt, execution
}

func claimResultExecutionFixture(t *testing.T, engine *fixtureEngine, event *Event) {
	t.Helper()
	state, attempt, execution := claimExecutionFixture(t, engine, event.Result.ActionID)
	event.Result.Execution = ExecutionRef{RunID: state.RunID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}
}

func observeCompletedExecution(t *testing.T, engine *fixtureEngine, action string) ExecutionObservation {
	t.Helper()
	state, attempt, execution := claimExecutionFixture(t, engine, action)
	if ended := execution.Termination(); ended != nil {
		return *ended
	}
	ref, ok := state.ExecutionRef(attempt.Task)
	if !ok || ref.AttemptID != attempt.ID || ref.ExecutionID != execution.ID {
		t.Fatal("completion fixture requires the current issued execution", action)
	}
	fact := ExecutionObservation{
		Ref: ref, RequestDigest: execution.RequestDigest, Reference: execution.Reference,
		EventID: "completed:" + execution.ID, Source: "native-source:" + execution.ID,
		Kind: ExecutionEnded, Cause: ExecutionCompleted,
	}
	event, err := NewExecutionObservationEvent(fact)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Submit(event, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	return fact
}

func completedResultObservation(t *testing.T, engine *fixtureEngine, event *Event, sampled ...fixtureObservation) fixtureObservation {
	t.Helper()
	_, state, err := engine.load()
	if err != nil {
		t.Fatal(err)
	}
	attempt, exists := state.AttemptForAction(event.Result.ActionID)
	if !exists {
		t.Fatal("result fixture requires the issued attempt")
	}
	execution, exists := attempt.CurrentExecution()
	if !exists {
		t.Fatal("result fixture requires the claimed execution")
	}
	ref := ExecutionRef{RunID: state.RunID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}
	event.Result.Execution = ref
	input := fixtureObservation{}
	if len(sampled) != 0 {
		input = sampled[0]
	}
	input.Executions = append(input.Executions, ExecutionObservation{Ref: ref, RequestDigest: execution.RequestDigest, EventID: "end:" + string(event.ID), Source: "native-source:" + execution.ID, Kind: ExecutionEnded, Cause: ExecutionCompleted, Reference: execution.Reference})
	return input
}

func finishExecutionFixture(t *testing.T, state *State, ref ExecutionRef, cause ExecutionEndCause) {
	t.Helper()
	attempt, execution, err := state.Execution(ref)
	if err != nil {
		t.Fatal(err)
	}
	execution.Observed = &ExecutionObservation{Ref: ref, RequestDigest: execution.RequestDigest, EventID: "end:" + ref.ExecutionID, Source: "native-source:" + ref.ExecutionID, Kind: ExecutionEnded, Cause: cause, Reference: execution.Reference}
	state.updateExecution(attempt, execution)
}

func executionUnknownEvent(t *testing.T, engine *fixtureEngine, id EventID, action, native string) Event {
	t.Helper()
	event := executionStartedEvent(t, engine, id, action, native)
	event.Execution.Kind = ExecutionStartUncertain
	event.Execution.Reference = NativeHandle{}
	event.Execution.Reason = "original native start acknowledgement was unavailable"
	return event
}

func executionFailedEvent(t *testing.T, engine *fixtureEngine, id EventID, action, native string) Event {
	t.Helper()
	event := executionUnknownEvent(t, engine, id, action, native)
	event.Execution.Kind = ExecutionStartFailed
	event.Execution.Reason = "native creation failed before a writer was started"
	return event
}

func fixtureExecutionObservation(t *testing.T, engine *fixtureEngine, id EventID, action, provider, native, status string) (Event, error) {
	t.Helper()
	_, state, err := engine.load()
	if err != nil {
		return Event{}, err
	}
	if _, exists := state.AttemptForAction(action); !exists {
		runID := state.RunID
		if runID == "" {
			runID = "unissued-run"
		}
		return NewExecutionObservationEvent(ExecutionObservation{Ref: ExecutionRef{RunID: runID, Task: TaskKey{Node: "unknown", Step: "unknown.worker"}, Generation: 1, AttemptID: action, ExecutionID: "execution:" + action}, RequestDigest: "unissued-request", EventID: string(id), Source: "native-source:" + native, Kind: ExecutionStarted, Reference: NativeHandle{Provider: provider, Payload: json.RawMessage(`{"native":"unissued"}`)}})
	}
	event := executionStartedEvent(t, engine, id, action, native)
	if status == "UNKNOWN" {
		event = executionUnknownEvent(t, engine, id, action, native)
	} else if status == "FAILED" {
		event = executionFailedEvent(t, engine, id, action, native)
	} else {
		event.Execution.Reference.Provider = provider
	}
	return event, event.Validate()
}
