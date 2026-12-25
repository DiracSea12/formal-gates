package workflow

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/requirement"
)

func unfinishedDevelopmentState(t *testing.T, role string) (*fixtureEngine, *State, PendingAction) {
	t.Helper()
	cd := compiledCanonicalWorkflow(t)
	s, _, task := developmentCheckState(t)
	s.RunProvider = "host"
	if role == "engine.repair.v7" {
		task = pipelineTask(cd, role, "repair-candidate")
		s.Validation.Waves = []ValidationWave{{ID: "wave", Status: "REPAIR", Repair: &ValidationRepair{Task: task}}}
	}
	binding := s.DispatchBindings["edit-action"]
	binding.Task = task
	if role == "engine.repair.v7" {
		binding.WaveID = "wave"
	}
	s.DispatchBindings["edit-action"] = binding
	delete(s.Results, "edit-action")
	pending := PendingAction{ActionID: "edit-action", Task: task, Step: string(task.Step), AttemptID: "same-attempt"}
	s.setPendingActionsFixture(map[string]PendingAction{pending.ActionID: pending})
	s.setAttemptsFixture(map[TaskKey]Attempt{task: {IssuedAction: IssuedAction{ActionID: pending.ActionID, Task: task}, ID: pending.AttemptID, Bindings: AttemptBindings{Task: task, Responsibility: s.RunProvider}, Business: true, BusinessFailures: 1, MaxAttempts: 2, Work: &binding}}, false)
	s.setExecutionFixture(pending.ActionID, ExecutionObservation{Kind: ExecutionStarted, Reference: nativeHandleFixture(s.RunProvider, "original-native-session")})
	s.RecoverableResults = map[string][]WorkerResult{}
	s.ObsoleteActions = map[string]ObsoleteAction{}
	s.DispatchIssueRevisions = map[string]uint64{pending.ActionID: 1}
	s.setTaskStatus(task, TaskRunning)
	s.Validation.Document = requirement.FrozenRequirementProjection{Content: "confirmed requirement"}
	bindings, err := bindInternalSteps(cd, definition.WorkflowRegistry(), nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Phase = PhaseIntakeRegistered
	s.DefinitionVersion = definition.Version
	return (&fixtureEngine{Engine: &Engine{cfg: Config{Definition: cd, Registry: definition.WorkflowRegistry(), InternalSteps: bindings}}}).connect(), s, pending
}

func TestDevelopmentContinuationUsesOriginalAdmissionAndReceipts(t *testing.T) {
	t.Parallel()
	for _, role := range []string{"engine.development.batch.v6", "engine.repair.v7"} {
		t.Run(role, func(t *testing.T) {
			e, s, pending := unfinishedDevelopmentState(t, role)
			originalAttempt := s.ActiveAttempts()[pending.Task]
			originalReceipt := executionForAction(t, s, pending.ActionID)
			partial := WorkerResultPayload{ActionID: pending.ActionID, Provider: "host", Outcome: OutcomePass, PayloadDigest: "actual-partial-output", Validation: &ValidationResult{Binding: s.DispatchBindings[pending.ActionID], Status: "CONTINUE", Development: &DevelopmentEvidence{Paths: []string{}, Summary: "Read the confirmed contract", RemainingWork: "Implement app.txt"}}}
			partial.Execution, _ = s.ExecutionRef(pending.Task)
			admit := func(payload *WorkerResultPayload, event string, want string) {
				t.Helper()
				if payload.Validation.Status == "PASS" {
					finishExecutionFixture(t, s, payload.Execution, ExecutionCompleted)
				}
				accepted, _, err := e.admitWorkerResultRecord(s, pending.ActionID, payload, event, "", 1, 2, Observation{})
				if err != nil || accepted.Status != want {
					t.Fatalf("%s: %#v %v", event, accepted, err)
				}
			}
			admit(&partial, "first", "ACCEPTED")
			first := s.Results[pending.ActionID]
			if s.PendingActions()[pending.ActionID] != pending || !reflect.DeepEqual(s.ActiveAttempts()[pending.Task], originalAttempt) || !reflect.DeepEqual(executionForAction(t, s, pending.ActionID), originalReceipt) || len(s.RecoveryRecords) != 0 || !s.developmentContinuation(pending.ActionID, e.cfg.Definition) || s.developmentResultRecord(pending.Task) != nil {
				t.Fatal("partial changed original execution or discharged work")
			}
			if _, ready := s.nextEditSource(e.cfg.Definition); ready {
				t.Fatal("partial froze source")
			}
			if _, ready := s.nextCheckParameters(pending.ActionID); ready {
				t.Fatal("partial ran approved checks")
			}
			input := s.WorkerInputs(e.cfg.Definition)[pending.ActionID]
			var projected *WorkerResult
			if role == "engine.repair.v7" {
				projected = input.Validation.Repair.Result
			} else {
				projected = input.Validation.Development.Result
			}
			if projected == nil || projected.Digest != first.Digest || projected.Validation.Development.RemainingWork != "Implement app.txt" {
				t.Fatal("original progress was not projected")
			}
			admit(&partial, "repeat-first", "DUPLICATE")
			persisted, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			var reopened State
			if err := json.Unmarshal(persisted, &reopened); err != nil {
				t.Fatal(err)
			}
			s = &reopened
			if !s.developmentContinuation(pending.ActionID, e.cfg.Definition) || !reflect.DeepEqual(executionForAction(t, s, pending.ActionID), originalReceipt) {
				t.Fatal("recovery lost continuation/native identity")
			}
			second := partial
			body := *partial.Validation
			progress := *body.Development
			progress.Paths = []string{"app.txt"}
			progress.Summary = "Delivered command parsing"
			progress.RemainingWork = "Finish output behavior"
			body.Development = &progress
			second.Validation = &body
			second.PayloadDigest = "actual-second-output"
			second.SourceResult = first.Digest
			admit(&second, "second", "ACCEPTED")
			if len(s.RecoverableResults[pending.ActionID]) != 1 || s.RecoverableResults[pending.ActionID][0].PayloadDigest != partial.PayloadDigest {
				t.Fatal("original partial evidence was not retained")
			}
			stale := second
			stale.PayloadDigest = "actual-stale-output"
			if _, _, err := e.admitWorkerResultRecord(s, pending.ActionID, &stale, "stale", "", 2, 3, Observation{}); err == nil {
				t.Fatal("stale source replaced current progress")
			}
			admit(&partial, "repeat-original", "DUPLICATE")
			if role == "engine.development.batch.v6" {
				final := second
				final.PayloadDigest = "actual-final-output"
				final.SourceResult = s.Results[pending.ActionID].Digest
				completed := *second.Validation
				delivered := *completed.Development
				delivered.RemainingWork = ""
				delivered.Completion = &developmentplan.DevelopmentCompletion{DoD: map[string]string{}, Handoff: "Ready for approved checks"}
				completed.Status = "PASS"
				completed.Development = &delivered
				final.Validation = &completed
				admit(&final, "final", "ACCEPTED")
				if s.developmentContinuation(pending.ActionID, e.cfg.Definition) || s.WorkerInputs(e.cfg.Definition)[pending.ActionID].Pending.ActionID != "" || s.Results[pending.ActionID].Validation.Development.RemainingWork != "" {
					t.Fatal("complete edit remained unfinished")
				}
				addDevelopmentSource(t, s)
				for {
					check, ready := s.nextCheckParameters(pending.ActionID)
					if !ready {
						break
					}
					addCheckReceipt(t, s, check, 0)
				}
				if s.developmentResultRecord(pending.Task) == nil || len(s.RecoverableResults[pending.ActionID]) != 2 {
					t.Fatal("approved checks did not close exact continued edit/history")
				}
			} else {
				if !s.endedWorkCurrent(originalAttempt, e.cfg.Definition) {
					t.Fatal("repair partial discharged recovery duty")
				}
				final := second
				final.PayloadDigest, final.SourceResult = "actual-final-output", s.Results[pending.ActionID].Digest
				completed, delivered := *second.Validation, *second.Validation.Development
				delivered.RemainingWork = ""
				completed.Status, completed.Development = "PASS", &delivered
				final.Validation = &completed
				admit(&final, "final", "ACCEPTED")
				if s.Results[pending.ActionID].Validation.Status != "PASS" || len(s.RecoverableResults[pending.ActionID]) != 2 {
					t.Fatal("repair completion lost original progress evidence")
				}
				admit(&partial, "repeat-after-complete", "DUPLICATE")
			}
		})
	}
}

// The developer who got its work back can save progress and complete in the
// same execution. That progress is not a second return to be judged.
func TestReturnedWorkCompletesAfterSavedProgress(t *testing.T) {
	t.Parallel()
	for _, role := range []string{"engine.development.batch.v6", "engine.repair.v7"} {
		t.Run(role, func(t *testing.T) {
			e, s, pending := unfinishedDevelopmentState(t, role)
			submit := func(output string, status string, evidence DevelopmentEvidence) {
				t.Helper()
				payload := WorkerResultPayload{ActionID: pending.ActionID, Provider: "host", Outcome: OutcomePass, PayloadDigest: output, SourceResult: s.Results[pending.ActionID].Digest,
					Validation: &ValidationResult{Binding: s.DispatchBindings[pending.ActionID], Status: status, Development: &evidence}}
				payload.Execution, _ = s.ExecutionRef(pending.Task)
				if status == "PASS" {
					finishExecutionFixture(t, s, payload.Execution, ExecutionCompleted)
				}
				accepted, _, err := e.admitWorkerResultRecord(s, pending.ActionID, &payload, output, "", 1, 2, Observation{})
				if err != nil || accepted.Status != "ACCEPTED" {
					t.Fatalf("%s: %#v %v", output, accepted, err)
				}
			}
			submit("first-return", "CONTINUE", DevelopmentEvidence{Paths: []string{}, Summary: "Read the contract", RemainingWork: "Implement app.txt"})
			ref, _ := s.ExecutionRef(pending.Task)
			finishExecutionFixture(t, s, ref, ExecutionCompleted)
			attempt := s.ActiveAttempts()[pending.Task]
			next := attempt.Executions[0]
			next.ID, next.SourceResult, next.Observed = "execution:continued", s.Results[pending.ActionID].Digest, nil
			attempt.Executions = append(attempt.Executions, next)
			s.storeAttempt(attempt, false)

			submit("saved-progress", "CONTINUE", DevelopmentEvidence{Paths: []string{"app.txt"}, Summary: "Implemented parsing", RemainingWork: "Finish output"})
			completed := DevelopmentEvidence{Paths: []string{"app.txt"}, Summary: "Implemented output"}
			if role == "engine.development.batch.v6" {
				completed.Completion = &developmentplan.DevelopmentCompletion{DoD: map[string]string{}, Handoff: "Ready for approved checks"}
			}
			submit("completed", "PASS", completed)
			if s.Results[pending.ActionID].PayloadDigest != "completed" || len(s.developmentAwaitingRuling()) != 0 {
				t.Fatal("completed work still waits for a judgment", s.Results[pending.ActionID].PayloadDigest)
			}
		})
	}
}

func TestDevelopmentContinuationCannotClaimCompletionOrOtherRoles(t *testing.T) {
	t.Parallel()
	e, s, pending := unfinishedDevelopmentState(t, "engine.development.batch.v6")
	partial := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: pending.ActionID, Outcome: OutcomePass, Validation: &ValidationResult{Binding: s.DispatchBindings[pending.ActionID], Status: "CONTINUE", Development: &DevelopmentEvidence{Paths: []string{}, Summary: "Actual progress", RemainingWork: "Remaining behavior"}}}}
	claimed := *partial.Validation.Development
	claimed.Completion = &developmentplan.DevelopmentCompletion{Handoff: "done"}
	partial.Validation.Development = &claimed
	if err := e.acceptValidationResult(s, partial, 2); err == nil {
		t.Fatal("partial DoD completion admitted")
	}
	partial.Validation.Status = "PASS"
	if err := e.acceptValidationResult(s, partial, 2); err == nil {
		t.Fatal("complete result retained unfinished work")
	}
	for _, role := range []string{"engine.qa.design.v6", "engine.qa.execution.v4", "engine.gate.v3", "engine.repair.verify.v2"} {
		task := pipelineTask(e.cfg.Definition, role, "candidate")
		binding := partial.Validation.Binding
		binding.Task = task
		s.DispatchBindings[pending.ActionID] = binding
		partial.Validation.Binding = binding
		partial.Validation.Status = "CONTINUE"
		if err := e.acceptValidationResult(s, partial, 2); err == nil {
			t.Fatalf("continuation admitted for %s", role)
		}
	}
}

func TestDevelopmentContinuationRetainsConfirmedRedoAndResetDuty(t *testing.T) {
	t.Parallel()
	_, s, pending := unfinishedDevelopmentState(t, "engine.repair.v7")
	original := RequirementWork{Task: pending.Task}
	entry := ConfirmedRevision{Revision: "req", StateRevision: 1, WorkDecisions: []RequirementWorkDecision{{Work: original, Disposition: RequirementWorkRedo}}}
	task := replacementWorkTask(entry, 0)
	s.RequirementRevisions = []ConfirmedRevision{entry}
	partial := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: pending.ActionID, Outcome: OutcomePass, Validation: &ValidationResult{Binding: WorkBinding{Task: task}, Status: "CONTINUE", Development: &DevelopmentEvidence{RemainingWork: "Still owed"}}}}
	s.Results[pending.ActionID] = partial
	attempt, _ := s.AttemptForAction(pending.ActionID)
	s.releaseAttempt(attempt.Task, false)
	attempt.Task = task
	s.storeAttempt(attempt, false)
	if !slices.Contains(s.requiredWorkTasks(), task) {
		t.Fatal("transport PASS discharged confirmed replacement")
	}
	s.Decisions["reset"] = RecordedDecision{RequestID: "reset", Control: ControlReset, Choice: "proceed", Revision: 3, Reset: &ResetDecision{Applied: true, Confirmed: true}}
	if !s.beforeResetBoundary(pending.ActionID) {
		t.Fatal("unfinished edit escaped the reset boundary")
	}
}

func TestDevelopmentContinuationPreservesFrozenRepairPlan(t *testing.T) {
	t.Parallel()
	e, s, pending := unfinishedDevelopmentState(t, "engine.repair.v7")
	e.Engine = withFixtureExecutables(e.Engine, "go")
	plan := plannedReviewEvidence(review.StartReadiness, "plan", "", "PASS", "approved member", nil).GranularityReview
	origin := pending.Task
	s.Results["plan"] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "plan", Outcome: OutcomePass, Validation: &ValidationResult{Binding: WorkBinding{Task: origin}, Status: "PASS", GranularityReview: plan}}}
	member := s.repairMembers(&s.Validation.Waves[0])[0]
	s.releaseAttempt(origin, false)
	attempt := Attempt{IssuedAction: IssuedAction{ActionID: pending.ActionID, Task: member.task}, ID: pending.AttemptID, Business: true, MaxAttempts: 2}
	pending.Task = member.task
	s.setPendingFixture(pending.ActionID, pending)
	s.setAttemptFixture(member.task, attempt, false)
	s.setTaskStatus(member.task, TaskRunning)
	binding := s.DispatchBindings[pending.ActionID]
	binding.Task, binding.PlanRequest, binding.BatchID = member.task, "plan", member.batch.ID
	s.DispatchBindings[pending.ActionID] = binding
	partial := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: pending.ActionID, Outcome: OutcomePass, PayloadDigest: "native-output", Validation: &ValidationResult{Binding: binding, Status: "CONTINUE", Development: &DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "Implemented command parsing", RemainingWork: "Implement output contract"}}}, Digest: "actual-partial"}
	if _, err := e.completeResult(s, partial, 2, Observation{}); err != nil {
		t.Fatal(err)
	}
	input := s.WorkerInputs(e.cfg.Definition)[pending.ActionID]
	if input.Validation == nil || input.Validation.Development == nil || input.Validation.Development.Batch.ID != member.batch.ID || input.Validation.Repair.Result == nil || !reflect.DeepEqual(input.Validation.Repair.Plan, plan) {
		t.Fatal("continuation lost original frozen plan/member")
	}
	dod := map[string]string{}
	for _, criterion := range member.batch.DoD {
		dod[criterion.ID] = "Implemented the approved behavior"
	}
	final := partial
	body, delivered := *partial.Validation, *partial.Validation.Development
	body.Status = "PASS"
	delivered.RemainingWork = ""
	delivered.Completion = &developmentplan.DevelopmentCompletion{DoD: dod, Handoff: "Ready for approved checks"}
	body.Development = &delivered
	final.Validation = &body
	if err := e.acceptValidationResult(s, final, 2); err != nil {
		t.Fatalf("completion required re-authoring the approved plan: %v", err)
	}
	if !reflect.DeepEqual(s.Results["plan"].Validation.GranularityReview, plan) || s.developmentResultRecord(member.task) != nil {
		t.Fatal("semantic completion modified plan or bypassed approved checks")
	}
}

func TestDevelopmentCompletionRequiresChangesOrNewCalls(t *testing.T) {
	t.Parallel()
	e, s, pending := unfinishedDevelopmentState(t, "engine.development.batch.v6")
	e.Engine = withFixtureExecutables(e.Engine, "go")
	record := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: pending.ActionID, Outcome: OutcomePass, Validation: &ValidationResult{Binding: s.DispatchBindings[pending.ActionID], Status: "PASS", Development: &DevelopmentEvidence{Paths: []string{}, Summary: "Claimed completion", Completion: &developmentplan.DevelopmentCompletion{DoD: map[string]string{}, Handoff: "Ready"}}}}}
	if err := e.acceptValidationResult(s, record, 2); err == nil {
		t.Fatal("completion without changes or new calls admitted")
	}
	plan := s.Results["readiness"].Review.GranularityReview
	for i := range plan.Batches[0].Checks {
		plan.Batches[0].Checks[i].Command, plan.Batches[0].Checks[i].Goal = "", "Verify the confirmed project boundary"
	}
	task := pipelineTask(e.cfg.Definition, definition.HandlerDevelopmentBatch, planTaskScope(plan, plan.Batches[0].ID))
	record.Validation.Binding.Task = task
	s.DispatchBindings[pending.ActionID] = record.Validation.Binding
	record.Validation.Development.Commands = []string{"go build ./...", "go test ./..."}
	if err := e.acceptValidationResult(s, record, 2); err != nil {
		t.Fatalf("newly prepared calls require unnecessary file changes: %v", err)
	}
	s.Results[pending.ActionID] = record
	if err := e.acceptValidationResult(s, record, 3); err == nil {
		t.Fatal("unchanged carried calls counted as new work")
	}
	updated := *record.Validation
	development := *updated.Development
	updated.Development = &development
	record.Validation = &updated
	record.Validation.Development.Commands = []string{"go build ./...", "go test -count=1 ./..."}
	if err := e.acceptValidationResult(s, record, 3); err != nil {
		t.Fatalf("corrected unfinished call requires unnecessary file changes: %v", err)
	}
}

func TestDevelopmentContinuationRetainsPreparedEditCalls(t *testing.T) {
	t.Parallel()
	e, s, pending := unfinishedDevelopmentState(t, "engine.development.batch.v6")
	e.Engine = withFixtureExecutables(e.Engine, "go")
	s.normalizeCollections()
	plan := s.Results["readiness"].Review.GranularityReview
	plan.Batches[0].Checks = []developmentplan.DevelopmentCheck{
		{ID: "edit", Purpose: developmentplan.CheckEdit, Goal: "Check the declared source after every edit"},
		{ID: "build", Purpose: developmentplan.CheckFullBuild, Goal: "Build the complete project"},
		{ID: "tests", Purpose: developmentplan.CheckFullTests, Goal: "Test the complete project"},
	}
	originalTask := pending.Task
	pending.Task = pipelineTask(e.cfg.Definition, definition.HandlerDevelopmentBatch, planTaskScope(plan, plan.Batches[0].ID))
	binding := s.DispatchBindings[pending.ActionID]
	binding.Task = pending.Task
	s.DispatchBindings[pending.ActionID] = binding
	attempt := s.ActiveAttempts()[originalTask]
	attempt.Task, attempt.Work = pending.Task, &binding
	s.releaseAttempt(originalTask, false)
	s.setAttemptFixture(pending.Task, attempt, false)
	delete(s.Tasks, originalTask)
	s.setTaskStatus(pending.Task, TaskRunning)
	s.setPendingFixture(pending.ActionID, pending)
	receipt := executionForAction(t, s, pending.ActionID)
	fact := *receipt.Observed
	fact.Ref.Task = pending.Task
	s.setExecutionFixture(pending.ActionID, fact)
	receipt = executionForAction(t, s, pending.ActionID)
	attempt = s.ActiveAttempts()[pending.Task]
	commands := []string{"go env -json '中文'\r\n", "go build ./...", "go test ./..."}
	payload := WorkerResultPayload{ActionID: pending.ActionID, Provider: "host", Outcome: OutcomePass, PayloadDigest: "prepared-call-output", Validation: &ValidationResult{Binding: binding, Status: "CONTINUE", Development: &DevelopmentEvidence{Summary: "Prepared the declared calls", RemainingWork: "Implement the confirmed command", Commands: commands}}}
	payload.Execution, _ = s.ExecutionRef(pending.Task)
	accepted, _, err := e.admitWorkerResultRecord(s, pending.ActionID, &payload, "prepared", "", 1, 2, Observation{})
	if err != nil || accepted.Status != "ACCEPTED" {
		t.Fatalf("declared-call preparation was not accepted: %#v %v", accepted, err)
	}
	first := s.Results[pending.ActionID]
	if first.Validation.Development.Paths != nil || first.Validation.Development.Completion != nil || len(s.RejectedResults) != 0 || len(s.EndedAttempts()) != 0 || s.PendingActions()[pending.ActionID] != pending || !reflect.DeepEqual(s.ActiveAttempts()[pending.Task], attempt) || !reflect.DeepEqual(executionForAction(t, s, pending.ActionID), receipt) {
		t.Fatal("preparation changed the original action, attempt, native receipt or completion")
	}
	if _, ready := s.nextEditSource(e.cfg.Definition); ready {
		t.Fatal("preparation froze unimplemented source")
	}
	if _, ready := s.nextCheckParameters(pending.ActionID); ready {
		t.Fatal("preparation ran batch-boundary checks")
	}
	accepted, _, err = e.admitWorkerResultRecord(s, pending.ActionID, &payload, "repeat-prepared", "", 1, 2, Observation{})
	if err != nil || accepted.Status != "DUPLICATE" {
		t.Fatalf("repeated preparation changed acceptance: %#v %v", accepted, err)
	}
	body, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var restored State
	if err := json.Unmarshal(body, &restored); err != nil {
		t.Fatal(err)
	}
	input := restored.WorkerInputs(e.cfg.Definition)[pending.ActionID]
	if input.Pending != pending || input.Validation == nil || input.Validation.Development == nil || input.Validation.Development.Result == nil || input.Validation.Development.Result.Digest != first.Digest || input.Validation.Development.Result.Validation.Development.Paths != nil || !slices.Equal(input.Validation.Development.Result.Validation.Development.Commands, commands) || !reflect.DeepEqual(executionForAction(t, &restored, pending.ActionID), receipt) {
		t.Fatal("recovery lost the accepted preparation or its original native owner")
	}
	checks, err := developmentplan.BindDevelopmentChecks(input.Validation.Development.Batch, input.Validation.Development.Result.Validation.Development.Commands)
	if err != nil || checks[0].Purpose != developmentplan.CheckEdit || checks[0].Goal != "" || checks[0].Command != commands[0] || !reflect.DeepEqual(plan.Batches[0].Checks[0], developmentplan.DevelopmentCheck{ID: "edit", Purpose: developmentplan.CheckEdit, Goal: "Check the declared source after every edit"}) {
		t.Fatal("binding lost declared EDIT duty, exact invocation bytes or original plan", err)
	}
	continued := payload
	progress, development := *payload.Validation, *payload.Validation.Development
	development.Paths = []string{"app.txt"}
	development.Summary, development.RemainingWork = "Implementing the confirmed command", "Complete its behavior"
	progress.Development = &development
	continued.Validation, continued.SourceResult, continued.PayloadDigest = &progress, first.Digest, "continued-call-output"
	accepted, _, err = e.admitWorkerResultRecord(&restored, pending.ActionID, &continued, "continued", "", 2, 3, Observation{})
	if err != nil || accepted.Status != "ACCEPTED" || !slices.Equal(restored.Results[pending.ActionID].Validation.Development.Commands, commands) || restored.Results[pending.ActionID].SourceResult != first.Digest || len(restored.RecoverableResults[pending.ActionID]) != 1 {
		t.Fatalf("continued development lost accepted calls or source-result lineage: %#v %v", accepted, err)
	}
}
