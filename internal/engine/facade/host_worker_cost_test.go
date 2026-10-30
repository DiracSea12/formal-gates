package facade

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/cost"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/settings"
)

func TestCrossConversationOwnerCostRemainsUnavailable(t *testing.T) {
	requireEndToEnd(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	transcript := filepath.Join(t.TempDir(), "owner.jsonl")
	const original = "11111111-1111-4111-8111-111111111111"
	const current = "22222222-2222-4222-8222-222222222222"
	start := `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":20,"output_tokens":10}}}}`
	end := `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":160,"cached_input_tokens":25,"output_tokens":14}}}}`
	if err := os.WriteFile(transcript, []byte(start+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f, root := workerMaterialHostFacade(t, "codex", OwnerBinding{Session: original, Transcript: transcript, Provider: "codex"})
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", run.Configuration.Name, nil, func(c *settings.Configuration) error {
		c.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: "codex", Model: "worker-model", ReasoningEffort: "high"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if run, err = f.Drive(); err != nil {
		t.Fatal(err)
	}
	var material WorkerMaterial
	for _, originalMaterial := range run.WorkerMaterials {
		material = originalMaterial
	}
	if material.Path == "" {
		t.Fatal("fixture did not issue a worker")
	}
	if err := os.WriteFile(transcript, []byte(start+"\n"+end+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_, measured, err := f.observeOwnerCost()
	if err != nil || measured == nil || measured.Source != cost.SourceTranscript || measured.TotalInputTokens != 60 || measured.OutputTokens != 4 {
		t.Fatal("original owner interval was not measurable", measured, err)
	}
	before, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, metadata := writeCodexController(t, f, current, "current-owner-turn")
	if _, err := f.PrepareHostWorker(material, "", current, metadata); err != nil {
		t.Fatal("current controller did not prepare an issued worker", err)
	}
	_, owner, err := f.observeOwnerCost()
	if err != nil || owner == nil || owner.Source != cost.SourceUnavailable || owner.TotalInputTokens != 0 || !strings.Contains(owner.Reason, "additional controlling conversation") {
		t.Fatal("additional controller was misreported as the old owner's measured cost", owner, err)
	}
	if _, err := f.finishOwnerCost(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.finishOwnerCost(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	after, err := reopened.engine.Load()
	if err != nil || after.State.OwnerSession != before.State.OwnerSession || after.State.OwnerTranscript != before.State.OwnerTranscript || after.State.OwnerBaseline == nil || *after.State.OwnerBaseline != *before.State.OwnerBaseline || after.State.Cost == nil || after.State.Cost.Owner == nil || *after.State.Cost.Owner != *owner {
		t.Fatal("cross-conversation cost changed its original binding or lost unavailable status", err)
	}
}

func TestCrossConversationWithoutOwnerBaselineRecordsUnavailable(t *testing.T) {
	requireEndToEnd(t)
	const original = "11111111-1111-4111-8111-111111111111"
	const current = "22222222-2222-4222-8222-222222222222"
	f, root, material := hostWorkerFacade(t, original)
	_, metadata := writeCodexController(t, f, current, "current-owner-turn")
	if _, err := f.PrepareHostWorker(material, "", current, metadata); err != nil {
		t.Fatal(err)
	}
	if _, err := f.finishOwnerCost(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := reopened.engine.Load()
	if err != nil || snapshot.State.OwnerSession != original || snapshot.State.OwnerTranscript != "" || snapshot.State.Cost == nil || snapshot.State.Cost.Owner == nil || snapshot.State.Cost.Owner.Source != cost.SourceUnavailable || !strings.Contains(snapshot.State.Cost.Owner.Reason, "additional controlling conversation") {
		t.Fatal("unbound controller cost did not remain explicitly unavailable", err)
	}
}

func TestCrossConversationUserInputMarksOwnerCostUnavailable(t *testing.T) {
	requireEndToEnd(t)
	const original = "11111111-1111-4111-8111-111111111111"
	const current = "22222222-2222-4222-8222-222222222222"
	const child = "33333333-3333-4333-8333-333333333333"
	f, _, material := hostWorkerFacade(t, original)
	home := t.TempDir()
	path := writeHostWorkerRollout(t, home, child, original, "original-turn", "worker-model", "high")
	recordedHostWorker(t, f, material, "", child, home)
	if _, err := f.ClaimHostWorker(material, "", child, home, ""); err != nil {
		t.Fatal(err)
	}
	if additional, err := f.unmeteredController(); err != nil || additional {
		t.Fatal("original controller was treated as another conversation", err)
	}
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "turn_aborted", "turn_id": "original-turn", "reason": "interrupted"})
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := f.PrepareControl(ControlInput{Ask: askPosition(t, run, protocol.ControlRecovery), Choice: "resume", UserInput: &protocol.ControlUserInput{Session: current, Choice: "resume"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := submitControlWithHost(t, f, candidate); err != nil {
		t.Fatal(err)
	}
	if additional, err := f.unmeteredController(); err != nil || !additional {
		t.Fatal("accepted user input from another conversation was not retained for cost", err)
	}
	if _, err := f.finishOwnerCost(); err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.engine.Load()
	if err != nil || snapshot.State.OwnerSession != original || snapshot.State.OwnerTranscript != "" || snapshot.State.Cost == nil || snapshot.State.Cost.Owner == nil || snapshot.State.Cost.Owner.Source != cost.SourceUnavailable {
		t.Fatal("unmeasured response was attributed to the original conversation", err)
	}
}

func TestCrossConversationObservationRecordsUnavailableOwnerCost(t *testing.T) {
	requireEndToEnd(t)
	const original = "11111111-1111-4111-8111-111111111111"
	const current = "22222222-2222-4222-8222-222222222222"
	const child = "33333333-3333-4333-8333-333333333333"
	f, root, material := hostWorkerFacade(t, original)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	nativeHome := run.Settings.Values.Native["codexConfigRoot"]
	writeHostWorkerRollout(t, nativeHome, child, original, "original-turn", "worker-model", "high")
	recordedHostWorker(t, f, material, "", child, nativeHome)
	if _, err := f.ClaimHostWorker(material, "", child, nativeHome, ""); err != nil {
		t.Fatal(err)
	}
	before, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.PrepareHostWorker(material, "", current, nil); err == nil || !strings.Contains(err.Error(), "current native controller cannot be verified") {
		t.Fatal("an unverified controller observed the original worker", err)
	}
	unchanged, err := f.engine.Load()
	if err != nil || unchanged.Revision != before.Revision {
		t.Fatal("unverified controller changed cost state", err)
	}
	_, metadata := writeCodexController(t, f, current, "current-owner-turn")
	if observed, err := f.PrepareHostWorker(material, "", current, metadata); err != nil || observed.Identity != child || observed.Operation != "" {
		t.Fatal("actual current controller could not observe the original worker", err)
	}
	reopened, err := Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	after, err := reopened.engine.Load()
	if err != nil || after.State.OwnerSession != original || after.State.OwnerTranscript != before.State.OwnerTranscript || after.State.PendingActions[material.ActionID] != before.State.PendingActions[material.ActionID] || !reflect.DeepEqual(after.State.SpawnReceipts[material.ActionID], before.State.SpawnReceipts[material.ActionID]) || after.State.Cost == nil || after.State.Cost.Owner == nil || after.State.Cost.Owner.Source != cost.SourceUnavailable || after.State.Cost.Owner.Reason != unmeteredControllerReason {
		t.Fatal("observing from a verified controller lost the original ownership or unknown cost", err)
	}
	if _, owner, err := reopened.observeOwnerCost(); err != nil || owner == nil || owner.Source != cost.SourceUnavailable || owner.Reason != unmeteredControllerReason {
		t.Fatal("reopened owner projection overstated the observed cost", owner, err)
	}
}

func TestSliceCheckpointRetainsUnavailableControllerCost(t *testing.T) {
	requireEndToEnd(t)
	child := promotedSlice(t, "selected", OwnerBinding{})
	state := driverState(t, child)
	entry := cost.OwnerCost{Source: cost.SourceUnavailable, Reason: "additional controlling conversation has no bound usage interval"}
	if err := child.f.engine.CheckpointSlice(state.PromotedSnapshot, state.PromotedDigest, &entry, "", protocol.Observation{}); err != nil {
		t.Fatal("checkpoint dropped the unavailable controller cost", err)
	}
	snapshot, err := child.f.engine.Load()
	if err != nil || snapshot.State.SliceReceipt == nil || snapshot.State.SliceReceipt.Receipt.Cost == nil || snapshot.State.SliceReceipt.Receipt.Cost.Owner == nil || *snapshot.State.SliceReceipt.Receipt.Cost.Owner != entry || snapshot.State.SliceReceipt.Receipt.OwnerTranscript != "" {
		t.Fatal("checkpoint changed the cost source or original owner binding", err)
	}
}

func TestOwnerCostRetainsUncommittedNativeAttempt(t *testing.T) {
	requireEndToEnd(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path := filepath.Join(t.TempDir(), "owner.jsonl")
	initial := `{"sessionId":"session","event":{"seq":1,"type":"assistant/message","data":{"usage":{"inputTokens":100,"cacheReadTokens":20,"outputTokens":10}}}}` + "\n"
	if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}
	f, root := workerMaterialHostFacade(t, "deepseek-harness", OwnerBinding{Session: "session", Transcript: path, Provider: "deepseek-harness"})
	attempt := `{"sessionId":"session","event":{"seq":2,"type":"assistant/attempt","data":{}}}` + "\n"
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(attempt); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	_, observed, err := f.observeOwnerCost()
	if err != nil || observed == nil || observed.Source != cost.SourceUnavailable || observed.Reason != "DSH interrupted model attempt has no committed usage" || observed.RecheckTranscript {
		t.Fatal("uncommitted native usage was classified as a transient transcript read", observed, err)
	}
	if _, err := f.finishOwnerCost(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := reopened.engine.Load()
	if err != nil || snapshot.State.OwnerSession != "session" || snapshot.State.OwnerTranscript != path || snapshot.State.Cost == nil || snapshot.State.Cost.Owner == nil || *snapshot.State.Cost.Owner != *observed {
		t.Fatal("reopening lost the original native source and unavailable cost", err)
	}
}
