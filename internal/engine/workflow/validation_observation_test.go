package workflow

import (
	"encoding/json"
	"reflect"
	"testing"

	"formal-gates/internal/engine/review"
	"formal-gates/internal/requirement"
)

func adjudicationState(t *testing.T) (*fixtureEngine, *State, FindingJudgment) {
	t.Helper()
	e, s, _ := guardPipelineFixture(t)
	s.NativeRoot = ""
	s.Validation.Document = requirement.FrozenRequirementProjection{Content: "confirmed requirement"}
	wave := s.currentValidationWave()
	wave.Status = "ADJUDICATING"
	var target *ValidationTarget
	for _, value := range wave.Targets {
		value.Status = "PASS"
		if value.Kind == "GATE" {
			target = value
		}
	}
	target.Status = "FAIL"
	target.ResultAction = "original-gate"
	raw := review.Finding{Severity: "P1", Message: "normal input fails", Requirement: "AC-001", NormalPath: "app run valid", ActualError: "valid input rejected", DeferralImpact: "success path unavailable", SeverityRationale: "core behavior unavailable", Locations: []string{"app.go:1"}}
	s.Results[target.ResultAction] = WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: target.ResultAction, Outcome: OutcomePass, PayloadDigest: "actual-gate-output", Validation: &ValidationResult{Status: "FAIL", Findings: []review.Finding{raw}}}}
	s.Validation.Findings["finding"] = &ValidationFinding{ID: "finding", WaveID: wave.ID, Target: target.Task.String(), Raw: &raw}
	judgment := FindingJudgment{Decision: FindingNew, RootCause: "incorrect valid input condition", Severity: "P1", Reason: "verified actual failure"}
	return e, s, judgment
}

func (s *State) acceptAdjudication(e *fixtureEngine, input *AdjudicationInput, judgments []FindingJudgment) error {
	observation, err := AssembleAdjudication(input, judgments)
	if err != nil {
		return err
	}
	return e.acceptValidationObservation(s, &OperatorObservationPayload{Subject: input.WaveID, Validation: &observation}, 3)
}

func TestAdjudicationProjectsEvidenceOnceAndAdmitsOriginalJudgment(t *testing.T) {
	t.Parallel()
	e, s, judgment := adjudicationState(t)
	if s.validationObservationInput() != nil {
		t.Fatal("finding adjudication stayed a semantic worker duty")
	}
	input := s.PendingAdjudication(e.cfg.Definition)
	if input == nil || len(input.Findings) != 1 || input.Results["original-gate"].PayloadDigest != "actual-gate-output" {
		t.Fatal("current projection lacks the finding or its original evidence")
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var reopened State
	if err := json.Unmarshal(raw, &reopened); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(input, reopened.PendingAdjudication(e.cfg.Definition)) {
		t.Fatal("reopening changed the issued projection or its digest")
	}
	if err := s.acceptAdjudication(e, input, []FindingJudgment{judgment}); err != nil {
		t.Fatal(err)
	}
	f := s.Validation.Findings["finding"]
	if len(f.History) != 1 || f.History[0].Severity != "P1" || f.History[0].ProblemID != FindingProblemID(ValidationFinding{ID: f.ID}) {
		t.Fatalf("original adjudication lost: %#v", f)
	}
	if s.PendingAdjudication(e.cfg.Definition) != nil {
		t.Fatal("an adjudicated finding is still awaiting judgment")
	}
	if err := s.acceptAdjudication(e, input, []FindingJudgment{judgment}); err == nil {
		t.Fatal("a repeated adjudication changed the original judgment")
	}
}

func TestAdjudicationProjectsExistingProblemOriginalHistoryAndSource(t *testing.T) {
	t.Parallel()
	e, s, judgment := adjudicationState(t)
	current := s.Validation.Findings["finding"]
	original := *current
	original.ID, original.WaveID = "original-finding", "original-wave"
	resolution := FindingResolution{FindingID: original.ID, Decision: FindingNew, Severity: "P1", AcceptedRevision: 1, RootCause: judgment.RootCause}
	resolution.ProblemID = FindingProblemID(original)
	original.History = []FindingResolution{resolution}
	target := *s.validationFindingTarget(s.currentValidationWave(), current)
	target.ResultAction = "original-source-action"
	s.Validation.Waves = append([]ValidationWave{{ID: original.WaveID, Status: "COMPLETE", Targets: map[string]*ValidationTarget{original.Target: &target}}}, s.Validation.Waves...)
	s.Validation.Findings[original.ID] = &original
	s.Validation.Problems[resolution.ProblemID] = &ValidationProblem{ID: resolution.ProblemID, FindingIDs: []string{original.ID}}
	originalResult := s.Results["original-gate"]
	originalResult.ActionID, originalResult.PayloadDigest = target.ResultAction, "original-source-hash"
	validation := *originalResult.Validation
	validation.Binding = WorkBinding{WaveID: original.WaveID, Task: target.Task}
	originalResult.Validation = &validation
	s.Results[target.ResultAction] = originalResult
	input := s.PendingAdjudication(e.cfg.Definition)
	if input == nil || len(input.Findings) != 1 || input.Findings[0].Finding.ID != "finding" || len(input.Problems) != 1 || len(input.Problems[0].Findings) != 1 {
		t.Fatal("historical evidence changed the current pending findings")
	}
	evidence := input.Problems[0].Findings[0]
	if input.Problems[0].ID != resolution.ProblemID || !reflect.DeepEqual(evidence.Finding, original) || !reflect.DeepEqual(evidence.Target, target) || !reflect.DeepEqual(input.Results[target.ResultAction], originalResult) {
		t.Fatal("existing problem lost its original finding, adjudication, target or source bytes")
	}
	s.archiveDispatchResults(target.ResultAction)
	if !reflect.DeepEqual(input, s.PendingAdjudication(e.cfg.Definition)) || len(s.ObsoleteResults[target.ResultAction]) != 1 || !reflect.DeepEqual(s.ObsoleteResults[target.ResultAction][0], originalResult) {
		t.Fatal("requirement invalidation lost or altered historical problem source")
	}
}

func TestAdjudicationRejectsStaleJudgments(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"changed-evidence", "later-finding", "other-wave"} {
		t.Run(scenario, func(t *testing.T) {
			e, s, judgment := adjudicationState(t)
			input := s.PendingAdjudication(e.cfg.Definition)
			switch scenario {
			case "changed-evidence":
				result := s.Results["original-gate"]
				result.PayloadDigest = "retried-gate-output"
				s.Results["original-gate"] = result
			case "later-finding":
				f := *s.Validation.Findings["finding"]
				f.ID = "later"
				s.Validation.Findings[f.ID] = &f
			case "other-wave":
				input.WaveID = "another-wave"
			}
			original, _ := json.Marshal(s.Validation)
			if err := s.acceptAdjudication(e, input, []FindingJudgment{judgment}); err == nil {
				t.Fatal("a stale judgment was admitted")
			}
			after, _ := json.Marshal(s.Validation)
			if string(original) != string(after) {
				t.Fatal("a rejected judgment mutated the validation domain")
			}
		})
	}
}

func TestChildPlanConfirmationWaitsForParentReviewAndOtherAsks(t *testing.T) {
	t.Parallel()
	e, s, _ := guardPipelineFixture(t)
	s.SliceChild = &SliceChildBinding{RequirementRevision: "rev-1", ParentReviewPending: true}
	s.Topology = &TopologyBinding{Decision: "split"}
	s.RouteConfirmed = false
	if s.RouteConfirmationDue(e.cfg.Definition) {
		t.Fatal("child plan choice was exposed before its reviews were satisfied")
	}
	s.SliceChild.ParentReviewPending = false
	s.PendingAsks["recovery"] = PendingAsk{RequestID: "recovery", Control: ControlRecovery, Options: []AskOption{{ID: "fresh", Label: "Transfer the current unfinished work"}, {ID: "abort", Label: "Abort run"}}}
	if !s.RouteConfirmationDue(e.cfg.Definition) || s.workflowChoiceBlocked(e.cfg.Definition) {
		t.Fatal("recovery Ask blocked the changed slice plan its work waits for")
	}
	s.PendingAsks["plan"] = PendingAsk{RequestID: "plan", Control: ControlSelectRoute}
	if !s.workflowChoiceBlocked(e.cfg.Definition) {
		t.Fatal("unresolved slice plan Ask was duplicated")
	}
	delete(s.PendingAsks, "plan")
	s.FlowSelection = &FlowSelection{Disabled: []string{"development"}}
	if s.RouteConfirmationDue(e.cfg.Definition) {
		t.Fatal("slice without development exposed a plan choice")
	}
	s.FlowSelection = nil
	s.SliceChild = nil
	if s.RouteConfirmationDue(e.cfg.Definition) {
		t.Fatal("main run exposed a separate plan choice")
	}
}
