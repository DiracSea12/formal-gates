package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func repairAwaitingPromotion(t *testing.T) *validationDriver {
	t.Helper()
	root := testkit.ShortRoot(t)
	base := snapshotRepoCommits(t, root)[0]
	original := startValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil)
	return prepareRepairPromotion(t, original, commandPlan())
}

// RepairPromotionFixture lets the external installation test use the same
// accepted review, development, QA and independent gate facts.
func RepairPromotionFixture(t *testing.T, root string, admission *Admission, dependencies Dependencies) *Application {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(validationDocument), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "requirements.md"}, {"commit", "-m", "Original requirement"}} {
		if output, err := (vcs.ExecRunner{}).Run(root, "git", args...); err != nil {
			t.Fatalf("git %v: %s %v", args, output, err)
		}
	}
	preview, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	base, err := vcs.New(root, nil).Resolve()
	if err != nil {
		t.Fatal(err)
	}
	ensureEditableConfiguration(t, root)
	f, run, err := startWithSelectedIntake(t, StartOptions{Root: root, ArtifactRoot: root, Capacity: 16, Admission: admission, Owner: OwnerBinding{Session: "fixture-controller"}, Request: StartRequest{RunID: "validation", Provider: admission.Provider, BaseSnapshot: base, IntakeConfirmationReceipt: preview.IntakeCandidate}}, dependencies)
	if err != nil {
		t.Fatal(err)
	}
	original := &validationDriver{t: t, f: f, run: run, revision: preview.IntakeCandidate.RequirementRevision, provider: admission.Provider, git: vcs.New(root, nil)}
	original.drive()
	plan := commandPlan()
	plan.Batches[0].Checks[1].Command = "go test -count=1 ./internal/atomicfile -run ^TestPublish"
	f = prepareRepairPromotion(t, original, plan).f
	retainNativeEvidence(t, f)
	return f
}

func prepareRepairPromotion(t *testing.T, original *validationDriver, plan *developmentplan.GranularityReview) *validationDriver {
	t.Helper()
	root := original.f.root
	if err := os.WriteFile(filepath.Join(root, "findings.md"), []byte("8. Repair the original command contract and preserve its unfinished work.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	preview, err := PrepareRepairRequirement(root, original.run.RunID, []RepairSource{{Path: "findings.md", Entry: 8}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := IdentifyIntake(&preview.IntakeCandidate); err != nil {
		t.Fatal(err)
	}
	f, run, err := startWithSelectedIntake(t, StartOptions{Root: root, ArtifactRoot: root, Capacity: 16, Admission: &original.f.admission, Owner: OwnerBinding{Session: "fixture-controller"}, Request: StartRequest{RunID: "program-repair", Provider: original.host(), BaseSnapshot: original.run.BaseSnapshot, IntakeConfirmationReceipt: preview.IntakeCandidate}}, original.f.dependencies)
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{t: t, f: f, run: run, revision: preview.IntakeCandidate.RequirementRevision, provider: original.host(), git: vcs.New(root, nil)}
	d.drive()
	passPreDevelopmentReviews(t, d, plan)
	d.confirmRoute(routeDecisionForGates([]string{"blackbox", "complexity-gate", "implementation-quality-gate"}))
	d.drive()
	d.reviewReady()
	qa, input := d.action("engine.qa.execution.v4")
	report := executionFor(input)
	tool, environment := workflow.ExecutionIdentities(input.ExecutionFacts)
	d.business(qa, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Execution: &report, Tool: tool, Environment: environment})
	var gates []string
	for action, input := range d.run.ValidationInputs {
		if input.Gate != nil {
			gates = append(gates, action)
		}
	}
	if len(gates) != 2 {
		t.Fatalf("repair did not issue both independent gates: %v", gates)
	}
	for index, action := range gates {
		input := d.run.ValidationInputs[action]
		result := workflow.ValidationResult{Binding: input.Binding, Status: "PASS"}
		if index == len(gates)-1 {
			d.recordBusinessResult(action, result)
		} else {
			d.business(action, result)
		}
	}
	return d
}

func TestRepairCompletionUsesOriginalInstallationAndReceiver(t *testing.T) {
	d := repairAwaitingPromotion(t)
	installed, resumed := 0, 0
	d.f.dependencies.InstallCompletedRepair = func(_ context.Context, root string, run Run) (*RepairBinding, error) {
		installed++
		if run.Status != "COMPLETE" || len(run.NotGuaranteed) != 0 || run.PromotedSnapshot == "" || root != d.f.root {
			t.Fatal("installation lost the completed candidate", run.Status, run.PromotedSnapshot)
		}
		if err := ValidateRepairConfiguration(root, run); err != nil {
			t.Fatal(err)
		}
		return RepairForRun(root, run)
	}
	session := Session{ObserveOnly: true, ResumeRepair: func(_ context.Context, binding *RepairBinding, result AdvanceResult) (bool, error) {
		resumed++
		if binding.Root != d.f.root || binding.RunID != "validation" || result.Run.RunID != d.run.RunID || result.Run.Status != "COMPLETE" {
			t.Fatal("continuation lost the original binding", binding, result.Run.RunID)
		}
		return true, nil
	}}
	result, err := d.f.AdmitAndAdvance(context.Background(), session)
	if err != nil || result.Run.Status != "COMPLETE" || installed != 1 || resumed != 1 {
		t.Fatal("public completion did not install and continue", result.Run.Status, installed, resumed, err)
	}
	summaryPath := filepath.Join(d.f.stateDir, "terminal-summary.json")
	summary, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := d.f.dependencies.Open(d.f.root, d.run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := opened.AdmitAndAdvance(context.Background(), session); err != nil || resumed != 2 {
		t.Fatal("reopened completion did not use the same path", resumed, err)
	}
	home := t.TempDir()
	opened.dependencies.NativeConfigRoot = func(string, settings.Values) (string, error) { return home, nil }
	session.Caller = host.Call{Provider: host.Codex, Session: codexShellThread, Shell: true}
	if refused, err := opened.AdmitAndAdvance(t.Context(), session); err != nil || !strings.Contains(refused.Blocked[d.run.RunID], "HOST_PERMISSION_UNAVAILABLE") || installed != 2 || resumed != 2 {
		t.Fatal("a shell without authority installed or resumed a completed repair", installed, resumed, refused.Blocked, err)
	}
	after, err := os.ReadFile(summaryPath)
	if err != nil || string(summary) != string(after) {
		t.Fatal("continuation rewrote the repair's terminal receipt")
	}
}

func TestRepairCompletionRetainsInstallationFailureAndMissingReceiver(t *testing.T) {
	d := repairAwaitingPromotion(t)
	result, err := d.f.AdmitAndAdvance(context.Background(), Session{})
	if err != nil || !strings.Contains(result.Blocked[d.run.RunID], "program repair installation is unavailable") {
		t.Fatal("missing installation adapter was silently completed", result.Blocked, err)
	}
	failure := errors.New("candidate build failed")
	d.f.dependencies.InstallCompletedRepair = func(context.Context, string, Run) (*RepairBinding, error) { return nil, failure }
	result, err = d.f.AdmitAndAdvance(context.Background(), Session{})
	if err != nil || !errors.Is(result.Failures[d.run.RunID], failure) || result.Blocked[d.run.RunID] != failure.Error() {
		t.Fatal("installation failure was hidden", result.Blocked, err)
	}
	d.f.dependencies.InstallCompletedRepair = func(_ context.Context, root string, run Run) (*RepairBinding, error) { return RepairForRun(root, run) }
	result, err = d.f.AdmitAndAdvance(context.Background(), Session{})
	if err != nil || !strings.Contains(result.Blocked[d.run.RunID], "WORKFLOW_CONTINUATION_REQUIRED") {
		t.Fatal("missing receiver was silently completed", result.Blocked, err)
	}
	resumed := false
	result, err = d.f.AdmitAndAdvance(context.Background(), Session{ResumeRepair: func(context.Context, *RepairBinding, AdvanceResult) (bool, error) { resumed = true; return true, nil }})
	if err != nil || !resumed || len(result.Blocked) != 0 {
		t.Fatal("later receiver could not continue", result.Blocked, resumed, err)
	}
}

func TestBorrowedProjectRetainsItsOriginalMaterialProtection(t *testing.T) {
	root := testkit.ShortRoot(t)
	base := snapshotRepoCommits(t, root)[0]
	d := startValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil)
	state := driverState(t, d)
	parameters := workflow.WorkspaceParameters{RequirementRevision: d.revision, Resource: workflow.NativeResource{Path: root, Borrowed: true, Role: "development", Source: base}}
	path := filepath.Join(root, "requirements.md")
	for _, missing := range []bool{false, true} {
		if missing {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(path, []byte("owner's unconfirmed material"), 0600); err != nil {
			t.Fatal(err)
		}
		invoked := false
		complete, err := d.f.injectRequirements(state, parameters, true, &invoked)
		if err == nil || !strings.Contains(err.Error(), "FROZEN_MATERIAL_CHANGED: 确认材料 requirements.md") || complete || invoked {
			t.Fatal("borrowed user workspace was overwritten", complete, invoked, err)
		}
		body, readErr := os.ReadFile(path)
		if missing && !os.IsNotExist(readErr) || !missing && (readErr != nil || string(body) != "owner's unconfirmed material") {
			t.Fatal("user material changed", string(body), readErr)
		}
	}
}
