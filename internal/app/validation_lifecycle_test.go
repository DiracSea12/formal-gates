package app

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
)

func (d *validationDriver) reopen() {
	d.t.Helper()
	reopened, err := d.f.dependencies.Open(d.f.root, d.run.RunID)
	if err != nil {
		d.t.Fatal(err)
	}
	// The driver retains its observed source provider across protocol reopen.
	if d.mockNative && d.git != nil {
		reopened.vcs = d.git
	}
	d.f = reopened
	d.run, err = d.f.Show()
	if err != nil {
		d.t.Fatal(err)
	}
}

func (d *validationDriver) validationAsk(kind string) PendingAskFace {
	d.t.Helper()
	for _, ask := range d.run.PendingAsks {
		if ask.Validation != nil && ask.Validation.Kind == kind {
			snapshot, err := d.f.engine.Load()
			if err != nil {
				d.t.Fatal(err)
			}
			stored := snapshot.State.PendingAsks[ask.RequestID]
			if snapshot.Revision != d.run.Revision || ask.Validation.StateRevision != d.run.Revision || !reflect.DeepEqual(stored.Validation, ask.Validation) || ask.Validation.Digest == "" || len(ask.Validation.Summary) == 0 {
				d.t.Fatal("current validation offer differs from its committed authorization")
			}
			return ask
		}
	}
	d.t.Fatalf("missing %s offer: %+v", kind, d.run.PendingAsks)
	return PendingAskFace{}
}

func (d *validationDriver) chooseValidation(req workflow.ValidationRequest, remedy string) workflow.Event {
	d.t.Helper()
	d.submit(workflow.Event{Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: workflow.ControlValidation, Options: []workflow.AskOption{{ID: "approve", Label: "Approve bound action"}}, Validation: &req}})
	ask := d.validationAsk(req.Kind)
	event := workflow.Event{ID: d.eventID(), Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "approve", Validation: &workflow.ValidationDecision{Digest: ask.Validation.Digest, StateRevision: d.run.Revision, Reason: "Confirmed the specific QA correction or disposition", Remedy: remedy}}}
	d.submit(event)
	return event
}

// Accepted design work, semantic reviews and execution retries retain separate identities.
func TestTestOnlyRedesignKeepsIndependentTaskAndReviewIdentity(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "whitebox", "quality")
	dev, input := d.action("engine.development.batch.v6")
	d.business(dev, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implemented input rejection"}})
	d.materialize()
	d.materialize()
	var priorManifest, priorCandidate string
	tasks := map[string]bool{}
	for semanticReview := 0; semanticReview < 2; semanticReview++ {
		id, input := d.action("engine.qa.design.v6")
		if tasks[input.Binding.Task.String()] {
			t.Fatal("a new design obligation reused completed work")
		}
		tasks[input.Binding.Task.String()] = true
		if semanticReview == 1 {
			logicalTask := input.Binding.Task
			d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
			d.drive()
			id, input = d.action("engine.qa.design.v6")
			if input.Binding.Task != logicalTask || len(d.run.Validation.Sets[qa.ReviewWhitebox].ReviewHistory) != semanticReview {
				t.Fatal("invalid design advanced the task or semantic review generation")
			}
		}
		manifest := input.Manifest
		manifest.Cases = []qa.AcceptanceCase{
			{CaseID: "accept", Scenario: "SUCCESS", TestRef: "app_test.go#TestAccept", Files: []string{"app_test.go"}, Oracle: "valid input succeeds"},
			{CaseID: "reject", Scenario: "MISUSE", TestRef: "app_test.go#TestReject", Files: []string{"app_test.go"}, Oracle: "invalid input is rejected"},
		}
		manifest.Edges = []qa.CoverageEdge{{SourceID: "REQ-001", PointID: "AC-001", CaseID: "accept"}, {SourceID: "REQ-001", PointID: "AC-001", CaseID: "reject"}}
		encoded, _ := json.Marshal(manifest)
		if semanticReview > 0 && string(encoded) != priorManifest {
			t.Fatal("fixture changed the manifest instead of test implementation")
		}
		priorManifest = string(encoded)
		d.receipt(id)
		event := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: fmt.Sprintf("test-implementation-%d", semanticReview), Validation: &workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}}}}}
		d.submit(event)
		d.submit(event)
		event.ID = d.eventID()
		d.submit(event)
		d.materialize()
		id, input = d.action("engine.qa.review.rationale.v2")
		if input.Binding.Candidate == "" || input.Binding.Candidate == priorCandidate {
			t.Fatal("review did not bind a new immutable test candidate")
		}
		priorCandidate = input.Binding.Candidate
		if input.Contract == nil || input.Manifest.Cases[0].TestRef != "app_test.go#TestAccept" {
			t.Fatal("whitebox review lost the test implementation reference")
		}
		result := approvedReview(manifest)
		if semanticReview == 0 {
			result.SetStatus = qa.StatusFail
			result.CaseDecisions[0].Status = qa.StatusFail
			result.PointDecisions[0].Status = qa.StatusFail
			result.SourceDecisions[0].Status = qa.StatusFail
		}
		d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: string(result.SetStatus), Review: &result})
		if semanticReview == 0 {
			d.reopen()
		}
		d.drive()
		if len(d.run.Validation.Sets[qa.ReviewWhitebox].ReviewHistory) != semanticReview+1 {
			t.Fatal("duplicate design changed semantic review usage")
		}
	}
	if d.run.Validation.Sets[qa.ReviewWhitebox].Status != "FROZEN" {
		t.Fatal("the approving review did not freeze the set")
	}
}

func TestStoppedWorkAwaitsItsJudgmentThroughIndependentProgress(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	var task string
	for i := 0; i < attemptLimit; i++ {
		id, input := d.action("engine.development.batch.v6")
		task = input.Binding.Task.String()
		d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
		d.drive()
	}
	stopped := awaitStoppedWork(d)
	id, input := d.action("engine.qa.design.v6")
	manifest := simpleManifest(input)
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
	d.drive()
	id, input = d.action("engine.qa.review.rationale.v2")
	reviewed := approvedReview(manifest)
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Review: &reviewed})
	d.reopen()
	d.drive()
	revision := d.run.Revision
	d.drive()
	if current := awaitStoppedWork(d); d.run.Revision != revision || !reflect.DeepEqual(current, stopped) {
		t.Fatal("independent progress changed what awaits its judgment", current)
	}
	sendBackStoppedWork(d)
	id, input = d.action("engine.development.batch.v6")
	if input.Binding.Task.String() != task {
		t.Fatal("extra attempt changed the obligation")
	}
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
	d.drive()
	d.reopen()
	d.drive()
	if again := awaitStoppedWork(d); again.Stopped.ID == stopped.Stopped.ID {
		t.Fatal("the failure of the attempt it was sent back for awaits no judgment", again)
	}
	for key, a := range d.run.EndedAttempts {
		if key.String() == task && (a.BusinessFailures != attemptLimit+1 || a.MaxAttempts != attemptLimit+1 || !a.BudgetExhausted()) {
			t.Fatalf("retry policy changed: %+v", a)
		}
	}
}

func failedOracleCase(t *testing.T, d *validationDriver) (workflow.ValidationInput, qa.ExecutionRecord) {
	t.Helper()
	_, designed := d.action("engine.qa.design.v6")
	manifest := simpleManifest(designed)
	for i := range manifest.Cases {
		if manifest.Cases[i].CaseID == "invalid" {
			manifest.Cases[i].Oracle = "invalid input is rejected with exit status 1"
		}
	}
	d.reviewReadyWithManifest(manifest)
	qaDispatch, qi := d.action("engine.qa.execution.v4")
	gate, gi := d.action("engine.gate.v3")
	report := executionFor(qi)
	var failed qa.ExecutionRecord
	for i := range report.Records {
		if report.Records[i].CaseID == "invalid" {
			var actual int
			for _, fact := range qi.ExecutionFacts {
				if fact.CaseID == "invalid" {
					actual = fact.Operations[len(fact.Operations)-1].Evidence.ExitCode
				}
			}
			if actual != 2 {
				t.Fatalf("invalid input did not establish its original exit-2 observation: %d", actual)
			}
			report.Records[i].Result = qa.ExecutedFail
			report.Records[i].Comparison = fmt.Sprintf("Case expected exit 1, while actual exit %d satisfies the requirement's input rejection", actual)
			failed = report.Records[i]
		}
	}
	if failed.CaseID == "" {
		t.Fatal("approved invalid-input case is missing")
	}
	d.business(qaDispatch, nativeExecutionResult(qi, workflow.ValidationResult{Binding: qi.Binding, Status: "FAIL", Execution: &report, Findings: []review.Finding{{Severity: "P2", Message: "Exit status differs from case oracle"}}}))
	req := workflow.ValidationRequest{Kind: "VALIDATION_DETAIL_DISPOSITION", Target: qi.Binding.WaveID, Remedies: []string{"REQUEST_REQUIREMENT_CHANGE", "DISMISS"}}
	request := func() workflow.Event {
		return workflow.Event{ID: d.eventID(), Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: workflow.ControlValidation, Options: []workflow.AskOption{{ID: "approve", Label: "Choose remedy"}}, Validation: &req}}
	}
	if _, _, err := d.f.Submit(request()); err == nil {
		t.Fatal("disposition bypassed an in-flight gate")
	}
	d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
	if _, _, err := d.f.Submit(request()); err == nil {
		t.Fatal("disposition bypassed unadjudicated findings")
	}

	return qi, failed
}

// Judging a failed case at fault returns it to its designer without a question.
// The corrected case runs again, and the original failure stays on record.
func TestDismissedCaseFailureIsRevisedAndKeepsItsEvidence(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	qi, failed := failedOracleCase(t, d)
	var resolutions []workflow.FindingResolution
	for id := range d.run.Validation.Findings {
		resolution := workflow.FindingResolution{FindingID: id, Decision: "DISMISSED", Reason: "Requirement mandates rejection, not exit 1"}
		resolutions = append(resolutions, resolution)
	}
	d.adjudicate(qi.Binding.WaveID, resolutions...)
	d.reopen()
	d.drive()
	if wave := d.run.Validation.Waves[0]; wave.Status != "INVALIDATED" || wave.Repair != nil || len(d.run.PendingAsks) != 0 {
		t.Fatal("the faulty case was repaired as a product problem or asked about", wave.Status, wave.Repair, d.run.PendingAsks)
	}
	id, input := d.action("engine.qa.design.v6")
	round := input.Exchanges[qa.ReviewPlace(qa.ReviewCase, failed.CaseID)][0]
	if !strings.Contains(round.Finding.Reason, failed.Comparison) || round.Finding.Trial == "" || round.Ruling == nil || round.Ruling.Reason != "Requirement mandates rejection, not exit 1" {
		t.Fatal("the designer does not see the failure and the judgment", round)
	}
	manifest := input.Manifest
	for i := range manifest.Cases {
		if manifest.Cases[i].CaseID == failed.CaseID {
			manifest.Cases[i].Oracle = "invalid input is rejected with any nonzero exit status"
		}
	}
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest, Answers: []qa.CaseAnswer{{Group: qa.ReviewCase, ID: failed.CaseID, Accept: true, Reason: "the requirement names no exit status"}}})
	d.drive()
	id, input = d.action("engine.qa.review.rationale.v2")
	reviewed := approvedReview(manifest)
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Review: &reviewed})
	d.drive()
	id, input = d.action("engine.qa.execution.v4")
	rerun := executionFor(input)
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Execution: &rerun, Tool: "app-v1", Environment: "isolated-project"})
	d.drive()
	if wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]; wave.Status != "COMPLETE" || wave.Candidate != d.run.Validation.Waves[0].Candidate {
		t.Fatal("the corrected case did not complete the validation of the same candidate beside the judged gate", wave.Status, wave.Candidate)
	}
	if target := d.run.Validation.Waves[0].Targets[qi.Binding.Task.String()]; target.Execution.Records[0] != failed {
		t.Fatal("raw failed execution was overwritten")
	}
}

func TestGateInputExcludesQAMaterialsAcrossReopen(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	d.reviewReady()
	for i := 0; i < 2; i++ {
		_, gate := d.action("engine.gate.v3")
		_, qa := d.action("engine.qa.execution.v4")
		if gate.Contract != nil || len(gate.Manifest.Cases) != 0 || len(gate.Manifest.SharedSteps) != 0 || gate.Execution != nil || len(gate.Completed) != 0 || gate.Whitelist != nil {
			t.Fatal("gate received QA materials")
		}
		if gate.Binding.Candidate != qa.Binding.Candidate || gate.Binding.WaveID != qa.Binding.WaveID || len(gate.Manifest.Points) == 0 {
			t.Fatal("gate lost its candidate or confirmed requirement inputs")
		}
		if qa.Contract == nil || len(qa.Contract.Manifests[0].Cases) != 2 || qa.Contract.Manifests[0].Cases[0].Steps == "" || qa.Whitelist == nil || qa.Execution == nil {
			t.Fatal("QA lost its frozen execution materials")
		}
		d.reopen()
	}
}
