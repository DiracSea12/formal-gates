package workflow

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/requirement"
)

func TestUnconfirmedPlanKeepsLiveContextAndHoldsReplacement(t *testing.T) {
	e, state, pending := unfinishedDevelopmentState(t, definition.HandlerDevelopmentBatch)
	ref, _ := state.ExecutionRef(pending.Task)
	original := state.Attempts[ref.AttemptID]
	want, current := state.WorkerInput(pending.ActionID, e.cfg.Definition)
	if !state.recoveryHeld(pending.Task) || !current {
		t.Fatal("fixture must retain a live developer while its plan awaits confirmation")
	}
	if input, err := state.WorkerExecutionIdentity(ref, e.cfg.Definition); err != nil || !reflect.DeepEqual(input, want) {
		t.Fatal("plan confirmation revoked the original live writer's context", input, err)
	}
	if input, ok := state.WorkerExecutionContext(ref, e.cfg.Definition); !ok || !reflect.DeepEqual(input, want) {
		t.Fatal("plan confirmation changed the original read context", input, ok)
	}
	ended := *original.Executions[0].Observed
	ended.EventID, ended.Source, ended.Kind, ended.Cause = "original-plan-unit-ended", "original-native-end", ExecutionEnded, ExecutionInterrupted
	acceptExecutionFact(t, e, state, ended)
	if err := e.advanceExecutions(state, 2, Observation{}); err != nil {
		t.Fatal(err)
	}
	attempt, execution, err := state.Execution(ref)
	if err != nil || !reflect.DeepEqual(execution.Termination(), &ended) || execution.RetiredReason != "" || len(attempt.Executions) != 1 || attempt.BusinessFailures != original.BusinessFailures || attempt.ID != original.ID {
		t.Fatal("unconfirmed plan replaced or lost its original stopped execution", attempt, execution, err)
	}
	if _, offered := state.WorkerInput(pending.ActionID, e.cfg.Definition); offered || len(state.WorkerInputs(e.cfg.Definition)) != 0 {
		t.Fatal("unconfirmed plan offered the stopped writer for replacement")
	}
	if input, ok := state.WorkerExecutionContext(ref, e.cfg.Definition); !ok || !reflect.DeepEqual(input, want) {
		t.Fatal("native termination lost the original semantic input", input, ok)
	}
	if _, err := state.WorkerExecutionIdentity(ref, e.cfg.Definition); err == nil {
		t.Fatal("stopped writer retained writing qualification")
	}
}

func TestUnconfirmedPlanRejectsReservedExecutionClaim(t *testing.T) {
	e, state, pending := unfinishedDevelopmentState(t, definition.HandlerDevelopmentBatch)
	attempt := state.Attempts[pending.AttemptID]
	ref, _ := state.ExecutionRef(pending.Task)
	reserved := Execution{ID: ref.ExecutionID, Parent: "original-parent", Locator: "original-locator"}
	attempt.Executions = []Execution{reserved}
	state.Attempts[attempt.ID] = attempt
	state.normalizeCollections()
	confirmation := reviewConfirmation()
	confirmation.RequirementRevision = state.RequirementRevision()
	state.IntakeConfirmationReceipt = confirmation
	state.IntakeReceipt = &IntakeReceipt{Confirmation: *confirmation, IntakeDigest: "original-intake", Revision: 1}
	state.RequirementRevisions[0].Source = RequirementSourceIntake
	state.RequirementRevisions[0].Classification = RequirementClassificationIntake
	state.RequirementRevisions[0].StateRevision = 1
	directory := t.TempDir()
	e.store = mustStore(t, directory)
	fingerprint, err := (Facts{}).Digest()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.Save(persistence.Transaction{ExpectedFingerprint: fingerprint, CollectFingerprint: (fixtureObservation{}).Fingerprint, Content: state}); err != nil {
		t.Fatal(err)
	}
	e.store = mustStore(t, directory)
	snapshot := e.LoadMustSucceed(t)
	if !snapshot.State.recoveryHeld(pending.Task) {
		t.Fatal("fixture must retain the unclaimed reservation of an unconfirmed plan")
	}
	choice, _ := snapshot.State.ActionExecutionChoice(pending.ActionID)
	request, err := json.Marshal(ref)
	if err != nil {
		t.Fatal(err)
	}
	operation := ExecutionOperation{
		Ref: ref, Kind: ExecutionStart, Provider: choice.Provider, Choice: choice,
		Parent: reserved.Parent, Locator: reserved.Locator, SourceResult: reserved.SourceResult,
		Request: request, RequestDigest: definition.Digest(request), Directory: directory + "/execution", Workspace: directory,
		Material: WorkerMaterial{ActionID: pending.ActionID, AttemptID: pending.AttemptID, Path: directory + "/material.json", Digest: "original-material"},
	}
	before := stateBytesOf(t, directory)
	if _, _, err := e.ReserveExecution(pending.ActionID, "original-parent", fixtureObservation{}); err == nil {
		t.Fatal("reopened unconfirmed plan reserved another execution")
	}
	if claimed, _, err := e.ClaimExecution(operation, fixtureObservation{}); err == nil || !strings.Contains(err.Error(), "awaits its confirmed development plan") || claimed {
		t.Fatal("a reservation granted Start after its plan confirmation was withdrawn", claimed, err)
	}
	if !reflect.DeepEqual(before, stateBytesOf(t, directory)) {
		t.Fatal("rejected reservation or claim changed the original durable state")
	}
	reopened := e.LoadMustSucceed(t).State
	attempt, execution, err := reopened.Execution(ref)
	if err != nil || execution.ClaimRevision != 0 || len(attempt.Executions) != 1 || attempt.BusinessFailures != state.Attempts[pending.AttemptID].BusinessFailures {
		t.Fatal("claim refusal changed the original reservation or budget", attempt, execution, err)
	}
}

func TestWorkerInputBindsDefinitionCodecs(t *testing.T) {
	t.Parallel()
	e, s, issued := parallelValidationInputState(t)
	var pending PendingAction
	for _, action := range issued {
		if s.PendingActions()[action.ActionID].Task.Step == "development.worker" {
			pending = s.PendingActions()[action.ActionID]
		}
	}
	input, ok := s.WorkerInput(pending.ActionID, e.cfg.Definition)
	if !ok || input.InputCodec != WorkerInputCodec || input.OutputCodec != "codec.any.out" || input.Handler != "engine.development.batch.v6" {
		t.Fatalf("issued input lost definition codecs or role: %+v", input)
	}
	body, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var recovered State
	if err := json.Unmarshal(body, &recovered); err != nil {
		t.Fatal(err)
	}
	reopened, ok := recovered.WorkerInput(pending.ActionID, e.cfg.Definition)
	if !ok || !reflect.DeepEqual(reopened, input) {
		t.Fatal("recovered issuance changed typed worker input")
	}
	for i := range e.cfg.Definition.Steps {
		step := &e.cfg.Definition.Steps[i]
		if step.Header.ID != pending.Task.Step {
			continue
		}
		if input.InputCodec != step.IO.InputCodec || input.OutputCodec != step.IO.OutputCodec || input.Handler != string(step.Payload.(definition.CompiledAgentStep).Handler) {
			t.Fatal("worker input does not carry its compiled declaration")
		}
		step.IO.InputCodec = "codec.unsupported.in"
		if _, ok := s.WorkerInput(pending.ActionID, e.cfg.Definition); ok {
			t.Fatal("unsupported codec selected the existing input projection")
		}
		step.IO.InputCodec = WorkerInputCodec
	}
}

func TestQAReviewIssuesOperationEvidenceForTheOriginalManifest(t *testing.T) {
	e, state, _ := guardPipelineFixture(t)
	state.Validation.Document.Content = "Confirm the public command rejects invalid input"
	mode := qa.ReviewBlackbox
	source, _, _ := qaOperationState(t)
	set := state.Validation.Sets[mode]
	set.Manifest = source.Validation.Sets[mode].Manifest
	set.Manifest.Binding = state.manifestBinding(mode, state.coverageContract(nil).RequiredSources.Binding)
	set.Status, set.Version = validationReview, set.Manifest.Version()
	task := state.reviewTask(mode, state.Validation.Generation, set.Version, e.cfg.Definition)
	state.DispatchIssueRevisions["review"] = 2
	state.setPendingFixture("review", PendingAction{Task: task, AttemptID: "review-attempt"})
	e.bindBusinessAttempt(state, task)
	input, ok := state.WorkerInput("review", e.cfg.Definition)
	if !ok || input.Validation.Manifest.Version() != set.Version {
		t.Fatal("new review lost its method evidence duty or original operations")
	}
}

func TestQAExecutionIssuesEvidenceContractForCommandsAndComparisons(t *testing.T) {
	s, cd, target := qaOperationState(t)
	s.Validation.Document.Content = "Verify the approved public invocation"
	s.setPendingFixture("qa", PendingAction{Task: target.Task})
	s.DispatchBindings["qa"] = s.qaCheckBinding(target, cd)
	manifest := &s.currentValidationWave().Coverage.Manifests[0]
	operations := manifest.Cases[0].Operations
	manifest.Cases[0].Operations = nil
	commands, ok := s.WorkerInput("qa", cd)
	if !ok || !reflect.DeepEqual(commands.Validation.CommandCases, []string{"case"}) {
		t.Fatalf("missing invocation lost its evidence contract: %+v", commands)
	}
	addQACommandCheckpoint(s, ValidationResult{Binding: commands.Validation.Binding, QACommands: []QACaseOperations{{CaseID: "case", Operations: operations}}})
	plans, err := s.qaCheckPlans(target, cd)
	if err != nil {
		t.Fatal(err)
	}
	for _, plan := range plans {
		addQAOperationReceipt(t, s, plan, "approved call", 0)
	}
	comparison, ok := s.WorkerInput("qa", cd)
	if !ok || len(comparison.Validation.CommandCases) != 0 || len(comparison.Validation.ExecutionFacts) != 1 {
		t.Fatalf("comparison changed the execution contract: %+v", comparison)
	}
}

func TestWorkerInputKeepsIssuedParallelValidationFrontier(t *testing.T) {
	t.Parallel()
	e, current, issued := parallelValidationInputState(t)
	body, err := json.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}
	var reopened State
	if err := json.Unmarshal(body, &reopened); err != nil {
		t.Fatal(err)
	}
	qa, development := 0, 0
	for _, action := range issued {
		input, ok := current.WorkerInput(action.ActionID, e.cfg.Definition)
		if !ok || input.InputCodec != WorkerInputCodec || input.OutputCodec != "codec.any.out" {
			t.Fatalf("legal issuance lost its declared codecs: %+v", input)
		}
		recovered, ok := reopened.WorkerInput(action.ActionID, e.cfg.Definition)
		if !ok || !reflect.DeepEqual(recovered, input) {
			t.Fatal("recovery changed parallel role input")
		}
		switch input.Handler {
		case "engine.qa.design.v6":
			qa++
		case "engine.development.batch.v6":
			development++
		}
	}
	if qa != 2 || development != 1 {
		t.Fatalf("parallel QA design/development frontier = %d/%d", qa, development)
	}
}

func parallelValidationInputState(t *testing.T) (*fixtureEngine, *State, IssuedSet) {
	t.Helper()
	e, _ := canonicalReviewEngine(t)
	product := issueReady(t, e)[0]
	submitVerifiedReviewResult(t, e, "parallel-product", product, plannedReviewEvidence(review.ProductReview, product, "", "PASS", "complete", nil))
	readiness := pendingActionID(t, e)
	submitVerifiedReviewResult(t, e, "parallel-readiness", readiness, plannedReviewEvidence(review.StartReadiness, readiness, "", "PASS", "complete", nil))
	confirmPlannedRoute(t, e, "input-route", developmentplan.RouteDecision{Selected: []string{"blackbox", "whitebox"}, Gates: []string{"blackbox", "whitebox"}})
	snap := e.LoadMustSucceed(t)
	s := snap.State
	s.Validation = &Validation{RequirementRevision: s.RequirementRevision(), Generation: s.requirementGeneration(), Document: requirement.FrozenRequirementProjection{Content: "confirmed requirement"}, Sets: map[qa.ReviewKind]*CaseSet{}}
	addAssembly(t, s, 1, "development")
	addCandidate(t, s, 2, CandidateParameters{Stage: candidateStageAuthoring, Base: "development"}, CandidateEvidence{Identity: "development"})
	s.NativeResources = map[string]NativeResource{}
	view := s.decisionView(e.cfg.Definition)
	for _, tasks := range view.RequiredTasks {
		for _, task := range tasks {
			resource := s.taskResource(task.Task, e.cfg.Definition)
			resource.Status, resource.Identity = "READY", "native-candidate"
			s.NativeResources[resource.ID] = resource
		}
	}
	if _, err := e.seedState(s, snap.Revision, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	plan, _, err := e.Plan(fixtureObservation{})
	if err != nil || plan.Next.Kind != KindReady {
		t.Fatalf("parallel public plan did not become ready: %+v %v", plan, err)
	}
	issued, _, err := e.IssueFromPlan(plan, Admission{Capacity: 4}, fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	return e, e.LoadMustSucceed(t).State, issued
}

func TestWorkerInputPreservesIssuedExecutionContext(t *testing.T) {
	t.Parallel()
	for _, role := range []string{"engine.development.batch.v6", "engine.repair.v7"} {
		t.Run(role, func(t *testing.T) {
			e, state, pending := unfinishedDevelopmentState(t, role)
			want := state.WorkerInputs(e.cfg.Definition)[pending.ActionID]
			input, current := state.WorkerInput(pending.ActionID, e.cfg.Definition)
			if !current || !reflect.DeepEqual(input, want) {
				t.Fatal("selected input differs from complete issuance projection")
			}
			ref, exists := state.ExecutionRef(pending.Task)
			if !exists {
				t.Fatal("fixture lacks the issued execution")
			}
			admitted, err := state.WorkerExecutionIdentity(ref, e.cfg.Definition)
			if err != nil || !reflect.DeepEqual(admitted, want) {
				t.Fatal("execution admission lost original context", err)
			}
			body, err := json.Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			var reopened State
			if err := json.Unmarshal(body, &reopened); err != nil {
				t.Fatal(err)
			}
			admitted, err = reopened.WorkerExecutionIdentity(ref, e.cfg.Definition)
			if err != nil || !reflect.DeepEqual(admitted, want) {
				t.Fatal("recovery changed admitted input", err)
			}
			wrong := ref
			wrong.AttemptID = "different-attempt"
			if _, err := state.WorkerExecutionIdentity(wrong, e.cfg.Definition); err == nil {
				t.Fatal("different attempt passed original issuance")
			}
			wrong = ref
			wrong.ExecutionID = "different-execution"
			if _, err := state.WorkerExecutionIdentity(wrong, e.cfg.Definition); err == nil {
				t.Fatal("different action passed original issuance")
			}
			original := executionForAction(t, state, pending.ActionID)
			unknown := *original.Observed
			unknown.Kind, unknown.Reference = ExecutionStartUncertain, NativeHandle{}
			state.setExecutionFixture(pending.ActionID, unknown)
			if _, err := state.WorkerExecutionIdentity(ref, e.cfg.Definition); err == nil {
				t.Fatal("UNKNOWN execution was admitted")
			}
			state.setExecutionFixture(pending.ActionID, *original.Observed)
			state.PendingAsks = map[string]PendingAsk{"change": {Control: ControlRequestRequirementChange}}
			if _, current := state.WorkerInput(pending.ActionID, e.cfg.Definition); current {
				t.Fatal("requirement barrier admitted selected work")
			}
			if len(state.WorkerInputs(e.cfg.Definition)) != 0 {
				t.Fatal("requirement barrier admitted enumerated work")
			}
			// The barrier holds new issuance only: a started execution keeps
			// reading and submitting, and its result is quarantined.
			if admitted, err := state.WorkerExecutionIdentity(ref, e.cfg.Definition); err != nil || !reflect.DeepEqual(admitted, want) {
				t.Fatal("requirement barrier revoked a started execution", err)
			}
			unstarted := *original.Observed
			unstarted.Kind, unstarted.Reference = ExecutionStartFailed, NativeHandle{}
			state.setExecutionFixture(pending.ActionID, unstarted)
			if _, err := state.WorkerExecutionIdentity(ref, e.cfg.Definition); err == nil {
				t.Fatal("requirement barrier admitted an execution that has not started")
			}
		})
	}
}

func TestReadinessInputReusesPreparedCallsFromConfirmedBatch(t *testing.T) {
	t.Parallel()
	engine, s, _ := unfinishedDevelopmentState(t, "engine.development.batch.v6")
	cd := engine.cfg.Definition
	plan := s.Results["readiness"].Review.GranularityReview
	batch := &plan.Batches[0]
	batch.Checks = []developmentplan.DevelopmentCheck{{ID: "build", Purpose: developmentplan.CheckFullBuild, Goal: "Build every production input"}, {ID: "tests", Purpose: developmentplan.CheckFullTests, Goal: "Test all project behavior"}, {ID: "regression", Goal: "Verify the changed public entry"}, {ID: "edit", Purpose: developmentplan.CheckEdit, Command: "original-edit-call"}}
	task := pipelineTask(cd, definition.HandlerDevelopmentBatch, planTaskScope(plan, batch.ID))
	binding := s.DispatchBindings["edit-action"]
	binding.Task = task
	s.DispatchBindings["edit-action"] = binding
	s.Results["edit-action"] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "edit-action", Outcome: OutcomePass, Validation: &ValidationResult{Binding: binding, Status: "PASS", Development: &DevelopmentEvidence{Commands: []string{"prepared-build", "prepared-tests", "prepared-regression"}}}}}
	reviewTask := TaskKey{Scope: "readiness-replan"}
	for _, step := range cd.Steps {
		if payload, ok := step.Payload.(definition.CompiledAgentStep); ok && payload.Handler == "engine.readiness.plan.v6" {
			reviewTask.Node, reviewTask.Step = step.Header.NodeID, step.Header.ID
		}
	}
	pending := PendingAction{ActionID: "readiness-replan", Task: reviewTask, Step: string(reviewTask.Step), AttemptID: "replan-attempt", ReviewSeries: review.StartReadiness}
	s.setPendingFixture(pending.ActionID, pending)
	s.setAttemptFixture(reviewTask, Attempt{IssuedAction: IssuedAction{ActionID: pending.ActionID, Task: reviewTask}, ID: pending.AttemptID, ReviewSeries: pending.ReviewSeries}, false)
	s.setTaskStatus(reviewTask, TaskRunning)
	input, ok := s.WorkerInput(pending.ActionID, cd)
	if !ok || input.Handler != "engine.readiness.plan.v6" || input.ApprovedPlan != plan {
		t.Fatal("readiness did not retain its confirmed plan")
	}
	commands := []string{}
	for _, check := range input.ApprovedChecks {
		if check.Command == "" || check.Goal != "" {
			t.Fatal("unbound goal was offered as an existing call")
		}
		commands = append(commands, check.Command)
	}
	expected := []string{"prepared-build", "prepared-tests", "prepared-regression", "original-edit-call"}
	if !reflect.DeepEqual(commands, expected) {
		t.Fatalf("readiness missed prepared calls: %+v", commands)
	}
	body, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var reopened State
	if err := json.Unmarshal(body, &reopened); err != nil {
		t.Fatal(err)
	}
	recovered, ok := reopened.WorkerInput(pending.ActionID, cd)
	if !ok || !reflect.DeepEqual(recovered, input) {
		t.Fatal("replan recovery changed original command choices")
	}
}

func TestWorkerReplacementRequiresExactRegisteredExecution(t *testing.T) {
	t.Parallel()
	for _, registration := range []string{"direct", "after-uncertain"} {
		t.Run(registration, func(t *testing.T) {
			cd := compiledCanonicalWorkflow(t)
			engine, err := newFixtureEngine(mustStore(t, t.TempDir()), Config{Definition: cd, Registry: definition.WorkflowRegistry(), Capacity: 4})
			if err != nil {
				t.Fatal(err)
			}
			view, err := NewPlanningState(definition.Version, PhaseIntakeRegistered)
			if err != nil {
				t.Fatal(err)
			}
			if err := view.CompleteStep("entry.registered", cd); err != nil {
				t.Fatal(err)
			}
			document := "# Requirement\n\n## 需求点\n\n### REQ-001：运行\n\n#### 要求\n保持原执行身份。\n\n#### 验收条件\n- AC-001：恢复使用原执行身份。\n\n#### 来源\n用户要求。\n"
			projection, err := requirement.ParseRequirementProjection("requirement.md", []byte(document))
			if err != nil {
				t.Fatal(err)
			}
			confirmation := reviewConfirmation()
			confirmation.RequirementRevision = "sha256:" + projection.ContentDigest
			confirmation.Artifacts = []IntakeArtifact{{Path: "requirement.md", Revision: confirmation.RequirementRevision}}
			observedInput := fixtureObservation{}
			if err := engine.InitWithMetadata(view, testProvider, observedInput, "native-replacement", confirmation, "", "", nil); err != nil {
				t.Fatal(err)
			}
			if _, err := engine.RecordIntakeReceipt(IntakeReceipt{Confirmation: *confirmation, IntakeDigest: digestOfCanonical(confirmation)}, observedInput); err != nil {
				t.Fatal(err)
			}
			observation := Event{ID: "confirmed-document", Kind: KindOperatorObservation, Observation: &OperatorObservationPayload{Subject: confirmation.RequirementRevision, Validation: &ValidationObservation{Kind: "REQUIREMENT", RequirementRevision: confirmation.RequirementRevision, Document: document}}}
			if _, err := engine.Submit(observation, observedInput); err != nil {
				t.Fatal(err)
			}
			action := issueReady(t, engine)[0]
			if input, current := engine.LoadMustSucceed(t).State.WorkerInput(action, cd); !current || input.Pending.ActionID != action || input.RequirementDocument.ContentDigest != projection.ContentDigest {
				t.Fatalf("canonical producer omitted its confirmed original input: %+v current=%t", input, current)
			}

			if registration == "after-uncertain" {
				if _, err := engine.Submit(executionUnknownEvent(t, engine, "unknown-native", action, "original-worker"), observedInput); err != nil {
					t.Fatal(err)
				}
			}
			started := executionStartedEvent(t, engine, "native-registered", action, "original-worker")
			if _, err := engine.Submit(started, observedInput); err != nil {
				t.Fatal(err)
			}
			before := engine.LoadMustSucceed(t).State
			original := started.Execution.Ref
			want, current := before.WorkerInput(action, cd)
			if !current {
				t.Fatal("original business input unavailable")
			}
			ended := *started.Execution
			ended.Kind, ended.Cause, ended.EventID = ExecutionEnded, ExecutionInterrupted, "original-interrupted"
			endEvent, err := NewExecutionObservationEvent(ended)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := engine.Submit(endEvent, observedInput); err != nil {
				t.Fatal(err)
			}
			replacement, reservedRevision, err := engine.ReserveExecution(action, "original-parent", observedInput)
			if err != nil {
				t.Fatal(err)
			}
			state := engine.LoadMustSucceed(t).State
			if replacement.AttemptID != original.AttemptID || replacement.Generation != original.Generation || replacement.ExecutionID == original.ExecutionID {
				t.Fatal("physical replacement changed its business obligation")
			}
			if _, err := state.WorkerExecutionIdentity(original, cd); err == nil {
				t.Fatal("stopped predecessor retained write qualification")
			}
			if _, err := state.WorkerExecutionIdentity(replacement, cd); err == nil {
				t.Fatal("unregistered replacement gained write qualification")
			}
			attempt, execution, err := state.Execution(replacement)
			if err != nil {
				t.Fatal(err)
			}
			execution.ClaimRevision, execution.RequestDigest = reservedRevision+1, "replacement-original-request"
			state.updateExecution(attempt, execution)
			fact := *started.Execution
			fact.Ref, fact.RequestDigest, fact.EventID = replacement, execution.RequestDigest, "replacement-registered"
			fact.Reference.Payload = json.RawMessage(`{"native":"replacement-worker"}`)
			acceptExecutionFact(t, engine, state, fact)
			input, err := state.WorkerExecutionIdentity(replacement, cd)
			if err != nil || !reflect.DeepEqual(input, want) {
				t.Fatal("registered replacement changed original business input", err)
			}
			wrong := replacement
			wrong.AttemptID = "different-attempt"
			if _, err := state.WorkerExecutionIdentity(wrong, cd); err == nil {
				t.Fatal("replacement admitted a different attempt")
			}
			wrongFact := fact
			wrongFact.EventID = "mismatched-native"
			wrongFact.Reference.Payload = json.RawMessage(`{"native":"another-worker"}`)
			mismatch, err := NewExecutionObservationEvent(wrongFact)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, _, err := engine.admitExecutionObservation(mismatch, state, 8, time.Unix(1, 0)); err == nil {
				t.Fatal("registered execution accepted another native identity")
			}
		})
	}
}
