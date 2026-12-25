package cli

import (
	"bytes"
	"fmt"
	"formal-gates/internal/host"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func terminalReviewFixture(t *testing.T) (string, *app.Application, app.Run) {
	t.Helper()
	root, f, _, verification := terminalReviewSourceFixture(t, false, false)
	_, run, err := f.SubmitControl(host.Call{}, verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(run.PendingAsks) != 1 || run.PendingAsks[0].Control != workflow.ControlReviewFindingDecision {
		t.Fatal("fixture did not create the original finding Ask", run.PendingAsks)
	}
	return root, f, run
}

func terminalReviewSourceFixture(t *testing.T, noFindings, reviewOnly bool, start ...func(*testing.T, string) *app.Application) (string, *app.Application, app.Run, app.ControlCandidate) {
	create := func(t *testing.T, root string) *app.Application {
		return startAdmittedEngineRun(t, root)
	}
	if len(start) != 0 {
		create = start[0]
	}
	return terminalReviewSource(t, noFindings, reviewOnly, create, nil)
}

func terminalReviewSource(t *testing.T, noFindings, reviewOnly bool, create func(*testing.T, string) *app.Application, findings []review.Finding, actions ...review.Action) (string, *app.Application, app.Run, app.ControlCandidate) {
	t.Helper()
	root := t.TempDir()
	if reviewOnly {
		saveReviewOnlyConfiguration(t, root)
	}
	action := review.ProductReview
	if len(actions) != 0 {
		action = actions[0]
	}
	f := create(t, root)
	run, verification := terminalReviewVerification(t, f, action, noFindings, findings)
	return root, f, run, verification
}

func terminalReviewVerification(t *testing.T, f *app.Application, action review.Action, noFindings bool, findings []review.Finding) (app.Run, app.ControlCandidate) {
	t.Helper()
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	id := ""
	for issued, pending := range run.PendingActions {
		if pending.ReviewSeries == action {
			id = issued
		}
	}
	if id == "" {
		t.Fatalf("fixture did not issue the original %s", action)
	}
	operation := workflowExecutionFixture(t, f, id)
	provider := operation.Provider
	if _, _, err = f.Submit(workflowExecutionEvent(t, operation, workflow.ExecutionStarted, "")); err != nil {
		t.Fatal(err)
	}
	evidence := workflow.ReviewResultEvidence{Action: action, DispatchID: id, RequirementRevision: run.Review.RequirementRevision, Status: "PASS", Message: "Original terminal review conclusion", Findings: []review.Finding{{Severity: "P2", Title: "补充命令示例", Message: "Original terminal review suggestion", NormalPath: "documented command invocation", ActualError: "missing documentation detail", DeferralImpact: "The consequence remains in the original report", Locations: []string{"requirements.md"}}}}
	if findings != nil {
		evidence.Findings = findings
	}
	for i := range evidence.Findings {
		if evidence.Findings[i].Title == "" {
			evidence.Findings[i].Title = "审查建议"
		}
	}
	verified := make([]workflow.ReviewFindingVerification, len(evidence.Findings))
	for index := range verified {
		verified[index] = workflow.ReviewFindingVerification{Valid: true, Reason: "The original suggestion concerns a missing command documentation detail"}
	}
	if noFindings {
		evidence.Findings = []review.Finding{}
		verified = []workflow.ReviewFindingVerification{}
	}
	event, err := workflow.NewReviewWorkerResultEvent(workflow.EventID("terminal-review-result:"+id), id, provider, "terminal-original-result", evidence)
	if err != nil {
		t.Fatal(err)
	}
	event.Result.Execution = operation.Ref
	if _, _, err = f.Submit(event); err != nil {
		t.Fatal(err)
	}
	if _, run, err = f.Submit(workflowExecutionEvent(t, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted)); err != nil {
		t.Fatal(err)
	}
	if len(run.ReviewVerifications) != 1 || !reflect.DeepEqual(*run.ReviewVerifications[0].Review, evidence) {
		t.Fatalf("fixture changed the original review evidence: got %+v, want %+v", run.ReviewVerifications, evidence)
	}
	checks := []string{}
	for _, check := range review.RequiredVerificationChecks() {
		checks = append(checks, "The fixture independently compared "+check+" against its original declared command behavior")
	}
	verification, err := f.PrepareControl(app.ControlInput{ReviewVerification: &app.ReviewVerificationInput{Digest: run.ReviewVerifications[0].Digest, Verification: checks, Findings: verified}})
	if err != nil {
		t.Fatal(err)
	}
	return run, verification
}

func TestReviewConfirmationRejectsPipesAndHostApproval(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root, f, run := terminalReviewFixture(t)
	before := snapshotEngineRunTree(t, root, run.RunID)
	for _, hostApproval := range []bool{false, true} {
		var output bytes.Buffer
		called := false
		streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: strings.NewReader("1\nUser accepts this suggestion\n"), Stderr: &output}
		if hostApproval {
			streams.confirmation = func(any) error {
				called = true
				return nil
			}
		}
		changed, err := confirmTerminalReviewFindings(streams, f, run)
		if err == nil || !strings.Contains(err.Error(), workflowUserControlRequired) || changed || called || strings.Contains(output.String(), "请选择") {
			t.Fatalf("non-terminal approval reached disposition: changed=%t called=%t err=%v output=%s", changed, called, err, output.String())
		}
		if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
			t.Fatal("rejected non-terminal interaction changed the original run")
		}
	}
}

// This opt-in test uses the real terminal and original engine boundaries. Its
// printed sequence lets a human or terminal driver supply the keyboard input.
func TestReviewConfirmationKeyboardDecisions(t *testing.T) {
	if os.Getenv("FORMAL_GATES_INTERACTIVE_CONFIRMATION") != "1" {
		t.Skip("requires an interactive terminal")
	}
	if !userTerminal(os.Stdin) {
		t.Fatal("review confirmation requires a real terminal")
	}
	for _, decision := range []string{"CONFIRM", "DISMISS"} {
		t.Run(decision, func(t *testing.T) {
			root, f, run := terminalReviewFixture(t)
			before := snapshotEngineRunTree(t, root, run.RunID)
			fmt.Fprintf(os.Stdout, "\n键盘审查 %s：先输入 0 取消。\n", decision)
			streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stdout}
			called := false
			streams.confirmation = func(any) error {
				called = true
				return nil
			}
			changed, err := confirmTerminalReviewFindings(streams, f, run)
			if err == nil || !strings.Contains(err.Error(), workflowUserControlRequired) || changed || called || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
				t.Fatal("host approval replaced direct keyboard input", changed, called, err)
			}
			streams.confirmation = nil
			changed, err = confirmTerminalReviewFindings(streams, f, run)
			if err != nil || changed || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
				t.Fatal("cancelled review confirmation changed its original workflow", changed, err)
			}
			var observed bytes.Buffer
			streams.reviewOutput = func(text string) error {
				return writeWorkflowReviewText(io.MultiWriter(os.Stdout, &observed), text)
			}
			choice := map[string]string{"CONFIRM": "1", "DISMISS": "2"}[decision]
			const note = "  terminal user choice  "
			fmt.Fprintf(os.Stdout, "键盘审查 %s：输入 %s，再输入理由 %q（含空格）。\n", decision, choice, note)
			changed, err = confirmTerminalReviewFindings(streams, f, run)
			if err != nil || !changed {
				t.Fatal("original keyboard review decision was not accepted", changed, err)
			}
			shown := observed.String()
			evidence := run.Review.Actions[0].Candidates[0].Findings[0].Evidence
			for _, detail := range []string{evidence.Title, evidence.ActualError, evidence.DeferralImpact} {
				if strings.Count(shown, detail) != 1 {
					t.Fatal("keyboard choice did not receive the complete original feedback", shown)
				}
			}
			reopened, err := testDependencies().Open(root, run.RunID)
			if err != nil {
				t.Fatal(err)
			}
			current, err := reopened.Show()
			if err != nil || len(current.PendingAsks) != 0 {
				t.Fatal("accepted keyboard disposition lost its original Ask", err)
			}
			original := run.Review.Actions[0].Candidates[0]
			settled := current.Review.Actions[0].Candidates[0]
			finding := settled.Findings[0]
			if original.ResultDigest != settled.ResultDigest || original.RequirementRevision != settled.RequirementRevision || original.Findings[0].Digest != finding.Digest || !reflect.DeepEqual(original.Findings[0].Evidence, finding.Evidence) || finding.EffectiveDecision != decision || finding.DecisionReason != strings.TrimSpace(note) || finding.Revised {
				t.Fatal("keyboard disposition changed original review evidence or applied a revision", settled)
			}
			recorded, found := nativeConsumerState(t, reopened).Decisions[run.PendingAsks[0].RequestID]
			if !found || recorded.Review == nil || recorded.Review.Correction == nil || recorded.Review.Correction.Reason != note {
				t.Fatal("original keyboard reason did not survive reopening", recorded)
			}
			if reply, err := pendingWorkflowUserReply(reopened, root, run.RunID); err != nil || reply == nil || !reply.Accepted || reply.EventID != recorded.EventID || reply.Reason != note {
				t.Fatal("keyboard reply lost the original reason or accepted decision", reply, err)
			}
			before = snapshotEngineRunTree(t, root, run.RunID)
			changed, err = confirmTerminalReviewFindings(IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: strings.NewReader(""), Stderr: &observed}, reopened, current)
			if err != nil || changed || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
				t.Fatal("settled review asked again after reopening", changed, err)
			}
		})
	}
}

type reviewConfirmationWriter func([]byte) (int, error)

func (write reviewConfirmationWriter) Write(data []byte) (int, error) {
	return write(data)
}

func TestReviewConfirmationKeyboardRejectsChangedFeedback(t *testing.T) {
	if os.Getenv("FORMAL_GATES_INTERACTIVE_CONFIRMATION") != "1" {
		t.Skip("requires an interactive terminal")
	}
	if !userTerminal(os.Stdin) {
		t.Fatal("review confirmation requires a real terminal")
	}
	root, f, run := terminalReviewFixture(t)
	other, err := testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	var concurrent map[string]string
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: os.Stdin, Stderr: os.Stdout}
	streams.reviewOutput = func(text string) error {
		if err := writeWorkflowReviewText(os.Stdout, text); err != nil {
			return err
		}
		if concurrent == nil {
			candidate, err := other.PrepareControl(app.ControlInput{Ask: 1, Choice: "DISMISS", Reason: "Another direct user already disposed this original finding"})
			if err != nil {
				return err
			}
			if _, _, err = other.SubmitUserControl(host.Call{}, candidate, func(any) error {
				return nil
			}); err != nil {
				return err
			}
			concurrent = snapshotEngineRunTree(t, root, run.RunID)
		}
		return nil
	}
	fmt.Fprintln(os.Stdout, "键盘审查并行边界：输入 1，再输入理由 stale user choice；另一个窗口已处置，当前输入必须被拒绝。")
	changed, err := confirmTerminalReviewFindings(streams, f, run)
	if err == nil || changed || concurrent == nil || !reflect.DeepEqual(concurrent, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("stale keyboard input overwrote a concurrent original disposition", changed, err)
	}
	current, err := other.Show()
	if err != nil || current.Review.Actions[0].Candidates[0].Findings[0].EffectiveDecision != "DISMISS" {
		t.Fatal("concurrent original disposition was not retained", err)
	}
}
