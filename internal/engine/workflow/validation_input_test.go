package workflow

import (
	"encoding/json"
	"fmt"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/settings"
)

// Project the supplied action independently of dispatch readiness.
func (s *State) validationInputFixture(pending PendingAction, cd *definition.CompiledDefinition) ValidationInput {
	var input ValidationInput
	_, sources, receipts := s.validationWorkApplicability(s.DispatchBindings[pending.ActionID], cd, &input)
	return s.validationInput(pending, cd, input, sources, receipts)
}

func TestSemanticRejectionFeedbackRequiresOriginalBinding(t *testing.T) {
	t.Parallel()
	for _, changed := range []string{"none", "task", "binding", "previous", "attempt"} {
		t.Run(changed, func(t *testing.T) {
			key := TaskKey{Node: "qa", Step: "design", Scope: "current-duty"}
			pending := PendingAction{ActionID: "retry", Task: key, AttemptID: "current-attempt"}
			binding := WorkBinding{Task: key, Generation: 2, RequirementRevision: "confirmed"}
			cd := &definition.CompiledDefinition{Steps: []definition.CompiledStep{{Header: definition.CompiledHeader{ID: "design"}, Payload: definition.CompiledAgentStep{Handler: "engine.qa.design.v6"}}}}
			state := &State{DispatchBindings: map[string]WorkBinding{"retry": binding, "rejected": binding}, RejectedResults: map[string]RejectedResult{"rejected": {ActionID: "rejected", Task: key, AttemptID: "original-attempt", Status: "REJECTED_INVALID_RESULT", Reason: "original semantic defect", Payload: WorkerResult{WorkerResultPayload: WorkerResultPayload{Outcome: OutcomePass}}}}, RecoveryRecords: []RecoveryRecord{{ActionID: "rejected", Task: key, AttemptID: "original-attempt", Detail: "original semantic defect"}}, Validation: &Validation{Sets: map[qa.ReviewKind]*CaseSet{}}}
			state.Tasks = map[TaskKey]Task{}
			state.setAttemptFixture(key, Attempt{IssuedAction: IssuedAction{ActionID: "rejected", Task: key}, ID: "original-attempt"}, true)
			state.setAttemptFixture(key, Attempt{IssuedAction: IssuedAction{ActionID: pending.ActionID, Task: key}, ID: pending.AttemptID, PreviousAction: "rejected"}, false)
			switch changed {
			case "task":
				rejected := state.RejectedResults["rejected"]
				rejected.Task.Scope = "another-duty"
				state.RejectedResults["rejected"] = rejected
			case "binding":
				previous := binding
				previous.Generation = 1
				state.DispatchBindings["rejected"] = previous
			case "previous":
				attempt := state.Attempts[pending.AttemptID]
				attempt.PreviousAction = "another-execution"
				state.setAttemptFixture(key, attempt, false)
			case "attempt":
				rejected := state.RejectedResults["rejected"]
				rejected.AttemptID = "another-attempt"
				state.RejectedResults["rejected"] = rejected
			}
			input := state.validationInputFixture(pending, cd)
			if (input.Interruption != nil) != (changed == "none") {
				t.Fatal("rejection feedback crossed its original binding", input.Interruption)
			}
		})
	}
}

func TestValidationInputIssuesReviewScopeFromBaseline(t *testing.T) {
	t.Parallel()
	key := TaskKey{Node: "qa", Step: "review", Scope: "1:BLACKBOX:case-version"}
	pending := PendingAction{ActionID: "review-action", Task: key}
	cd := &definition.CompiledDefinition{Steps: []definition.CompiledStep{{Header: definition.CompiledHeader{ID: "review"}, Payload: definition.CompiledAgentStep{Handler: "engine.qa.review.rationale.v2"}}}}
	set := &CaseSet{Manifest: qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: qa.ReviewBlackbox}}}
	state := &State{RunID: "run", SelectedGates: []string{"blackbox"}, DispatchBindings: map[string]WorkBinding{pending.ActionID: {Task: key, RequirementRevision: "issued-revision"}}, Validation: &Validation{Sets: map[qa.ReviewKind]*CaseSet{qa.ReviewBlackbox: set}}}
	if input := state.validationInputFixture(pending, cd); input.ReviewScope != qa.ScopeFull || input.Binding.RequirementRevision != "issued-revision" {
		t.Fatal("first review did not receive original binding and FULL baseline")
	}
	set.ReviewHistory = []qa.CaseReviewEvidence{{Manifest: qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: qa.ReviewWhitebox}}, Review: qa.ReviewResult{Scope: qa.ScopeFull}}}
	if state.validationInputFixture(pending, cd).ReviewScope != qa.ScopeFull {
		t.Fatal("another mode supplied the baseline")
	}
	set.ReviewHistory = append(set.ReviewHistory, qa.CaseReviewEvidence{Manifest: set.Manifest, Review: qa.ReviewResult{Scope: qa.ScopeFull}})
	if state.validationInputFixture(pending, cd).ReviewScope != qa.ScopeAffected {
		t.Fatal("established baseline did not issue AFFECTED")
	}
}

func TestSharedReviewInheritanceIncludesApprovedOperations(t *testing.T) {
	t.Parallel()
	step := qa.SharedStep{ID: "setup", Procedure: "prepare documented public state", Operations: []qa.Operation{{Kind: qa.OperationShell, Command: "./app prepare", Stdin: "original input"}}}
	set := &CaseSet{Manifest: qa.AcceptanceManifest{SharedSteps: []qa.SharedStep{step}, Cases: []qa.AcceptanceCase{{CaseID: "case", SharedSteps: []string{"setup"}}}}}
	set.ReviewHistory = []qa.CaseReviewEvidence{{Manifest: set.Manifest, Review: qa.ReviewResult{SharedStepDecisions: []qa.ReviewDecision{{ID: "setup", Status: qa.StatusPass, Reason: "approved shared operation and oracle context"}}}}}
	state := &State{Validation: &Validation{Sets: map[qa.ReviewKind]*CaseSet{qa.ReviewBlackbox: set}}}
	if state.casePositions(qa.ReviewBlackbox)[1].Standing != CaseCarried {
		t.Fatal("identical approved shared operations lost inheritance")
	}
	before := qa.CaseReviewIdentity(set.Manifest, "case")
	changed := step
	changed.Operations = []qa.Operation{{Kind: qa.OperationShell, Command: "./app prepare-other", Stdin: "original input"}}
	set.Manifest.SharedSteps = []qa.SharedStep{changed}
	if state.casePositions(qa.ReviewBlackbox)[1].Standing != CasePending || qa.CaseReviewIdentity(set.Manifest, "case") == before {
		t.Fatal("changed approved operations inherited old review identity")
	}
}

func TestSharedTestMaterialInheritanceRequiresCandidateContent(t *testing.T) {
	t.Parallel()
	for _, variant := range []string{"same", "empty", "equivalent", "changed", "unavailable"} {
		t.Run(variant, func(t *testing.T) {
			decision := qa.ReviewDecision{ID: "setup", Status: qa.StatusPass, Reason: "Read the associated fixture and independently classified it as test material"}
			manifest := qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: qa.ReviewWhitebox}, SharedSteps: []qa.SharedStep{{ID: "setup", Files: []string{"fixture.data"}, Procedure: "prepare the test input"}}}
			set := &CaseSet{Candidate: "after", Manifest: manifest, ReviewHistory: []qa.CaseReviewEvidence{{Candidate: "before", Manifest: manifest, Review: qa.ReviewResult{Scope: qa.ScopeFull, SharedStepDecisions: []qa.ReviewDecision{decision}}}}}
			state := &State{HostActionReceipts: map[string]HostActionReceipt{}, PendingHostActions: map[string]HostActionIntent{}}
			if variant == "same" {
				set.Candidate = "before"
			}
			if variant == "empty" {
				set.Candidate = ""
			}
			if variant == "equivalent" || variant == "changed" {
				for _, identity := range []string{"before", "after"} {
					digest := "sha256:original-tree"
					if variant == "changed" && identity == "after" {
						digest = "sha256:changed-fixture"
					}
					raw, err := json.Marshal(CandidateEvidence{Identity: identity, Digest: digest, ParametersDigest: "payload:" + identity})
					if err != nil {
						t.Fatal(err)
					}
					var values map[string]any
					if err := json.Unmarshal(raw, &values); err != nil {
						t.Fatal(err)
					}
					state.PendingHostActions[identity] = HostActionIntent{ActionID: identity, PayloadDigest: "payload:" + identity, Adapter: &AdapterHostAction{Operation: "op.candidate", Params: map[string]any{"stage": "QA_ARTIFACT"}}}
					state.HostActionReceipts[identity] = HostActionReceipt{ActionID: identity, AdapterOperation: "op.candidate", Status: HostActionStatusExecuted, AdapterEvidence: &AdapterEvidence{Values: values}}
				}
			}
			allowed := variant == "same" || variant == "equivalent"
			state.Validation = &Validation{Sets: map[qa.ReviewKind]*CaseSet{qa.ReviewWhitebox: set}}
			if got := state.casePositions(qa.ReviewWhitebox)[0].Standing; (got == CaseCarried) != allowed {
				t.Fatalf("the shared material is %v, expected approval=%v", got, allowed)
			}
			inherited := decision
			inherited.Inherited = true
			submitted := qa.ReviewResult{Binding: manifest.Binding, Scope: qa.ScopeAffected, SharedStepDecisions: []qa.ReviewDecision{inherited}}
			if err := submitted.ValidateReviewPolicy(set.ReviewHistory, *state.carriedCaseReview(qa.ReviewWhitebox)); (err == nil) != allowed {
				t.Fatalf("shared approval admission=%v, expected approval=%v", err, allowed)
			}
		})
	}
}

func TestIntakeConfirmationFollowsSignedWorkEpoch(t *testing.T) {
	t.Parallel()
	initial := &IntakeConfirmationReceipt{RequirementRevision: "same-requirement", SolutionRevision: "initial-solution"}
	confirmed := &IntakeConfirmationReceipt{RequirementRevision: "same-requirement", SolutionRevision: "confirmed-solution"}
	latest := &IntakeConfirmationReceipt{RequirementRevision: "same-requirement", SolutionRevision: "latest-solution"}
	for _, variant := range []string{"initial", "confirmed", "retry", "unissued", "before-confirmation", "missing-epoch", "wrong-requirement", "missing-intake"} {
		t.Run(variant, func(t *testing.T) {
			binding := WorkBinding{Task: TaskKey{Node: "qa", Step: "review"}, RequirementRevision: "same-requirement", Generation: 5}
			issued := uint64(6)
			want := confirmed
			switch variant {
			case "initial":
				binding.Generation, want = 0, initial
			case "retry":
				issued = 20
			case "unissued":
				issued, want = 0, nil
			case "before-confirmation":
				issued, want = 4, nil
			case "missing-epoch":
				binding.Generation, want = 4, nil
			case "wrong-requirement":
				binding.RequirementRevision, want = "another-requirement", nil
			case "missing-intake":
				want = nil
			}
			state := &State{IntakeConfirmationReceipt: initial, RequirementRevisions: []ConfirmedRevision{{Revision: initial.RequirementRevision, StateRevision: 1}, {Revision: confirmed.RequirementRevision, StateRevision: 5, Intake: confirmed}, {Revision: latest.RequirementRevision, StateRevision: 10, Intake: latest}}, DispatchBindings: map[string]WorkBinding{"original": binding}, DispatchIssueRevisions: map[string]uint64{"original": issued}}
			if variant == "missing-intake" {
				state.RequirementRevisions[1].Intake = nil
			}
			if got := state.intakeConfirmationForWork(binding); got != want {
				t.Fatalf("signed confirmation = %v, want %v", got, want)
			}
		})
	}
}

func TestCarriedReviewRequiresOriginalCasesAndCandidate(t *testing.T) {
	t.Parallel()
	cd := &definition.CompiledDefinition{Steps: []definition.CompiledStep{{Header: definition.CompiledHeader{NodeID: "qa", ID: "design"}, Payload: definition.CompiledAgentStep{Handler: "engine.qa.design.v6"}}, {Header: definition.CompiledHeader{NodeID: "qa", ID: "review"}, Payload: definition.CompiledAgentStep{Handler: "engine.qa.review.rationale.v2"}}}}
	for _, mode := range []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox, qa.ReviewMerge} {
		for _, variant := range []string{"carry", "no-carry", "redo", "missing-intake", "redesigned-cases", "candidate-content", "reopened"} {
			t.Run(string(mode)+"/"+variant, func(t *testing.T) {
				original := qa.AcceptanceManifest{Binding: qa.ManifestBinding{SourceBinding: qa.SourceBinding{RunID: "run", RequirementRevision: "original", SolutionRevision: "original-solution"}, ReviewKind: mode, RouteScope: "original-route"}, Cases: []qa.AcceptanceCase{{CaseID: "case", Oracle: "documented result"}}}
				set := &CaseSet{Status: "REVIEW", DesignTask: pipelineTask(cd, "engine.qa.design.v6", fmt.Sprintf("0:%s:1", mode)), Manifest: original, Candidate: "original-candidate"}
				state := &State{RunID: "run", SelectedGates: []string{"blackbox", "whitebox", settings.MergeQAID}, IntakeConfirmationReceipt: &IntakeConfirmationReceipt{RequirementRevision: "original", SolutionRevision: "original-solution"}, Validation: &Validation{Generation: 10, RequirementRevision: "current", Sets: map[qa.ReviewKind]*CaseSet{mode: set}}}
				binding := WorkBinding{Task: state.reviewTask(mode, 0, digestOfCanonical(original), cd), RequirementRevision: "original", RouteScope: "original-route", CaseVersion: digestOfCanonical(original), Candidate: "original-candidate"}
				choice := RequirementWorkDecision{Work: RequirementWork{ActionID: "review", Task: binding.Task, RequirementRevision: "original", IssuedRevision: 2}, Disposition: RequirementWorkCarry, Reason: "unchanged review duty"}
				state.RequirementRevisions = []ConfirmedRevision{{Revision: "original", StateRevision: 1}, {Revision: "current", StateRevision: 10, Intake: &IntakeConfirmationReceipt{RequirementRevision: "current", SolutionRevision: "current-solution"}, WorkDecisions: []RequirementWorkDecision{choice}}}
				state.DispatchBindings = map[string]WorkBinding{"review": binding}
				state.DispatchIssueRevisions = map[string]uint64{"review": 2}
				set.Manifest.Binding.RequirementRevision, set.Manifest.Binding.SolutionRevision, set.Manifest.Binding.RouteScope = "current", "current-solution", "current-route"
				switch variant {
				case "no-carry":
					state.RequirementRevisions[1].WorkDecisions = nil
				case "redo":
					state.RequirementRevisions[1].WorkDecisions[0].Disposition = RequirementWorkRedo
				case "missing-intake":
					state.IntakeConfirmationReceipt = nil
				case "redesigned-cases":
					// Only an accepted design changes the cases under review.
					set.DesignTask.Scope += ":redesigned"
					set.Manifest.Cases[0].Oracle = "another result"
				case "candidate-content":
					set.Candidate = "changed-candidate"
				case "reopened":
					set.Status = "THAWED"
					state.PendingAsks = map[string]PendingAsk{"reopen": {Validation: &ValidationRequest{Kind: "THAW", Mode: mode}}}
					state.Decisions = map[string]RecordedDecision{"reopen": {Choice: "approve", Revision: 11}}
				}
				allowed := variant == "carry" || variant == "candidate-content" && mode != qa.ReviewWhitebox
				if got := state.validationWorkCurrent(binding, cd); got != allowed {
					t.Fatalf("review applicability = %t, want %t", got, allowed)
				}
			})
		}
	}
}
