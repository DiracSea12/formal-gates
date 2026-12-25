package app

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

// Pending Ask content and token belong to one snapshot across an intervening
// receipt; the answer to the displayed question extends its allowance once.
func TestPendingAskProjectionKeepsOneSnapshot(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	identities := snapshotRepoCommits(t, root, "implementation", "validated output")
	runner := &transientOrganizationRunner{inner: vcs.ExecRunner{}, root: root, base: identities[0]}
	d := completePromotionPipeline(t, runner, root, identities[0])
	runner.source = d.run.Validation.Candidate.Identity
	var correlation string
	var displayed ControlCandidate
	failure := func() {
		t.Helper()
		if _, err := d.f.PrepareCandidate("deliver within approved allowance"); err == nil {
			t.Fatal("declared transport failure was not reached")
		}
		snapshot, err := d.f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		intent, exists := snapshot.State.PromotionIntent()
		if !exists {
			t.Fatal("failed execution has no signed responsibility")
		}
		var failed workflow.HostActionReceipt
		var issuedRevision uint64
		for _, history := range snapshot.State.HostActionFailures {
			for _, receipt := range history {
				original := snapshot.State.PendingHostActions[receipt.ActionID]
				if receipt.Correlation == intent.Correlation && original.Revision > issuedRevision {
					failed, issuedRevision = receipt, original.Revision
				}
			}
		}
		if failed.ActionID == "" {
			t.Fatal("failed native call has no recorded receipt")
		}
		if correlation == "" {
			correlation = intent.Correlation
		} else if intent.Correlation != correlation {
			t.Fatal("same native responsibility changed its allowance identity")
		}
		event, err := workflow.NewAdapterHostActionReceiptEvent(d.eventID(), failed.ActionID, failed.AdapterOperation, failed.Provider, failed.Correlation, failed.PayloadDigest, failed.Status, failed.FailureClass, failed.Reason, failed.AdapterEvidence.Values)
		if err != nil {
			t.Fatal(err)
		}
		var projectionBefore workflow.Snapshot
		var faceBefore PendingAskFace
		if runner.calls == 2 {
			projectionBefore, err = d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			for _, face := range d.f.pendingAskFaces(projectionBefore, nil) {
				if face.Validation != nil && face.Validation.Kind == "RETRY" {
					faceBefore = face
					break
				}
			}
			if faceBefore.Token == "" {
				t.Fatal("current exhausted retry snapshot has no token")
			}
			run, err := d.f.Show()
			if err != nil {
				t.Fatal(err)
			}
			displayed, err = d.f.PrepareControl(ControlInput{Ask: askPosition(t, run, workflow.ControlValidation), Choice: "approve", Reason: "authorize one additional native execution"})
			if err != nil {
				t.Fatal(err)
			}
		}
		// Receipts are admitted without re-entering the promotion they describe.
		accepted := d.admit(event)
		beforeReceiptReplay, err := d.f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		replayedReceipt := d.admit(event)
		afterReceiptReplay, err := d.f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(accepted, replayedReceipt) || beforeReceiptReplay.Revision != afterReceiptReplay.Revision || !reflect.DeepEqual(beforeReceiptReplay.State, afterReceiptReplay.State) {
			t.Fatal("same EventID receipt replay changed its acceptance or persisted state")
		}
		if runner.calls == 2 {
			var projected PendingAskFace
			for _, face := range d.f.pendingAskFaces(projectionBefore, nil) {
				if face.RequestID == faceBefore.RequestID {
					projected = face
					break
				}
			}
			current, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			proof, err := json.Marshal(map[string]any{"snapshotRevision": projectionBefore.Revision, "currentRevision": current.Revision, "snapshotAsk": faceBefore, "sameSnapshotProjectedAsk": projected, "interveningInput": event, "interveningAcceptance": accepted, "nativeCalls": runner.calls})
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("pending Ask snapshot proof: %s", proof)
			if projected.Token != faceBefore.Token || !reflect.DeepEqual(projected.Validation, faceBefore.Validation) {
				t.Fatal("read-only projection combined the original snapshot Ask with a token from a different commit")
			}
			stored := current.State.PendingAsks[faceBefore.RequestID]
			if accepted.Status != "DUPLICATE" || current.Revision != projectionBefore.Revision+1 || stored.Resolved || stored.Validation.StateRevision != current.Revision || stored.Validation.Digest != faceBefore.Validation.Digest {
				t.Fatal("new EventID same-value receipt lost current authorization or stable obligation identity")
			}
		}
	}
	failure()
	failure()
	if runner.calls != 2 {
		t.Fatalf("automatic allowance premise: calls=%d", runner.calls)
	}
	ask := d.validationAsk("RETRY")
	if ask.Validation == nil || ask.Token == "" || ask.Validation.Target == "" {
		t.Fatalf("no exact exhausted native responsibility Ask: %+v", ask)
	}
	// The question the user read survives the later receipt. The answer is
	// admitted on its own; the extra native execution it authorizes runs at
	// the next delivery.
	decide := func() workflow.Acceptance {
		t.Helper()
		accepted, _, _, err := d.f.admitControl(displayed, controlConversation, nil)
		if err != nil {
			t.Fatal(err)
		}
		return accepted
	}
	accepted := decide()
	beforeReplay, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	replayed := decide()
	afterReplay, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(accepted, replayed) || beforeReplay.Revision != afterReplay.Revision || !reflect.DeepEqual(beforeReplay.State, afterReplay.State) || runner.calls != 2 {
		t.Fatal("replayed accepted authorization changed receipt, State or native execution count")
	}
	failure()
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	var records []workflow.HostActionReceipt
	for _, values := range snapshot.State.HostActionFailures {
		for _, value := range values {
			if value.Correlation == correlation {
				records = append(records, value)
			}
		}
	}
	if runner.calls != 3 || len(records) != 3 {
		t.Fatalf("one extra native allowance premise: calls=%d records=%+v", runner.calls, records)
	}
	if !reflect.DeepEqual(afterReplay.State.PendingAsks[ask.RequestID], snapshot.State.PendingAsks[ask.RequestID]) || !reflect.DeepEqual(afterReplay.State.Decisions[ask.RequestID], snapshot.State.Decisions[ask.RequestID]) || !reflect.DeepEqual(afterReplay.State.Events[string(displayed.Event.ID)], snapshot.State.Events[string(displayed.Event.ID)]) {
		t.Fatal("later failure rewrote the resolved Ask or accepted authorization evidence")
	}
	before, err := d.f.observePromotion()
	if err != nil {
		t.Fatal(err)
	}
	_, rejected := d.f.PrepareCandidate("deliver within approved allowance")
	after, err := d.f.observePromotion()
	if err != nil {
		t.Fatal(err)
	}
	rejection := ""
	if rejected != nil {
		rejection = rejected.Error()
	}
	// JSON is the raw evidence boundary; judgments remain the business assertions.
	proof, err := json.Marshal(map[string]any{
		"correlation": correlation, "ask": ask, "decisionInput": displayed.Event,
		"accepted": accepted, "replayed": replayed,
		"beforeReplayRevision": beforeReplay.Revision, "afterReplayRevision": afterReplay.Revision,
		"storedGrant": afterReplay.State.Decisions[ask.RequestID], "failureReceipts": records,
		"fourthCallError": rejection, "nativeCalls": runner.calls,
		"nativeBefore": before, "nativeAfter": after,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("native retry boundary evidence: %s", proof)
	if rejected == nil || runner.calls != 3 || !reflect.DeepEqual(before, after) {
		t.Fatal("one exact retry approval allowed further native execution after its additional slot was consumed")
	}
}

// The fixture fails only the signed delivery's organization command with a typed transient
// error; all other native operations execute through the real Git runner.
type transientOrganizationRunner struct {
	inner  vcs.Runner
	root   string
	base   string
	source string
	calls  int
}

func (r *transientOrganizationRunner) Run(dir, command string, args ...string) (string, error) {
	organization := len(args) == 6 && args[0] == "commit-tree" && args[1] == r.source+"^{tree}" && args[2] == "-p" && args[3] == r.base && args[4] == "-m" && strings.Contains(args[5], deliveryMark)
	if command == "git" && vcs.SamePath(dir, r.root) && organization {
		r.calls++
		return "", fmt.Errorf("transient organization fixture: %w", syscall.EAGAIN)
	}
	return r.inner.Run(dir, command, args...)
}

func (r *transientOrganizationRunner) RunRaw(dir, command string, input []byte, args ...string) ([]byte, error) {
	return r.inner.RunRaw(dir, command, input, args...)
}

func TestControlAskProjectionsKeepTheirSnapshot(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "quality")
	pkg := workflow.RequirementDecisionPackage{CandidateRevision: "sha256:clarified-requirement", DeltaDigest: "sha256:formatting", ImpactDigest: "sha256:unchanged-behavior", Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved}
	for _, work := range d.run.RequirementWork {
		pkg.WorkDecisions = append(pkg.WorkDecisions, workflow.RequirementWorkDecision{Work: work, Disposition: workflow.RequirementWorkCarry, Reason: "unchanged behavior retains this dispatch"})
	}
	request, err := workflow.NewRequirementRequestEvent(d.eventID(), pkg, workflow.AskOption{ID: "abort", Label: "Keep requirement"})
	if err != nil {
		t.Fatal(err)
	}
	d.submit(request)
	abort := testkit.RequestEvent(d.eventID(), workflow.ControlAbort, workflow.AskOption{ID: "cancel", Label: "Continue"})
	d.submit(abort)
	old, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	oldFaces := d.f.pendingAskFaces(old, nil)
	oldRequirement := pendingRequirementAskFace(d.f.pendingAskFaces(old, nil))
	if len(oldFaces) != 2 || oldRequirement == nil || oldRequirement.Token == "" {
		t.Fatalf("missing control Ask premise: %+v %+v", oldFaces, oldRequirement)
	}
	withdrawal, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, workflow.ControlRequestRequirementChange), Choice: "abort"})
	if err != nil {
		t.Fatal(err)
	}
	advance := testkit.RequestEvent(d.eventID(), workflow.ControlAbort, workflow.AskOption{ID: "cancel", Label: "Continue"})
	d.submit(advance)
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if before.Revision <= old.Revision {
		t.Fatal("intervening commit did not advance revision")
	}
	if !reflect.DeepEqual(oldFaces, d.f.pendingAskFaces(old, nil)) || !reflect.DeepEqual(oldRequirement, pendingRequirementAskFace(d.f.pendingAskFaces(old, nil))) {
		t.Fatal("control projection combined content and token from different snapshots")
	}
	after, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if before.Revision != after.Revision || !reflect.DeepEqual(before.State, after.State) {
		t.Fatal("read-only projection changed state")
	}
	controlFound := false
	for _, face := range d.run.PendingAsks {
		if face.RequestID == string(abort.ID) {
			current, err := workflow.NewDecideEvent(d.eventID(), workflow.RequestID(face.RequestID), face.Token, "cancel")
			if err != nil {
				t.Fatal(err)
			}
			accepted := d.submit(current)
			if accepted.Status != "ACCEPTED" || accepted.RequestID != string(abort.ID) {
				t.Fatal("current control choice did not accept the original request identity")
			}
			controlFound = true
			break
		}
	}
	if !controlFound {
		t.Fatal("original control request has no current choice")
	}
	d.reopen()
	current := d.run.PendingRequirementAsk
	if current == nil || current.Token == oldRequirement.Token || !reflect.DeepEqual(current.Package, oldRequirement.Package) {
		t.Fatal("reopen lost requirement content or retained its old token")
	}
	accepted, run, err := d.f.SubmitConversationControl(host.Call{}, withdrawal)
	if err != nil || run.PendingRequirementAsk != nil {
		t.Fatal("other requests sent the displayed withdrawal back", err)
	}
	resolved, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	d.reopen()
	replay, _, err := d.f.SubmitConversationControl(host.Call{}, withdrawal)
	if err != nil {
		t.Fatal(err)
	}
	final, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(accepted, replay) || resolved.Revision != final.Revision || !reflect.DeepEqual(resolved.State, final.State) {
		t.Fatal("accepted requirement replay changed its persisted decision")
	}
}
