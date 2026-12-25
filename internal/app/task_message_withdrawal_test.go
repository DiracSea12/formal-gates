package app

import (
	"bytes"
	"encoding/json"
	"formal-gates/internal/host"
	"os"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness/workertest"
)

func TestWithdrawPendingMessagesPreservesOriginalPayloadsAcrossReplacement(t *testing.T) {
	withdrawOriginalSources(t, false)
}
func TestWithdrawnSourcesRemainUnavailableAfterUserHandoff(t *testing.T) {
	withdrawOriginalSources(t, true)
}
func withdrawOriginalSources(t *testing.T, handoff bool) {
	requireEndToEnd(t)
	var f *Application
	var material workflow.WorkerMaterial
	var directory, path string
	var originalDeveloper handoffDeveloper
	worker := 1
	if handoff {
		originalDeveloper = startedHandoffDeveloper(t)
		f, material, directory, path = originalDeveloper.driver.f, originalDeveloper.operation.Material, originalDeveloper.operation.Directory, originalDeveloper.reference.Transcript
		worker = workerNumberForAction(originalDeveloper.driver.run, material.ActionID)
	} else {
		f, material, directory, path, _ = messageHostWorker(t)
	}
	bodies := [][]byte{[]byte("earlier source one"), []byte("earlier source two"), []byte("current source\r\n末行  ")}
	messages := make([]workflow.TaskMessage, 0, len(bodies))
	for _, body := range bodies {
		_, position, err := SaveOriginalPayload(f.WorkerTextDirectory(material.ActionID, material.AttemptID), body)
		if err != nil {
			t.Fatal(err)
		}
		message, err := f.QueueWorkerPayloadReference(worker, position)
		if err != nil {
			t.Fatal(err)
		}
		messages = append(messages, message)
	}
	reason := "User selected only the current source"
	if err := f.WithdrawWorkerMessages(worker, []int{1, 2}, reason); err != nil {
		t.Fatal(err)
	}
	before, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, original := range messages[:2] {
		withdrawn := before.State.TaskMessages[original.ID]
		if withdrawn.Status != "WITHDRAWN" || withdrawn.Reason != reason || withdrawn.Text != original.Text || withdrawn.Execution != original.Execution || withdrawn.ActionID != original.ActionID || withdrawn.Revision != original.Revision {
			t.Fatal("withdrawal changed original message identity or content")
		}
	}
	if !reflect.DeepEqual(before.State.TaskMessages[messages[2].ID], messages[2]) {
		t.Fatal("withdrawal changed the current source")
	}
	if err := f.WithdrawWorkerMessages(worker, []int{1, 2}, reason); err != nil {
		t.Fatal("repeated withdrawal failed", err)
	}
	after, err := f.engine.Load()
	if err != nil || after.Revision != before.Revision {
		t.Fatal("repeated withdrawal changed state", err)
	}
	if err := f.WithdrawWorkerMessages(worker, []int{3}, ""); err == nil {
		t.Fatal("withdrawal without an explicit user reason succeeded")
	}
	if err := f.WithdrawWorkerMessages(worker, []int{1, 3}, "A different reason"); err == nil {
		t.Fatal("mixed invalid withdrawal was partially accepted")
	}
	after, err = f.engine.Load()
	if err != nil || after.Revision != before.Revision || !reflect.DeepEqual(after.State.TaskMessages[messages[2].ID], messages[2]) {
		t.Fatal("rejected withdrawal changed the current source", err)
	}
	operation, err := f.ExecutionOperation(messages[2].Execution)
	if err != nil {
		t.Fatal(err)
	}
	index := func(directory, child string) []map[string]any {
		t.Helper()
		value, err := workertest.Tool(directory, "workspace", child, json.RawMessage(`{"action":"message"}`), messageServices(f))
		if err != nil {
			t.Fatal(err)
		}
		return value.(map[string]any)["messages"].([]map[string]any)
	}
	entries := index(operation.Directory, messageChild)
	if len(entries) != 3 || entries[0]["status"] != "WITHDRAWN" || entries[1]["status"] != "WITHDRAWN" || strings.Contains(entries[0]["summary"].(string), "原补充正文引用") || entries[2]["status"] != "PENDING" {
		t.Fatal("worker index exposed a withdrawn source as deliverable", entries)
	}
	if _, err := workertest.Tool(directory, "workspace", messageChild, json.RawMessage(`{"action":"message","entry":1}`), messageServices(f)); err == nil {
		t.Fatal("worker read a withdrawn source")
	}
	paths, err := OriginalPayloadPaths(f.WorkerTextDirectory(material.ActionID, material.AttemptID))
	if err != nil || len(paths) != len(bodies) {
		t.Fatal("withdrawal lost original payload archive", err)
	}
	for index, path := range paths {
		body, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(body, bodies[index]) {
			t.Fatal("withdrawal altered an original payload", err)
		}
	}
	var replacement workflow.ExecutionOperation
	var current host.Invocation
	if handoff {
		next := transferDeveloper(t, originalDeveloper, 1)
		f, replacement, current = next.driver.f, next.operation, next.reference
	} else {
		var reference host.Invocation
		if err := json.Unmarshal(operation.Reference.Payload, &reference); err != nil {
			t.Fatal(err)
		}
		appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "turn_aborted", "turn_id": messageTurn, "reason": "interrupted"})
		recordedHostWorker(t, f, operation, reference)
		f, err = f.dependencies.Open(f.root, f.runID)
		if err != nil {
			t.Fatal(err)
		}
		replacement, err = fixtureExecution(t, f, material.ActionID)
		if err != nil {
			t.Fatal(err)
		}
		current = codexWorkerSource(t, replacement, "33333333-3333-4333-8333-333333333333", "replacement-turn")
		recordedHostWorker(t, f, replacement, current)
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, original := range messages[:2] {
		if !reflect.DeepEqual(snapshot.State.TaskMessages[original.ID], before.State.TaskMessages[original.ID]) {
			t.Fatal("replacement moved or redelivered withdrawn text")
		}
	}
	if snapshot.State.TaskMessages[messages[2].ID].Text != messages[2].Text || snapshot.State.TaskMessages[messages[2].ID].Status != "PENDING" {
		t.Fatal("replacement lost the current source")
	}
	directory, child := replacement.Directory, current.Session
	entries = index(directory, child)
	if len(entries) != 3 || entries[0]["status"] != "WITHDRAWN" || entries[1]["status"] != "WITHDRAWN" || strings.Contains(entries[0]["summary"].(string), "原补充正文引用") || entries[2]["status"] != "PENDING" {
		t.Fatal("replacement changed stable entries or exposed withdrawn sources", entries)
	}
	if _, err := workertest.Tool(directory, "workspace", child, json.RawMessage(`{"action":"message","entry":1}`), messageServices(f)); err == nil {
		t.Fatal("replacement read withdrawn source")
	}
	page, err := workertest.Tool(directory, "workspace", child, json.RawMessage(`{"action":"message","entry":3}`), messageServices(f))
	if err != nil {
		t.Fatal(err)
	}
	args, err := json.Marshal(map[string]any{"action": "payload", "read": page.(map[string]any)["read"]})
	if err != nil {
		t.Fatal(err)
	}
	value, err := workertest.Tool(directory, "workspace", child, args, messageServices(f))
	if err != nil || !bytes.Equal([]byte(strings.Join(value.(map[string]any)["lines"].([]string), "")), bodies[2]) {
		t.Fatal("replacement could not read current original source", err)
	}
}

func TestWithdrawalAndMessageClaimShareOneNativeWindow(t *testing.T) {
	requireEndToEnd(t)
	f, _, directory, _, _ := messageHostWorker(t)
	worker := 1
	message, err := f.QueueWorkerMessage(worker, "Original source")
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	withdrawn, claimed := make(chan error, 1), make(chan error, 1)
	go func() {
		<-start
		withdrawn <- f.WithdrawWorkerMessages(worker, []int{1}, "User selected the current source")
	}()
	go func() {
		<-start
		_, err := f.dependencies.NativeTaskMessages(directory, messageChild, 1)
		claimed <- err
	}()
	close(start)
	withdrawErr, claimErr := <-withdrawn, <-claimed
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	actual := snapshot.State.TaskMessages[message.ID]
	if withdrawErr == nil && (claimErr == nil || actual.Status != "WITHDRAWN") || withdrawErr != nil && (claimErr != nil || actual.Status != "SENDING") || actual.Text != message.Text || actual.Execution != message.Execution {
		t.Fatal("claim and withdrawal crossed the same message boundary", withdrawErr, claimErr, actual.Status)
	}
}
