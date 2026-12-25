package app

import (
	"bytes"
	"encoding/json"
	"formal-gates/internal/host"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
)

func TestConversationControlPreservesRejectionPrecedence(t *testing.T) {
	d := startValidationDriver(t, nil)
	request, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlReset})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err := d.f.SubmitConversationControl(host.Call{}, request)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, run, workflow.ControlReset), Choice: "proceed", Reason: "The user requests a reset."})
	if err != nil {
		t.Fatal(err)
	}
	foreign := decision
	foreign.Root, foreign.Event = t.TempDir(), workflow.Event{}
	otherRun := decision
	otherRun.Run.RunID = "another-run"
	native := decision
	nativeDecision := *decision.Event.Decide
	nativeDecision.UserInput = &workflow.ControlUserInput{Session: "caller", Choice: "proceed"}
	native.Event.Decide = &nativeDecision
	for _, item := range []struct {
		name      string
		candidate ControlCandidate
		want      string
	}{
		{"foreign-project", foreign, "confirmation belongs to a different project or run"},
		{"foreign-run", otherRun, "confirmation belongs to a different project or run"},
		{"native-input", native, "conversation control requires an original candidate without native input"},
		{"completed-node", decision, "USER_WINDOW_REQUIRED: 回到已完成节点须使用原用户确认窗口"},
	} {
		t.Run(item.name, func(t *testing.T) {
			before, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = d.f.SubmitConversationControl(host.Call{}, item.candidate)
			if err == nil || err.Error() != item.want {
				t.Fatalf("error = %v, want %q", err, item.want)
			}
			after, err := d.f.engine.Load()
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatal("rejected conversation control changed workflow state", err)
			}
		})
	}
}

func TestConversationControlConcurrentReplayRetainsOneAcceptance(t *testing.T) {
	d := startValidationDriver(t, nil)
	candidate, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	candidate = candidate.ForPersistence()
	submitPreDevelopmentReview(t, d, commandPlan(), review.ProductReview)
	d.drive()
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if before.Revision <= candidate.Run.Revision {
		t.Fatal("product review did not advance the original run")
	}
	const callers = 6
	receipts := make([]workflow.Acceptance, callers)
	errors := make([]error, callers)
	var pending sync.WaitGroup
	for i := range receipts {
		pending.Add(1)
		go func(i int) {
			defer pending.Done()
			receipts[i], _, errors[i] = d.f.SubmitConversationControl(host.Call{}, candidate)
		}(i)
	}
	pending.Wait()
	for i := range receipts {
		if errors[i] != nil || receipts[i].Status != "ACCEPTED" || !reflect.DeepEqual(receipts[0], receipts[i]) {
			t.Fatalf("caller %d returned a different original acceptance: %+v %v", i, receipts[i], errors[i])
		}
	}
	after, err := d.f.engine.Load()
	if err != nil || after.Revision != before.Revision+1 || len(after.State.Events) != len(before.State.Events)+1 {
		t.Fatal("concurrent replay wrote more than the original accepted event", err)
	}
	if decision, ok := after.State.AbortDecision(); !ok || decision.EventID != string(candidate.Event.ID) {
		t.Fatal("the original decision did not cancel the run", decision)
	}
}

// One conversation submission of a complete revision opens the barrier,
// binds and adopts it; a replay returns the same receipt and writes nothing.
func TestConversationRequirementReplayRestoresOriginalMaterial(t *testing.T) {
	d := startValidationDriver(t, nil)
	request, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err := d.f.SubmitConversationControl(host.Call{}, request)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.f.root, "requirements.md"), []byte(validationDocument+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	work := make([]WorkChoice, len(run.RequirementWork))
	for i := range work {
		work[i] = WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "Formatting preserves the original duty."}
	}
	candidate, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Ask: askPosition(t, run, workflow.ControlRequestRequirementChange), Requirement: &RequirementChangeInput{Classification: workflow.RequirementClassificationPreserved, Work: work, Impact: workflow.RequirementImpact{ChangedItems: []string{"requirement formatting"}, CarryReasons: []string{"the original contract remains unchanged"}}}})
	if err != nil {
		t.Fatal(err)
	}
	accepted, run, err := d.f.SubmitConversationControl(host.Call{}, candidate)
	if err != nil {
		t.Fatal(err)
	}
	if run.PendingRequirementAsk != nil || run.Review.RequirementRevision == request.Run.Review.RequirementRevision {
		t.Fatalf("the chat decision did not adopt the complete revision: %+v", run.PendingRequirementAsk)
	}
	paths, err := OriginalPayloadPaths(d.f.controlPayloadDirectory(run))
	if err != nil || len(paths) != 1 {
		t.Fatalf("original material evidence = %v: %v", paths, err)
	}
	original, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(paths[0]); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		replayed, _, err := d.f.SubmitConversationControl(host.Call{}, candidate)
		if err != nil || !reflect.DeepEqual(accepted, replayed) {
			t.Fatal("a replay lost the original accepted receipt", err)
		}
		retained, err := os.ReadFile(paths[0])
		if err != nil || !bytes.Equal(original, retained) {
			t.Fatal("a replay changed the exact original candidate bytes", err)
		}
		after, err := d.f.engine.Load()
		if err != nil || !reflect.DeepEqual(before, after) {
			t.Fatal("a replay changed the original workflow facts", err)
		}
	}
}

func TestRequirementControlReplayRetainsEvidenceAfterCommitInterruption(t *testing.T) {
	d := startValidationDriver(t, nil)
	if err := os.WriteFile(filepath.Join(d.f.root, "requirements.md"), []byte(validationDocument+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	input := ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &RequirementChangeInput{Classification: workflow.RequirementClassificationPreserved, Impact: workflow.RequirementImpact{ChangedItems: []string{"requirement formatting"}, CarryReasons: []string{"The original behavior remains unchanged."}}}}
	for range d.run.RequirementWork {
		input.Requirement.Work = append(input.Requirement.Work, WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "The original duty remains valid."})
	}
	candidate, err := d.f.PrepareControl(input)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.f.verifyRequirementControl(&candidate, false, nil); err != nil {
		t.Fatal(err)
	}
	// Stop at the accepted event boundary before control evidence is retained.
	accepted, run, _, err := d.f.submit(candidate.Event, "conversation", true)
	if err != nil || run.PendingRequirementAsk != nil {
		t.Fatal("the original complete revision was not adopted", err)
	}
	if candidate.Run.IntakeConfirmationReceipt.Digest != d.run.IntakeConfirmationReceipt.Digest || run.IntakeConfirmationReceipt.Digest != candidate.Intake.IntakeCandidate.Digest || run.IntakeConfirmationReceipt.Digest == candidate.Run.IntakeConfirmationReceipt.Digest {
		t.Fatal("the accepted revision did not keep its original base and changed current intake")
	}
	if paths, err := OriginalPayloadPaths(d.f.controlPayloadDirectory(run)); err != nil || len(paths) != 0 {
		t.Fatal("the commit boundary already retained control evidence", paths, err)
	}
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := testDependencies().Open(d.f.root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	replayed, _, err := reopened.SubmitConversationControl(host.Call{}, candidate)
	if err != nil || !reflect.DeepEqual(accepted, replayed) {
		t.Fatal("the interrupted response did not recover its accepted receipt", replayed, err)
	}
	paths, err := OriginalPayloadPaths(d.f.controlPayloadDirectory(run))
	if err != nil || len(paths) != 1 {
		t.Fatal("the replay did not retain its original accepted evidence", paths, err)
	}
	retained, err := os.ReadFile(paths[0])
	var original ControlCandidate
	if err != nil || json.Unmarshal(retained, &original) != nil || original.Event.ID != candidate.Event.ID || !reflect.DeepEqual(original.Intake, candidate.Intake) || !reflect.DeepEqual(original.ReviewDelta, candidate.ReviewDelta) {
		t.Fatal("the replay did not retain its complete original material", err)
	}
	after, err := d.f.engine.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("evidence recovery changed the accepted workflow", err)
	}
}

// A replan is one submission: without a barrier its candidate opens one and
// the chat decision adopts it; with an open barrier it binds to that Ask.
func TestConversationReplanIsOneSubmission(t *testing.T) {
	for _, barrier := range []bool{false, true} {
		d := startValidationDriver(t, nil)
		run := d.run
		if barrier {
			request, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange})
			if err != nil {
				t.Fatal(err)
			}
			if _, run, err = d.f.SubmitConversationControl(host.Call{}, request); err != nil {
				t.Fatal(err)
			}
		}
		work := make([]WorkChoice, len(run.RequirementWork))
		for i := range work {
			work[i] = WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "the issued work remains valid"}
		}
		candidate, err := d.f.PrepareReplan(RequirementChangeInput{Work: work, Impact: workflow.RequirementImpact{CarryReasons: []string{"the confirmed requirement is unchanged"}}})
		if err != nil {
			t.Fatal(err)
		}
		if bound := candidate.Event.Request.Request != ""; bound != barrier {
			t.Fatalf("barrier=%t: replan bound to an existing Ask = %t", barrier, bound)
		}
		_, after, err := d.f.SubmitConversationControl(host.Call{}, candidate)
		if err != nil {
			t.Fatalf("barrier=%t: %v", barrier, err)
		}
		if after.PendingRequirementAsk != nil || len(after.PendingAsks) != 0 && after.PendingAsks[0].Control == workflow.ControlRequestRequirementChange {
			t.Fatalf("barrier=%t: replan needed another confirmation: %+v", barrier, after.PendingAsks)
		}
	}
}
