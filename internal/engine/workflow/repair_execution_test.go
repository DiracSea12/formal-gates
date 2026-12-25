package workflow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/settings"
)

func TestValidationTargetControlsPreserveFrozenExpectedSet(t *testing.T) {
	t.Parallel()
	gate := TaskKey{Node: "validation", Step: "gate", Scope: "member-source"}
	ordinary := TaskKey{Node: "validation", Step: "gate", Scope: "candidate"}
	target := &ValidationTarget{Task: gate, Kind: "GATE", Gate: "quality", Status: "PENDING"}
	w := ValidationWave{ID: "wave", Status: "REPAIR", ExpectedDigest: "frozen", Targets: map[string]*ValidationTarget{ordinary.String(): {Task: ordinary, Status: "PASS"}}, Repair: &ValidationRepair{Targets: map[string]*ValidationTarget{gate.String(): target}}}
	s := &State{Validation: &Validation{Waves: []ValidationWave{w}}, Attempts: map[string]Attempt{}, ObsoleteActions: map[string]ObsoleteAction{}}
	s.Tasks = map[TaskKey]Task{}
	if s.validationWaveForTask(gate) == nil || !s.sameValidationDuty(WorkBinding{WaveID: w.ID, Task: gate}, &s.Validation.Waves[0]) {
		t.Fatal("repair target lost its frozen duty")
	}
	s.endBusinessAttempt(PendingAction{ActionID: "attempt", Task: gate}, Attempt{IssuedAction: IssuedAction{ActionID: "attempt", Task: gate}, ID: "attempt", BusinessFailures: 2, MaxAttempts: 2}, "transport failed", 2)
	if target.Status != OutcomeRuntimeError || s.Validation.Waves[0].ExpectedDigest != "frozen" || len(s.Validation.Waves[0].Targets) != 1 {
		t.Fatal("attempt status changed frozen expected set or missed repair target")
	}
	ask := PendingAsk{Validation: &ValidationRequest{Kind: validationRequestDispose, Binding: WorkBinding{WaveID: w.ID, Task: gate}, Obligations: []string{gate.String()}}}
	if err := (&Engine{cfg: Config{Definition: compiledCanonicalWorkflow(t)}}).waiveValidation(s, ask, &ValidationDecision{Obligations: []string{gate.String()}, Reason: "skip unavailable source gate"}, &s.Validation.Waves[0]); err != nil {
		t.Fatal(err)
	}
	if target.Status != validationDisposed || target.DispositionReason != "skip unavailable source gate" || len(s.EndedAttempts()) != 0 {
		t.Fatal("waiver did not end the exact finite attempt")
	}
}

func TestRepairMembersUseTheSelectedQualityRole(t *testing.T) {
	t.Parallel()
	cd := compiledCanonicalWorkflow(t)
	for _, enabled := range []bool{true, false} {
		s := &State{RunID: "run", RouteConfirmed: true, SelectedGates: []string{"quality"}, Results: map[string]WorkerResult{}, DispatchBindings: map[string]WorkBinding{}, DispatchIssueRevisions: map[string]uint64{}}
		if !enabled {
			s.FlowSelection = &FlowSelection{Disabled: []string{"gate"}}
		}
		task := pipelineTask(cd, "engine.repair.v7", "candidate")
		s.Validation = &Validation{Generation: 1, RequirementRevision: "confirmed", Waves: []ValidationWave{{ID: "repair", Status: "REPAIR", Repair: &ValidationRepair{Task: task}}}}
		wave := &s.Validation.Waves[0]
		plan := &developmentplan.GranularityReview{Batches: []developmentplan.DevelopmentBatch{{ID: "parser", Checks: []developmentplan.DevelopmentCheck{{ID: "parse", Command: "printf parsed"}}}, {ID: "logging", Checks: []developmentplan.DevelopmentCheck{{ID: "log", Command: "printf logged"}}}}}
		s.Results["proposal"] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "proposal", Outcome: OutcomePass, Validation: &ValidationResult{Binding: WorkBinding{Task: task}, Status: OutcomePass, GranularityReview: plan}}}
		for _, member := range s.repairMembers(wave) {
			action := member.batch.ID
			binding := WorkBinding{Task: member.task, Generation: 1, RequirementRevision: "confirmed", WaveID: wave.ID, PlanRequest: "proposal", BatchID: member.batch.ID, WorkspaceID: action + ":workspace"}
			s.Results[action] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: action, Outcome: OutcomePass, Validation: &ValidationResult{Binding: binding, Status: OutcomePass, Development: &DevelopmentEvidence{Paths: []string{action + ".go"}, Summary: "completed declared member"}}}}
			s.DispatchBindings[action] = binding
			recordDevelopmentChecksFixture(t, s, action, *member.batch)
			freezeRepair(t, s, member.task)
		}
		s.ensureRepairGates(cd)
		if len(wave.Repair.Targets) != map[bool]int{true: 2, false: 0}[enabled] {
			t.Fatal("member gate owner created the wrong obligations", enabled, wave.Repair.Targets)
		}
		for _, member := range s.repairWork() {
			if s.repairGatesComplete(member) == enabled {
				t.Fatal("member barrier disagrees with real selected gate obligations", enabled)
			}
		}
		for _, target := range wave.Repair.Targets {
			if target.Status != "PENDING" || target.ResultAction != "" {
				t.Fatal("gate selection manufactured a member approval", target)
			}
		}
	}
}

func TestCandidateChildViewsUseFinalIssuedOwner(t *testing.T) {
	t.Parallel()
	s := &State{Validation: &Validation{Generation: 1, RequirementRevision: "req", Candidate: &qa.ValidationCandidate{Identity: "candidate", Digest: "tree"}}, ReconciledEffects: map[string]ReconciledEffect{}, HostActionReceipts: map[string]HostActionReceipt{}, Events: map[string]EventRecord{}}
	var original Event
	var originalEvidence []byte
	for i, stage := range []string{"REVIEW_READY", "DEVELOPMENT"} {
		action := stage
		p := CandidateParameters{Stage: stage, Generation: 1, RequirementRevision: "req"}
		parameters, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		params := map[string]any{}
		if err = json.Unmarshal(parameters, &params); err != nil {
			t.Fatal(err)
		}
		adapter := &AdapterHostAction{Operation: "op.candidate", Params: params}
		intent := HostActionIntent{ActionID: action, Operation: HostActionExecuteAdapterOperation, Revision: uint64(i + 1), PayloadDigest: digestOfCanonical(adapter), Adapter: adapter}
		s.ReconciledEffects[action] = ReconciledEffect{Intent: &intent}
		view := ChildValidationView{BaseSnapshot: "base", ReceiptDigest: stage}
		proof := CandidateEvidence{ParametersDigest: intent.PayloadDigest, Identity: "candidate", Digest: "tree", ChildViews: map[string]ChildValidationView{"child": view}}
		body, err := json.Marshal(proof)
		if err != nil {
			t.Fatal(err)
		}
		values := map[string]any{}
		if err = json.Unmarshal(body, &values); err != nil {
			t.Fatal(err)
		}
		if stage == "REVIEW_READY" {
			view := values["childViews"].(map[string]any)["child"].(map[string]any)
			view["ownedChanges"], view["contentEqual"] = []any{}, true
			original, err = NewAdapterHostActionReceiptEvent(EventID("native:"+action), action, adapter.Operation, "codex", "candidate", intent.PayloadDigest, HostActionStatusExecuted, "", "", values)
			if err != nil {
				t.Fatal(err)
			}
			digest, err := original.Digest()
			if err != nil {
				t.Fatal(err)
			}
			s.Events[string(original.ID)] = EventRecord{Digest: digest, Acceptance: Acceptance{EventID: string(original.ID), Kind: string(original.Kind), Status: "ACCEPTED", Revision: 2, ActionID: action}}
			originalEvidence, err = json.Marshal(values)
			if err != nil {
				t.Fatal(err)
			}
		}
		s.HostActionReceipts[action] = HostActionReceipt{ActionID: action, Status: HostActionStatusExecuted, AdapterEvidence: &AdapterEvidence{Values: values}}
	}
	stored, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var reopened State
	if err := json.Unmarshal(stored, &reopened); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 30; i++ {
		if views := reopened.candidateChildViews(); views["child"].ReceiptDigest != "REVIEW_READY" {
			t.Fatal("same native identity selected a partial source view")
		}
	}
	reopenedEvidence, err := json.Marshal(reopened.HostActionReceipts[original.HostAction.ActionID].AdapterEvidence.Values)
	if err != nil || !bytes.Equal(reopenedEvidence, originalEvidence) {
		t.Fatal("original candidate evidence was rewritten on recovery", err)
	}
	evaluation := &Evaluation{before: Snapshot{Revision: 3, State: &reopened}}
	submission, acceptance, err := evaluation.PrepareSubmission(original)
	if err != nil || submission.RequiresAdmission() || !reflect.DeepEqual(acceptance, s.Events[string(original.ID)].Acceptance) {
		t.Fatal("original candidate event did not replay its recorded acceptance", err)
	}
}

func TestCorrectedSourceProblemsCloseOnlyAfterCompleteValidation(t *testing.T) {
	t.Parallel()
	for _, boundary := range []string{"complete", "missing-member", "missing-self-run", "final-fail", "late-resolution", "same-problem-fail", "deferred-repeat"} {
		t.Run(boundary, func(t *testing.T) {
			cd, err := definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
			if err != nil {
				t.Fatal(err)
			}
			s := &State{RunID: "run", RouteConfirmed: true, SelectedGates: []string{"quality"}, Results: map[string]WorkerResult{}, DispatchBindings: map[string]WorkBinding{}, DispatchIssueRevisions: map[string]uint64{}}
			s.Tasks = map[TaskKey]Task{}
			task := pipelineTask(cd, "engine.repair.v7", "candidate")
			s.Validation = &Validation{Generation: 1, RequirementRevision: "req", Findings: map[string]*ValidationFinding{}, Problems: map[string]*ValidationProblem{"original": {ID: "original", FindingIDs: []string{"finding"}}, "source": {ID: "source", FindingIDs: []string{"finding"}}, "later": {ID: "later", FindingIDs: []string{"later-finding"}}}, Waves: []ValidationWave{{ID: "source-wave", Generation: 1, Status: "REPAIR", Candidate: qa.ValidationCandidate{Identity: "base"}, Targets: map[string]*ValidationTarget{}, Repair: &ValidationRepair{Task: task, Problems: []string{"original"}}}}}
			w := &s.Validation.Waves[0]
			plan := &developmentplan.GranularityReview{Batches: []developmentplan.DevelopmentBatch{{ID: "parser", Checks: []developmentplan.DevelopmentCheck{{ID: "parse", Command: "printf parsed"}}}, {ID: "logging", Checks: []developmentplan.DevelopmentCheck{{ID: "log", Command: "printf logged"}}}}}
			s.Results["plan"] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "plan", Outcome: OutcomePass, Validation: &ValidationResult{Binding: WorkBinding{Task: task}, GranularityReview: plan}}}
			members := s.repairMembers(w)
			complete := func(key TaskKey, action string) {
				s.Results[action] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: action, Outcome: OutcomePass, Validation: &ValidationResult{Binding: WorkBinding{Task: key, Generation: 1, RequirementRevision: "req", WaveID: w.ID, PlanRequest: "plan", BatchID: fixtureRepairBatchID(s, key)}, Status: OutcomePass, Development: &DevelopmentEvidence{Paths: []string{action + ".go"}, Summary: "complete"}}}}
				if work := s.repairMember(key); work != nil && work.batch != nil {
					r := s.Results[action]
					r.Validation.Binding.WorkspaceID = action + ":workspace"
					s.Results[action] = r
					s.DispatchBindings[action] = r.Validation.Binding
					recordDevelopmentChecksFixture(t, s, action, *work.batch)
					freezeRepair(t, s, key)
				}
			}
			complete(members[0].task, "parser")
			complete(members[1].task, "logging")
			s.ensureRepairGates(cd)
			key, target := s.memberGateTarget(members[0], "quality")
			target.Status = "FAIL"
			target.ResultAction = "gate-failure"
			_, other := s.memberGateTarget(members[1], "quality")
			other.Status, other.ResultAction = "PASS", "gate-pass"
			s.Results["gate-pass"] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "gate-pass", Outcome: OutcomePass, Validation: &ValidationResult{Status: "PASS"}}}
			f := &ValidationFinding{ID: "finding", WaveID: w.ID, Target: key.String(), History: []FindingResolution{{FindingID: "finding", ProblemID: "source", Decision: "NEW", Severity: "P2", AcceptedRevision: 10}}}
			s.Validation.Findings[f.ID] = f
			correction := s.repairMembers(w)[0]
			complete(correction.task, "correction")
			s.Results["correction"].Validation.Development.AffectedCases = []string{"normal"}
			s.DispatchBindings["correction"] = s.Results["correction"].Validation.Binding
			s.DispatchIssueRevisions["correction"] = 20
			for _, member := range s.repairMembers(w) {
				mergeRepair(t, s, member)
			}
			verification := s.repairVerificationWork(w, compiledCanonicalWorkflow(t))
			if verification == nil {
				t.Fatal("missing integrated verification projection")
			}
			s.Results["self-run"] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "self-run", Outcome: OutcomePass, Validation: &ValidationResult{Binding: WorkBinding{Task: verification.task, WaveID: w.ID}, Status: OutcomePass, Development: &DevelopmentEvidence{Summary: "native facts compared"}}}}
			final := ValidationWave{ID: "final", Generation: 1, Status: "COLLECTING", Candidate: qa.ValidationCandidate{Identity: "final"}, SourceTasks: []TaskKey{correction.task, members[1].task}, Targets: map[string]*ValidationTarget{"gate": {Task: pipelineTask(cd, "engine.gate.v3", "final:quality"), Kind: "GATE", Gate: "quality", Status: "PASS"}}}
			switch boundary {
			case "missing-member":
				final.SourceTasks = final.SourceTasks[:1]
			case "missing-self-run":
				delete(s.Results, "self-run")
			case "final-fail":
				final.Targets["gate"].Status = "FAIL"
			case "deferred-repeat":
				final.Targets["gate"].Status = "FAIL"
				s.Validation.Findings["repeat"] = &ValidationFinding{ID: "repeat", WaveID: final.ID, Target: final.Targets["gate"].Task.String(), History: []FindingResolution{{FindingID: "repeat", ProblemID: "deferred-other", Decision: "SAME_AS", Inherited: "deferred", Severity: "P2", AcceptedRevision: 30}}}
			case "late-resolution":
				f.History = append(f.History, FindingResolution{FindingID: f.ID, ProblemID: "source", Decision: "SAME_AS", Severity: "P2", AcceptedRevision: 30})
			case "same-problem-fail":
				final.Targets["other"] = &ValidationTarget{Task: pipelineTask(cd, "engine.gate.v3", "final:security"), Kind: "GATE", Gate: "security", Status: "FAIL"}
				s.Validation.Findings["other-finding"] = &ValidationFinding{ID: "other-finding", WaveID: final.ID, Target: final.Targets["other"].Task.String(), History: []FindingResolution{{FindingID: "other-finding", ProblemID: "source", Decision: "SAME_AS", Severity: "P2", AcceptedRevision: 30}}}
			}
			final.Targets = func() map[string]*ValidationTarget {
				targets := map[string]*ValidationTarget{}
				for _, target := range final.Targets {
					targets[target.Task.String()] = target
				}
				return targets
			}()
			later := &ValidationFinding{ID: "later-finding", WaveID: w.ID, Target: key.String(), History: []FindingResolution{{FindingID: "later-finding", ProblemID: "later", Decision: "NEW", Severity: "P2", AcceptedRevision: 30}}}
			if boundary == "complete" || boundary == "deferred-repeat" {
				s.Validation.Findings[later.ID] = later
			}
			s.resolveValidationProblems(&final, compiledCanonicalWorkflow(t))
			if s.Validation.Problems["source"].Resolved != (boundary == "complete" || boundary == "deferred-repeat") {
				t.Fatalf("source completion boundary %s: %+v", boundary, s.Validation.Problems["source"])
			}
			if s.Validation.Problems["later"].Resolved {
				t.Fatal("old completion swallowed a later problem")
			}
		})
	}
}

func TestInvalidatedRepairDutyUsesConfirmedMemberAuthority(t *testing.T) {
	t.Parallel()
	for _, boundary := range []string{"carry", "member-redo", "all-redo", "retired-task", "thaw", "unconfirmed"} {
		t.Run(boundary, func(t *testing.T) {
			root := TaskKey{Node: "development", Step: "repair", Scope: "candidate"}
			w := ValidationWave{ID: "wave", Generation: 1, Status: "INVALIDATED", Repair: &ValidationRepair{Task: root}}
			s := &State{Validation: &Validation{Generation: 20, RequirementRevision: "current", Waves: []ValidationWave{w}}, Results: map[string]WorkerResult{}, PendingAsks: map[string]PendingAsk{}, Decisions: map[string]RecordedDecision{}}
			s.Tasks = map[TaskKey]Task{}
			s.Results["plan"] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "plan", Outcome: OutcomePass, Validation: &ValidationResult{Binding: WorkBinding{Task: root}, GranularityReview: &developmentplan.GranularityReview{Batches: []developmentplan.DevelopmentBatch{{ID: "parser"}, {ID: "logging"}}}}}}
			members := s.repairMembers(&s.Validation.Waves[0])
			entry := ConfirmedRevision{Revision: "current", StateRevision: 20}
			for i, member := range members {
				disposition := RequirementWorkCarry
				if boundary == "all-redo" || boundary == "member-redo" && i == 1 {
					disposition = RequirementWorkRedo
				}
				entry.WorkDecisions = append(entry.WorkDecisions, RequirementWorkDecision{Work: RequirementWork{Task: member.task}, Disposition: disposition})
			}
			s.RequirementRevisions = []ConfirmedRevision{entry}
			initialResource := s.repairAssemblyResource(&s.Validation.Waves[0])
			if boundary == "retired-task" {
				s.setTaskStatus(members[0].task, TaskTerminal)
			}
			if boundary == "thaw" {
				s.PendingAsks["retire"] = PendingAsk{Validation: &ValidationRequest{Kind: "THAW", Binding: WorkBinding{WaveID: w.ID}}}
				s.Decisions["retire"] = RecordedDecision{Choice: "approve", Revision: 30}
			}
			if boundary == "unconfirmed" {
				s.RequirementRevisions = nil
			}
			current := s.repairDutyCurrent(&s.Validation.Waves[0])
			if current != (boundary == "carry" || boundary == "member-redo" || boundary == "all-redo") {
				t.Fatalf("duty authority boundary %s: %t", boundary, current)
			}
			if boundary == "member-redo" || boundary == "all-redo" {
				if initialResource.ID == s.resource("repair-integration", "", w.ID+":"+digestOfCanonical([]TaskKey{members[0].task, members[1].task})).ID {
					t.Fatal("replacement closure reused the original assembly identity")
				}
			}
		})
	}
}

// A single planned completion discharges the original task through the same
// batch-completion contract as isolated members.
func TestSingleRepairPlanCompletionKeepsOriginalTask(t *testing.T) {
	t.Parallel()
	task := TaskKey{Node: "validation", Step: "repair", Scope: "candidate"}
	batch := developmentplan.DevelopmentBatch{ID: "command", Subtasks: []developmentplan.DevelopmentSubtask{{ID: "input", Description: "implement input contract"}}, Deliverable: "command", PublicEntry: "app", Artifacts: []string{"app.go"}, Interfaces: "arguments", StateBoundary: "no state", Risk: "normal input", DoD: []developmentplan.DevelopmentCriterion{{ID: "normal", Description: "normal command"}}, Checks: []developmentplan.DevelopmentCheck{{ID: "build", Command: "go build ./..."}}, Rollback: "revert", Recovery: "retry", Handoff: "command", ContextCost: "one file"}
	plan := &developmentplan.GranularityReview{Reason: "one coherent command", VerificationTier: "FINAL", Batches: []developmentplan.DevelopmentBatch{batch}}
	for _, complete := range []bool{false, true} {
		t.Run(fmt.Sprintf("completion=%t", complete), func(t *testing.T) {
			s := &State{Results: map[string]WorkerResult{}, Validation: &Validation{Generation: 1, RequirementRevision: "req", Waves: []ValidationWave{{ID: "wave", Status: "REPAIR", Repair: &ValidationRepair{Task: task}}}}}
			binding := WorkBinding{Task: task, WaveID: "wave", Generation: 1, RequirementRevision: "req"}
			evidence := &DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "command completed"}
			if complete {
				evidence.Completion = &developmentplan.DevelopmentCompletion{DoD: map[string]string{"normal": "verified"}, Handoff: "command ready"}
			}
			r := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "completion", Outcome: OutcomePass, Validation: &ValidationResult{Binding: binding, Status: "PASS", GranularityReview: plan, Development: evidence}}}
			err := fixtureAcceptRepairResult(s, r, "go")
			if (err == nil) != complete {
				t.Fatalf("single-batch completion boundary: %v", err)
			}
			if complete {
				s.Results[r.ActionID] = r
				r.Validation.Binding.WorkspaceID = "completion-workspace"
				s.DispatchBindings = map[string]WorkBinding{r.ActionID: r.Validation.Binding}
				recordDevelopmentChecksFixture(t, s, r.ActionID, batch)
				members := s.repairMembers(&s.Validation.Waves[0])
				if len(members) != 1 || members[0].task != task || s.developmentResultRecord(task) == nil {
					t.Fatal("single-batch completion created another task or lost its result")
				}
			}
		})
	}
}

func TestRepairMembersRetainOneObligation(t *testing.T) {
	t.Parallel()
	task := TaskKey{Node: "development", Step: "repair", Scope: "candidate"}
	w := &ValidationWave{ID: "wave", Status: "REPAIR", Repair: &ValidationRepair{Task: task, Problems: []string{"problem"}}}
	s := &State{Results: map[string]WorkerResult{}}
	if members := s.repairMembers(w); len(members) != 1 || members[0].task != task {
		t.Fatalf("unplanned members: %+v", members)
	}
	p := &developmentplan.GranularityReview{Batches: []developmentplan.DevelopmentBatch{{ID: "parser"}, {ID: "logging"}, {ID: "command", DependsOn: []string{"parser"}}}}
	s.Results["plan"] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "plan", Outcome: OutcomePass, Validation: &ValidationResult{Binding: WorkBinding{Task: task}, GranularityReview: p}}}
	members := s.repairMembers(w)
	if len(members) != 3 {
		t.Fatalf("members: %+v", members)
	}
	for _, member := range members {
		if member.wave != w || member.planAction != "plan" || member.task == task {
			t.Fatalf("member lost its original obligation: %+v", member)
		}
	}
	if members[0].task == members[1].task || members[1].task == members[2].task {
		t.Fatal("members share an execution identity")
	}
}

func TestRepairGateFailureKeepsObligationAndFiniteAuthorization(t *testing.T) {
	t.Parallel()
	for _, severity := range []string{"P1", "P2"} {
		t.Run(severity, func(t *testing.T) {
			cd, err := definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
			if err != nil {
				t.Fatal(err)
			}
			s := &State{RunID: "run", RouteConfirmed: true, SelectedGates: []string{"quality"}, Results: map[string]WorkerResult{}, DispatchBindings: map[string]WorkBinding{}, DispatchIssueRevisions: map[string]uint64{}, PendingAsks: map[string]PendingAsk{}, Decisions: map[string]RecordedDecision{}}
			s.Tasks = map[TaskKey]Task{}
			task := pipelineTask(cd, "engine.repair.v7", "candidate")
			s.Validation = &Validation{Generation: 1, RequirementRevision: "req", Findings: map[string]*ValidationFinding{}, Problems: map[string]*ValidationProblem{}, Waves: []ValidationWave{{ID: "wave", Generation: 1, RequirementRevision: "req", Status: "REPAIR", Counted: true, Repair: &ValidationRepair{Task: task, Problems: []string{"original"}}}}}
			w := &s.Validation.Waves[0]
			base := developmentplan.DevelopmentBatch{ID: "parser", Subtasks: []developmentplan.DevelopmentSubtask{{ID: "parse", Description: "parse"}}, Artifacts: []string{"parser.go"}, Deliverable: "parser", PublicEntry: "app", Interfaces: "input", StateBoundary: "none", Risk: "normal input", DoD: []developmentplan.DevelopmentCriterion{{ID: "normal", Description: "normal input"}}, Checks: []developmentplan.DevelopmentCheck{{ID: "build", Command: "go build ./..."}}, Rollback: "revert", Recovery: "retry", Handoff: "parser output", ContextCost: "one file"}
			other := base
			other.ID = "logging"
			other.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "log", Description: "log"}}
			other.Artifacts = []string{"logging.go"}
			p := &developmentplan.GranularityReview{Reason: "two independent owned boundaries", VerificationTier: "FINAL", Batches: []developmentplan.DevelopmentBatch{base, other}}
			binding := WorkBinding{Task: task, WaveID: w.ID, Generation: 1, RequirementRevision: "req", RouteScope: s.validationRouteDigest(s.RouteConfirmed)}
			s.DispatchBindings["plan"] = binding
			e := (&Engine{cfg: Config{Definition: cd}}).Begin(Snapshot{State: s}, fixtureExecutables("go"))
			plan := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "plan", Outcome: OutcomePass, Validation: &ValidationResult{Binding: binding, Status: "PASS", GranularityReview: p}}}
			if err := e.acceptValidationResult(s, plan, 2); err != nil {
				t.Fatal(err)
			}
			s.Results["plan"] = plan
			complete := func(member repairWork) {
				r := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: member.task.String() + ":completed", Outcome: OutcomePass, Validation: &ValidationResult{Binding: WorkBinding{Task: member.task, WaveID: w.ID, Generation: 1, RequirementRevision: "req"}, Status: "PASS", Development: &DevelopmentEvidence{Paths: member.batch.Artifacts, Summary: "completed owned behavior", Completion: &developmentplan.DevelopmentCompletion{DoD: map[string]string{"normal": "normal input verified"}, Handoff: "owned boundary delivered"}}}}}
				r.Validation.Binding.PlanRequest = member.planAction
				r.Validation.Binding.BatchID = member.batch.ID
				r.Validation.Binding.WorkspaceID = r.ActionID + ":workspace"
				s.Results[r.ActionID] = r
				s.DispatchBindings[r.ActionID] = r.Validation.Binding
				recordDevelopmentChecksFixture(t, s, r.ActionID, *member.batch)
				freezeRepair(t, s, member.task)
			}
			for _, member := range s.repairMembers(w) {
				complete(member)
			}
			if s.completedValidationWaves() != 1 {
				t.Fatal("member count increased business repairs")
			}
			fail := func(member repairWork) {
				s.ensureRepairGates(cd)
				key, target := s.memberGateTarget(member, "quality")
				if target == nil {
					t.Fatal("missing member gate")
				}
				b, _ := s.repairGateBinding(key, s.repairWork())
				action := key.String() + ":review"
				s.DispatchBindings[action] = b
				r := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: action, Outcome: OutcomePass, Validation: &ValidationResult{Binding: b, Status: map[string]string{"P1": "FAIL", "P2": "PASS"}[severity], Findings: []review.Finding{{Severity: severity, Message: "normal command behavior fails", Requirement: "AC-001", NormalPath: "app normal", ActualError: "wrong normal output", DeferralImpact: "normal command unusable", SeverityRationale: "normal behavior contract", Locations: []string{"parser.go:1"}}}}}}
				if err := e.acceptValidationResult(s, r, 2); err != nil {
					t.Fatal(err)
				}
				s.Results[action] = r
				var finding string
				for id, f := range s.Validation.Findings {
					if f.Target == key.String() {
						finding = id
					}
				}
				resolution := FindingResolution{FindingID: finding, Decision: "NEW", RootCause: "normal output", Severity: severity, Reason: "observed source-specific failure"}
				if err := e.adjudicateValidation(s, w, []FindingResolution{resolution}, 10); err != nil {
					t.Fatal(err)
				}
			}
			members := s.repairMembers(w)
			s.ensureRepairGates(cd)
			_, otherTarget := s.memberGateTarget(members[1], "quality")
			otherTarget.Status = "PASS"
			fail(members[0])
			correction := s.repairMembers(w)[0]
			if correction.task == members[0].task || correction.previous == nil || correction.wave.Repair.Task != task {
				t.Fatal("gate correction lost original obligation or frozen source")
			}
			if severity == "P2" {
				input := s.repairInput(correction.task)
				if input == nil || !input.Obligation.PureP2 || w.Repair.PureP2 {
					t.Fatal("member P2 correction lost its self-run duty in issued input")
				}
				if len(s.repairGates(correction)) != 0 || s.completedValidationWaves() != 1 {
					t.Fatal("P2 correction repeated gate or spent a business round")
				}
				return
			}
			if s.completedValidationWaves() != 2 {
				t.Fatal("new P1 source did not count one business repair")
			}
			complete(correction)
			fail(correction)
			next := s.repairMembers(w)[0]
			if s.completedValidationWaves() != settings.DefaultRoundLimit || s.repairExtraAuthorized(&next) {
				t.Fatal("exhausted source acquired stale authority")
			}
			s.AppliedConfigurations = []AppliedConfiguration{appliedAt(11, settings.Configuration{RoundLimits: map[string]int{"repair": 64}})}
			if s.repairRoundBlocked(&next) {
				t.Fatal("configured capacity ignored counted waves plus per-batch gate depth")
			}
			s.AppliedConfigurations = append(s.AppliedConfigurations, appliedAt(12, settings.Configuration{RoundLimits: map[string]int{"repair": 1}}))
			if !s.repairRoundBlocked(&next) || s.completedValidationWaves() != 3 {
				t.Fatal("lowering the limit changed the combined business count")
			}
			s.PendingAsks["grant"] = PendingAsk{Validation: &ValidationRequest{Kind: "REPAIR", Binding: WorkBinding{Task: next.task}}}
			s.Decisions["grant"] = RecordedDecision{Choice: "approve"}
			if !s.repairExtraAuthorized(&next) {
				t.Fatal("exact source grant missing")
			}
			complete(next)
			fail(next)
			later := s.repairMembers(w)[0]
			w.ExtraAuthorized = true
			if s.repairExtraAuthorized(&later) {
				t.Fatal("an earlier source grant authorized the next failure")
			}
		})
	}
}

// State acceptance and native consumption share the same case evidence owner.
func TestRepairEvidenceUsesSelectedManifests(t *testing.T) {
	t.Parallel()
	manifests := []qa.AcceptanceManifest{{Binding: qa.ManifestBinding{ReviewKind: qa.ReviewMerge}, Cases: []qa.AcceptanceCase{{CaseID: "changed"}, {CaseID: "unchanged"}}}}
	s := &State{SelectedGates: []string{settings.MergeQAID}, Validation: &Validation{Sets: map[qa.ReviewKind]*CaseSet{qa.ReviewMerge: {Manifest: manifests[0]}}}}
	row := RepairCaseEvidence{Mode: qa.ReviewMerge, CaseID: "changed", Result: qa.ExecutedPass, Procedure: "ran exact changed-case command", Observation: "exit=0 output matched changed-case bytes", Comparison: "matched exact declared changed-case oracle"}
	for _, scenario := range []string{"subset", "all", "extra", "outside", "duplicate-affected", "duplicate-run", "wrong-mode", "bad-status", "empty-reason", "missing-optional", "missing-required", "empty-required", "ambiguous"} {
		t.Run(scenario, func(t *testing.T) {
			d := DevelopmentEvidence{AffectedCases: []string{"changed"}, CaseRuns: []RepairCaseEvidence{row}}
			require := false
			approved := manifests
			valid := true
			switch scenario {
			case "all":
				d.AffectedCases = append(d.AffectedCases, "unchanged")
				other := row
				other.CaseID = "unchanged"
				d.CaseRuns = append(d.CaseRuns, other)
			case "extra":
				other := row
				other.CaseID = "unchanged"
				d.CaseRuns = append(d.CaseRuns, other)
				valid = false
			case "outside":
				d.AffectedCases = []string{"outside"}
				valid = false
			case "duplicate-affected":
				d.AffectedCases = append(d.AffectedCases, "changed")
				valid = false
			case "duplicate-run":
				d.CaseRuns = append(d.CaseRuns, row)
				valid = false
			case "wrong-mode":
				d.CaseRuns[0].Mode = qa.ReviewBlackbox
				valid = false
			case "bad-status":
				d.CaseRuns[0].Result = qa.ExecutedFail
				valid = false
			case "empty-reason":
				d.CaseRuns[0].Comparison = ""
				valid = false
			case "missing-optional":
				d.CaseRuns = nil
			case "missing-required":
				d.CaseRuns = nil
				require = true
				valid = false
			case "empty-required":
				d.AffectedCases = nil
				d.CaseRuns = nil
				require = true
				valid = false
			case "ambiguous":
				approved = append(append([]qa.AcceptanceManifest{}, manifests...), manifests[0])
				valid = false
			}
			shared := ValidateRepairEvidence(approved, d, require)
			if (shared == nil) != valid {
				t.Fatalf("shared evidence %s: %v", scenario, shared)
			}
			if scenario != "ambiguous" {
				actual := s.validateRepairEvidence(d, require)
				if (actual == nil) != (shared == nil) || actual != nil && actual.Error() != shared.Error() {
					t.Fatalf("state evidence differs: %v / %v", actual, shared)
				}
			}
		})
	}
}

func fixtureRepairBatchID(s *State, key TaskKey) string {
	if w := s.repairMember(key); w != nil && w.batch != nil {
		return w.batch.ID
	}
	return ""
}

func TestWaivedProblemStaysWaivedOnLaterCandidates(t *testing.T) {
	t.Parallel()
	gateTask := func(scope string) TaskKey { return TaskKey{Node: "validation", Step: "gate", Scope: scope} }
	failedGate := func(scope, gate, action string) *ValidationTarget {
		return &ValidationTarget{Task: gateTask(scope), Kind: "GATE", Gate: gate, Status: OutcomeFail, ResultAction: action}
	}
	finding := func(id, wave string, target *ValidationTarget, problem, decision string) *ValidationFinding {
		return &ValidationFinding{ID: id, WaveID: wave, Target: target.Task.String(), History: []FindingResolution{{FindingID: id, ProblemID: problem, Decision: decision, Severity: "P1", AcceptedRevision: 1}}}
	}
	first := failedGate("first:quality", "quality", "first-quality")
	repeated := failedGate("second:quality", "quality", "second-quality")
	fresh := failedGate("second:security", "security", "second-security")
	s := &State{Decisions: map[string]RecordedDecision{}, PendingAsks: map[string]PendingAsk{}, DispatchBindings: map[string]WorkBinding{}, Tasks: map[TaskKey]Task{}}
	s.Validation = &Validation{
		Problems: map[string]*ValidationProblem{"waived": {ID: "waived", FindingIDs: []string{"original"}}, "fresh": {ID: "fresh", FindingIDs: []string{"new"}}},
		Findings: map[string]*ValidationFinding{},
		Waves: []ValidationWave{
			{ID: "first", Candidate: qa.ValidationCandidate{Identity: "base"}, Targets: map[string]*ValidationTarget{first.Task.String(): first}},
			{ID: "second", Candidate: qa.ValidationCandidate{Identity: "repaired"}, Targets: map[string]*ValidationTarget{repeated.Task.String(): repeated, fresh.Task.String(): fresh}},
		},
	}
	for _, f := range []*ValidationFinding{
		finding("original", "first", first, "waived", FindingNew),
		finding("again", "second", repeated, "waived", FindingSameAs),
		finding("new", "second", fresh, "fresh", FindingNew),
	} {
		s.Validation.Findings[f.ID] = f
	}
	s.PendingAsks["waive"] = PendingAsk{Validation: &ValidationRequest{Kind: validationRequestValidationDetailDisposition, Binding: WorkBinding{WaveID: "first"}, Obligations: []string{"waived"}}}
	s.Decisions["waive"] = RecordedDecision{Choice: "waive", Validation: &ValidationDecision{Obligations: []string{"waived"}, Reason: "accepted risk"}}
	got := s.validationObligations(&s.Validation.Waves[1])
	if !reflect.DeepEqual(got, []string{"fresh"}) {
		t.Fatalf("obligations on the repaired candidate = %v, want only the new problem", got)
	}
}
