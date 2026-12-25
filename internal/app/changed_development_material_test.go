package app

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

func TestRequirementDevelopmentRedoPreservesActualWhiteboxMaterials(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, approvedArtifact := range []bool{false, true} {
		t.Run(fmt.Sprintf("approved=%t", approvedArtifact), func(t *testing.T) {
			t.Parallel()
			d, _ := startNativeProviderDriver(t, "svn")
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

			if approvedArtifact {
				approved := approvedReview(manifest)
				d.business(review, workflow.ValidationResult{Binding: before.Binding, Status: "PASS", Review: &approved})
			}
			var choices []workflow.RequirementWorkDecision
			for _, work := range d.run.RequirementWork {
				disposition := workflow.RequirementWorkCarry
				if work.ActionID == dev || work.ActionID == design || work.ActionID == review {
					disposition = workflow.RequirementWorkRedo
				}
				choices = append(choices, workflow.RequirementWorkDecision{Work: work, Disposition: disposition, Reason: "Rebuild implementation and its retained test responsibility against the confirmed document"})
			}
			document := validationDocument + "\n"
			receipt := driverState(t, d).CurrentIntakeConfirmation()
			if err := os.WriteFile(filepath.Join(d.f.root, receipt.RequirementSource), []byte(document), 0600); err != nil {
				t.Fatal(err)
			}
			intake, err := intakeFiles{}.prepareConfirmed(d.f.root, receipt, true)
			if err != nil {
				t.Fatal(err)
			}
			revision := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(document)))
			impact := &workflow.RequirementImpact{ChangedItems: []string{"document formatting"}, TransitiveImpacts: []string{"implementation and test source rebinding"}, CarryReasons: []string{"public valid/invalid input meaning remains the same"}}
			pkg := workflow.RequirementDecisionPackage{Intake: &intake.IntakeCandidate, CandidateRevision: revision, DeltaDigest: "sha256:formatting", ImpactDigest: "sha256:source-rebinding", Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved, RedoStartReadiness: true, RedoRoute: true, WorkDecisions: choices, Impact: impact}
			event, err := testkit.NewRequirementRequestEvent(d.eventID(), pkg, workflow.AskOption{ID: "proceed", Label: "Confirm"}, workflow.AskOption{ID: "abort", Label: "Keep requirement"})
			if err != nil {
				t.Fatal(err)
			}
			d.submit(event)
			ask := d.run.PendingRequirementAsk
			d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "proceed", Requirement: &workflow.RequirementDecisionPayload{RequirementDecisionPackage: workflow.RequirementDecisionPackage{Intake: pkg.Intake, CandidateRevision: revision, DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: pkg.Classification, RedoStartReadiness: pkg.RedoStartReadiness, RedoRoute: pkg.RedoRoute, WorkDecisions: choices, Impact: impact}, BaseRevision: ask.BaseRevision, Reason: "Confirm each retained and rebuilt responsibility"}}}.WithRequirementDocument(document))
			refreshValidationPlan(d, commandPlan())
			d.drive()
			nextDev, newInput := d.action("engine.development.batch.v6")
			devEntry, statErr := os.ReadFile(filepath.Join(newInput.Workspace.Path, "app_test.go"))
			if err := os.WriteFile(filepath.Join(newInput.Workspace.Path, "app.go"), []byte("package command\nfunc Valid(s string) bool { return len(s) >= 2 }\n"), 0644); err != nil {
				t.Fatal(err)
			}
			d.business(nextDev, workflow.ValidationResult{Binding: newInput.Binding, Status: "PASS", Development: batchEvidence(newInput)})
			d.drive()
			_, after := d.action("engine.qa.design.v6")
			actual, materialErr := os.ReadFile(filepath.Join(after.Workspace.Path, "app_test.go"))
			facts := map[string]any{"approvedArtifact": approvedArtifact, "oldDevelopment": before.ReviewBase, "oldArtifact": before.ReviewArtifact, "oldWorkspace": before.Workspace, "newDevelopment": driverState(t, d).DevelopmentSnapshot(), "newDevelopmentInput": newInput, "newDeveloperTestBody": string(devEntry), "newDeveloperTestError": fmt.Sprint(statErr), "newAuthoring": after, "newAuthoringTestBody": string(actual), "newAuthoringTestError": fmt.Sprint(materialErr), "confirmedRequirementChoices": choices, "rejected": d.run.RejectedResults}
			if evidence := os.Getenv("NATIVE_VCS_EVIDENCE"); evidence != "" {
				data, err := json.MarshalIndent(facts, "", "  ")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(filepath.Dir(d.f.root), "whitebox-material-facts.json"), data, 0644); err != nil {
					t.Fatal(err)
				}
			}
			if after.Workspace.Source != driverState(t, d).DevelopmentSnapshot() {
				t.Fatal("new author is not bound to the actual current development")
			}
			if materialErr != nil || string(actual) != body {
				t.Fatal("confirmed development redo lost retained actual whitebox material", materialErr)
			}
			production, err := os.ReadFile(filepath.Join(after.Workspace.Path, "app.go"))
			if err != nil || string(production) != "package command\nfunc Valid(s string) bool { return len(s) >= 2 }\n" {
				t.Fatal("authoring material assembly restored obsolete production", string(production), err)
			}
			if after.ReviewBase != driverState(t, d).DevelopmentSnapshot() {
				t.Fatal("authoring terminal facts lack their actual development baseline", after.ReviewBase)
			}
			native := d.f.vcs.At(after.Workspace.Path, after.Workspace.Handle)
			paths, err := native.ChangedPathsFrom(after.ReviewBase)
			if err != nil || len(paths) != 1 || paths[0] != "app_test.go" {
				t.Fatal("prepared source does not expose its complete actual test diff", paths, err)
			}
			originalInput := after
			d.reopen()
			_, restored := d.action("engine.qa.design.v6")
			if !reflect.DeepEqual(originalInput, restored) {
				t.Fatal("reopened authoring changed its original source binding", restored)
			}
		})
	}
}

// A requirement revision that redoes a development batch carries the QA design
// work issued or approved on the replaced development. A carried dispatch keeps
// its issued identity and source across recovery, and its result is admitted.
// The delivery candidate then holds the carried batch, the replacement batch
// and the designed cases, whichever QA work was standing at the revision,
// whichever side finishes first, and with or without batch gates. Cases a
// carried review rejects are designed again on the replacement development.
func TestCarriedQADesignCompletesAcrossDevelopmentRedo(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	const (
		designHandler = "engine.qa.design.v6"
		reviewHandler = "engine.qa.review.rationale.v2"
		approvedCases = "approved cases"
		tests         = "package main\nimport \"testing\"\nfunc TestValid(t *testing.T) {}\nfunc TestInvalid(t *testing.T) {}\n"
		revisedTests  = "package main\nimport \"testing\"\nfunc TestValid(t *testing.T) { t.Log(\"word\") }\nfunc TestInvalid(t *testing.T) {}\n"
	)
	for _, scenario := range []struct {
		name  string
		route []string
		// standing is the QA work the revision carries: a design or review
		// dispatch still running, or the approved cases.
		standing string
		// carriedFirst finishes the carried dispatch before the replacement batch.
		carriedFirst bool
		// rejected fails the first review of the designed cases.
		rejected bool
	}{
		{name: "whitebox/design/replacement-first", route: []string{"whitebox"}, standing: designHandler},
		{name: "whitebox/design/design-first", route: []string{"whitebox"}, standing: designHandler, carriedFirst: true},
		{name: "whitebox/design/batch-gates", route: []string{"whitebox", "quality"}, standing: designHandler},
		{name: "whitebox/design/rejected", route: []string{"whitebox"}, standing: designHandler, rejected: true},
		{name: "whitebox/review/replacement-first", route: []string{"whitebox"}, standing: reviewHandler},
		{name: "whitebox/review/review-first", route: []string{"whitebox"}, standing: reviewHandler, carriedFirst: true},
		{name: "whitebox/review/rejected-first", route: []string{"whitebox"}, standing: reviewHandler, carriedFirst: true, rejected: true},
		{name: "whitebox/approved-cases", route: []string{"whitebox"}, standing: approvedCases},
		{name: "blackbox/design", route: []string{"blackbox"}, standing: designHandler},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			whitebox := scenario.route[0] == "whitebox"
			p := commandPlan()
			consumer := commandPlan().Batches[0]
			consumer.ID = "consumer"
			consumer.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "consumer-body", Description: "Consume the predecessor command contract"}}
			consumer.DependsOn = []string{p.Batches[0].ID}
			consumer.Artifacts = []string{"consumer.go"}
			p.Batches = append(p.Batches, consumer)
			d := nativeMasterDriver(t)
			passPreDevelopmentReviews(t, d, p)
			d.confirmRoute(routeDecisionForGates(scenario.route))
			d.drive()

			delivered := map[string]string{}
			develop := func(batch, body string) string {
				t.Helper()
				id, in := planBatchAction(d, batch)
				path := in.Development.Batch.Artifacts[0]
				if err := os.WriteFile(filepath.Join(in.Workspace.Path, path), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
				delivered[path] = body
				d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: batchEvidence(in)})
				d.drive()
				for gate, input := range d.run.ValidationInputs {
					if input.Gate != nil {
						d.business(gate, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
						d.drive()
						break
					}
				}
				return id
			}
			develop("command", "package main\nfunc main() { println(\"command\") }\n")
			replaced := develop("consumer", "package main\n\nconst consumer = \"replaced\"\n")

			redoPending := false
			redevelop := func() {
				t.Helper()
				redoPending = false
				if replacement := develop("consumer", "package main\n\nconst consumer = \"replacement\"\n"); replacement == replaced {
					t.Fatal("the redone batch kept its replaced dispatch")
				}
			}
			// revise confirms the revision while the scenario's QA work stands.
			revise := func(standing string) {
				t.Helper()
				if scenario.standing != standing {
					return
				}
				confirmValidationWork(d, replaced)
				refreshValidationPlan(d, p)
				d.drive()
				if redoPending = scenario.carriedFirst; !redoPending {
					redevelop()
				}
			}
			// issue starts a QA dispatch and returns how to finish it: the
			// dispatch must still stand as issued, also after recovery, when its
			// result is submitted.
			issue := func(handler string) (workflow.ValidationInput, func(workflow.ValidationResult)) {
				t.Helper()
				id, issued := d.action(handler)
				d.receipt(id)
				return issued, func(result workflow.ValidationResult) {
					t.Helper()
					carried, current := d.action(handler)
					if carried != id || current.Binding != issued.Binding {
						t.Fatalf("carried %s lost its issued identity: %s %+v, issued %s %+v", handler, carried, current.Binding, id, issued.Binding)
					}
					if !reflect.DeepEqual(current.Workspace, issued.Workspace) || current.ReviewBase != issued.ReviewBase {
						t.Errorf("carried %s lost its issued source: %+v on %q, issued %+v on %q", handler, current.Workspace, current.ReviewBase, issued.Workspace, issued.ReviewBase)
					}
					effects := len(driverState(t, d).HostActionReceipts)
					d.reopen()
					d.drive()
					if _, recovered := d.action(handler); !reflect.DeepEqual(recovered, current) || len(driverState(t, d).HostActionReceipts) != effects {
						t.Errorf("recovery changed the standing %s or repeated a native effect", handler)
					}
					result.Binding = issued.Binding
					d.business(id, result)
					d.drive()
					if admitted := driverState(t, d).Results[id]; admitted.Validation == nil || admitted.Validation.Status != result.Status {
						t.Fatalf("carried %s result was not admitted", handler)
					}
					if redoPending {
						redevelop()
					}
				}
			}
			designed := func(input workflow.ValidationInput, body string) workflow.ValidationResult {
				t.Helper()
				if !whitebox {
					manifest := simpleManifest(input)
					return workflow.ValidationResult{Status: "PASS", Manifest: &manifest}
				}
				manifest := input.Manifest
				manifest.Cases = []qa.AcceptanceCase{{CaseID: "valid", Scenario: "SUCCESS", TestRef: "app_test.go::TestValid", Oracle: "The command accepts the actual word", Files: []string{"app_test.go"}}, {CaseID: "invalid", Scenario: "MISUSE", TestRef: "app_test.go::TestInvalid", Oracle: "The command rejects empty input", Files: []string{"app_test.go"}}}
				manifest.Edges = []qa.CoverageEdge{{SourceID: "REQ-001", PointID: "AC-001", CaseID: "valid"}, {SourceID: "REQ-001", PointID: "AC-001", CaseID: "invalid"}}
				if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app_test.go"), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
				delivered["app_test.go"] = body
				return workflow.ValidationResult{Status: "PASS", Manifest: &manifest, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}}}
			}

			design, finishDesign := issue(designHandler)
			revise(designHandler)
			finishDesign(designed(design, tests))
			review, finishReview := issue(reviewHandler)
			revise(reviewHandler)
			verdict := approvedReview(review.Manifest)
			if scenario.rejected {
				verdict.SetStatus = qa.StatusFail
				verdict.CaseDecisions[0].Status = qa.StatusFail
				verdict.CaseDecisions[0].Reason = "The valid case asserts nothing about the accepted word, so its oracle cannot fail."
				verdict.PointDecisions[0].Status = qa.StatusFail
				verdict.SourceDecisions[0].Status = qa.StatusFail
				finishReview(workflow.ValidationResult{Status: "FAIL", Review: &verdict})

				redesign, finishRedesign := issue(designHandler)
				snapshot := driverState(t, d).DevelopmentSnapshot()
				if redesign.Workspace.Source != snapshot || redesign.ReviewBase != snapshot {
					t.Errorf("rejected cases are designed again on %q reviewing from %q, want the replacement development %q", redesign.Workspace.Source, redesign.ReviewBase, snapshot)
				}
				for path, want := range delivered {
					body, err := os.ReadFile(filepath.Join(redesign.Workspace.Path, path))
					if err != nil || string(body) != want {
						t.Errorf("redesign workspace %s = %q, want %q: %v", path, body, want, err)
					}
				}
				finishRedesign(designed(redesign, revisedTests))
				review, finishReview = issue(reviewHandler)
				verdict = approvedReview(review.Manifest)
			}
			finishReview(workflow.ValidationResult{Status: "PASS", Review: &verdict})
			revise(approvedCases)

			state := driverState(t, d)
			candidate := state.Validation.Candidate
			if candidate == nil {
				t.Fatal("the reviewed cases and replacement development froze no delivery candidate")
			}
			for path, want := range delivered {
				body, err := (vcs.ExecRunner{}).RunRaw(d.f.root, "git", nil, "show", candidate.Identity+":"+path)
				if err != nil || string(body) != want {
					t.Errorf("delivery candidate %s = %q, want %q: %v", path, body, want, err)
				}
			}
		})
	}
}
