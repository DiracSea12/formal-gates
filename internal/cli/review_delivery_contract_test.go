package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

func TestReviewGroupAdoptsEveryUnchangedItem(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, run := reviewGroupFixture(t)
	streams := reviewPresentedCaller(t, run)
	streams.replyRoot = root
	forms := 0
	streams.nativeForm = func(value any) error {
		forms++
		form := value.(*harness.Form)
		if len(form.RequestedSchema["properties"].(map[string]any)) != 1+len(run.PendingAsks) || len(form.RequestedSchema["required"].([]string)) != 0 {
			t.Fatal("expected one adopted item per finding and one note", form)
		}
		form.Action, form.Content = "accept", json.RawMessage(`{}`)
		return nil
	}
	displayReviewFixture(t, &streams, f, run)
	changed, err := confirmPendingWorkflowDecisions(streams, f, run)
	after, showErr := f.Show()
	if err != nil || showErr != nil || !changed || forms != 1 || !settledAt(after, run.Revision+1) {
		t.Fatal(changed, forms, err, showErr, after.PendingAsks)
	}
	for _, finding := range after.Review.Actions[0].Candidates[0].Findings {
		if finding.EffectiveDecision != "CONFIRM" {
			t.Fatal("an item left as adopted was not adopted", finding)
		}
	}
}

func TestControlSelectionExplainsMissingRequest(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f := startReviewCodeModeRun(t, t.TempDir())
	before, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	for _, prepare := range []func(app.ControlInput) (app.ControlCandidate, error){f.PrepareCurrentControl, f.PrepareControl} {
		_, err := prepare(app.ControlInput{Requirement: &app.RequirementChangeInput{}})
		if err == nil || strings.Contains(err.Error(), "outside the current") || !strings.Contains(err.Error(), "REQUEST_REQUIREMENT_CHANGE") {
			t.Fatal("missing request must explain how to prepare the revision", err)
		}
	}
	for _, selection := range []int{0, 999} {
		_, err := f.PrepareCurrentControl(app.ControlInput{Ask: selection})
		if err == nil || strings.Contains(err.Error(), "outside the current") || !strings.Contains(err.Error(), "workflow next") {
			t.Fatal("invalid selection must explain how to read current choices", err)
		}
	}
	after, err := f.Show()
	if err != nil || before.Revision != after.Revision {
		t.Fatal("rejected selection changed the workflow", err, before.Revision, after.Revision)
	}
}

func TestReviewDisplayKeepsVerifiedExampleDetails(t *testing.T) {
	run := admittedReviewFeedbackFixture()
	finding := &run.Review.Actions[1].Candidates[0].Findings[0]
	finding.Verification = &workflow.ReviewFindingVerification{Valid: true, Reason: `--text "-5 度" 实际被接受，--text -x 才退出 2。`}
	body, _ := workflowReviewDecisionText(run)
	if !strings.Contains(body, finding.Verification.Reason) {
		t.Fatal(body)
	}
}
