package facade

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"formal-gates/internal/engine/protocol"
)

func TestConversationControlPreservesRejectionPrecedence(t *testing.T) {
	d := startValidationDriver(t, nil)
	request, err := d.f.PrepareControl(ControlInput{Request: protocol.ControlReset})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err := d.f.SubmitConversationControl(request)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, run, protocol.ControlReset), Choice: "proceed", Reason: "The user requests a reset."})
	if err != nil {
		t.Fatal(err)
	}
	foreign := decision
	foreign.Root, foreign.Event = t.TempDir(), protocol.Event{}
	native := decision
	nativeDecision := *decision.Event.Decide
	nativeDecision.UserInput = &protocol.ControlUserInput{Session: "caller", Choice: "proceed"}
	native.Event.Decide, native.Run.Revision = &nativeDecision, 0
	stale := decision
	stale.Run.Revision = 0
	for _, item := range []struct {
		name      string
		candidate ControlCandidate
		want      string
	}{
		{"foreign-project", foreign, "confirmation belongs to a different project or run"},
		{"native-input", native, "conversation control requires an original candidate without native input"},
		{"completed-node", stale, "USER_WINDOW_REQUIRED: 回到已完成节点须使用原用户确认窗口"},
	} {
		t.Run(item.name, func(t *testing.T) {
			before, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = d.f.SubmitConversationControl(item.candidate)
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
	candidate, err := d.f.PrepareControl(ControlInput{Request: protocol.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	const callers = 6
	receipts := make([]protocol.Acceptance, callers)
	errors := make([]error, callers)
	var pending sync.WaitGroup
	for i := range receipts {
		pending.Add(1)
		go func(i int) {
			defer pending.Done()
			receipts[i], _, errors[i] = d.f.SubmitConversationControl(candidate)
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
}

func TestConversationRequirementReplayRestoresOriginalMaterial(t *testing.T) {
	d := startValidationDriver(t, nil)
	request, err := d.f.PrepareControl(ControlInput{Request: protocol.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err := d.f.SubmitConversationControl(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.f.root, "requirements.md"), []byte(validationDocument+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	work := make([]WorkChoice, len(run.RequirementWork))
	for i := range work {
		work[i] = WorkChoice{Disposition: protocol.RequirementWorkCarry, Reason: "Formatting preserves the original duty."}
	}
	candidate, err := d.f.PrepareControl(ControlInput{Request: protocol.ControlRequestRequirementChange, Ask: askPosition(t, run, protocol.ControlRequestRequirementChange), Requirement: &RequirementChangeInput{Classification: protocol.RequirementClassificationPreserved, Work: work, Impact: protocol.RequirementImpact{ChangedItems: []string{"requirement formatting"}, CarryReasons: []string{"the original contract remains unchanged"}}}})
	if err != nil {
		t.Fatal(err)
	}
	accepted, run, err := d.f.SubmitConversationControl(candidate)
	if err != nil {
		t.Fatal(err)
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
	for i := 0; i < 2; i++ {
		if err := os.Remove(paths[0]); err != nil {
			t.Fatal(err)
		}
		replayed, _, err := d.f.SubmitConversationControl(candidate)
		if err != nil || !reflect.DeepEqual(accepted, replayed) {
			t.Fatal("material recovery lost the original accepted receipt", err)
		}
		restored, err := os.ReadFile(paths[0])
		if err != nil || !bytes.Equal(original, restored) {
			t.Fatal("material recovery changed the exact original candidate bytes", err)
		}
		after, err := d.f.engine.Load()
		if err != nil || !reflect.DeepEqual(before, after) {
			t.Fatal("material recovery changed the original workflow facts", err)
		}
	}
}
