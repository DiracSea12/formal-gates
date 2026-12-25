package app

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

func TestQAReviewFailureReasonReachesReopenedDesign(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	id, input := d.action("engine.qa.design.v6")
	manifest := simpleManifest(input)
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
	id, input = d.action("engine.qa.review.rationale.v2")
	rejected := approvedReview(manifest)
	rejected.SetStatus = qa.StatusFail
	rejected.SourceDecisions[0].Status = qa.StatusFail
	rejected.PointDecisions[0].Status = qa.StatusFail
	rejected.CaseDecisions[1].Status = qa.StatusFail
	reason := "The invalid-input case must record the actual diagnostic from its documented public entry."
	rejected.CaseDecisions[1].Reason = reason
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Review: &rejected})
	id, _ = d.action("engine.qa.design.v6")
	snapshot := driverState(t, d)
	current := snapshot.WorkerInputs(d.f.definition)[id]
	for _, source := range current.SourceRefs {
		if source.Execution.Task != current.Pending.Task {
			t.Fatal("design gained another duty's source stream")
		}
	}
	operation, err := fixtureExecution(t, d.f, id)
	if err != nil {
		t.Fatal(err)
	}
	material, err := readWorkerMaterial(operation.Material)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(materialContextBytes(t, material), []byte(reason)) {
		t.Fatal("the automatically reopened design cannot read the original failed-review reason through its business context")
	}
}

// The designer reads each finding in its issued context, answers it in the same
// submission as the revision, and a recovered or repeated run changes neither.
func TestCaseFindingIsAnsweredWithItsRevisionAcrossRecovery(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	design, input := d.action("engine.qa.design.v6")
	manifest := simpleManifest(input)
	d.business(design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
	review, input := d.action("engine.qa.review.rationale.v2")
	rejected := approvedReview(manifest)
	const finding = "The rejected input may exit without a diagnostic."
	const suggestion = "Run the documented entry directly."
	rejected.CaseDecisions[1].Status, rejected.CaseDecisions[1].Reason, rejected.SetStatus = qa.StatusFail, finding, qa.StatusFail
	rejected.CaseDecisions[0].SuggestedChange = suggestion
	d.business(review, workflow.ValidationResult{Binding: input.Binding, Status: "FAIL", Review: &rejected})
	design, input = d.action("engine.qa.design.v6")
	if context := issuedContext(d, design); !strings.Contains(context, finding) || !strings.Contains(context, suggestion) {
		t.Fatal("the issued context omits a finding", context)
	}
	d.reopen()
	d.drive()
	if again, repeated := d.action("engine.qa.design.v6"); again != design || !reflect.DeepEqual(repeated.RevisionInstruction, input.RevisionInstruction) {
		t.Fatal("recovery changed the issued revision")
	}

	const oracle = "rejects invalid input with its specified diagnostic"
	body := `{"cases":[{"case":2,"oracle":"` + oracle + `"}],"answers":[
		{"kind":"case","entry":2,"accept":true,"reason":"The oracle now states the diagnostic"},
		{"kind":"case","entry":1,"accept":false,"reason":"The steps already use the documented entry"}]}`
	event, err := worker.DecodeResultWithFacts(driverState(t, d).WorkerInputs(d.f.definition)[design], d.eventID(), []byte(body), "answered-revision", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	d.receipt(design)
	if accepted := d.submit(event); accepted.Status != "ACCEPTED" {
		t.Fatal("the answered revision was not accepted", accepted)
	}
	if replay, _, err := d.f.Submit(event); err != nil || replay.Status != "ACCEPTED" {
		t.Fatal("the original result cannot be replayed", replay, err)
	}
	d.drive()
	review, input = d.action("engine.qa.review.rationale.v2")
	if !reflect.DeepEqual(input.Manifest.Cases[0], manifest.Cases[0]) || input.Manifest.Cases[1].Oracle != oracle || len(input.CarriedReview.CaseDecisions) != 1 || input.CarriedReview.CaseDecisions[0].ID != "normal" {
		t.Fatal("the revision changed another case or its approval", input.Manifest.Cases, input.CarriedReview.CaseDecisions)
	}
	if context := issuedContext(d, review); !strings.Contains(context, "The oracle now states the diagnostic") {
		t.Fatal("the next review does not read the answer", context)
	}
}

func TestCaseFindingsStayWithTheirKindOfCase(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "whitebox", "quality")
	development, di := d.action("engine.development.batch.v6")
	design, input := qaModeAction(d, "engine.qa.design.v6", qa.ReviewBlackbox)
	black := simpleManifest(input)
	d.business(design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &black})
	d.business(development, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implement the confirmed command"}})
	d.materialize()
	d.materialize()
	design, input = qaModeAction(d, "engine.qa.design.v6", qa.ReviewWhitebox)
	white := input.Manifest
	white.Cases = []qa.AcceptanceCase{{CaseID: "white-normal", Scenario: "SUCCESS", TestRef: "app_test.go::TestValid", Oracle: "valid input succeeds"}, {CaseID: "white-invalid", Scenario: "FAILURE", TestRef: "app_test.go::TestInvalid", Oracle: "invalid input rejected"}}
	for _, item := range white.Cases {
		white.Edges = append(white.Edges, qa.CoverageEdge{SourceID: "REQ-001", PointID: "AC-001", CaseID: item.CaseID})
	}
	d.business(design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &white, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}}})
	d.materialize()
	reasons := map[qa.ReviewKind]string{qa.ReviewBlackbox: "The public diagnostic is not recorded.", qa.ReviewWhitebox: "The structural fixture is not described."}
	for mode, reason := range reasons {
		review, input := qaModeAction(d, "engine.qa.review.rationale.v2", mode)
		rejected := approvedReview(input.Manifest)
		rejected.CaseDecisions[0].Status, rejected.CaseDecisions[0].Reason, rejected.SetStatus = qa.StatusFail, reason, qa.StatusFail
		d.business(review, workflow.ValidationResult{Binding: input.Binding, Status: "FAIL", Review: &rejected})
	}
	d.drive()
	for mode := range reasons {
		action, _ := qaModeAction(d, "engine.qa.design.v6", mode)
		context := issuedContext(d, action)
		for reviewed, reason := range reasons {
			if strings.Contains(context, reason) != (reviewed == mode) {
				t.Errorf("the %s design holds the %s finding: %t", mode, reviewed, reviewed != mode)
			}
		}
	}
}

func TestIssuedRevisionContextRefreshesCurrentMaterialAndPreservesHistory(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	design, input := d.action("engine.qa.design.v6")
	manifest := simpleManifest(input)
	d.business(design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
	review, input := d.action("engine.qa.review.rationale.v2")
	approved := approvedReview(manifest)
	const reason = "The exact current public-entry diagnostic is not recorded."
	approved.CaseDecisions[1].Status, approved.CaseDecisions[1].Reason, approved.SetStatus = qa.StatusFail, reason, qa.StatusFail
	d.business(review, workflow.ValidationResult{Binding: input.Binding, Status: "FAIL", Review: &approved})
	design, input = d.action("engine.qa.design.v6")
	operation, err := fixtureExecution(t, d.f, design)
	if err != nil {
		t.Fatal(err)
	}
	material, err := readWorkerMaterial(operation.Material)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(material)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	validation := document["input"].(map[string]any)["validation"].(map[string]any)
	delete(validation, "revisionInstruction")
	raw, err = json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "material.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	frozen, _, err := worker.ReadMaterialFile(path, definition.Digest(raw))
	if err != nil || frozen.Input.Validation.RevisionInstruction != nil {
		t.Fatal("supported material payload did not retain its original revision state", err)
	}
	invocation := nativeWorkerInvocation{binding: nativeWorkerBinding{Execution: operation.Ref}, material: frozen}
	current, err := d.f.workerContext(invocation)
	if err != nil || current.Validation.RevisionInstruction == nil {
		t.Fatal("current execution did not refresh its original material from authoritative state", err)
	}
	sections, err := worker.ContextSections(current)
	if err != nil {
		t.Fatal(err)
	}
	context, _ := json.Marshal(sections["revision"])
	if !bytes.Contains(context, []byte(reason)) {
		t.Fatal("current execution used historical material as the revision authority")
	}
	manifest = input.Manifest
	manifest.Cases = slices.Clone(manifest.Cases)
	manifest.Cases[1].Preconditions += "; capture the public diagnostic"
	d.business(design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
	review, input = d.action("engine.qa.review.rationale.v2")
	approved = approvedReview(manifest)
	d.business(review, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Review: &approved})
	historical, err := d.f.workerContext(invocation)
	if err != nil || !reflect.DeepEqual(historical, frozen.Input) {
		t.Fatal("historical execution was given another responsibility's current material", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(raw, after) {
		t.Fatal("context reads rewrote immutable material bytes", err)
	}
}
