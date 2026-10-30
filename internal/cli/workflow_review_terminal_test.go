package cli

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/lifecycle"
)

func terminalReviewFixture(t *testing.T) (string, *facade.Facade, facade.Run) {
	t.Helper()
	root, f, _, verification := terminalReviewSourceFixture(t, false, false)
	_, run, err := f.SubmitControl(verification, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(run.PendingAsks) != 1 || run.PendingAsks[0].Control != protocol.ControlReviewFindingDecision {
		t.Fatal("fixture did not create the original finding Ask", run.PendingAsks)
	}
	return root, f, run
}

func terminalReviewSourceFixture(t *testing.T, noFindings, reviewOnly bool, start ...func(*testing.T, string) *facade.Facade) (string, *facade.Facade, facade.Run, facade.ControlCandidate) {
	create := func(t *testing.T, root string) *facade.Facade { return startAdmittedEngineRun(t, root) }
	if len(start) != 0 {
		create = start[0]
	}
	return terminalReviewSource(t, noFindings, reviewOnly, create, nil)
}

func terminalReviewSource(t *testing.T, noFindings, reviewOnly bool, create func(*testing.T, string) *facade.Facade, findings []review.Finding, actions ...review.Action) (string, *facade.Facade, facade.Run, facade.ControlCandidate) {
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
	var material worker.Material
	if err := readJSONFileInto(run.WorkerMaterials[id].Path, &material); err != nil {
		t.Fatal(err)
	}
	provider := material.Input.Provider
	spawn, err := protocol.NewSpawnReceiptEvent("terminal-review-source", id, provider, "terminal-review-session", protocol.SpawnStatusSpawned)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.Submit(spawn); err != nil {
		t.Fatal(err)
	}
	evidence := protocol.ReviewResultEvidence{Action: action, DispatchID: id, RequirementRevision: run.Review.RequirementRevision, Status: "PASS", Message: "Original terminal review conclusion", Findings: []review.Finding{{Severity: "P3", Message: "Original terminal review suggestion", NormalPath: "documented command invocation", ActualError: "missing documentation detail", DeferralImpact: "The consequence remains in the original report", Locations: []string{"requirements.md"}}}}
	if findings != nil {
		evidence.Findings = findings
	}
	verified := make([]protocol.ReviewFindingVerification, len(evidence.Findings))
	for index := range verified {
		verified[index] = protocol.ReviewFindingVerification{Valid: true, Reason: "The original suggestion concerns a missing command documentation detail"}
	}
	if noFindings {
		evidence.Findings = []review.Finding{}
		verified = []protocol.ReviewFindingVerification{}
	}
	event, err := protocol.NewReviewWorkerResultEvent("terminal-review-result", id, provider, "terminal-original-result", evidence)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = f.Submit(event); err != nil {
		t.Fatal(err)
	}
	if err = lifecycle.ObserveNativeCompletion(root, run.RunID, id, provider, "terminal-review-session"); err != nil {
		t.Fatal(err)
	}
	for index, edge := range []string{protocol.LifecycleStart, protocol.LifecycleStop} {
		event, err := protocol.NewLifecycleEventEvent(protocol.EventID(fmt.Sprintf("terminal-review-life-%d", index)), provider, "terminal-review-session", edge)
		if err != nil {
			t.Fatal(err)
		}
		if _, run, err = f.Submit(event); err != nil {
			t.Fatal(err)
		}
	}
	if len(run.ReviewVerifications) != 1 || !reflect.DeepEqual(*run.ReviewVerifications[0].Review, evidence) {
		t.Fatal("fixture changed the original review evidence")
	}
	checks := []string{}
	for _, check := range review.RequiredVerificationChecks() {
		checks = append(checks, "The fixture independently compared "+check+" against its original declared command behavior")
	}
	verification, err := f.PrepareControl(facade.ControlInput{ReviewVerification: &facade.ReviewVerificationInput{Result: 1, Verification: checks, Findings: verified}})
	if err != nil {
		t.Fatal(err)
	}
	return root, f, run, verification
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
		streams := IO{Stdin: strings.NewReader("1\nUser accepts this suggestion\n"), Stderr: &output}
		if hostApproval {
			streams.confirmation = func(any) error { called = true; return nil }
		}
		changed, err := confirmTerminalReviewFindings(streams, f, run)
		if err == nil || !strings.Contains(err.Error(), "USER_CONTROL_REQUIRED") || changed || called || strings.Contains(output.String(), "请选择") {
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
	for _, decision := range []string{"CONFIRM", "DISMISS", "DEFER"} {
		t.Run(decision, func(t *testing.T) {
			root, f, run := terminalReviewFixture(t)
			before := snapshotEngineRunTree(t, root, run.RunID)
			fmt.Fprintf(os.Stdout, "\n键盘审查 %s：先输入 0 取消。\n", decision)
			streams := IO{Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stdout}
			called := false
			streams.confirmation = func(any) error { called = true; return nil }
			changed, err := confirmTerminalReviewFindings(streams, f, run)
			if err == nil || !strings.Contains(err.Error(), "USER_CONTROL_REQUIRED") || changed || called || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
				t.Fatal("host approval replaced direct keyboard input", changed, called, err)
			}
			streams.confirmation = nil
			changed, err = confirmTerminalReviewFindings(streams, f, run)
			if err != nil || changed || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
				t.Fatal("cancelled review confirmation changed its original workflow", changed, err)
			}
			var observed bytes.Buffer
			streams.Stderr = io.MultiWriter(os.Stdout, &observed)
			choice := map[string]string{"CONFIRM": "1", "DISMISS": "2", "DEFER": "3"}[decision]
			fmt.Fprintf(os.Stdout, "键盘审查 %s：输入 %s，再输入理由 terminal user choice。\n", decision, choice)
			changed, err = confirmTerminalReviewFindings(streams, f, run)
			if err != nil || !changed {
				t.Fatal("original keyboard review decision was not accepted", changed, err)
			}
			shown := observed.String()
			if strings.Index(shown, "Original terminal review suggestion") < 0 || strings.Index(shown, "The consequence remains in the original report") > strings.Index(shown, "请选择") || strings.Index(shown, "The consequence remains in the original report") < 0 {
				t.Fatal("keyboard choice appeared before complete original feedback", shown)
			}
			reopened, err := facade.Open(root, run.RunID)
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
			if original.ResultDigest != settled.ResultDigest || original.RequirementRevision != settled.RequirementRevision || original.Findings[0].Digest != finding.Digest || !reflect.DeepEqual(original.Findings[0].Evidence, finding.Evidence) || finding.EffectiveDecision != decision || finding.DecisionReason != "terminal user choice" || finding.Revised {
				t.Fatal("keyboard disposition changed original review evidence or applied a revision", settled)
			}
			before = snapshotEngineRunTree(t, root, run.RunID)
			changed, err = confirmTerminalReviewFindings(IO{Stdin: strings.NewReader(""), Stderr: &observed}, reopened, current)
			if err != nil || changed || !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) {
				t.Fatal("settled review asked again after reopening", changed, err)
			}
		})
	}
}

type reviewConfirmationWriter func([]byte) (int, error)

func (write reviewConfirmationWriter) Write(data []byte) (int, error) { return write(data) }

func TestReviewConfirmationKeyboardRejectsChangedFeedback(t *testing.T) {
	if os.Getenv("FORMAL_GATES_INTERACTIVE_CONFIRMATION") != "1" {
		t.Skip("requires an interactive terminal")
	}
	if !userTerminal(os.Stdin) {
		t.Fatal("review confirmation requires a real terminal")
	}
	root, f, run := terminalReviewFixture(t)
	other, err := facade.Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	var concurrent map[string]string
	writer := reviewConfirmationWriter(func(data []byte) (int, error) {
		if concurrent == nil && bytes.Contains(data, []byte("请选择")) {
			candidate, err := other.PrepareControl(facade.ControlInput{Ask: 1, Choice: "DISMISS", Reason: "Another direct user already disposed this original finding"})
			if err != nil {
				return 0, err
			}
			if _, _, err = other.SubmitUserControl(candidate, func(any) error { return nil }); err != nil {
				return 0, err
			}
			concurrent = snapshotEngineRunTree(t, root, run.RunID)
		}
		return os.Stdout.Write(data)
	})
	fmt.Fprintln(os.Stdout, "键盘审查并行边界：输入 1，再输入理由 stale user choice；另一个窗口已处置，当前输入必须被拒绝。")
	changed, err := confirmTerminalReviewFindings(IO{Stdin: os.Stdin, Stderr: writer}, f, run)
	if err == nil || changed || concurrent == nil || !reflect.DeepEqual(concurrent, snapshotEngineRunTree(t, root, run.RunID)) {
		t.Fatal("stale keyboard input overwrote a concurrent original disposition", changed, err)
	}
	current, err := other.Show()
	if err != nil || current.Review.Actions[0].Candidates[0].Findings[0].EffectiveDecision != "DISMISS" {
		t.Fatal("concurrent original disposition was not retained", err)
	}
}
