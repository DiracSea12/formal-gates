package workflow

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/settings"
)

func TestRevisionCheckpointReducesOutstandingSources(t *testing.T) {
	affected := []string{"rows", "count"}
	issued := qa.AcceptanceManifest{
		Cases: []qa.AcceptanceCase{
			{CaseID: "rows", SharedSteps: []string{"fixture"}},
			{CaseID: "count", SharedSteps: []string{"fixture"}},
		},
		SharedSteps: []qa.SharedStep{{ID: "fixture", Procedure: "load rows"}},
	}
	revision := &QARevisionInstruction{Execution: &QARevisionExecution{
		CommandCases:   []string{"rows", "rows", "count"},
		CommandSources: []string{"shared:fixture", "case:rows", "case:count"},
	}}
	proposal := issued
	proposal.Cases = slices.Clone(issued.Cases)
	proposal.Cases[0].SharedSteps = nil
	if err := revision.ValidateDesignRevision(issued, proposal, affected, &ValidationResult{Checkpoint: true}); err == nil {
		t.Fatal("the second case still requires the shared preparation")
	}
	proposal.Cases[0].TestRef = "rows_test.go::TestRows"
	if err := revision.ValidateDesignRevision(issued, proposal, affected, &ValidationResult{Checkpoint: true}); err != nil {
		t.Fatal("exact test did not resolve the first case", err)
	}
	issued = proposal
	proposal.Cases = slices.Clone(issued.Cases)
	proposal.Cases[1].TestRef = "rows_test.go::TestCount"
	proposal.SharedSteps = nil
	proposal.Cases[1].SharedSteps = nil
	proposal.Cases[0].TestRef = "rows.feature::Rows"
	if err := revision.ValidateDesignRevision(issued, proposal, affected, &ValidationResult{Checkpoint: true}); err == nil {
		t.Fatal("fewer missing calls hid a regression to a non-executable label")
	}
	proposal.Cases[0].TestRef = issued.Cases[0].TestRef
	if err := revision.ValidateDesignRevision(issued, proposal, affected, &ValidationResult{Checkpoint: true}); err != nil {
		t.Fatal("the remaining duties were completed", err)
	}
	if err := revision.ValidateDesignRevision(issued, proposal, affected, &ValidationResult{}); err != nil {
		t.Fatal("complete proposal was not ready for review", err)
	}
}

func TestRevisionCheckpointCannotRotateFailedCases(t *testing.T) {
	reviewed := qa.AcceptanceManifest{Cases: []qa.AcceptanceCase{{CaseID: "rows", Oracle: "read rows"}, {CaseID: "count", Oracle: "read count"}}}
	revision := &QARevisionInstruction{ReviewFeedback: &qa.ReviewResult{CaseDecisions: []qa.ReviewDecision{
		{ID: "rows", Status: qa.StatusFail, Reason: "verify row order"},
		{ID: "count", Status: qa.StatusFail, Reason: "verify count"},
	}}}
	revision.bindFailedItems(reviewed, nil, nil)
	draft := reviewed
	draft.Cases = slices.Clone(reviewed.Cases)
	draft.Cases[0].Oracle = "require both rows in input order"
	checkpoint := &ValidationResult{Checkpoint: true}
	if err := revision.ValidateDesignRevision(reviewed, draft, nil, checkpoint); err != nil {
		t.Fatal(err)
	}
	next := draft
	next.Cases = slices.Clone(draft.Cases)
	next.Cases[0].Oracle = "compare every field of both rows in input order"
	if err := revision.ValidateDesignRevision(draft, next, nil, checkpoint); err == nil {
		t.Error("another edit to rows left count unresolved")
	}
	next.Cases[0] = reviewed.Cases[0]
	next.Cases[1].Oracle = "require count 2"
	if err := revision.ValidateDesignRevision(draft, next, nil, checkpoint); err == nil {
		t.Error("switching unresolved cases advanced the draft")
	}
	next.Cases[0] = draft.Cases[0]
	if err := revision.ValidateDesignRevision(draft, next, nil, checkpoint); err != nil {
		t.Fatal(err)
	}
	if err := revision.ValidateDesignRevision(next, next, nil, &ValidationResult{}); err != nil {
		t.Fatal(err)
	}
	final := next
	final.Cases = slices.Clone(next.Cases)
	final.Cases[1].Oracle = "require count 2 and no additional output"
	if err := revision.ValidateDesignRevision(next, final, nil, checkpoint); err == nil {
		t.Fatal("all items were already revised")
	}
	if err := revision.ValidateDesignRevision(next, final, nil, &ValidationResult{}); err != nil {
		t.Fatal("completion cannot refine a revised case", err)
	}
}

func TestRevisionCheckpointCanResolveCallsAndFeedbackSeparately(t *testing.T) {
	reviewed := qa.AcceptanceManifest{Cases: []qa.AcceptanceCase{{CaseID: "rows", Oracle: "read rows"}, {CaseID: "count"}}}
	revision := &QARevisionInstruction{
		ReviewFeedback: &qa.ReviewResult{CaseDecisions: []qa.ReviewDecision{{ID: "rows", Status: qa.StatusFail, Reason: "check the order"}}},
		Execution:      &QARevisionExecution{CommandSources: []string{"case:count"}},
	}
	revision.bindFailedItems(reviewed, nil, nil)
	rows := reviewed
	rows.Cases = slices.Clone(reviewed.Cases)
	rows.Cases[0].Oracle = "compare rows in input order"
	count := reviewed
	count.Cases = slices.Clone(reviewed.Cases)
	count.Cases[1].TestRef = "rows_test.go::TestCount"
	complete := qa.AcceptanceManifest{Cases: []qa.AcceptanceCase{rows.Cases[0], count.Cases[1]}}
	checkpoint := &ValidationResult{Checkpoint: true}
	for _, first := range []qa.AcceptanceManifest{rows, count} {
		if err := revision.ValidateDesignRevision(reviewed, first, nil, checkpoint); err != nil {
			t.Fatal("one duty could not advance independently", err)
		}
		if err := revision.ValidateDesignRevision(first, complete, nil, checkpoint); err != nil {
			t.Fatal("could not resolve the remaining duty", err)
		}
	}
	if revision.ValidateDesignRevision(rows, count, nil, checkpoint) == nil || revision.ValidateDesignRevision(count, rows, nil, checkpoint) == nil {
		t.Fatal("resolving one duty reopened the other")
	}
}

func TestQAArtifactRevisionLimitsRedesignToCurrentFailures(t *testing.T) {
	t.Parallel()
	e, state, _ := guardPipelineFixture(t)
	cd, mode := e.cfg.Definition, qa.ReviewBlackbox
	template, _, _ := qaOperationState(t)
	set := template.Validation.Sets[mode]
	state.RequirementRevisions[0].Coverage = &CoverageInventory{
		Sources: []qa.RequiredSource{{SourceID: "source", Category: qa.SolutionConstraint, Applicability: qa.QAApplicability}},
		Points:  set.Manifest.Points,
		Links:   []SourcePoint{{SourceID: "source", PointID: "point"}, {SourceID: "source", PointID: "other"}},
	}
	set.Manifest.Binding = state.manifestBinding(mode, state.coverageContract(nil).RequiredSources.Binding)
	set.Manifest.SharedSteps[0].Operations = nil
	for i := range set.Manifest.Cases {
		set.Manifest.Cases[i].Operations = nil
	}
	for _, id := range []string{"third", "fourth", "outside approval"} {
		item, edge := set.Manifest.Cases[1], set.Manifest.Edges[2]
		item.CaseID, edge.CaseID = id, id
		set.Manifest.Cases = append(set.Manifest.Cases, item)
		set.Manifest.Edges = append(set.Manifest.Edges, edge)
	}
	set.Status, set.Version = validationReview, set.Manifest.Version()
	set.DesignTask = pipelineTask(cd, definition.HandlerQADesign, "0:BLACKBOX:1:original")
	approved := []string{"case", "complement", "third", "fourth"}
	want := []string{"case", "fourth"}
	set.AffectedCases = slices.Clone(approved)
	state.Validation.Sets[mode] = set
	prior := *state.currentValidationWave()
	prior.Status = validationInvalidated
	prior.Coverage.Manifests = []qa.AcceptanceManifest{set.Manifest}
	prior.Versions = map[qa.ReviewKind]string{mode: set.Version}
	current := prior
	current.ID = "replacement-wave"
	approveBlackboxReopening(t, state, &prior, &current, approved[0])
	approval := state.PendingAsks[current.AuthorizationRequest].Validation
	approval.Kind, approval.AffectedCases = validationRequestQAArtifactRepair, approved
	approval.Binding = WorkBinding{WaveID: prior.ID, CaseVersion: set.Version}
	state.Decisions[current.AuthorizationRequest] = RecordedDecision{Choice: "approve", Revision: 6, Validation: &ValidationDecision{}}
	state.Validation.Waves = []ValidationWave{prior}
	state.applyRoundLimits(settings.Configuration{RoundLimits: map[string]int{"qa-blackbox": 1}}, 7)

	review := template.Validation.Waves[0].Reviews[0]
	review.Binding, review.SetStatus = set.Manifest.Binding, qa.StatusFail
	review.SourceDecisions[0].Status, review.PointDecisions[0].Status, review.PointDecisions[1].Status = qa.StatusFail, qa.StatusFail, qa.StatusFail
	review.SharedStepDecisions[0].Reason = "Preparation produces the declared input"
	review.CaseDecisions = nil
	for _, item := range set.Manifest.Cases {
		status, reason := qa.StatusPass, "Original procedure checks the required behavior"
		if slices.Contains(want, item.CaseID) {
			status, reason = qa.StatusFail, "The current test does not verify the required value"
		}
		review.CaseDecisions = append(review.CaseDecisions, qa.ReviewDecision{ID: item.CaseID, Status: status, Reason: reason})
	}
	reviewer := state.reviewTask(mode, state.Validation.Generation, set.Version, cd)
	binding := state.validationBinding(reviewer, cd)
	state.DispatchBindings["review"] = binding
	state.DispatchIssueRevisions["review"] = 8
	result := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "review", Outcome: OutcomePass, Validation: &ValidationResult{Binding: binding, Status: OutcomePass, Review: &review}}}
	if err := e.acceptValidationResult(state, result, 9); err != nil {
		t.Fatal(err)
	}
	state.Results["review"] = result
	// A stored draft can still carry the whole material approval. The newer
	// review must qualify the design with the same scope after loading it.
	set.AffectedCases = slices.Clone(approved)
	encoded, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	var restored State
	if err := json.Unmarshal(encoded, &restored); err != nil {
		t.Fatal(err)
	}
	state = &restored
	set = state.Validation.Sets[mode]
	design := pipelineTask(cd, definition.HandlerQADesign, state.nextDesignScope(mode, cd))
	binding = state.validationBinding(design, cd)
	state.DispatchBindings["redesign"] = binding
	state.DispatchIssueRevisions["redesign"] = 12
	input := state.validationInputFixture(PendingAction{ActionID: "redesign", Task: design}, cd)
	if !slices.Equal(input.AffectedCases, want) || input.RevisionInstruction == nil || input.RevisionInstruction.Review() == nil {
		t.Fatalf("restored redesign did not reuse its bound review: %v, %+v", input.AffectedCases, input.RevisionInstruction)
	}
	if id, request, _ := state.qaArtifactRevisionScope(mode); id != current.AuthorizationRequest || request == nil || !slices.Equal(request.AffectedCases, approved) {
		t.Fatal("the decisions on the rejections replaced the original material approval")
	}
	manifest := set.Manifest
	manifest.Cases = slices.Clone(manifest.Cases)
	manifest.Cases[0].Oracle = "check exact output value on the original input"
	manifest.Cases[3].Oracle = "reject the example with an incorrect value"
	accept := func(proposal qa.AcceptanceManifest) error {
		t.Helper()
		return e.acceptValidationResult(state, WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "redesign", Outcome: OutcomePass, Validation: &ValidationResult{Binding: binding, Status: OutcomePass, Manifest: &proposal}}}, 13)
	}
	for _, index := range []int{1, 2, 4} {
		proposal := manifest
		proposal.Cases = slices.Clone(proposal.Cases)
		proposal.Cases[index].Oracle = "an unrelated result"
		if err := accept(proposal); err == nil || rejectionCode(t, err) != CodeValidationEvidenceRejected {
			t.Fatalf("the approved redesign widened to case %d: %v", index+1, err)
		}
	}
	proposal := manifest
	proposal.SharedSteps = slices.Clone(proposal.SharedSteps)
	proposal.SharedSteps[0].Procedure = "different preparation"
	if err := accept(proposal); err == nil || rejectionCode(t, err) != CodeValidationEvidenceRejected {
		t.Fatal("the approved preparation was made editable", err)
	}
	checkpoint := &ValidationResult{Binding: binding, Status: OutcomePass, Manifest: &manifest, Checkpoint: true}
	if err := e.acceptValidationResult(state, WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: "redesign", Outcome: OutcomePass, Validation: checkpoint}}, 13); err != nil {
		t.Fatal(err)
	}
	resumed := state.validationInputFixture(PendingAction{ActionID: "redesign", Task: design}, cd)
	if resumed.ReviewedDesignDigest != set.Manifest.DesignDigest() || !resumed.Manifest.SameDesign(manifest) || !slices.Equal(resumed.AffectedCases, want) {
		t.Fatal("resumed design lost its reviewed baseline, draft or authorized scope")
	}
	if err := accept(set.Manifest); err == nil || rejectionCode(t, err) != CodeValidationEvidenceRejected {
		t.Fatal("return to the unchanged reviewed design was accepted", err)
	}
	if err := accept(manifest); err != nil {
		t.Fatal("the original issued redesign could not be accepted", err)
	}
	settled := state.Validation.Sets[mode]
	if settled.Status != validationReview || !settled.Manifest.SameDesign(manifest) {
		t.Fatal("the completed draft did not enter review intact")
	}
	carried, prepared := state.carriedCaseReview(mode), review.SharedStepDecisions[0]
	prepared.Inherited = true
	if len(carried.CaseDecisions) != 3 || carried.CaseDecisions[0].ID != "complement" || carried.CaseDecisions[1].ID != "third" || !slices.Equal(carried.SharedStepDecisions, []qa.ReviewDecision{prepared}) {
		t.Fatal("the next review lost its unaffected cases or shared preparation", carried)
	}
}

func TestScopedQADesignKeepsUnselectedCasesAndTheirPreparation(t *testing.T) {
	t.Parallel()
	approved := qa.AcceptanceManifest{
		Cases: []qa.AcceptanceCase{
			{CaseID: "selected", Steps: "original selected steps", SharedSteps: []string{"common", "selected-setup"}},
			{CaseID: "untouched", Steps: "original untouched steps", SharedSteps: []string{"common"}},
		},
		SharedSteps: []qa.SharedStep{{ID: "common", Procedure: "stable setup"}, {ID: "selected-setup", Artifacts: []string{"output described in prose"}}},
		Edges:       []qa.CoverageEdge{{CaseID: "selected", SourceID: "requirement"}, {CaseID: "untouched", SourceID: "requirement"}},
	}
	proposed := qa.AcceptanceManifest{
		Cases: []qa.AcceptanceCase{
			{CaseID: "selected", Steps: "valid repair", SharedSteps: []string{"common", "selected-setup"}},
			{CaseID: "untouched", Steps: "unapproved change", SharedSteps: []string{"common"}},
			{CaseID: "extra", SharedSteps: []string{"extra-setup"}},
		},
		SharedSteps: []qa.SharedStep{{ID: "common", Procedure: "unapproved common change"}, {ID: "selected-setup", Artifacts: []string{"real-output.txt"}}, {ID: "extra-setup"}},
		Edges:       append(append([]qa.CoverageEdge{}, approved.Edges...), qa.CoverageEdge{CaseID: "extra", SourceID: "requirement"}),
	}
	got := qa.ScopedDesign(approved, proposed, []string{"selected"}, nil)
	want := approved
	want.Cases = []qa.AcceptanceCase{proposed.Cases[0], approved.Cases[1]}
	want.SharedSteps = []qa.SharedStep{approved.SharedSteps[0], proposed.SharedSteps[1]}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("scoped recovery lost the intended repair or changed an unselected input: %+v", got)
	}
	if projected := qa.ScopedDesign(approved, got, []string{"selected"}, nil); !reflect.DeepEqual(projected, got) {
		t.Fatal("an eligible incremental repair cannot be accepted through the same scope")
	}
}

func TestQAReviewRepairFollowsFailedSharedPreparation(t *testing.T) {
	manifest := qa.AcceptanceManifest{Cases: []qa.AcceptanceCase{
		{CaseID: "primary", SharedSteps: []string{"setup"}},
		{CaseID: "consumer", SharedSteps: []string{"setup"}},
		{CaseID: "independent"},
	}}
	failed := qa.ReviewResult{SharedStepDecisions: []qa.ReviewDecision{{ID: "setup", Status: qa.StatusFail}}}
	approved := []string{"primary", "consumer", "independent"}
	if got := qaReviewAffectedCases(manifest, &failed, approved); !slices.Equal(got, []string{"primary", "consumer"}) {
		t.Fatal("failed preparation did not select precisely its consumers", got)
	}
	approved = []string{"primary", "independent"}
	if got := qaReviewAffectedCases(manifest, &failed, approved); !slices.Equal(got, approved) {
		t.Fatal("shared preparation expanded the repair beyond its approval", got)
	}
	coverage := qa.ReviewResult{PointDecisions: []qa.ReviewDecision{{ID: "point", Status: qa.StatusFail}}}
	if got := qaReviewAffectedCases(manifest, &coverage, approved); !slices.Equal(got, approved) {
		t.Fatal("aggregate review without a named case lost the original repair scope", got)
	}
	revision := QARevisionInstruction{ReviewFeedback: &coverage}
	revision.bindFailedItems(manifest, approved, nil)
	if len(revision.FailedItems) != 0 {
		t.Fatal("aggregate feedback created case repair obligations")
	}
}

func TestWhiteboxRevisionFollowsReferencedFilesAcrossCheckpoints(t *testing.T) {
	mode := qa.ReviewWhitebox
	manifest := qa.AcceptanceManifest{
		Binding: qa.ManifestBinding{ReviewKind: mode},
		Cases: []qa.AcceptanceCase{
			{CaseID: "rows", TestRef: "rows_test.go::TestRows"},
			{CaseID: "count", SharedSteps: []string{"setup"}},
		},
		SharedSteps: []qa.SharedStep{{ID: "setup", Files: []string{"fixture.go"}}},
	}
	review := qa.ReviewResult{
		Binding:             manifest.Binding,
		CaseDecisions:       []qa.ReviewDecision{{ID: "rows", Status: qa.StatusFail}, {ID: "count", Status: qa.StatusFail}},
		SharedStepDecisions: []qa.ReviewDecision{{ID: "setup", Status: qa.StatusFail}},
	}
	set := &CaseSet{Manifest: manifest, ReviewHistory: []qa.CaseReviewEvidence{{Manifest: manifest, Review: review}}}
	binding := WorkBinding{CaseVersion: manifest.Version()}
	state := State{
		Validation:             &Validation{Sets: map[qa.ReviewKind]*CaseSet{mode: set}},
		DispatchIssueRevisions: map[string]uint64{"review": 5, "design": 6},
		Results:                map[string]WorkerResult{"review": {WorkerResultPayload: WorkerResultPayload{ActionID: "review", Validation: &ValidationResult{Binding: binding, Review: &review}}}},
	}
	instruction := state.qaRevisionInstruction(mode, binding, 6, definition.HandlerQADesign)
	draft := manifest
	draft.Cases = slices.Clone(manifest.Cases)
	draft.Cases[1].Oracle = "require the exact count"
	checkpoint := ValidationResult{Binding: binding, Manifest: &draft, Checkpoint: true, Development: &DevelopmentEvidence{Paths: []string{"rows_test.go"}}}
	if err := instruction.ValidateDesignRevision(manifest, draft, nil, &checkpoint); err != nil {
		t.Fatal(err)
	}
	state.RecoverableResults = map[string][]WorkerResult{"design": {{WorkerResultPayload: WorkerResultPayload{ActionID: "design", Validation: &checkpoint}}}}
	set.Manifest = draft
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	var restored State
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	revision := restored.qaRevisionInstruction(mode, binding, 6, definition.HandlerQADesign)
	result := ValidationResult{Development: &DevelopmentEvidence{Paths: []string{"unrelated.go"}}}
	if err := revision.ValidateDesignRevision(draft, draft, nil, &result); err == nil || !strings.Contains(err.Error(), "sharedSteps 原序号 1") {
		t.Fatal("unrelated files satisfied the failed preparation or checkpoint evidence was lost", err)
	}
	result.Development.Paths = []string{"fixture.go"}
	if err := revision.ValidateDesignRevision(draft, draft, nil, &result); err != nil {
		t.Fatal(err)
	}
	if err := instruction.ValidateDesignRevision(manifest, draft, nil, &result); err == nil || !strings.Contains(err.Error(), "cases 原序号 1") {
		t.Fatal("new checkpoint leaked into the original issue", err)
	}
}

func TestQADesignReceivesTheReasonsOfConsecutiveReturns(t *testing.T) {
	t.Parallel()
	e, state, _ := guardPipelineFixture(t)
	cd, mode := e.cfg.Definition, qa.ReviewBlackbox
	template, _, _ := qaOperationState(t)
	manifest := template.Validation.Sets[mode].Manifest
	state.RequirementRevisions[0].Coverage = &CoverageInventory{
		Sources: []qa.RequiredSource{{SourceID: "source", Category: qa.SolutionConstraint, Applicability: qa.QAApplicability}},
		Points:  manifest.Points,
		Links:   []SourcePoint{{SourceID: "source", PointID: "point"}, {SourceID: "source", PointID: "other"}},
	}
	manifest.Binding = state.manifestBinding(mode, state.coverageContract(nil).RequiredSources.Binding)
	manifest.SharedSteps[0].Operations = nil
	for i := range manifest.Cases {
		manifest.Cases[i].Operations = nil
	}
	delete(state.Validation.Sets, mode)
	issue := func(task TaskKey, revision uint64) PendingAction {
		t.Helper()
		action := PendingAction{ActionID: fmt.Sprintf("issue-%d", revision), Task: task}
		state.DispatchIssueRevisions[action.ActionID] = revision
		state.setAttemptFixture(task, Attempt{IssuedAction: IssuedAction{ActionID: action.ActionID, Task: task}}, false)
		e.bindBusinessAttempt(state, task)
		return action
	}
	accept := func(action PendingAction, value ValidationResult) {
		t.Helper()
		result := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: action.ActionID, Outcome: OutcomePass, Validation: &value}}
		if err := e.acceptValidationResult(state, result, state.DispatchIssueRevisions[action.ActionID]+1); err != nil {
			t.Fatal(err)
		}
		state.Results[action.ActionID] = result
		state.releaseAttempt(action.Task, true)
	}
	findings := func(input ValidationInput, place string) (reasons []string) {
		for _, exchange := range input.Exchanges[place] {
			reasons = append(reasons, exchange.Finding.Reason)
		}
		return reasons
	}
	reasons := []string{"check the original input", "check the completion signal", "check the original input"}
	for i, reason := range reasons {
		revision := uint64(5*i + 2)
		design := issue(pipelineTask(cd, definition.HandlerQADesign, state.nextDesignScope(mode, cd)), revision)
		input := state.validationInputFixture(design, cd)
		switch i {
		case 0:
			if input.RevisionInstruction != nil {
				t.Fatal("the initial design has a prior duty")
			}
		case 1:
			if r := input.RevisionInstruction; r.Review() == nil || len(input.Exchanges["case:case"]) != 1 {
				t.Fatal("the first return named earlier findings", input.Exchanges)
			}
		case 2:
			r := input.RevisionInstruction
			if r.Review() == nil || r.Decision != nil || !slices.Equal(findings(input, "case:case"), reasons[:2]) || !slices.Equal(findings(input, "sharedStep:setup"), []string{"read the prepared file", "check the file exists"}) {
				t.Fatal("automatic design lost continuous case or shared feedback", input.Exchanges)
			}
		}
		proposal := manifest
		proposal.Cases = slices.Clone(manifest.Cases)
		proposal.Cases[0].Steps = fmt.Sprintf("submit input %d and wait for completion", i)
		if i >= 1 {
			proposal.SharedSteps = slices.Clone(input.Manifest.SharedSteps)
			unchanged := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: design.ActionID, Outcome: OutcomePass, Validation: &ValidationResult{Binding: input.Binding, Status: OutcomePass, Manifest: &proposal}}}
			if _, err := e.prepareValidationResult(state, unchanged, revision+1); err == nil || !strings.Contains(err.Error(), "sharedSteps 原序号 1") {
				t.Fatal("case edit left the failed preparation unchanged", err)
			}
			proposal.SharedSteps[0].Procedure = fmt.Sprintf("prepare and read the file for input %d, verify it exists and contains the expected input", i)
		}
		accept(design, ValidationResult{Binding: input.Binding, Status: OutcomePass, Manifest: &proposal})
		set := state.Validation.Sets[mode]
		state.applyRoundLimits(settings.Configuration{RoundLimits: map[string]int{"qa-blackbox": len(reasons)}}, revision+1)
		task := state.reviewTask(mode, state.Validation.Generation, set.Version, cd)
		action := issue(task, revision+2)
		issued := state.validationInputFixture(action, cd)
		if issued.RevisionInstruction != nil {
			t.Fatal("independent review received design feedback", issued.RevisionInstruction)
		}
		fail := func(id, text string) qa.ReviewDecision {
			return qa.ReviewDecision{ID: id, Status: qa.StatusFail, Reason: text}
		}
		review := qa.ReviewResult{
			Binding: manifest.Binding, Scope: issued.ReviewScope, SetStatus: qa.StatusFail,
			SourceDecisions:     []qa.ReviewDecision{fail("source", "source coverage incomplete")},
			PointDecisions:      []qa.ReviewDecision{fail("point", "point coverage incomplete"), fail("other", "missing evidence")},
			CaseDecisions:       []qa.ReviewDecision{fail("case", reason), {ID: "complement", Status: qa.StatusPass, Reason: "validated other input"}},
			SharedStepDecisions: []qa.ReviewDecision{fail("setup", "read the prepared file")},
		}
		if i == 1 {
			review.SharedStepDecisions[0].Reason = "check the file exists"
		}
		accept(action, ValidationResult{Binding: issued.Binding, Status: OutcomePass, Review: &review})
	}
	design := issue(pipelineTask(cd, definition.HandlerQADesign, state.nextDesignScope(mode, cd)), 24)
	before := digestOfCanonical(state)
	issued := state.validationInputFixture(design, cd)
	instruction := issued.RevisionInstruction
	if instruction.Review() == nil || instruction.Decision != nil ||
		instruction.Review().SharedStepDecisions[0].Reason != "read the prepared file" || !slices.Equal(findings(issued, "case:case"), reasons) {
		t.Fatal("the next design lost the active review or an earlier round", instruction, issued.Exchanges)
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	var recovered State
	if err := json.Unmarshal(data, &recovered); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(recovered.validationInputFixture(design, cd).RevisionInstruction, instruction) || before != digestOfCanonical(state) {
		t.Fatal("restoring or rereading the same design changed its instructions or evidence")
	}
}

func TestQARevisionReasonsFollowFailedItemsAcrossReorderedReviews(t *testing.T) {
	t.Parallel()
	mode := qa.ReviewBlackbox
	binding := qa.ManifestBinding{ReviewKind: mode, RouteScope: "route", SourceBinding: qa.SourceBinding{RunID: "run", RequirementRevision: "confirmed"}}
	fail := func(id, reason string) qa.ReviewDecision {
		return qa.ReviewDecision{ID: id, Status: qa.StatusFail, Reason: reason}
	}
	review := func(reason string) qa.CaseReviewEvidence {
		return qa.CaseReviewEvidence{
			Manifest: qa.AcceptanceManifest{
				Binding: binding,
				Cases: []qa.AcceptanceCase{
					{CaseID: "same", SharedSteps: []string{"same", "common"}},
					{CaseID: "returning"}, {CaseID: "unselected", SharedSteps: []string{"common"}},
				},
				SharedSteps: []qa.SharedStep{{ID: "same"}, {ID: "common"}},
			},
			Review: qa.ReviewResult{
				Binding: binding,
				CaseDecisions: []qa.ReviewDecision{
					fail("same", reason), fail("returning", "returned "+reason), {ID: "unselected", Status: qa.StatusPass, Reason: "checked"},
				},
				SharedStepDecisions: []qa.ReviewDecision{fail("same", "step "+reason), {ID: "common", Status: qa.StatusPass, Reason: "checked"}},
				PointDecisions:      []qa.ReviewDecision{fail("same", "point "+reason)},
				SourceDecisions:     []qa.ReviewDecision{fail("same", "source "+reason)},
			},
		}
	}
	first, repeated, middle, current := review("first"), review("first"), review("second"), review("current")
	middle.Review.SharedStepDecisions[0] = qa.ReviewDecision{ID: "same", Status: qa.StatusPass, Reason: "checked"}
	middle.Manifest.Cases = slices.Delete(middle.Manifest.Cases, 1, 2)
	middle.Review.CaseDecisions = slices.Delete(middle.Review.CaseDecisions, 1, 2)
	slices.Reverse(middle.Manifest.Cases)
	slices.Reverse(middle.Review.CaseDecisions)
	set := &CaseSet{
		Manifest: current.Manifest, Version: current.Manifest.Version(),
		ReviewHistory: []qa.CaseReviewEvidence{first, repeated, middle, current},
	}
	state := &State{Validation: &Validation{Sets: map[qa.ReviewKind]*CaseSet{mode: set}}}
	work := WorkBinding{RequirementRevision: binding.RequirementRevision, RouteScope: binding.RouteScope, CaseVersion: set.Version}
	state.DispatchIssueRevisions = map[string]uint64{"accepted": 10}
	state.Results = map[string]WorkerResult{"accepted": {WorkerResultPayload: WorkerResultPayload{
		ActionID: "accepted", Outcome: OutcomePass, Validation: &ValidationResult{Binding: work, Status: OutcomePass, Review: &current.Review},
	}}}
	got := state.qaRevisionInstruction(mode, work, 11, definition.HandlerQADesign)
	if got.Review() == nil {
		t.Fatal("the accepted review did not reach the design", got)
	}
	if state.qaRevisionInstruction(mode, work, 9, definition.HandlerQADesign) != nil {
		t.Fatal("an unissued review was available to an earlier design")
	}
	delta := qa.AcceptanceManifest{Binding: binding, Cases: []qa.AcceptanceCase{{CaseID: "returning", Oracle: "check actual output"}}}
	draft, err := qa.MergeQADesign(set.Manifest, delta, qa.QADesignChange{}, current.Manifest.DesignDigest())
	if err != nil {
		t.Fatal(err)
	}
	if err := got.ValidateDesignRevision(set.Manifest, draft, nil, &ValidationResult{}); err == nil {
		t.Fatal("changing only returning advanced the untouched failed case and shared step")
	}
	if err := got.ValidateDesignRevision(set.Manifest, draft, nil, &ValidationResult{Checkpoint: true}); err != nil {
		t.Fatal(err)
	}
	set.Manifest = draft
	revised := state.qaRevisionInstruction(mode, work, 12, definition.HandlerQADesign)
	complete := draft
	complete.SharedSteps = slices.Clone(draft.SharedSteps)
	complete.SharedSteps[0].Procedure = "prepare the real fixture"
	if err := revised.ValidateDesignRevision(draft, complete, nil, &ValidationResult{}); err != nil {
		t.Fatal("referenced preparation and earlier checkpoint did not resolve all editable failures", err)
	}
	complete.Cases = slices.Clone(complete.Cases)
	complete.Cases[1] = current.Manifest.Cases[1]
	if err := revised.ValidateDesignRevision(draft, complete, nil, &ValidationResult{}); err == nil {
		t.Fatal("the final draft restored a failed item to its reviewed content")
	}
}

func TestQARevisionProjectionUsesCurrentOriginalDecision(t *testing.T) {
	t.Parallel()
	mode := qa.ReviewBlackbox
	history := qa.CaseReviewEvidence{Manifest: qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: mode}, Cases: []qa.AcceptanceCase{{CaseID: "case"}}}, Review: qa.ReviewResult{SetStatus: qa.StatusPass}}
	set := &CaseSet{AffectedCases: []string{"case"}, ReviewHistory: []qa.CaseReviewEvidence{history}}
	binding := WorkBinding{RequirementRevision: "confirmed", Generation: 4, Task: TaskKey{Node: "qa", Step: "design"}}
	for _, kind := range []string{"THAW", "QA_ARTIFACT_REPAIR"} {
		t.Run(kind, func(t *testing.T) {
			request := ValidationRequest{Kind: kind, Mode: mode, Category: "CASE_EXECUTABILITY", AffectedCases: []string{"case"}, Binding: binding}
			request.Target = "4:BLACKBOX:1"
			request.Summary, _ = json.Marshal(struct{ Detail Validation }{Validation{Sets: map[qa.ReviewKind]*CaseSet{mode: set}}})
			decision := RecordedDecision{RequestID: "current", Choice: "approve", Revision: 12, UserInput: &ControlUserInput{Text: "original form evidence"}, Validation: &ValidationDecision{Reason: "original audit note"}}
			state := &State{Validation: &Validation{Generation: 4, Sets: map[qa.ReviewKind]*CaseSet{mode: set}}, PendingAsks: map[string]PendingAsk{"current": {Resolved: true, Validation: &request}}, Decisions: map[string]RecordedDecision{"current": decision}}
			state.Results = map[string]WorkerResult{"review": {WorkerResultPayload: WorkerResultPayload{ActionID: "review", Validation: &ValidationResult{Binding: WorkBinding{CaseVersion: digestOfCanonical(history.Manifest)}, Review: &history.Review}}}}
			state.DispatchIssueRevisions = map[string]uint64{"review": 5}
			got := state.qaRevisionInstruction(mode, binding, 20, definition.HandlerQADesign)
			if got == nil || got.Decision.RequestID != "current" || got.Decision.Choice != decision.Choice || got.Decision.Validation.Reason != "" || got.Decision.UserInput != nil || got.Request.Binding != request.Binding || got.Request.Summary != nil || !reflect.DeepEqual(got.Request.AffectedCases, request.AffectedCases) {
				t.Fatal("projection changed original decision or binding")
			}
			if original := state.Decisions["current"]; original.Validation.Reason != "original audit note" || original.UserInput.Text != "original form evidence" {
				t.Fatal("private projection changed original authorization evidence")
			}
			fresh := binding
			fresh.Generation++
			if state.qaRevisionInstruction(mode, fresh, 20, definition.HandlerQADesign) != nil {
				t.Fatal("old generation leaked original feedback")
			}
			fresh = binding
			fresh.RequirementRevision = "new-confirmed"
			if state.qaRevisionInstruction(mode, fresh, 20, definition.HandlerQADesign) != nil {
				t.Fatal("old requirement leaked feedback")
			}
			replacement := *set
			replacement.AffectedCases = nil
			replacement.ReviewHistory = append(append([]qa.CaseReviewEvidence{}, set.ReviewHistory...), history)
			state.Validation.Sets[mode] = &replacement
			if state.qaRevisionInstruction(mode, binding, 20, definition.HandlerQADesign) != nil {
				t.Fatal("finished revision retained active feedback")
			}
		})
	}
}

func TestDesignCheckpointRequiresReferencedWhiteboxFile(t *testing.T) {
	m := qa.AcceptanceManifest{
		Binding:     qa.ManifestBinding{ReviewKind: qa.ReviewWhitebox},
		Cases:       []qa.AcceptanceCase{{CaseID: "sum", TestRef: "calc_test.go::TestTotal", Files: []string{"inputs.json"}, SharedSteps: []string{"prepare"}}},
		SharedSteps: []qa.SharedStep{{ID: "prepare", Files: []string{"setup.go"}}, {ID: "unused", Files: []string{"unused.go"}}},
	}
	for _, tc := range []struct {
		path  string
		valid bool
	}{
		{"unrelated.go", false}, {"unused.go", false}, {"calc_test.go", true}, {"inputs.json", true}, {"setup.go", true},
	} {
		body := &ValidationResult{Checkpoint: true, Development: &DevelopmentEvidence{Paths: []string{tc.path}}}
		_, err := qa.MergeQADesign(m, m, qa.QADesignChange{}, body.DesignBaseline(m, m.DesignDigest()))
		if (err == nil) != tc.valid {
			t.Errorf("checkpoint for %s, want accepted=%v, got %v", tc.path, tc.valid, err)
		}
	}
}
