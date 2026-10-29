package facade

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/harness"
)

func TestWithdrawPendingMessagesPreservesOriginalPayloadsAcrossHandoff(t *testing.T) {
	requireEndToEnd(t)
	fixture := startedHandoffDeveloper(t)
	d := fixture.driver
	worker := workerNumberForAction(d.run, fixture.action)
	bodies := [][]byte{[]byte("earlier source one"), []byte("earlier source two"), []byte("current source\r\n末行  ")}
	messages := make([]protocol.TaskMessage, 0, len(bodies))
	for _, body := range bodies {
		_, position, err := SaveOriginalPayload(d.f.WorkerTextDirectory(fixture.action, fixture.material.AttemptID), body)
		if err != nil {
			t.Fatal(err)
		}
		message, err := d.f.QueueWorkerPayloadReference(worker, position)
		if err != nil {
			t.Fatal(err)
		}
		messages = append(messages, message)
	}
	reason := "User selected only the current source"
	if err := d.f.WithdrawWorkerMessages(worker, []int{1, 2}, reason); err != nil {
		t.Fatal(err)
	}
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, original := range messages[:2] {
		withdrawn := before.State.TaskMessages[original.ID]
		if withdrawn.Status != "WITHDRAWN" || withdrawn.Reason != reason || withdrawn.Text != original.Text || withdrawn.Identity != original.Identity || withdrawn.ActionID != original.ActionID || withdrawn.Revision != original.Revision {
			t.Fatal("withdrawal changed original message identity or content")
		}
	}
	if before.State.TaskMessages[messages[2].ID] != messages[2] {
		t.Fatal("withdrawal changed the current source")
	}
	if err := d.f.WithdrawWorkerMessages(worker, []int{1, 2}, reason); err != nil {
		t.Fatal("repeated withdrawal failed", err)
	}
	after, err := d.f.engine.Load()
	if err != nil || after.Revision != before.Revision {
		t.Fatal("repeated withdrawal changed state", err)
	}
	if err := d.f.WithdrawWorkerMessages(worker, []int{3}, ""); err == nil {
		t.Fatal("withdrawal without an explicit user reason succeeded")
	}
	if err := d.f.WithdrawWorkerMessages(worker, []int{1, 3}, "A different reason"); err == nil {
		t.Fatal("mixed invalid withdrawal was partially accepted")
	}
	after, err = d.f.engine.Load()
	if err != nil || after.Revision != before.Revision || after.State.TaskMessages[messages[2].ID] != messages[2] {
		t.Fatal("rejected withdrawal changed the current source", err)
	}
	index, err := harness.HostWorkerMessageIndex(fixture.directory, fixture.identity, messageServices())
	if err != nil {
		t.Fatal(err)
	}
	entries := index.(map[string]any)["messages"].([]map[string]any)
	if len(entries) != 3 || entries[0]["status"] != "WITHDRAWN" || entries[1]["status"] != "WITHDRAWN" || strings.Contains(entries[0]["summary"].(string), "原补充正文引用") || entries[2]["status"] != "PENDING" {
		t.Fatal("worker index exposed a withdrawn source as deliverable", entries)
	}
	if _, err := harness.InvokeHostWorkerTool(fixture.directory, "workspace", fixture.identity, json.RawMessage(`{"action":"message","entry":1}`), messageServices()); err == nil {
		t.Fatal("worker read a withdrawn source")
	}
	paths, err := OriginalPayloadPaths(d.f.WorkerTextDirectory(fixture.action, fixture.material.AttemptID))
	if err != nil || len(paths) != len(bodies) {
		t.Fatal("withdrawal lost original payload archive", err)
	}
	for index, path := range paths {
		body, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(body, bodies[index]) {
			t.Fatal("withdrawal altered an original payload", err)
		}
	}
	signedDeveloperResume(t, fixture)
	if d.run, err = d.f.RequestWorkerHandoff(worker, "Transfer unfinished work"); err != nil {
		t.Fatal(err)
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
	replacement := snapshot.State.ObsoleteActions[fixture.action].ReplacedBy
	for _, original := range messages[:2] {
		if snapshot.State.TaskMessages[original.ID] != before.State.TaskMessages[original.ID] {
			t.Fatal("handoff moved or redelivered withdrawn text")
		}
	}
	if snapshot.State.TaskMessages[messages[2].ID].ActionID != replacement || snapshot.State.TaskMessages[messages[2].ID].Status != "PENDING" {
		t.Fatal("handoff lost the current source")
	}
	const parent = "22222222-2222-4222-8222-222222222222"
	const child = "33333333-3333-4333-8333-333333333333"
	parentPath, metadata := writeCodexController(t, d.f, parent, "new-parent-turn")
	material := d.run.WorkerMaterials[replacement]
	if _, err := d.f.PrepareHostWorker(material, "", parent, metadata); err != nil {
		t.Fatal(err)
	}
	childPath := writeHostWorkerRollout(t, fixture.nativeHome, child, parent, "new-child-turn", "worker-model", "high")
	childBytes, err := os.ReadFile(childPath)
	if err != nil {
		t.Fatal(err)
	}
	childBytes = bytes.ReplaceAll(childBytes, []byte("/root/original-worker"), []byte("/root/"+HostWorkerTaskName(material)))
	if err := os.WriteFile(childPath, childBytes, 0600); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerTask(t, childPath, "new-child-turn", "/root/"+HostWorkerTaskName(material), HostWorkerDispatchPrompt(material, ""))
	appendHostWorkerRecord(t, parentPath, "event_msg", map[string]any{"type": "item_completed", "thread_id": parent, "turn_id": "new-parent-turn", "item": map[string]any{"type": "SubAgentActivity", "agent_thread_id": child, "agent_path": "/root/" + HostWorkerTaskName(material)}})
	directory, err := d.f.ClaimHostWorker(material, "", child, fixture.nativeHome, "new-child-turn")
	if err != nil {
		t.Fatal(err)
	}
	index, err = harness.HostWorkerMessageIndex(directory, child, messageServices())
	if err != nil || len(index.(map[string]any)["messages"].([]map[string]any)) != 1 {
		t.Fatal("replacement received withdrawn source references", err)
	}
	page, err := harness.InvokeHostWorkerTool(directory, "workspace", child, json.RawMessage(`{"action":"message","entry":1}`), messageServices())
	if err != nil {
		t.Fatal(err)
	}
	args, err := json.Marshal(map[string]any{"action": "payload", "read": page.(map[string]any)["read"]})
	if err != nil {
		t.Fatal(err)
	}
	value, err := harness.InvokeHostWorkerTool(directory, "workspace", child, args, messageServices())
	if err != nil || !bytes.Equal([]byte(strings.Join(value.(map[string]any)["lines"].([]string), "")), bodies[2]) {
		t.Fatal("replacement could not read current original source", err)
	}
}

func TestWithdrawalAndMessageClaimShareOneNativeWindow(t *testing.T) {
	requireEndToEnd(t)
	fixture := startedHandoffDeveloper(t)
	d := fixture.driver
	worker := workerNumberForAction(d.run, fixture.action)
	message, err := d.f.QueueWorkerMessage(worker, "Original source")
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	withdrawn, claimed := make(chan error, 1), make(chan error, 1)
	go func() {
		<-start
		withdrawn <- d.f.WithdrawWorkerMessages(worker, []int{1}, "User selected the current source")
	}()
	go func() {
		<-start
		_, err := NativeTaskMessages(fixture.directory, fixture.identity, 1)
		claimed <- err
	}()
	close(start)
	withdrawErr, claimErr := <-withdrawn, <-claimed
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	actual := snapshot.State.TaskMessages[message.ID]
	if withdrawErr == nil && (claimErr == nil || actual.Status != "WITHDRAWN") || withdrawErr != nil && (claimErr != nil || actual.Status != "SENDING") || actual.Text != message.Text || actual.Identity != message.Identity {
		t.Fatal("claim and withdrawal crossed the same message boundary", withdrawErr, claimErr, actual.Status)
	}
}
