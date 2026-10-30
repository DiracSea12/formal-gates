package facade

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

type handoffDeveloper struct {
	driver     *validationDriver
	action     string
	material   WorkerMaterial
	identity   string
	directory  string
	parent     string
	turn       string
	childPath  string
	nativeHome string
	metadata   json.RawMessage
}

func startedHandoffDeveloper(t *testing.T) handoffDeveloper {
	t.Helper()
	root := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	testkit.ConfigureNativePaths(t, root, "codex")
	base := snapshotRepoCommits(t, root)[0]
	d := plannedValidationDriverAtVCS(t, root, "codex", nil, base, nil, commandPlan(), "blackbox")
	action, _ := d.action("engine.development.batch.v6")
	material := d.run.WorkerMaterials[action]
	const originalParent = "11111111-1111-4111-8111-111111111111"
	const identity = "44444444-4444-4444-8444-444444444444"
	const originalTurn = "old-child-turn"
	parentPath, oldMetadata := writeCodexController(t, d.f, originalParent, "old-parent-turn")
	if _, err := d.f.PrepareHostWorker(material, "", originalParent, oldMetadata); err != nil {
		t.Fatal("original controller could not prepare its worker", err)
	}
	oldRun, err := d.f.Show()
	if err != nil {
		t.Fatal(err)
	}
	nativeHome := oldRun.Settings.Values.Native["codexConfigRoot"]
	childPath := writeHostWorkerRollout(t, nativeHome, identity, originalParent, originalTurn, "worker-model", "high")
	childBytes, err := os.ReadFile(childPath)
	if err != nil {
		t.Fatal(err)
	}
	childBytes = bytes.ReplaceAll(childBytes, []byte("/root/original-worker"), []byte("/root/"+HostWorkerTaskName(material)))
	if err := os.WriteFile(childPath, childBytes, 0600); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerTask(t, childPath, originalTurn, "/root/"+HostWorkerTaskName(material), HostWorkerDispatchPrompt(material, ""))
	appendHostWorkerRecord(t, parentPath, "event_msg", map[string]any{"type": "item_completed", "thread_id": originalParent, "turn_id": "old-parent-turn", "item": map[string]any{"type": "SubAgentActivity", "agent_thread_id": identity, "agent_path": "/root/" + HostWorkerTaskName(material)}})
	originalDirectory, err := d.f.ClaimHostWorker(material, "", identity, nativeHome, originalTurn)
	if err != nil {
		t.Fatal("original observed child could not claim its work", err)
	}
	d.reopen()
	return handoffDeveloper{driver: d, action: action, material: material, identity: identity, directory: originalDirectory, parent: originalParent, turn: originalTurn, childPath: childPath, nativeHome: nativeHome, metadata: oldMetadata}
}

func signedDeveloperResume(t *testing.T, fixture handoffDeveloper) string {
	t.Helper()
	d, action := fixture.driver, fixture.action
	appendHostWorkerRecord(t, fixture.childPath, "event_msg", map[string]any{"type": "turn_aborted", "turn_id": fixture.turn, "reason": "interrupted"})
	var err error
	if d.run, err = d.f.Drive(); err != nil {
		t.Fatal("original interrupted child was not observed", err)
	}
	candidate, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, protocol.ControlRecovery), Choice: "resume", Reason: "Continue the original child"})
	if err != nil {
		t.Fatal(err)
	}
	if _, d.run, err = submitControlWithHost(t, d.f, candidate); err != nil {
		t.Fatal(err)
	}
	for id, intent := range d.run.AdapterIntents {
		if intent.Resume != nil && intent.Resume.WorkerActionID == action {
			return id
		}
	}
	t.Fatal("original choice did not issue its signed resume")
	return ""
}

func TestHandoffPreservesOriginalMessagesAndPayload(t *testing.T) {
	requireEndToEnd(t)
	fixture := startedHandoffDeveloper(t)
	d, action, material := fixture.driver, fixture.action, fixture.material
	identity, originalDirectory := fixture.identity, fixture.directory
	worker := workerNumberForAction(d.run, action)
	body := []byte("Original payload\r\n末行  ")
	_, position, err := SaveOriginalPayload(d.f.WorkerTextDirectory(action, material.AttemptID), body)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := d.f.QueueWorkerPayloadReference(worker, position)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := d.f.QueueWorkerMessage(worker, "Original pending text")
	if err != nil {
		t.Fatal(err)
	}
	inFlight, err := d.f.QueueWorkerMessage(worker, "Delivery still in flight")
	if err != nil {
		t.Fatal(err)
	}
	claimedEntries, err := NativeTaskMessages(originalDirectory, identity, 3)
	if err != nil || len(claimedEntries) != 1 || claimedEntries[0].ID != inFlight.ID {
		t.Fatal("original in-flight message was not claimed", err)
	}
	claimed := &claimedEntries[0]
	accepted, err := d.f.QueueWorkerMessage(worker, "Previously delivered text")
	if err != nil {
		t.Fatal(err)
	}
	acceptedEntries, err := NativeTaskMessages(originalDirectory, identity, 4)
	if err != nil || len(acceptedEntries) != 1 || acceptedEntries[0].ID != accepted.ID {
		t.Fatal("previously delivered message was not claimed", err)
	}
	acceptedClaim := &acceptedEntries[0]
	acceptedClaim.Status = "ACCEPTED"
	if err := RecordNativeMessage(originalDirectory, *acceptedClaim); err != nil {
		t.Fatal(err)
	}
	acceptedPayload, err := d.f.QueueWorkerPayloadReference(worker, position)
	if err != nil {
		t.Fatal(err)
	}
	acceptedPayloadEntries, err := NativeTaskMessages(originalDirectory, identity, 5)
	if err != nil || len(acceptedPayloadEntries) != 1 || acceptedPayloadEntries[0].ID != acceptedPayload.ID {
		t.Fatal("previously delivered payload reference was not claimed", err)
	}
	acceptedPayloadClaim := acceptedPayloadEntries[0]
	acceptedPayloadClaim.Status = "ACCEPTED"
	if err := RecordNativeMessage(originalDirectory, acceptedPayloadClaim); err != nil {
		t.Fatal(err)
	}
	older, err := d.f.QueueWorkerMessage(worker, "Earlier source reference")
	if err != nil {
		t.Fatal(err)
	}
	correction, err := d.f.QueueWorkerMessage(worker, "Read every pending message first. Only use the newest source; retain earlier sources as records and do not apply them.")
	if err != nil {
		t.Fatal(err)
	}
	newest, err := d.f.QueueWorkerMessage(worker, "Newest source reference")
	if err != nil {
		t.Fatal(err)
	}
	failedDelivery, err := d.f.QueueWorkerMessage(worker, "Delivery later reported as failed")
	if err != nil {
		t.Fatal(err)
	}
	failedEntries, err := NativeTaskMessages(originalDirectory, identity, 9)
	if err != nil || len(failedEntries) != 1 || failedEntries[0].ID != failedDelivery.ID {
		t.Fatal("failure fixture did not begin original delivery", err)
	}
	failedReceipt := failedEntries[0]
	resume := signedDeveloperResume(t, fixture)
	if _, err := d.f.PrepareHostWorker(material, resume, "22222222-2222-4222-8222-222222222222", nil); err == nil || !strings.Contains(err.Error(), "original native child cannot be continued") {
		t.Fatal("foreign conversation silently continued the original child", err)
	}
	if d.run, err = d.f.RequestWorkerHandoff(worker, "Transfer unfinished work"); err != nil {
		t.Fatal(err)
	}
	beforeDecision, err := d.f.engine.Load()
	if err != nil || beforeDecision.State.TaskMessages[payload.ID] != payload || beforeDecision.State.TaskMessages[plain.ID] != plain {
		t.Fatal("unconfirmed handoff changed pending messages", err)
	}
	intent := beforeDecision.State.PendingHostActions[resume]
	if intent.Resume == nil || intent.Resume.Identity != identity || beforeDecision.State.Decisions[intent.Correlation].Choice != "resume" {
		t.Fatal("unconfirmed handoff changed the original resume")
	}
	if _, obsolete := beforeDecision.State.ObsoleteActions[action]; obsolete {
		t.Fatal("resume was changed into an unconfirmed handoff")
	}
	d.reopen()
	if d.run, err = d.f.RequestWorkerHandoff(worker, "Transfer unfinished work"); err != nil {
		t.Fatal("repeated handoff request lost its pending choice", err)
	}
	candidate, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, protocol.ControlRecovery), Choice: "fresh", Reason: "Transfer unfinished work"})
	if err != nil {
		t.Fatal(err)
	}
	if _, d.run, err = submitControlWithHost(t, d.f, candidate); err != nil {
		t.Fatal(err)
	}
	d.reopen()
	d.drive()
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	effect := snapshot.State.ReconciledEffects[resume]
	if effect.Status != "WITHDRAWN" || effect.Intent == nil || effect.Intent.Resume == nil || effect.Intent.Resume.Identity != identity || effect.ObservationDigest == "" || snapshot.State.Decisions[effect.Intent.Correlation].Choice != "resume" {
		t.Fatal("confirmed handoff did not settle the unclaimed original resume from its observed facts")
	}
	old := snapshot.State.ObsoleteActions[action]
	replacement := old.ReplacedBy
	newAttempt := snapshot.State.PendingActions[replacement].AttemptID
	if replacement == "" || newAttempt == "" {
		t.Fatal("confirmed handoff did not issue a replacement")
	}
	for _, original := range []protocol.TaskMessage{payload, plain, older, correction, newest} {
		moved := snapshot.State.TaskMessages[original.ID]
		if moved.ActionID != replacement || moved.AttemptID != newAttempt || moved.Identity != "" || moved.OriginalActionID != action || moved.OriginalAttemptID != material.AttemptID || moved.Status != "PENDING" || moved.Text != original.Text || moved.Revision != original.Revision {
			t.Fatal("handoff did not preserve the original pending message", moved.ID)
		}
		originAction, originAttempt, err := snapshot.State.TaskMessageOrigin(moved)
		if err != nil || originAction != action || originAttempt != material.AttemptID {
			t.Fatal("handoff did not retain the original payload source", err)
		}
		if source := snapshot.State.SpawnReceipts[originAction]; source.Correlation != identity || source.Status != protocol.SpawnStatusSpawned {
			t.Fatal("handoff lost the original observed recipient")
		}
	}
	unknown := snapshot.State.TaskMessages[inFlight.ID]
	if unknown.Status != "UNKNOWN" || unknown.Identity != identity || unknown.ActionID != action || unknown.Text != claimed.Text || !strings.Contains(unknown.Reason, "outcome unknown") || snapshot.State.TaskMessages[accepted.ID] != *acceptedClaim {
		t.Fatal("handoff lost the original unknown delivery outcome")
	}
	if snapshot.State.TaskMessages[failedDelivery.ID].Status != "UNKNOWN" {
		t.Fatal("stopped original delivery was not recorded as unknown")
	}
	oldReceipt := payload
	oldReceipt.Status = "ACCEPTED"
	if err := d.f.engine.RecordTaskMessage(oldReceipt, protocol.Observation{}); err == nil {
		t.Fatal("old worker acknowledged a message transferred before delivery")
	}
	const parent = "22222222-2222-4222-8222-222222222222"
	const newIdentity = "33333333-3333-4333-8333-333333333333"
	parentPath, metadata := writeCodexController(t, d.f, parent, "new-parent-turn")
	newMaterial := d.run.WorkerMaterials[replacement]
	failedReceipt.Status = "FAILED"
	failedReceipt.Reason = "original native delivery reported failure"
	if err := RecordNativeMessage(originalDirectory, failedReceipt); err != nil {
		t.Fatal("late original failure was lost", err)
	}
	if err := RecordNativeMessage(originalDirectory, failedReceipt); err != nil {
		t.Fatal("late original failure was not idempotent", err)
	}
	paths, err := OriginalPayloadPaths(d.f.WorkerTextDirectory(action, material.AttemptID))
	if err != nil || len(paths) < position {
		t.Fatal("original saved payload was lost", err)
	}
	actual, err := os.ReadFile(paths[position-1])
	if err != nil || !bytes.Equal(actual, body) {
		t.Fatal("handoff changed original saved payload bytes", err)
	}
	d.reopen()
	reserved, err := d.f.PrepareHostWorker(newMaterial, "", parent, metadata)
	if err != nil || reserved.Operation != "start" {
		t.Fatalf("replacement was not reserved for the actual new controller: %v", err)
	}
	run, err := d.f.Show()
	if err != nil {
		t.Fatal(err)
	}
	nativeHome := run.Settings.Values.Native["codexConfigRoot"]
	childPath := writeHostWorkerRollout(t, nativeHome, newIdentity, parent, "new-child-turn", "worker-model", "high")
	childBytes, err := os.ReadFile(childPath)
	if err != nil {
		t.Fatal(err)
	}
	childBytes = bytes.ReplaceAll(childBytes, []byte("/root/original-worker"), []byte("/root/"+HostWorkerTaskName(newMaterial)))
	if err := os.WriteFile(childPath, childBytes, 0600); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerTask(t, childPath, "new-child-turn", "/root/"+HostWorkerTaskName(newMaterial), HostWorkerDispatchPrompt(newMaterial, ""))
	appendHostWorkerRecord(t, parentPath, "event_msg", map[string]any{"type": "item_completed", "thread_id": parent, "turn_id": "new-parent-turn", "item": map[string]any{"type": "SubAgentActivity", "agent_thread_id": newIdentity, "agent_path": "/root/" + HostWorkerTaskName(newMaterial)}})
	directory, err := d.f.ClaimHostWorker(newMaterial, "", newIdentity, nativeHome, "new-child-turn")
	if err != nil {
		t.Fatal("actual replacement could not claim its issued work", err)
	}
	middleRead, err := harness.InvokeHostWorkerTool(directory, "workspace", newIdentity, json.RawMessage(`{"action":"message","entry":6}`), messageServices())
	if err != nil {
		t.Fatal("first replacement could not read a transferred message", err)
	}
	middlePage := middleRead.(map[string]any)
	if strings.Join(middlePage["lines"].([]string), "") != older.Text {
		t.Fatal("first replacement read different transferred text")
	}
	middleAck, err := json.Marshal(map[string]any{"action": "message", "read": middlePage["read"]})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := harness.InvokeHostWorkerTool(directory, "workspace", newIdentity, middleAck, messageServices()); err != nil {
		t.Fatal("first replacement could not acknowledge its actual delivery", err)
	}
	middleState, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	middleAccepted := middleState.State.TaskMessages[older.ID]
	if middleAccepted.Status != "ACCEPTED" || middleAccepted.Identity != newIdentity || middleAccepted.OriginalActionID != action {
		t.Fatal("first replacement lost the original source or real recipient")
	}
	if d.run, err = d.f.Show(); err != nil {
		t.Fatal(err)
	}
	secondWorker := workerNumberForAction(d.run, replacement)
	if d.run, err = d.f.RequestWorkerHandoff(secondWorker, "Transfer the same unfinished work again"); err != nil {
		t.Fatal(err)
	}
	secondCandidate, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, protocol.ControlRecovery), Choice: "fresh", Reason: "Transfer the same unfinished work again"})
	if err != nil {
		t.Fatal(err)
	}
	if _, d.run, err = submitControlWithHost(t, d.f, secondCandidate); err != nil {
		t.Fatal(err)
	}
	var termination protocol.HostActionIntent
	for _, intent := range d.run.AdapterIntents {
		if intent.Terminate != nil && intent.Terminate.WorkerActionID == replacement {
			termination = intent
		}
	}
	if termination.ActionID == "" {
		t.Fatal("second handoff did not retain its running original child")
	}
	if handled, stopped, err := d.f.HostWorkerTermination(termination); err != nil || !handled || stopped {
		t.Fatal("second handoff treated a running child as stopped", handled, stopped, err)
	}
	appendHostWorkerRecord(t, childPath, "event_msg", map[string]any{"type": "turn_aborted", "turn_id": "new-child-turn", "reason": "interrupted"})
	if handled, stopped, err := d.f.HostWorkerTermination(termination); err != nil || !handled || !stopped {
		t.Fatal("second handoff could not observe the original stop", handled, stopped, err)
	}
	d.reopen()
	d.drive()
	snapshot, err = d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	finalAction := snapshot.State.ObsoleteActions[replacement].ReplacedBy
	if finalAction == "" {
		t.Fatal("second confirmed handoff did not issue a replacement")
	}
	finalAttempt := snapshot.State.PendingActions[finalAction].AttemptID
	if err := snapshot.State.HandoffMessageContext(*acceptedClaim, finalAction, finalAttempt); err != nil {
		t.Fatal("confirmed handoffs lost prior delivered context", err)
	}
	for _, original := range []protocol.TaskMessage{payload, plain, correction, newest} {
		moved := snapshot.State.TaskMessages[original.ID]
		originAction, originAttempt, err := snapshot.State.TaskMessageOrigin(moved)
		if err != nil || moved.ActionID != finalAction || moved.Status != "PENDING" || moved.Identity != "" || moved.Text != original.Text || originAction != action || originAttempt != material.AttemptID || snapshot.State.SpawnReceipts[originAction].Correlation != identity {
			t.Fatal("repeated handoff lost the original message or recipient", err)
		}
		withoutReceipt := *snapshot.State
		withoutReceipt.SpawnReceipts = map[string]protocol.SpawnReceipt{}
		if _, _, err := withoutReceipt.TaskMessageOrigin(moved); err == nil {
			t.Fatal("handoff accepted an unavailable original recipient")
		}
		if err := withoutReceipt.HandoffMessageContext(*acceptedClaim, finalAction, finalAttempt); err == nil {
			t.Fatal("historical context accepted an unavailable original recipient")
		}
		withoutDecision := *snapshot.State
		withoutDecision.Decisions = make(map[string]protocol.RecordedDecision, len(snapshot.State.Decisions))
		for id, recorded := range snapshot.State.Decisions {
			withoutDecision.Decisions[id] = recorded
		}
		for _, record := range snapshot.State.RecoveryRecords {
			if record.Handoff && record.ActionID == replacement {
				delete(withoutDecision.Decisions, record.RequestID)
			}
		}
		if _, _, err := withoutDecision.TaskMessageOrigin(moved); err == nil {
			t.Fatal("handoff accepted a chain without its second decision")
		}
		if err := withoutDecision.HandoffMessageContext(*acceptedClaim, finalAction, finalAttempt); err == nil {
			t.Fatal("historical context accepted a chain without its second decision")
		}
		if err := withoutDecision.HandoffMessageContext(middleAccepted, finalAction, finalAttempt); err == nil {
			t.Fatal("transferred historical context accepted an incomplete chain")
		}
	}
	finalMaterial := d.run.WorkerMaterials[finalAction]
	if projected, err := d.f.PrepareHostWorker(finalMaterial, "", parent, metadata); err != nil || projected.Operation != "start" {
		t.Fatal("second replacement was not bound to the current controller", err)
	}
	const finalIdentity = "55555555-5555-4555-8555-555555555555"
	finalPath := writeHostWorkerRollout(t, nativeHome, finalIdentity, parent, "final-child-turn", "worker-model", "high")
	finalBytes, err := os.ReadFile(finalPath)
	if err != nil {
		t.Fatal(err)
	}
	finalBytes = bytes.ReplaceAll(finalBytes, []byte("/root/original-worker"), []byte("/root/"+HostWorkerTaskName(finalMaterial)))
	if err := os.WriteFile(finalPath, finalBytes, 0600); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerTask(t, finalPath, "final-child-turn", "/root/"+HostWorkerTaskName(finalMaterial), HostWorkerDispatchPrompt(finalMaterial, ""))
	appendHostWorkerRecord(t, parentPath, "event_msg", map[string]any{"type": "item_completed", "thread_id": parent, "turn_id": "new-parent-turn", "item": map[string]any{"type": "SubAgentActivity", "agent_thread_id": finalIdentity, "agent_path": "/root/" + HostWorkerTaskName(finalMaterial)}})
	directory, err = d.f.ClaimHostWorker(finalMaterial, "", finalIdentity, nativeHome, "final-child-turn")
	if err != nil {
		t.Fatal("second replacement could not claim its issued work", err)
	}
	index, err := harness.HostWorkerMessageIndex(directory, finalIdentity, messageServices())
	if err != nil {
		t.Fatal("replacement could not see the original message index at claim", err)
	}
	entries := index.(map[string]any)["messages"].([]map[string]any)
	if len(entries) != 9 || entries[2]["status"] != "UNKNOWN" || entries[2]["historical"] != true || entries[3]["summary"] != accepted.Text || entries[3]["historical"] != true || entries[4]["historical"] != true || entries[5]["summary"] != older.Text || entries[5]["historical"] != true || entries[6]["summary"] != correction.Text || entries[7]["summary"] != newest.Text || entries[8]["status"] != "FAILED" || entries[8]["historical"] != true {
		t.Fatal("claim index did not expose the later correction alongside both source references", entries)
	}
	snapshot, err = d.f.engine.Load()
	if err != nil || snapshot.State.TaskMessages[older.ID] != middleAccepted || snapshot.State.TaskMessages[correction.ID].Status != "PENDING" || snapshot.State.TaskMessages[newest.ID].Status != "PENDING" {
		t.Fatal("claim index falsely acknowledged original messages", err)
	}
	call := func(identity string, input any) (any, error) {
		encoded, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		return harness.InvokeHostWorkerTool(directory, "workspace", identity, encoded, messageServices())
	}
	if _, err := call(identity, map[string]any{"action": "message", "entry": 1}); err == nil {
		t.Fatal("old worker acquired the replacement's pending message")
	}
	if _, err := call(newIdentity, map[string]any{"action": "message", "entry": 1}); err == nil {
		t.Fatal("intermediate worker acquired the replacement's pending message")
	}
	for index, original := range []protocol.TaskMessage{payload, plain} {
		value, err := call(finalIdentity, map[string]any{"action": "message", "entry": index + 1})
		if err != nil {
			t.Fatal("replacement could not read original pending message", err)
		}
		page := value.(map[string]any)
		if strings.Join(page["lines"].([]string), "") != original.Text {
			t.Fatal("replacement read changed original message text")
		}
		if original.ID == payload.ID {
			value, err = call(finalIdentity, map[string]any{"action": "payload", "read": page["read"]})
			if err != nil {
				t.Fatal("replacement could not read original archived payload", err)
			}
			content := value.(map[string]any)
			if !bytes.Equal([]byte(strings.Join(content["lines"].([]string), "")), body) || content["contentDigest"] != fmt.Sprintf("sha256:%x", sha256.Sum256(body)) {
				t.Fatal("replacement payload changed original bytes or digest")
			}
		}
		if _, err := call(finalIdentity, map[string]any{"action": "message", "read": page["read"]}); err != nil {
			t.Fatal("replacement acknowledgement was not accepted", err)
		}
		if _, err := call(finalIdentity, map[string]any{"action": "message", "read": page["read"]}); err != nil {
			t.Fatal("repeated replacement acknowledgement was not idempotent", err)
		}
	}
	value, err := call(finalIdentity, map[string]any{"action": "message", "entry": 7})
	if err != nil || strings.Join(value.(map[string]any)["lines"].([]string), "") != correction.Text {
		t.Fatal("replacement could not read the original latest-only correction", err)
	}
	for _, old := range []struct {
		entry   int
		message protocol.TaskMessage
	}{
		{3, unknown},
		{4, *acceptedClaim},
		{5, acceptedPayloadClaim},
		{6, middleAccepted},
		{9, failedReceipt},
	} {
		value, err := call(finalIdentity, map[string]any{"action": "message", "entry": old.entry})
		if err != nil {
			t.Fatal("replacement could not read prior delivered context", err)
		}
		page := value.(map[string]any)
		if page["historical"] != true || strings.Join(page["lines"].([]string), "") != old.message.Text {
			t.Fatal("historical context changed the original text or delivery status", page)
		}
		if page["status"] != old.message.Status {
			t.Fatal("historical context misrepresented its delivery outcome", page)
		}
		if old.message.ID == acceptedPayload.ID {
			value, err := call(finalIdentity, map[string]any{"action": "payload", "read": page["read"]})
			if err != nil || !bytes.Equal([]byte(strings.Join(value.(map[string]any)["lines"].([]string), "")), body) {
				t.Fatal("replacement could not read the prior delivered payload", err)
			}
		}
		if _, err := call(finalIdentity, map[string]any{"action": "message", "read": page["read"]}); err == nil || !strings.Contains(err.Error(), "read-only context") {
			t.Fatal("historical context received a fabricated new acknowledgement", err)
		}
	}
	claimed.Status = "ACCEPTED"
	if err := RecordNativeMessage(originalDirectory, *claimed); err != nil {
		t.Fatal("late original acknowledgement was lost", err)
	}
	if err := RecordNativeMessage(originalDirectory, *claimed); err != nil {
		t.Fatal("repeated original acknowledgement did not remain idempotent", err)
	}
	if _, err := os.Stat(filepath.Join(directory, "owner")); !os.IsNotExist(err) {
		t.Fatal("handoff fabricated an independent execution owner", err)
	}
	d.reopen()
	snapshot, err = d.f.engine.Load()
	if err != nil || snapshot.State.TaskMessages[payload.ID].Status != "ACCEPTED" || snapshot.State.TaskMessages[payload.ID].Identity != finalIdentity || snapshot.State.TaskMessages[plain.ID].Identity != finalIdentity || snapshot.State.TaskMessages[inFlight.ID] != *claimed || snapshot.State.TaskMessages[accepted.ID] != *acceptedClaim || snapshot.State.TaskMessages[acceptedPayload.ID] != acceptedPayloadClaim || snapshot.State.TaskMessages[older.ID] != middleAccepted || snapshot.State.TaskMessages[failedDelivery.ID] != failedReceipt {
		t.Fatal("reopen changed delivery or redelivered accepted text", err)
	}
}

func TestHandoffWaitsForOriginalResumeObservation(t *testing.T) {
	requireEndToEnd(t)
	fixture := startedHandoffDeveloper(t)
	d, action, material := fixture.driver, fixture.action, fixture.material
	resume := signedDeveloperResume(t, fixture)
	worker := workerNumberForAction(d.run, action)
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.f.RequestWorkerHandoff(worker, " "); err == nil || !strings.Contains(err.Error(), "HANDOFF_BINDING") {
		t.Fatal("handoff without a user reason was admitted", err)
	}
	after, err := d.f.engine.Load()
	if err != nil || before.Revision != after.Revision {
		t.Fatal("rejected handoff withdrew the original resume", err)
	}
	reserved, err := d.f.PrepareHostWorker(material, resume, fixture.parent, fixture.metadata)
	if err != nil || reserved.Operation != "start" || reserved.Identity != fixture.identity {
		t.Fatal("original resume could not be reserved", err)
	}
	const otherParent = "22222222-2222-4222-8222-222222222222"
	_, otherMetadata := writeCodexController(t, d.f, otherParent, "other-parent-turn")
	if _, err := d.f.PrepareHostWorker(material, resume, otherParent, otherMetadata); err == nil || !strings.Contains(err.Error(), "original native dispatch outcome is unknown") {
		t.Fatal("unobserved reservation was treated as a foreign child", err)
	}
	if d.run, err = d.f.RequestWorkerHandoff(worker, "Transfer unfinished work"); err != nil {
		t.Fatal("unknown original resume prevented a handoff offer", err)
	}
	before, err = d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, protocol.ControlRecovery), Choice: "fresh", Reason: "Transfer unfinished work"})
	if err != nil {
		t.Fatal(err)
	}
	confirm := func() {
		t.Helper()
		if _, _, err := submitControlWithHost(t, d.f, candidate); err == nil || !strings.Contains(err.Error(), "original resume has a native reservation") {
			t.Fatal("an unknown resume outcome permitted confirmed handoff", err)
		}
	}
	confirm()
	d.reopen()
	after, err = d.f.engine.Load()
	if err != nil || after.Revision != before.Revision || after.State.PendingHostActions[resume].Resume == nil {
		t.Fatal("unknown resume was changed across reopen", err)
	}
	appendHostWorkerRecord(t, fixture.childPath, "event_msg", map[string]any{"type": "task_started", "turn_id": "resumed-child-turn"})
	appendHostWorkerRecord(t, fixture.childPath, "turn_context", map[string]any{"turn_id": "resumed-child-turn", "model": "worker-model", "effort": "high"})
	appendHostWorkerTask(t, fixture.childPath, "resumed-child-turn", "/root/"+HostWorkerTaskName(material), HostWorkerDispatchPrompt(reserved.Material, "different-resume"), "unrelated-input")
	if _, err := d.f.PrepareHostWorker(material, resume, otherParent, otherMetadata); err == nil || !strings.Contains(err.Error(), "original native dispatch outcome is unknown") {
		t.Fatal("another native followup was mistaken for the signed resume", err)
	}
	appendHostWorkerRecord(t, fixture.childPath, "event_msg", map[string]any{"type": "task_complete", "turn_id": "resumed-child-turn"})
	appendHostWorkerRecord(t, fixture.childPath, "event_msg", map[string]any{"type": "task_started", "turn_id": "original-resume-turn"})
	appendHostWorkerRecord(t, fixture.childPath, "turn_context", map[string]any{"turn_id": "original-resume-turn", "model": "worker-model", "effort": "high"})
	appendHostWorkerTask(t, fixture.childPath, "original-resume-turn", "/root/"+HostWorkerTaskName(material), HostWorkerDispatchPrompt(reserved.Material, resume))
	appendHostWorkerRecord(t, fixture.childPath, "event_msg", map[string]any{"type": "task_complete", "turn_id": "original-resume-turn"})
	appendHostWorkerRecord(t, fixture.childPath, "event_msg", map[string]any{"type": "task_started", "turn_id": "unrelated-after-turn"})
	appendHostWorkerRecord(t, fixture.childPath, "turn_context", map[string]any{"turn_id": "unrelated-after-turn", "model": "worker-model", "effort": "high"})
	appendHostWorkerTask(t, fixture.childPath, "unrelated-after-turn", "/root/"+HostWorkerTaskName(material), "An unrelated later followup", "later-unrelated-input")
	ref, err := hostInvocation(reserved.Request)
	if err != nil {
		t.Fatal(err)
	}
	ref, err = host.FindCodexInvocation(fixture.nativeHome, ref, "")
	if err != nil {
		t.Fatal("original resumed turn could not be located", err)
	}
	if _, turn, err := ref.Observe(); err != nil || turn.ID != "original-resume-turn" || turn.State != "completed" {
		t.Fatal("fixture did not observe the matching original resume", turn.ID, turn.State, err)
	}
	if observed, err := d.f.PrepareHostWorker(material, resume, otherParent, otherMetadata); err != nil || observed.Identity != fixture.identity || observed.Operation != "" {
		t.Fatal("actual original child could not be observed from another conversation", err)
	}
	confirm()
	appendHostWorkerRecord(t, fixture.childPath, "event_msg", map[string]any{"type": "task_complete", "turn_id": "unrelated-after-turn"})
	confirm()
	final, err := d.f.engine.Load()
	if err != nil || final.Revision != before.Revision || final.State.PendingHostActions[resume].Resume == nil {
		t.Fatal("the original resume was settled without its result observation", err)
	}
}

func TestHandoffCancellationKeepsOriginalResume(t *testing.T) {
	requireEndToEnd(t)
	fixture := startedHandoffDeveloper(t)
	d, action, material := fixture.driver, fixture.action, fixture.material
	resume := signedDeveloperResume(t, fixture)
	worker := workerNumberForAction(d.run, action)
	var err error
	if d.run, err = d.f.RequestWorkerHandoff(worker, "Transfer unfinished work"); err != nil {
		t.Fatal(err)
	}
	candidate, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, protocol.ControlRecovery), Choice: "fresh", Reason: "Transfer unfinished work"})
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(d.f.root, EngineNamespace, d.f.runID, "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, decision := range []string{"cancelled", "declined"} {
		_, _, err := d.f.SubmitControl(candidate, func(any) error { return fmt.Errorf("native confirmation %s", decision) })
		if err == nil || !strings.Contains(err.Error(), decision) {
			t.Fatal("native rejection did not stop handoff", err)
		}
		after, err := os.ReadFile(statePath)
		if err != nil || !bytes.Equal(before, after) {
			t.Fatal("rejected handoff changed the original resume or messages", err)
		}
	}
	d.reopen()
	if d.run, err = d.f.RequestWorkerHandoff(worker, "Transfer unfinished work"); err != nil {
		t.Fatal("repeated request did not retain the same offer", err)
	}
	after, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("repeated request changed the original resume", err)
	}
	keep, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, protocol.ControlRecovery), Choice: "resume", Reason: "Continue the already selected original execution"})
	if err != nil {
		t.Fatal("cancelled handoff did not offer the original recovery", err)
	}
	if _, d.run, err = submitControlWithHost(t, d.f, keep); err != nil {
		t.Fatal(err)
	}
	state, err := d.f.engine.Load()
	if err != nil || state.State.PendingHostActions[resume].Resume == nil || state.State.ReconciledEffects[resume].Status == "WITHDRAWN" {
		t.Fatal("continuing the original execution changed its signed resume", err)
	}
	for _, ask := range d.run.PendingAsks {
		if ask.Control == protocol.ControlRecovery {
			t.Fatal("continued original execution remained blocked by the cancelled handoff")
		}
	}
	projection, err := d.f.PrepareHostWorker(material, resume, fixture.parent, fixture.metadata)
	if err != nil || projection.Operation != "start" || projection.Identity != fixture.identity {
		t.Fatal("original conversation could not continue its signed resume", err)
	}
	appendHostWorkerRecord(t, fixture.childPath, "event_msg", map[string]any{"type": "task_started", "turn_id": "original-resumed-turn"})
	appendHostWorkerRecord(t, fixture.childPath, "turn_context", map[string]any{"turn_id": "original-resumed-turn", "model": "worker-model", "effort": "high"})
	appendHostWorkerTask(t, fixture.childPath, "original-resumed-turn", "/root/"+HostWorkerTaskName(material), HostWorkerDispatchPrompt(projection.Material, resume))
	if _, err := d.f.ClaimHostWorker(projection.Material, resume, fixture.identity, fixture.nativeHome, "original-resumed-turn"); err != nil {
		t.Fatal("original child could not claim the original signed resume", err)
	}
	snapshot, err := d.f.engine.Load()
	if err != nil || snapshot.State.HostActionReceipts[resume].Status != protocol.HostActionStatusExecuted || snapshot.State.ReconciledEffects[resume].Status == "WITHDRAWN" {
		t.Fatal("original resume did not retain its actual execution receipt", err)
	}
}

func TestInterruptedResumeControllerKeepsSignedIntentUntilNativeInput(t *testing.T) {
	requireEndToEnd(t)
	fixture := startedHandoffDeveloper(t)
	d := fixture.driver
	resume := signedDeveloperResume(t, fixture)
	parent, err := host.FindCodexThread(fixture.nativeHome, fixture.parent)
	if err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, parent.Path, "event_msg", map[string]any{"type": "task_complete", "turn_id": "old-parent-turn"})
	appendHostWorkerRecord(t, parent.Path, "event_msg", map[string]any{"type": "task_started", "turn_id": "resume-parent-turn"})
	appendHostWorkerRecord(t, parent.Path, "turn_context", map[string]any{"turn_id": "resume-parent-turn", "model": "controller-model", "effort": "high"})
	appendHostWorkerRecord(t, parent.Path, "response_item", map[string]any{"type": "custom_tool_call", "id": "resume-controller-item", "call_id": "resume-controller-cell", "name": "exec", "input": "resume driver cell", "internal_chat_message_metadata_passthrough": map[string]any{"turn_id": "resume-parent-turn"}})
	metadata, err := json.Marshal(map[string]any{"itemId": "resume-controller-item", "callId": "resume-nested-call", "x-codex-turn-metadata": map[string]string{"thread_id": fixture.parent, "turn_id": "resume-parent-turn"}})
	if err != nil {
		t.Fatal(err)
	}
	reserved, err := d.f.PrepareHostWorker(fixture.material, resume, fixture.parent, metadata)
	if err != nil || reserved.Operation != "start" || reserved.Identity != fixture.identity {
		t.Fatal("original resume was not reserved", err)
	}
	requestPath := filepath.Join(reserved.Directory, "native-request.json")
	beforeRequest, err := os.ReadFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	var request struct {
		Controller host.Invocation `json:"controller"`
	}
	if err := json.Unmarshal(beforeRequest, &request); err != nil || request.Controller.Turn != "resume-parent-turn" {
		t.Fatal("resume did not retain its actual controller turn", request.Controller, err)
	}
	if projected, err := d.f.ProjectHostWorker(fixture.material, resume); err != nil || projected.State != "pending" {
		t.Fatal("a running resume controller did not remain observable", projected.State, err)
	}
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, parent.Path, "event_msg", map[string]any{"type": "turn_aborted", "turn_id": "resume-parent-turn", "reason": "interrupted"})
	for range 2 {
		d.reopen()
		projected, err := d.f.ProjectHostWorker(fixture.material, resume)
		if err == nil || !strings.Contains(err.Error(), "HOST_DISPATCH_OUTCOME_UNKNOWN") || projected.State != "pending" {
			t.Fatal("interrupted original resume appeared as an ordinary wait", projected.State, err)
		}
		after, err := d.f.engine.Load()
		if err != nil || after.Revision != before.Revision || !reflect.DeepEqual(after.State.PendingHostActions[resume], before.State.PendingHostActions[resume]) {
			t.Fatal("unknown original resume changed its signed decision", err)
		}
		request, err := os.ReadFile(requestPath)
		if err != nil || !bytes.Equal(request, beforeRequest) {
			t.Fatal("unknown original resume changed its reservation", err)
		}
	}
	appendHostWorkerRecord(t, fixture.childPath, "event_msg", map[string]any{"type": "task_started", "turn_id": "original-resumed-turn"})
	appendHostWorkerRecord(t, fixture.childPath, "turn_context", map[string]any{"turn_id": "original-resumed-turn", "model": "worker-model", "effort": "high"})
	appendHostWorkerTask(t, fixture.childPath, "original-resumed-turn", "/root/"+HostWorkerTaskName(fixture.material), HostWorkerDispatchPrompt(reserved.Material, resume))
	projected, err := d.f.ProjectHostWorker(fixture.material, resume)
	if err != nil || projected.Identity != fixture.identity || projected.State != "running" {
		t.Fatal("late original resume input was not observed", projected.State, err)
	}
	after, err := d.f.engine.Load()
	if err != nil || after.State.HostActionReceipts[resume].Status != protocol.HostActionStatusExecuted || after.State.ReconciledEffects[resume].Status == "WITHDRAWN" {
		t.Fatal("actual original resume did not retain its real execution receipt", err)
	}
}

func TestHandoffRequestAfterOriginalRecoveryChoice(t *testing.T) {
	requireEndToEnd(t)
	fixture := startedHandoffDeveloper(t)
	d, action := fixture.driver, fixture.action
	worker := workerNumberForAction(d.run, action)
	appendHostWorkerRecord(t, fixture.childPath, "event_msg", map[string]any{"type": "turn_aborted", "turn_id": fixture.turn, "reason": "interrupted"})
	var err error
	if d.run, err = d.f.Drive(); err != nil {
		t.Fatal(err)
	}
	if d.run, err = d.f.RequestWorkerHandoff(worker, "Transfer unfinished work"); err != nil {
		t.Fatal(err)
	}
	choice, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, protocol.ControlRecovery), Choice: "resume", Reason: "Continue the original child"})
	if err != nil {
		t.Fatal(err)
	}
	if _, d.run, err = submitControlWithHost(t, d.f, choice); err != nil {
		t.Fatal(err)
	}
	if d.run, err = d.f.RequestWorkerHandoff(worker, "Transfer unfinished work"); err != nil {
		t.Fatal(err)
	}
	ask := d.run.PendingAsks[askPosition(t, d.run, protocol.ControlRecovery)-1]
	if len(ask.Options) != 3 || ask.Options[0].ID != "resume" || ask.Options[1].ID != "fresh" || ask.Options[2].ID != "abort" {
		t.Fatal("repeated request did not expose the new handoff choice", ask.Options)
	}
	keep, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, protocol.ControlRecovery), Choice: "resume", Reason: "Keep the original execution"})
	if err != nil {
		t.Fatal(err)
	}
	if _, d.run, err = submitControlWithHost(t, d.f, keep); err != nil {
		t.Fatal(err)
	}
	if d.run, err = d.f.RequestWorkerHandoff(worker, "Transfer unfinished work"); err != nil {
		t.Fatal(err)
	}
	if next := d.run.PendingAsks[askPosition(t, d.run, protocol.ControlRecovery)-1]; next.RequestID == ask.RequestID {
		t.Fatal("a new explicit handoff request replayed a resolved offer")
	}
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.State.Decisions[string(choice.Event.Decide.Request)].Choice != "resume" {
		t.Fatal("repeated request changed the original recovery choice")
	}
	for _, intent := range snapshot.State.PendingHostActions {
		if intent.Resume != nil && intent.Resume.WorkerActionID == action {
			return
		}
	}
	t.Fatal("repeated request withdrew the original signed resume")
}

func TestHandoffAndResumeShareOneNativeWindow(t *testing.T) {
	requireEndToEnd(t)
	fixture := startedHandoffDeveloper(t)
	d, action, material := fixture.driver, fixture.action, fixture.material
	resume := signedDeveloperResume(t, fixture)
	worker := workerNumberForAction(d.run, action)
	message, err := d.f.QueueWorkerMessage(worker, "Retain this pending message")
	if err != nil {
		t.Fatal(err)
	}
	if d.run, err = d.f.RequestWorkerHandoff(worker, "Transfer unfinished work"); err != nil {
		t.Fatal(err)
	}
	candidate, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, protocol.ControlRecovery), Choice: "fresh", Reason: "Transfer unfinished work"})
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		projection HostWorkerProjection
		err        error
	}
	start := make(chan struct{})
	resumeResult := make(chan outcome, 1)
	handoffResult := make(chan error, 1)
	var group sync.WaitGroup
	group.Add(2)
	go func() {
		defer group.Done()
		<-start
		value, err := d.f.PrepareHostWorker(material, resume, fixture.parent, fixture.metadata)
		resumeResult <- outcome{value, err}
	}()
	go func() {
		defer group.Done()
		<-start
		_, _, err := d.f.SubmitControl(candidate, func(any) error { return nil })
		handoffResult <- err
	}()
	close(start)
	group.Wait()
	prepared, handoffErr := <-resumeResult, <-handoffResult
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if prepared.err == nil {
		if prepared.projection.Operation != "start" || handoffErr == nil || !strings.Contains(handoffErr.Error(), "original resume has a native reservation") || snapshot.State.PendingHostActions[resume].Resume == nil {
			t.Fatal("prepared original resume did not block a competing handoff", handoffErr)
		}
	} else {
		effect := snapshot.State.ReconciledEffects[resume]
		if handoffErr != nil || effect.Status != "WITHDRAWN" || snapshot.State.PendingHostActions[resume].Resume != nil {
			t.Fatal("observed handoff did not retire the unclaimed original resume", prepared.err, handoffErr)
		}
	}
	actual := snapshot.State.TaskMessages[message.ID]
	if prepared.err == nil && actual != message || prepared.err != nil && (actual.Text != message.Text || actual.Status != "PENDING" || actual.OriginalActionID != message.ActionID || actual.OriginalAttemptID != message.AttemptID || actual.ActionID == message.ActionID) {
		t.Fatal("competing operations lost or fabricated delivery of the original text")
	}
}

func TestHandoffAndOriginalMessageReceiptShareOneNativeWindow(t *testing.T) {
	requireEndToEnd(t)
	fixture := startedHandoffDeveloper(t)
	d := fixture.driver
	worker := workerNumberForAction(d.run, fixture.action)
	message, err := d.f.QueueWorkerMessage(worker, "Original supplementary text")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := harness.InvokeHostWorkerTool(fixture.directory, "workspace", fixture.identity, json.RawMessage(`{"action":"message","entry":1}`), messageServices()); err != nil {
		t.Fatal("original worker could not begin delivery", err)
	}
	entries, err := NativeTaskMessages(fixture.directory, fixture.identity, 1)
	if err != nil || len(entries) != 1 || entries[0].Status != "SENDING" {
		t.Fatal("original delivery was not in flight", err)
	}
	receipt := entries[0]
	receipt.Status = "ACCEPTED"
	signedDeveloperResume(t, fixture)
	if d.run, err = d.f.RequestWorkerHandoff(worker, "Transfer unfinished work"); err != nil {
		t.Fatal(err)
	}
	candidate, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, protocol.ControlRecovery), Choice: "fresh", Reason: "Transfer unfinished work"})
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	ackResult, handoffResult := make(chan error, 1), make(chan error, 1)
	go func() {
		<-start
		ackResult <- RecordNativeMessage(fixture.directory, receipt)
	}()
	go func() {
		<-start
		_, _, err := d.f.SubmitControl(candidate, func(any) error { return nil })
		handoffResult <- err
	}()
	close(start)
	if err := <-ackResult; err != nil {
		t.Fatal("actual original acknowledgement was lost during handoff", err)
	}
	handoffErr := <-handoffResult
	d.reopen()
	if handoffErr != nil {
		if d.run, err = d.f.RequestWorkerHandoff(worker, "Transfer unfinished work"); err != nil {
			t.Fatal("stale handoff could not be prepared again", handoffErr, err)
		}
		candidate, err = d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, protocol.ControlRecovery), Choice: "fresh", Reason: "Transfer unfinished work"})
		if err != nil {
			t.Fatal(err)
		}
		if _, d.run, err = submitControlWithHost(t, d.f, candidate); err != nil {
			t.Fatal("handoff could not use the settled acknowledgement", err)
		}
	}
	d.reopen()
	d.drive()
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	replacement := snapshot.State.ObsoleteActions[fixture.action].ReplacedBy
	if replacement == "" || len(snapshot.State.TaskMessages) != 1 || snapshot.State.TaskMessages[message.ID] != receipt {
		t.Fatal("concurrent handoff lost or replayed the original accepted receipt")
	}
	if err := snapshot.State.HandoffMessageContext(receipt, replacement, snapshot.State.PendingActions[replacement].AttemptID); err != nil {
		t.Fatal("concurrent handoff lost the accepted context", err)
	}
}
