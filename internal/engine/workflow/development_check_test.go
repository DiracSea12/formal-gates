package workflow

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/settings"
)

func developmentCheckState(t *testing.T, configure ...func(*developmentplan.GranularityReview)) (*State, developmentplan.DevelopmentBatch, TaskKey) {
	t.Helper()
	cd := compiledCanonicalWorkflow(t)
	batch := developmentplan.DevelopmentBatch{ID: "source", Checks: []developmentplan.DevelopmentCheck{{ID: "quoted", Command: "printf '%s' 'a b' | cat"}, {ID: "exit", Command: "sh -c 'exit 2'; test $? -eq 2"}}}
	dependent := developmentplan.DevelopmentBatch{ID: "consumer", DependsOn: []string{batch.ID}}
	plan := &developmentplan.GranularityReview{Batches: []developmentplan.DevelopmentBatch{batch, dependent}}
	if len(configure) != 0 {
		configure[0](plan)
		batch = plan.Batches[0]
	}
	task := pipelineTask(cd, definition.HandlerDevelopmentBatch, planTaskScope(plan, batch.ID))
	binding := WorkBinding{Task: task, PlanRequest: developmentplan.ContractDigest(plan), BatchID: batch.ID, RequirementRevision: "req", Generation: 1, WorkspaceID: "edit"}
	source := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "edit-action", Outcome: OutcomePass, Validation: &ValidationResult{Binding: binding, Status: "PASS", Development: &DevelopmentEvidence{Paths: []string{"app.txt"}, Completion: &developmentplan.DevelopmentCompletion{Handoff: "ready"}}}}}
	s := &State{RunID: "run", NativeRoot: t.TempDir(), Validation: &Validation{RequirementRevision: "req", Generation: 1}, Results: map[string]WorkerResult{"edit-action": source, "readiness": {WorkerResultPayload: WorkerResultPayload{ActionID: "readiness", Outcome: OutcomePass, Review: &ReviewResultEvidence{Action: review.StartReadiness, GranularityReview: plan}}}}, DispatchBindings: map[string]WorkBinding{"edit-action": binding}, NativeResources: map[string]NativeResource{"edit": {ID: "edit", Owner: "run", Status: "READY", Identity: "base"}}, PendingHostActions: map[string]HostActionIntent{}, HostActionReceipts: map[string]HostActionReceipt{}}
	s.AppliedConfigurations = []AppliedConfiguration{appliedAt(1, settings.DefaultConfiguration())}
	s.ReviewSeries = review.NewSetWithLimits(settings.DefaultRoundLimit, settings.DefaultRoundLimit, 1)
	s.Decisions = map[string]RecordedDecision{}
	s.Tasks = map[TaskKey]Task{task: {Status: TaskTerminal, Generation: 1}}
	s.RequirementRevisions = []ConfirmedRevision{{Revision: "req"}}
	s.acceptDevelopmentPlan(s.Results["readiness"].Review.GranularityReview, "readiness")
	s.ReviewSeries.StartReadiness.Effective = review.EffectiveStatus{Status: "PASS", RequirementRevision: "req", ResultDigest: "readiness-digest"}
	s.ReviewSeries.StartReadiness.RawCandidates = []review.RawCandidate{{DispatchID: "readiness", ResultDigest: "readiness-digest"}}
	return s, batch, task
}

func addDevelopmentSource(t *testing.T, s *State) CandidateEvidence {
	t.Helper()
	p, ready := s.nextEditSource(compiledCanonicalWorkflow(t))
	if !ready {
		t.Fatal("edit source not ready")
	}
	raw, _ := normalizeHostActionParams(p)
	intent := HostActionIntent{ActionID: "freeze", Adapter: &AdapterHostAction{Operation: "op.candidate", Params: raw}, PayloadDigest: "freeze-digest"}
	proof := CandidateEvidence{ParametersDigest: intent.PayloadDigest, WorkspaceID: "edit", Identity: "source", Digest: "source-tree", Paths: p.Paths}
	values, _ := normalizeHostActionParams(proof)
	s.PendingHostActions[intent.ActionID] = intent
	s.HostActionReceipts[intent.ActionID] = HostActionReceipt{ActionID: intent.ActionID, AdapterOperation: "op.candidate", Status: HostActionStatusExecuted, AdapterEvidence: &AdapterEvidence{Values: values}}
	r := s.checkResource("edit-action", proof)
	r.Status, r.Identity = "READY", "source"
	s.NativeResources[r.ID] = r
	return proof
}

func addCheckReceipt(t *testing.T, s *State, p CheckParameters, exit int) HostActionIntent {
	t.Helper()
	values, _ := normalizeHostActionParams(p)
	intent := HostActionIntent{ActionID: p.Check.ID, Adapter: &AdapterHostAction{Operation: "op.check", Params: values}, PayloadDigest: p.Check.ID + "-digest"}
	proof := CheckEvidence{ParametersDigest: intent.PayloadDigest, SourceActionID: p.SourceActionID, SourceIdentity: p.SourceIdentity, SourceDigest: p.SourceDigest, WorkspaceID: p.WorkspaceID, RequestDigest: "request-digest", Directory: "evidence", ExitCode: exit, Stdout: CheckStreamProof{SHA256: "out"}, Stderr: CheckStreamProof{SHA256: "err"}}
	encoded, _ := normalizeHostActionParams(proof)
	s.PendingHostActions[intent.ActionID] = intent
	s.HostActionReceipts[intent.ActionID] = HostActionReceipt{ActionID: intent.ActionID, AdapterOperation: "op.check", Status: HostActionStatusExecuted, AdapterEvidence: &AdapterEvidence{Values: encoded}}
	return intent
}

func TestDevelopmentCheckCompletionOwnsDependency(t *testing.T) {
	t.Parallel()
	s, batch, task := developmentCheckState(t)
	cd := compiledCanonicalWorkflow(t)
	if s.developmentResult(task) != nil {
		t.Fatal("worker PASS completed approved commands")
	}
	addDevelopmentSource(t, s)
	for i, command := range batch.Checks {
		p, ready := s.nextCheckParameters("edit-action")
		if !ready || p.Check != command {
			t.Fatalf("approved command order/value: %#v", p)
		}
		if s.developmentResult(task) != nil {
			t.Fatal("partial checks completed batch")
		}
		view := PlanningState{RequiredTasks: map[definition.StepID][]RequiredTask{}}
		s.projectDevelopmentTasks(&view, cd)
		for _, tasks := range view.RequiredTasks {
			for _, required := range tasks {
				if required.Task == task {
					t.Fatal("pending checks reissued editing task")
				}
			}
		}
		addCheckReceipt(t, s, p, 0)
		if i == len(batch.Checks)-1 && s.developmentResult(task) == nil {
			t.Fatal("all actual checks did not complete batch")
		}
	}
	// Persistence keeps the raw edit outcome and the same execution receipts.
	body, _ := json.Marshal(s)
	var reopened State
	if err := json.Unmarshal(body, &reopened); err != nil {
		t.Fatal(err)
	}
	if reopened.developmentResult(task) == nil || reopened.Results["edit-action"].Outcome != OutcomePass {
		t.Fatal("reopen lost completion/raw result")
	}
}

func TestDevelopmentCheckFailureCannotBeTextPass(t *testing.T) {
	t.Parallel()
	s, _, task := developmentCheckState(t)
	_ = compiledCanonicalWorkflow(t)
	addDevelopmentSource(t, s)
	p, ready := s.nextCheckParameters("edit-action")
	if !ready {
		t.Fatal("not ready")
	}
	intent := addCheckReceipt(t, s, p, 1)
	if s.developmentResult(task) != nil || s.developmentCheckFailure() == nil {
		t.Fatal("actual failure did not block completion")
	}
	if _, ready := s.nextCheckParameters("edit-action"); ready {
		t.Fatal("business failure became automatic retry")
	}
	original := s.HostActionReceipts[intent.ActionID]
	for _, field := range []string{"sourceActionId", "sourceIdentity", "sourceDigest", "workspaceId", "parametersDigest"} {
		altered := original
		values := map[string]any{}
		for key, value := range original.AdapterEvidence.Values {
			values[key] = value
		}
		values[field] = "other"
		altered.AdapterEvidence = &AdapterEvidence{Values: values}
		if _, err := s.validateNativeCheckReceipt(intent, p, altered); err == nil {
			t.Fatalf("receipt admitted changed %s", field)
		}
	}
}

func TestFailedDeveloperKeepsSharedEditingFrontierOpen(t *testing.T) {
	t.Parallel()
	s, _, task := developmentCheckState(t)
	cd := compiledCanonicalWorkflow(t)
	addDevelopmentSource(t, s)
	p, ready := s.nextCheckParameters("edit-action")
	if !ready {
		t.Fatal("original check not ready")
	}
	addCheckReceipt(t, s, p, 1)
	s.setPendingActionsFixture(map[string]PendingAction{"edit-action": {ActionID: "edit-action", Task: task}})
	if s.editWorkspaceQuiescent("edit", cd) {
		t.Fatal("a developer eligible to change its failed source was treated as a settled writer")
	}
	// The next accepted edit has a distinct result identity. Its source cannot
	// borrow the preceding failed source; the original receipt remains in place.
	current := s.Results["edit-action"]
	current.Digest = "new-edit-digest"
	s.Results["edit-action"] = current
	if !s.editWorkspaceQuiescent("edit", cd) {
		t.Fatal("returned new edit did not settle its writer")
	}
	if _, frozen := s.editSourceProof("edit-action"); frozen {
		t.Fatal("new edit borrowed failed source")
	}
	if source, ready := s.nextEditSource(cd); !ready || source.SourceResults["edit-action"] != current.Digest {
		t.Fatal("new freeze lacks exact delivered result digest")
	}
}

func TestDevelopmentCheckSharedFrontierFreezesAfterWriters(t *testing.T) {
	t.Parallel()
	independent := developmentplan.DevelopmentBatch{ID: "independent", Checks: []developmentplan.DevelopmentCheck{{ID: "actual", Command: "false"}}}
	s, batch, firstTask := developmentCheckState(t, func(plan *developmentplan.GranularityReview) {
		plan.Batches = append(plan.Batches, independent, developmentplan.DevelopmentBatch{ID: "blocked", DependsOn: []string{independent.ID}})
	})
	cd := compiledCanonicalWorkflow(t)
	plan := s.Results["readiness"].Review.GranularityReview
	otherTask := pipelineTask(cd, definition.HandlerDevelopmentBatch, planTaskScope(plan, independent.ID))
	binding := s.DispatchBindings["edit-action"]
	binding.Task, binding.BatchID = otherTask, independent.ID
	other := s.Results["edit-action"]
	other.ActionID = "other-edit"
	copy := *other.Validation
	copy.Binding = binding
	dev := *copy.Development
	dev.Paths = []string{"other.txt"}
	copy.Development = &dev
	other.Validation = &copy
	s.DispatchBindings[other.ActionID] = binding
	s.setPendingActionsFixture(map[string]PendingAction{other.ActionID: {ActionID: other.ActionID, Task: otherTask}})
	if _, ready := s.nextEditSource(cd); ready {
		t.Fatal("froze while another shared writer was active")
	}
	s.removePendingFixture(other.ActionID)
	s.setAttemptsFixture(map[TaskKey]Attempt{otherTask: {AwaitingResult: true, Work: &binding}}, true)
	if _, ready := s.nextEditSource(cd); ready {
		t.Fatal("froze while another shared writer owed its result")
	}
	s.releaseAttempt(otherTask, true)
	s.Results[other.ActionID] = other
	s.setTaskStatus(otherTask, TaskTerminal)
	p, ready := s.nextEditSource(cd)
	if !ready || !sameTaskSet(p.SourceTasks, []TaskKey{firstTask, otherTask}) || !slices.Equal(p.Paths, []string{"app.txt", "other.txt"}) {
		t.Fatalf("shared complete frontier %#v ready %v", p, ready)
	}
	proof := addDevelopmentSource(t, s)
	if otherProof, ok := s.editSourceProof(other.ActionID); !ok || otherProof.Identity != proof.Identity || otherProof.Digest != proof.Digest {
		t.Fatal("parallel edits did not share one frozen source")
	}
	resource := s.checkResource(other.ActionID, proof)
	resource.Status, resource.Identity = "READY", proof.Identity
	s.NativeResources[resource.ID] = resource
	for range batch.Checks {
		check, ready := s.nextCheckParameters("edit-action")
		if !ready {
			t.Fatal("missing first check")
		}
		addCheckReceipt(t, s, check, 0)
	}
	otherCheck, ready := s.nextCheckParameters(other.ActionID)
	if !ready {
		t.Fatal("missing independent check")
	}
	addCheckReceipt(t, s, otherCheck, 1)
	if s.developmentResult(firstTask) == nil || s.developmentResult(otherTask) != nil {
		t.Fatal("parallel actual verdicts were merged")
	}
	dependent := s.currentPlanTask(cd, plan, "consumer")
	blocked := s.currentPlanTask(cd, plan, "blocked")
	s.InitialSnapshot = "base"
	prepareWorkspace(t, s, dependent, cd)
	view := PlanningState{RequiredTasks: map[definition.StepID][]RequiredTask{}}
	s.projectDevelopmentTasks(&view, cd)
	found := map[TaskKey]WaitReason{}
	for _, tasks := range view.RequiredTasks {
		for _, required := range tasks {
			found[required.Task] = required.BlockedBy
		}
	}
	if found[dependent] != "" || found[blocked] != WaitDependencies {
		t.Fatalf("dependency checks did not unlock separately %#v", found)
	}
}

func TestMissingVerificationCallsRequireBoundActualReceipts(t *testing.T) {
	t.Parallel()
	s, batch, task := developmentCheckState(t, func(plan *developmentplan.GranularityReview) {
		for i := range plan.Batches[0].Checks {
			check := &plan.Batches[0].Checks[i]
			check.Goal, check.Command = "Verify the confirmed project boundary", ""
		}
	})
	source := s.Results["edit-action"]
	if s.developmentResult(task) != nil {
		t.Fatal("missing calls completed development")
	}
	if _, err := developmentplan.BindDevelopmentChecks(batch, nil); err == nil {
		t.Fatal("missing calls counted as skipped checks")
	}
	if _, err := developmentplan.BindDevelopmentChecks(batch, []string{"one"}); err == nil {
		t.Fatal("partial binding accepted")
	}
	source.Validation.Development.Commands = []string{"build-project", "tests-project"}
	s.Results[source.ActionID] = source
	addDevelopmentSource(t, s)
	first, ready := s.nextCheckParameters(source.ActionID)
	if !ready || first.Check.ID != batch.Checks[0].ID || first.Check.Command != "build-project" || first.Check.Goal != "" {
		t.Fatalf("program did not bind the confirmed obligation: %+v", first)
	}
	addCheckReceipt(t, s, first, 0)
	second, ready := s.nextCheckParameters(source.ActionID)
	if !ready || second.Check.Command != "tests-project" {
		t.Fatal("second missing call was lost")
	}
	failed := addCheckReceipt(t, s, second, 127)
	if s.developmentResult(task) != nil || !checksFailed(s, source) {
		t.Fatal("actual missing-command failure completed development")
	}
	data, _ := json.Marshal(s)
	var reopened State
	if err := json.Unmarshal(data, &reopened); err != nil {
		t.Fatal(err)
	}
	if !checksFailed(&reopened, source) || reopened.developmentResult(task) != nil {
		t.Fatal("recovery changed failed command qualification")
	}
	if err := fixtureDevelopmentCalls(&reopened, source.ActionID, batch, []string{"build-project", "formal-gates-unavailable-verification-call"}, "formal-gates-unavailable-verification-call"); err == nil || !strings.Contains(err.Error(), "PATH") {
		t.Fatal("protocol admitted an unavailable revised call", err)
	}
	corrected := []string{"build-project", "go test ./..."}
	if err := fixtureDevelopmentCalls(&reopened, source.ActionID, batch, corrected, "go"); err != nil {
		t.Fatal("failed call could not be revised in its original responsibility", err)
	}
	current := reopened.Results[source.ActionID]
	current.Validation.Development.Commands = corrected
	reopened.Results[source.ActionID] = current
	if reopened.checkInputsCurrent(failed, nil, nil) || !reopened.checkInputsCurrent(reopened.PendingHostActions[first.Check.ID], nil, nil) {
		t.Fatal("command revision did not distinguish the failed call from the passed call")
	}
	if err := fixtureDevelopmentCalls(&reopened, source.ActionID, batch, []string{"go build ./...", corrected[1]}, "go"); err == nil {
		t.Fatal("passed call could be rewritten after another call failed")
	}
	original, err := checkParameters(reopened.PendingHostActions[failed.ActionID])
	if err != nil || original.Check.Command != "tests-project" {
		t.Fatal("revision rewrote the original failed invocation", err)
	}
	var retained CheckEvidence
	if err := decodeAdapterValues(reopened.HostActionReceipts[failed.ActionID], &retained); err != nil || retained.ExitCode != 127 {
		t.Fatal("revision rewrote the original failed receipt", err)
	}
}

func sharedProjectCheckState(t *testing.T, separateBuild ...string) (*State, string, CandidateEvidence) {
	t.Helper()
	s, first, _ := developmentCheckState(t, func(plan *developmentplan.GranularityReview) {
		first := plan.Batches[0]
		first.Checks[0].Purpose, first.Checks[1].Purpose = developmentplan.CheckFullBuild, developmentplan.CheckFullTests
		other := first
		other.ID = "independent"
		other.Checks = slices.Clone(first.Checks)
		other.Checks[0].ID, other.Checks[1].ID = "other-build", "other-tests"
		if len(separateBuild) != 0 {
			other.Checks[0].Command = separateBuild[0]
		}
		plan.Batches = []developmentplan.DevelopmentBatch{first, other}
	})
	plan := s.Results["readiness"].Review.GranularityReview
	other := plan.Batches[1]
	cd := compiledCanonicalWorkflow(t)
	original := s.Results["edit-action"]
	second := original
	second.ActionID = "other-edit"
	validation := *original.Validation
	validation.Binding.Task, validation.Binding.BatchID = pipelineTask(cd, definition.HandlerDevelopmentBatch, planTaskScope(plan, other.ID)), other.ID
	development := *original.Validation.Development
	development.Paths = []string{"other.txt"}
	validation.Development = &development
	second.Validation = &validation
	if len(separateBuild) != 0 {
		second.Validation.Status = "CONTINUE"
	}
	s.Results[second.ActionID] = second
	s.DispatchBindings[second.ActionID] = validation.Binding
	s.Tasks = map[TaskKey]Task{original.Validation.Binding.Task: {Status: TaskTerminal, Generation: 1}, validation.Binding.Task: {Status: TaskTerminal, Generation: 1}}
	proof := addDevelopmentSource(t, s)
	resource := s.checkResource(second.ActionID, proof)
	resource.Status, resource.Identity = "READY", proof.Identity
	s.NativeResources[resource.ID] = resource
	for range first.Checks {
		p, ready := s.nextCheckParameters(original.ActionID)
		if !ready {
			t.Fatal("first complete project check was not issued")
		}
		addCheckReceipt(t, s, p, 0)
	}
	return s, second.ActionID, proof
}

func TestCompleteProjectChecksReuseOriginalSourceReceipts(t *testing.T) {
	t.Parallel()
	s, action, proof := sharedProjectCheckState(t)
	for range 2 {
		before, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if p, ready := s.nextCheckParameters(action); ready {
			t.Fatalf("identical complete project check was issued again: %+v", p)
		}
		if !checksPassed(s, s.Results[action]) {
			t.Fatal("shared original receipts did not complete the sibling responsibility")
		}
		for _, check := range s.editChecks(s.Results[action]) {
			fact, done := s.checkReceipt(action, check.ID, &proof)
			if !done || fact.Evidence.SourceActionID != "edit-action" || fact.Evidence.WorkspaceID != s.checkResource("edit-action", proof).ID {
				t.Fatal("shared execution rewrote the original source or workspace evidence")
			}
		}
		after, err := json.Marshal(s)
		if err != nil || string(after) != string(before) {
			t.Fatal("receipt reuse created a second state projection", err)
		}
		var recovered State
		if err := json.Unmarshal(after, &recovered); err != nil {
			t.Fatal(err)
		}
		s = &recovered
	}
}

func TestCompleteProjectCheckReuseRequiresValidOriginalAuthority(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"missing-receipt", "failed-execution", "execution-error", "obsolete-check", "withdrawn-check", "obsolete-editor", "changed-result", "changed-source", "changed-command", "changed-purpose", "local-check", "removed-original-command", "invalid-receipt"} {
		t.Run(name, func(t *testing.T) {
			s, action, proof := sharedProjectCheckState(t)
			plan := s.Results["readiness"].Review.GranularityReview
			check := plan.Batches[0].Checks[0]
			switch name {
			case "missing-receipt":
				delete(s.HostActionReceipts, check.ID)
			case "failed-execution", "execution-error", "invalid-receipt":
				receipt := s.HostActionReceipts[check.ID]
				values := receipt.AdapterEvidence.Values
				if name == "failed-execution" {
					values["exitCode"] = 1
				} else if name == "execution-error" {
					values["error"] = "execution unavailable"
				} else {
					values["sourceDigest"] = "unrelated-tree"
				}
			case "obsolete-check", "obsolete-editor":
				id := check.ID
				if name == "obsolete-editor" {
					id = "edit-action"
				}
				s.ObsoleteActions = map[string]ObsoleteAction{id: {ActionID: id}}
			case "withdrawn-check":
				s.ReconciledEffects = map[string]ReconciledEffect{check.ID: {Status: "WITHDRAWN"}}
			case "changed-result":
				original := s.Results["edit-action"]
				original.Digest = "different-result"
				s.Results[original.ActionID] = original
			case "changed-source":
				proof.Digest = "new-tree"
			case "changed-command":
				plan.Batches[1].Checks[0].Command += " changed"
			case "changed-purpose":
				plan.Batches[1].Checks[0].Purpose = developmentplan.CheckFullTests
			case "local-check":
				plan.Batches[0].Checks[0].Purpose, plan.Batches[1].Checks[0].Purpose = developmentplan.CheckEdit, developmentplan.CheckEdit
			case "removed-original-command":
				plan.Batches[0].Checks[0].Command = "different-approved-command"
			}
			approved := s.editChecks(s.Results[action])
			if _, found := s.checkReceipt(action, approved[0].ID, &proof, approved...); found {
				t.Fatal("invalid original authority was reused")
			}
			if checksPassed(s, s.Results[action]) && name != "changed-source" {
				t.Fatal("missing or invalid evidence completed development")
			}
		})
	}
}

func TestOwnProjectCheckFailureTakesPrecedenceOverSharedPass(t *testing.T) {
	t.Parallel()
	s, action, proof := sharedProjectCheckState(t)
	result := s.Results[action]
	check := s.editChecks(result)[0]
	p := CheckParameters{SourceActionID: action, Binding: result.Validation.Binding, Check: check, SourceIdentity: proof.Identity, SourceDigest: proof.Digest, WorkspaceID: s.checkResource(action, proof).ID}
	addCheckReceipt(t, s, p, 1)
	if checksPassed(s, result) || !checksFailed(s, result) {
		t.Fatal("a sibling PASS hid this responsibility's actual failed execution")
	}
	if _, ready := s.nextCheckParameters(action); ready {
		t.Fatal("failed own execution was automatically retried")
	}
}

func TestIssuedProjectCheckWaitsForOwnReceiptAcrossRecovery(t *testing.T) {
	t.Parallel()
	for _, exit := range []int{0, 1} {
		t.Run(map[int]string{0: "pass", 1: "fail"}[exit], func(t *testing.T) {
			s, action, proof := sharedProjectCheckState(t)
			result := s.Results[action]
			task := result.Validation.Binding.Task
			check := s.editChecks(result)[0]
			p := CheckParameters{SourceActionID: action, Binding: result.Validation.Binding, Check: check, SourceIdentity: proof.Identity, SourceDigest: proof.Digest, WorkspaceID: s.checkResource(action, proof).ID}
			intent := addCheckReceipt(t, s, p, exit)
			intent.Correlation, intent.Revision = "check:"+digestOfCanonical(p), 1
			s.PendingHostActions[intent.ActionID] = intent
			delete(s.HostActionReceipts, intent.ActionID)
			s.setPendingActionsFixture(map[string]PendingAction{action: {ActionID: action, Task: task}})
			s.setTaskStatus(task, TaskIssued)
			engine := &Engine{cfg: Config{Definition: compiledCanonicalWorkflow(t)}}
			for range 2 {
				if checksPassed(s, result) || s.developmentResult(task) != nil {
					t.Fatal("shared PASS bypassed an issued check awaiting its own receipt")
				}
				if changed, err := engine.advanceDevelopmentChecks(s, 2); changed || err != nil {
					t.Fatal("pending own execution terminalized development or issued another check", changed, err)
				}
				if s.TaskStatusOf(task) != TaskIssued || len(s.PendingActions()) != 1 {
					t.Fatal("pending own execution released the original task")
				}
				body, err := json.Marshal(s)
				if err != nil {
					t.Fatal(err)
				}
				var recovered State
				if err := json.Unmarshal(body, &recovered); err != nil {
					t.Fatal(err)
				}
				s = &recovered
			}
			s.HostActionReceipts[intent.ActionID] = HostActionReceipt{ActionID: intent.ActionID, AdapterOperation: "op.check", Status: HostActionStatusUnknown}
			if checksPassed(s, result) {
				t.Fatal("an unknown own execution borrowed a sibling PASS")
			}
			addCheckReceipt(t, s, p, exit)
			if checksPassed(s, result) != (exit == 0) || checksFailed(s, result) != (exit != 0) {
				t.Fatal("own observed execution did not decide completion")
			}
		})
	}
}

func TestFullTestCheckRetainsOriginalInputsAcrossRecovery(t *testing.T) {
	s, _, _ := developmentCheckState(t, func(plan *developmentplan.GranularityReview) {
		plan.Batches[0].Checks[0].Purpose = developmentplan.CheckFullTests
	})
	addDevelopmentSource(t, s)
	original, ready := s.nextCheckParameters("edit-action")
	if !ready || original.Check.Purpose != developmentplan.CheckFullTests {
		t.Fatal("confirmed complete-check contract was not runnable")
	}
	engine := &Engine{cfg: Config{Definition: compiledCanonicalWorkflow(t)}}
	if _, err := engine.acceptValidationRequest(s, &ValidationRequest{Kind: developmentplan.CheckFullTests, Target: "check"}, 8); err == nil {
		t.Fatal("test purpose was accepted as a universal authorization request")
	}
	for range 2 {
		body, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		var recovered State
		if err := json.Unmarshal(body, &recovered); err != nil {
			t.Fatal(err)
		}
		s = &recovered
		actual, ready := s.nextCheckParameters("edit-action")
		if !ready || actual != original {
			t.Fatal("recovery changed complete-check inputs or introduced an authorization wait", actual)
		}
	}
}

func TestDevelopmentCheckReceiptsKeepTheirDeclaredPositions(t *testing.T) {
	s, action, _ := sharedProjectCheckState(t, "go env GOOS")
	input := s.developmentInput(s.Results[action].Validation.Binding.Task, compiledCanonicalWorkflow(t))
	if input == nil || input.Result == nil || len(input.Checks) != 2 || input.Checks[0] != nil || input.Checks[1] == nil || input.Checks[1].ParametersDigest == "" {
		t.Fatal("later shared receipt was assigned to an unexecuted earlier check", input)
	}
}

func TestRepairPlanCallsBindOnlyNewInvocations(t *testing.T) {
	t.Parallel()
	s, _, _ := developmentCheckState(t)
	batch := developmentplan.DevelopmentBatch{ID: "repair", Checks: []developmentplan.DevelopmentCheck{{ID: "local", Command: "formal-gates-retained-verification-call"}}}
	original := s.Results["edit-action"]
	original.Validation.GranularityReview = &developmentplan.GranularityReview{Batches: []developmentplan.DevelopmentBatch{batch}}
	s.Results["edit-action"] = original
	if err := fixtureDevelopmentCalls(s, "edit-action", batch, nil); err != nil {
		t.Fatal("unchanged accepted repair call was resolved again", err)
	}
	batch.Checks = slices.Clone(batch.Checks)
	batch.Checks[0].Command = "formal-gates-unavailable-verification-call"
	if err := fixtureDevelopmentCalls(s, "edit-action", batch, nil, "formal-gates-unavailable-verification-call"); err == nil || !strings.Contains(err.Error(), "PATH") {
		t.Fatal("unavailable revised repair call was admitted", err)
	}
	batch.Checks[0].Command = "go version"
	if err := fixtureDevelopmentCalls(s, "edit-action", batch, nil, "go"); err != nil {
		t.Fatal("available revised repair call was rejected", err)
	}
}

func checksPassed(s *State, r WorkerResult) bool {
	_, passed := s.developmentChecksPassed(r)
	return passed
}

func checksFailed(s *State, r WorkerResult) bool {
	_, failed := s.failedCheck(r)
	return failed
}
