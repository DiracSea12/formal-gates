package worker

import (
	"encoding/json"
	"reflect"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
)

func TestPlanAllocatesIdentitiesAndMapsSemanticChoices(t *testing.T) {
	owner := 1
	value := &Granularity{Reason: "Independent responsibilities", VerificationTier: "CHECKPOINT", CheckpointGroups: [][]int{{1}, {2}}, Batches: []Batch{{Owner: &owner, Subtasks: []Subtask{{Description: "Create public behavior"}}, DoD: []Criterion{{Description: "Public oracle holds"}}, Checks: []Check{{Purpose: developmentplan.CheckFullTests, Command: "project-tests"}}}, {DependsOn: []int{1}, Subtasks: []Subtask{{Description: "Integrate output"}}}}}
	input := workflow.WorkerInput{AvailableRouteCandidates: []string{"quality", "diff"}}
	before, _ := json.Marshal(value)
	plan, err := decodeGranularity(input, value, nil, nil, false, &developmentplan.ProposalReferences{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Batches[0].ID == "" || plan.Batches[0].Subtasks[0].ID == "" || plan.Batches[0].DoD[0].ID == "" || plan.Batches[0].Checks[0].ID == "" || plan.Batches[0].Owner != "slice-1" || !reflect.DeepEqual(plan.Batches[1].DependsOn, []string{plan.Batches[0].ID}) || !reflect.DeepEqual(plan.CheckpointGroups, [][]string{{plan.Batches[0].ID}, {plan.Batches[1].ID}}) || plan.Batches[0].Route != nil {
		t.Fatal("program identity or semantic choice mapping lost")
	}
	after, _ := json.Marshal(value)
	if string(before) != string(after) {
		t.Fatal("identity assembly mutated semantic output")
	}
	value.Batches[1].DependsOn = []int{3}
	if _, err := decodeGranularity(input, value, nil, nil, false, &developmentplan.ProposalReferences{}); err == nil {
		t.Fatal("unknown batch selector accepted")
	}
}

func TestPlanExecutionRequirementsSurviveChangesAndContext(t *testing.T) {
	value := &Granularity{Reason: "Native acceptance", Batches: []Batch{{ExecutionRequirements: []string{"NATIVE_COMMAND", "INSTALLATION_READ", "WORKFLOW_DRIVE", "USER_INTERACTION"}, Subtasks: []Subtask{{Description: "Drive installed public entry"}}}}}
	input := workflow.WorkerInput{}
	plan, err := decodeGranularity(input, value, nil, nil, false, &developmentplan.ProposalReferences{})
	if err != nil {
		t.Fatal(err)
	}
	input.ApprovedPlan = plan
	var change Granularity
	if err := json.Unmarshal([]byte(`{"batches":[{"reuse":1,"handoff":"Original native evidence"}]}`), &change); err != nil {
		t.Fatal(err)
	}
	retained, err := decodeGranularity(input, &change, nil, nil, false, &developmentplan.ProposalReferences{})
	if err != nil || !reflect.DeepEqual(retained.Batches[0].ExecutionRequirements, value.Batches[0].ExecutionRequirements) {
		t.Fatalf("capabilities lost on plan reuse: %+v %v", retained, err)
	}
	if !reflect.DeepEqual(batchContext(retained.Batches[0])["executionRequirements"], value.Batches[0].ExecutionRequirements) {
		t.Fatal("execution requirements missing from dispatched context")
	}
}

func TestScopeIncludesMandatoryCasesWithoutModelRepetition(t *testing.T) {
	input := &workflow.ObservationInput{Scopes: []workflow.ObservationScope{{Mode: qa.ReviewBlackbox, ApprovedCases: []string{"required", "selected", "stable"}, MustExecute: []string{"required"}}}}
	judgments := &ObservationJudgments{Scopes: []ScopeJudgment{{Cases: []int{2}, Reason: "Related behavior changed"}}, GateImpacts: []ImpactJudgment{}}
	rows, err := assembleObservations(input, judgments)
	if err != nil || !reflect.DeepEqual(rows[0].Validation.AffectedCases, []string{"selected", "required"}) {
		t.Fatal("mandatory execution did not come from its original owner", err)
	}
	if !reflect.DeepEqual(judgments.Scopes[0].Cases, []int{2}) {
		t.Fatal("program changed authored selection")
	}
}

func TestProposalArtifactsReuseOriginalLocationsAndAuthorOnlyNewNames(t *testing.T) {
	input := workflow.WorkerInput{}
	facts := []LocationFact{{Kind: "listing", Paths: []string{"existing/source.ext", "other/source.ext"}}}
	value := &Granularity{Reason: "One boundary", VerificationTier: "FINAL", Batches: []Batch{{Artifacts: []Location{{Listing: 1, Entry: 2}}, NewArtifacts: []string{"new/source.ext"}, Checks: []Check{{Purpose: developmentplan.CheckFullTests, Command: "original-project-test"}}}}}
	plan, err := decodeGranularity(input, value, nil, facts, false, &developmentplan.ProposalReferences{})
	if err != nil || !reflect.DeepEqual(plan.Batches[0].Artifacts, []string{"other/source.ext", "new/source.ext"}) || plan.Batches[0].Checks[0].Command != "original-project-test" || plan.Batches[0].Checks[0].Purpose != developmentplan.CheckFullTests {
		t.Fatalf("proposal lost source selection or original authorship: %v %+v", err, plan)
	}
	value.Batches[0].NewArtifacts = []string{"existing/source.ext"}
	if _, err := decodeGranularity(input, value, nil, facts, false, &developmentplan.ProposalReferences{}); err == nil {
		t.Fatal("known source path was accepted as a new artifact")
	}
	value.Batches[0].NewArtifacts = nil
	value.Batches[0].Artifacts = []Location{{Listing: 1, Entry: 3}}
	if _, err := decodeGranularity(input, value, nil, facts, false, &developmentplan.ProposalReferences{}); err == nil {
		t.Fatal("unpublished source selection was accepted")
	}
}

func TestDevelopmentPathsComeOnlyFromTerminalFacts(t *testing.T) {
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: "engine.development.batch.v6", Provider: "host", Pending: workflow.PendingAction{ActionID: "edit"}, Validation: &workflow.ValidationInput{Development: &workflow.DevelopmentInput{Batch: developmentplan.DevelopmentBatch{ID: "issued"}}}}
	raw := []byte(`{"summary":"Created the authorized behavior","remainingWork":"Finish the oracle"}`)
	event, err := DecodeResultWithPaths(input, "result", raw, "native-source", []string{"arbitrary-language/source.ext"})
	if err != nil || !reflect.DeepEqual(event.Result.Validation.Development.Paths, []string{"arbitrary-language/source.ext"}) || event.Result.Validation.Status != "CONTINUE" {
		t.Fatal("terminal path facts not assembled", err)
	}
	for _, body := range []string{`{"paths":["guessed"],"summary":"progress","remainingWork":"pending"}`, `{"status":"CONTINUE","summary":"progress","remainingWork":"pending"}`} {
		if _, err := DecodeResultWithPaths(input, "result", []byte(body), "native-source", []string{"real"}); err == nil {
			t.Fatal("manual mechanical field accepted")
		}
	}
}

func TestVerificationGoalsRetainDistinctObligations(t *testing.T) {
	input := workflow.WorkerInput{Handler: "engine.readiness.plan.v6", Review: &workflow.WorkerReviewInput{Action: review.StartReadiness}}
	value := &Granularity{Batches: []Batch{{Checks: []Check{{Purpose: developmentplan.CheckFullTests, Goal: "Verify malformed options"}, {Purpose: developmentplan.CheckFullTests, Goal: "Verify stored state"}}}}}
	plan, err := decodeGranularity(input, value, nil, nil, false, &developmentplan.ProposalReferences{})
	if err != nil {
		t.Fatal(err)
	}
	checks := plan.Batches[0].Checks
	if len(checks) != 2 || checks[0].Goal != value.Batches[0].Checks[0].Goal || checks[1].Goal != value.Batches[0].Checks[1].Goal || checks[0].ID != "batch-1-check-1" || checks[1].ID != "batch-1-check-2" {
		t.Fatalf("distinct goals lost their original duties or allocated identities: %+v", checks)
	}
	input = workflow.WorkerInput{Handler: "engine.repair.v7"}
	value.Batches[0].Checks = []Check{{Command: "go version"}, {Command: "go version"}}
	plan, err = decodeGranularity(input, value, nil, nil, false, &developmentplan.ProposalReferences{})
	if err != nil || len(plan.Batches[0].Checks) != 1 {
		t.Fatalf("equal existing calls changed their deduplication: %v", err)
	}
}
