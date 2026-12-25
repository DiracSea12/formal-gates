package app

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
)

func TestWhiteboxSemanticRevisionReusesExactAuthoringMaterials(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d, runner := startNativeProviderDriver(t, "svn")
	passPreDevelopmentReviews(t, d, commandPlan())

	d.confirmRoute(routeDecisionForGates([]string{"whitebox", "quality"}))
	d.drive()
	dev, di := d.action("engine.development.batch.v6")
	if err := os.WriteFile(filepath.Join(di.Workspace.Path, "app.go"), []byte("package command\nfunc Valid(s string) bool { return len(s) > 1 }\n"), 0644); err != nil {
		t.Fatal(err)
	}
	d.business(dev, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: batchEvidence(di)})
	d.drive()
	design, in := d.action("engine.qa.design.v6")
	authoring := in.Workspace.ID
	manifest := in.Manifest
	manifest.Cases = []qa.AcceptanceCase{{CaseID: "valid", Scenario: "SUCCESS", TestRef: "app_test.go::TestValid", Oracle: "Valid accepts the actual word", Files: []string{"app_test.go"}}, {CaseID: "invalid", Scenario: "MISUSE", TestRef: "app_test.go::TestInvalid", Oracle: "Valid rejects empty input", Files: []string{"app_test.go"}}}
	manifest.Edges = []qa.CoverageEdge{{SourceID: "REQ-001", PointID: "AC-001", CaseID: "valid"}, {SourceID: "REQ-001", PointID: "AC-001", CaseID: "invalid"}}
	body := "package command\nimport \"testing\"\nfunc TestValid(t *testing.T) { if !Valid(\"word\") { t.Fatal(\"valid input\") } }\nfunc TestInvalid(t *testing.T) { if Valid(\"\") { t.Fatal(\"invalid input\") } }\n"
	if err := os.WriteFile(filepath.Join(in.Workspace.Path, "app_test.go"), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	d.business(design, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &manifest, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}}})
	d.drive()
	review, before := d.action("engine.qa.review.rationale.v2")
	if before.ReviewArtifact == nil {
		t.Fatal("first actual test artifact is absent")
	}
	rejected := approvedReview(manifest)
	rejected.CaseDecisions[0].Status, rejected.CaseDecisions[0].Reason, rejected.SetStatus = qa.StatusFail, "The oracle does not state the tested word", qa.StatusFail
	d.business(review, workflow.ValidationResult{Binding: before.Binding, Status: "FAIL", Review: &rejected})
	d.drive()
	design, in = d.action("engine.qa.design.v6")
	if in.Workspace.ID != authoring || in.Workspace.Source != before.ReviewBase || in.Workspace.Identity != before.ReviewArtifact.Identity {
		t.Fatalf("semantic reopening discarded actual source/material identity: %+v; original=%+v", in.Workspace, before.Workspace)
	}
	actual, err := os.ReadFile(filepath.Join(in.Workspace.Path, "app_test.go"))
	if err != nil || string(actual) != body {
		t.Fatal("issued revision lacks original test bytes", err)
	}
	reopenNativeProviderDriver(t, d, "svn", runner)
	sameDesign, reopened := d.action("engine.qa.design.v6")
	if sameDesign != design || !reflect.DeepEqual(reopened, in) {
		t.Fatal("recovery changed issued revision materials")
	}
	paths, err := d.f.vcs.At(in.Workspace.Path, in.Workspace.Handle).ChangedPathsFrom(in.Workspace.Source)
	if err != nil || !reflect.DeepEqual(paths, []string{"app_test.go"}) {
		t.Fatal("semantic native facts lost actual material", paths, err)
	}
	manifest = in.Manifest
	manifest.Cases[0].Oracle += ": word"
	d.business(design, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &manifest, Development: &workflow.DevelopmentEvidence{Paths: paths}})
	d.drive()
	review, after := d.action("engine.qa.review.rationale.v2")
	if after.ReviewArtifact == nil || after.Binding.Candidate != before.Binding.Candidate || after.Workspace.ID != before.Workspace.ID || after.ReviewBase != before.ReviewBase || !reflect.DeepEqual(after.ReviewArtifact.Changes, before.ReviewArtifact.Changes) {
		t.Fatalf("semantic revision lost exact candidate test diff: %+v", after)
	}
	failed := approvedReview(manifest)
	failed.Scope = after.ReviewScope
	failed.SetStatus = qa.StatusFail
	failed.CaseDecisions[1] = after.CarriedReview.CaseDecisions[0]
	failed.CaseDecisions[1].Inherited = true
	failed.CaseDecisions[0].Status = qa.StatusFail
	failed.CaseDecisions[0].Reason = "Clarify this oracle once more while retaining its actual assertion"
	failed.PointDecisions[0].Status = qa.StatusFail
	failed.PointDecisions[0].Reason = "The bound positive case needs its actual input stated in the oracle"
	failed.SourceDecisions[0].Status = qa.StatusFail
	failed.SourceDecisions[0].Reason = "The bound acceptance point includes the unresolved positive oracle"
	d.business(review, workflow.ValidationResult{Binding: after.Binding, Status: "FAIL", Review: &failed})
	if len(d.run.RejectedResults) != 0 {
		t.Fatalf("bound failed review was rejected: %+v", d.run.RejectedResults)
	}
	d.drive()
	mustRuleCases(d, workflow.FindingJudgment{Decision: workflow.FindingNew, Reason: "State the input in the oracle"})
	_, unapproved := d.action("engine.qa.design.v6")
	if unapproved.Workspace.ID != authoring || unapproved.Workspace.Identity != after.ReviewArtifact.Identity {
		t.Fatal("failed review discarded written test material source", unapproved.Workspace)
	}
	actual, err = os.ReadFile(filepath.Join(unapproved.Workspace.Path, "app_test.go"))
	if err != nil || string(actual) != body {
		t.Fatal("unapproved material bytes were replaced", err)
	}
}
