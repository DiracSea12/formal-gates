package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/app/runstate"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
)

const messageParent = "11111111-aaaa-4111-8111-111111111111"
const messageChild = "22222222-bbbb-4222-8222-222222222222"
const messageTurn = "33333333-cccc-4333-8333-333333333333"

func messageHostWorker(t *testing.T) (*Application, workflow.WorkerMaterial, string, string, workflow.ExecutionOperation) {
	t.Helper()
	f, _, material := hostWorkerFacade(t, messageParent)
	operation, err := fixtureExecution(t, f, material.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	reference := codexWorkerSource(t, operation, messageChild, messageTurn)
	recordedHostWorker(t, f, operation, reference)
	return f, material, operation.Directory, reference.Transcript, operation
}

func messageServices(f *Application) harness.ExecutionServices { return hostWorkerServices(f) }

func callHostMessage(t *testing.T, f *Application, directory string, arguments any) map[string]any {
	t.Helper()
	body, err := json.Marshal(arguments)
	if err != nil {
		t.Fatal(err)
	}
	value, err := workertest.Tool(directory, "workspace", messageChild, body, messageServices(f))
	if err != nil {
		t.Fatal(err)
	}
	return value.(map[string]any)
}

// readWholeText reads every page of one saved text.
func readWholeText(t *testing.T, f *Application, directory string, arguments map[string]any) (string, []map[string]any) {
	t.Helper()
	var text strings.Builder
	var pages []map[string]any
	for {
		page := callHostMessage(t, f, directory, arguments)
		text.WriteString(strings.Join(page["lines"].([]string), ""))
		pages = append(pages, page)
		next, more := page["next"].(map[string]any)
		if !more {
			return text.String(), pages
		}
		maps.Copy(arguments, next)
	}
}

func TestHostMessagesKeepOriginalBytesAndExplicitDeliveryAcrossReopen(t *testing.T) {
	requireEndToEnd(t)
	f, material, directory, _, _ := messageHostWorker(t)
	originalRequest, err := os.ReadFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	originalMaterial, err := os.ReadFile(material.Path)
	if err != nil {
		t.Fatal(err)
	}
	before, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Repeat("冻结维护差异：原文和空格  \r\n", 1200)
	payload, _, err := SaveOriginalPayload(filepath.Join(f.stateDir, "payloads", "messages"), []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(payload)
	if err != nil {
		t.Fatal(err)
	}
	first, err := f.QueueWorkerMessage(1, string(body))
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.QueueWorkerMessage(1, "Second original message\n第二条  ")
	if err != nil {
		t.Fatal(err)
	}
	index := callHostMessage(t, f, directory, map[string]any{"action": "message"})
	if _, err := os.Stat(filepath.Join(filepath.Dir(directory), "tool-facts.jsonl")); !os.IsNotExist(err) {
		t.Fatal("claim index published delivery or business facts", err)
	}
	if len(index["messages"].([]map[string]any)) != 2 {
		t.Fatal("original message index missing", index)
	}
	queued, _ := f.engine.Load()
	if queued.State.TaskMessages[first.ID].Status != "PENDING" || queued.State.TaskMessages[second.ID].Status != "PENDING" {
		t.Fatal("index acknowledged text without delivery")
	}
	for _, invalid := range []string{`{"action":"message","entry":3}`, `{"action":"message","entry":1,"to":1201}`, `{"action":"message","read":1}`, `{"action":"message","query":"external-file"}`} {
		if _, err := workertest.Tool(directory, "workspace", messageChild, json.RawMessage(invalid), messageServices(f)); err == nil {
			t.Fatal("unpublished entry, read or range accepted", invalid)
		}
	}
	if _, err := workertest.Tool(directory, "workspace", messageParent, json.RawMessage(`{"action":"message"}`), messageServices(f)); err == nil {
		t.Fatal("parent acquired the original child's messages")
	}
	page := callHostMessage(t, f, directory, map[string]any{"action": "message", "entry": 2})
	if strings.Join(page["lines"].([]string), "") != second.Text {
		t.Fatal("original supplementary bytes changed", page)
	}
	read := page["read"].(int)
	reading, _ := f.engine.Load()
	if reading.State.TaskMessages[second.ID].Status != "SENDING" || reading.State.TaskMessages[first.ID].Status != "PENDING" {
		t.Fatal("selected message claimed other text or falsely acknowledged delivery")
	}
	callHostMessage(t, f, directory, map[string]any{"action": "message", "read": read})
	acknowledged, _ := f.engine.Load()
	callHostMessage(t, f, directory, map[string]any{"action": "message", "read": read})
	repeated, _ := f.engine.Load()
	if repeated.Revision != acknowledged.Revision || !repeated.State.TaskMessages[second.ID].Read || repeated.State.TaskMessages[second.ID].Status != "SENDING" {
		t.Fatal("duplicate acknowledgement changed authoritative state")
	}
	page = callHostMessage(t, f, directory, map[string]any{"action": "message", "entry": 1})
	if page["from"] != 1 || page["total"] != 1200 || page["next"] == nil {
		t.Fatal("a long original text was not paged", page)
	}
	read = page["read"].(int)
	if received, readings := readWholeText(t, f, directory, map[string]any{"action": "message", "entry": 1}); received != text || len(readings) < 2 || readings[1]["read"] != read {
		t.Fatal("the pages did not retain full original text and read identity")
	}
	f, err = f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	callHostMessage(t, f, directory, map[string]any{"action": "message"})
	interrupted, _ := f.engine.Load()
	if interrupted.State.TaskMessages[first.ID].Status != "SENDING" {
		t.Fatal("reopen resent or acknowledged uncertain delivery")
	}
	page = callHostMessage(t, f, directory, map[string]any{"action": "message", "entry": 1, "from": 1196})
	if page["to"] != 1200 || len(page["lines"].([]string)) != 5 || page["read"] != read {
		t.Fatal("later original page unavailable after reopen", page)
	}
	callHostMessage(t, f, directory, map[string]any{"action": "message", "read": read})
	after, _ := f.engine.Load()
	if after.State.TaskMessages[first.ID].Text != text || !after.State.TaskMessages[first.ID].Read || after.State.TaskMessages[first.ID].Status != "SENDING" || !reflect.DeepEqual(before.State.PendingActions(), after.State.PendingActions()) || !reflect.DeepEqual(before.State.Attempts, after.State.Attempts) || !reflect.DeepEqual(before.State.Guard, after.State.Guard) {
		t.Fatal("message delivery changed text, original duty or budgets")
	}
	if _, err := workertest.Tool(directory, "workspace", messageChild, json.RawMessage(fmt.Sprintf(`{"action":"replace","read":%d,"from":1,"to":1,"content":"source"}`, read)), messageServices(f)); err == nil {
		t.Fatal("semantic message read became physical edit authority")
	}
	if _, err := f.dependencies.NativeTaskMessages(directory, messageParent, 0); err == nil {
		t.Fatal("foreign native identity obtained original text")
	}
	requestAfter, _ := os.ReadFile(filepath.Join(directory, "native-request.json"))
	materialAfter, _ := os.ReadFile(material.Path)
	if !bytes.Equal(originalRequest, requestAfter) || !bytes.Equal(originalMaterial, materialAfter) {
		t.Fatal("message reads rewrote original request or material")
	}
}

func TestHostMessagesDeliverOriginalSupplementarySourceMaterial(t *testing.T) {
	original := supplementaryText(t)
	f, material, directory, _, _ := messageHostWorker(t)
	before, err := os.ReadFile(material.Path)
	if err != nil {
		t.Fatal(err)
	}
	message, err := f.QueueWorkerMessage(1, string(original))
	if err != nil {
		t.Fatal(err)
	}
	received, pages := readWholeText(t, f, directory, map[string]any{"action": "message", "entry": 1})
	read := pages[0]["read"].(int)
	for _, page := range pages {
		if page["read"] != read {
			t.Fatal("later pages duplicated original full-text evidence")
		}
	}
	if len(pages) < 2 || received != string(original) {
		t.Fatal("selected original source material lost bytes across pages")
	}
	callHostMessage(t, f, directory, map[string]any{"action": "message", "read": read})
	snapshot, err := f.engine.Load()
	if err != nil || !snapshot.State.TaskMessages[message.ID].Read || snapshot.State.TaskMessages[message.ID].Status != "SENDING" {
		t.Fatal("selected original source material was not acknowledged", err)
	}
	after, err := os.ReadFile(material.Path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("source material delivery changed original issued input", err)
	}
	t.Logf("Original supplementary source: bytes=%d lines=%d; one read fact=%d; original action/attempt=%s/%s", len(original), len(bytes.Split(original, []byte{'\n'})), read, message.ActionID, message.AttemptID)
}

func TestHostMessagesMeasureOriginalMaterialDelivery(t *testing.T) {
	original := supplementaryText(t)
	f, _, directory, _, _ := messageHostWorker(t)
	timings := map[string]float64{}
	start := time.Now()
	if _, err := f.QueueWorkerMessage(1, string(original)); err != nil {
		t.Fatal(err)
	}
	timings["queue"] = float64(time.Since(start).Microseconds()) / 1000
	start = time.Now()
	callHostMessage(t, f, directory, map[string]any{"action": "message"})
	timings["index"] = float64(time.Since(start).Microseconds()) / 1000
	start = time.Now()
	first := callHostMessage(t, f, directory, map[string]any{"action": "message", "entry": 1})
	timings["firstPage"] = float64(time.Since(start).Microseconds()) / 1000
	factsPath := filepath.Join(filepath.Dir(directory), "tool-facts.jsonl")
	firstFacts, err := os.ReadFile(factsPath)
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	second := callHostMessage(t, f, directory, map[string]any{"action": "message", "entry": 1, "from": 121})
	timings["secondPage"] = float64(time.Since(start).Microseconds()) / 1000
	secondFacts, err := os.ReadFile(factsPath)
	if err != nil || !bytes.Equal(firstFacts, secondFacts) || second["read"] != first["read"] {
		t.Fatal("later pages duplicated original material evidence", err)
	}
	start = time.Now()
	complete, _ := readWholeText(t, f, directory, map[string]any{"action": "message", "entry": 1})
	timings["everyPage"] = float64(time.Since(start).Microseconds()) / 1000
	if complete != string(original) {
		t.Fatal("the pages changed original text")
	}
	start = time.Now()
	callHostMessage(t, f, directory, map[string]any{"action": "message", "read": first["read"]})
	timings["acknowledge"] = float64(time.Since(start).Microseconds()) / 1000
	start = time.Now()
	callHostMessage(t, f, directory, map[string]any{"action": "list"})
	timings["subsequentWorkspaceMetadata"] = float64(time.Since(start).Microseconds()) / 1000
	start = time.Now()
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	rawRun, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	timings["showAndSerializeRawRun"] = float64(time.Since(start).Microseconds()) / 1000
	state, err := os.ReadFile(filepath.Join(f.stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	report, err := json.MarshalIndent(map[string]any{"originalTextBytes": len(original), "stateBytes": len(state), "rawRunJSONBytes": len(rawRun), "factsBytes": len(secondFacts), "sameReadFactAcrossPages": true, "timingsMilliseconds": timings, "fixtureOnly": true}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if output := os.Getenv("FORMAL_GATES_SUPPLEMENTARY_MEASUREMENTS"); output != "" {
		if err := os.WriteFile(output, append(report, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Log(string(report))
}

func TestHostMessagesShareWriteWindowWithParallelQueueReadAndAcknowledgement(t *testing.T) {
	requireEndToEnd(t)
	f, _, directory, _, _ := messageHostWorker(t)
	first, err := f.QueueWorkerMessage(1, "First original text")
	if err != nil {
		t.Fatal(err)
	}
	page := callHostMessage(t, f, directory, map[string]any{"action": "message", "entry": 1})
	read := page["read"].(int)
	start := make(chan struct{})
	failures := make(chan error, 3)
	var group sync.WaitGroup
	for _, arguments := range []string{`{"action":"message","entry":1}`, fmt.Sprintf(`{"action":"message","read":%d}`, read)} {
		group.Add(1)
		go func(arguments string) {
			defer group.Done()
			<-start
			_, err := workertest.Tool(directory, "workspace", messageChild, json.RawMessage(arguments), messageServices(f))
			failures <- err
		}(arguments)
	}
	group.Add(1)
	go func() {
		defer group.Done()
		<-start
		_, err := f.QueueWorkerMessage(1, "Concurrent original text")
		failures <- err
	}()
	close(start)
	group.Wait()
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal("message transaction did not share original write window", err)
		}
	}
	snapshot, _ := f.engine.Load()
	if len(snapshot.State.TaskMessages) != 2 || !snapshot.State.TaskMessages[first.ID].Read || snapshot.State.TaskMessages[first.ID].Status != "SENDING" {
		t.Fatal("parallel queue/read/ack lost original delivery")
	}
}

func TestHostWorkerRecordingRetainsOriginalFactsAcrossParallelCalls(t *testing.T) {
	requireEndToEnd(t)
	f, _, directory, _, _ := messageHostWorker(t)
	services := messageServices(f)
	firstIndexed := make(chan struct{})
	finishFirst := make(chan struct{})
	defer func() {
		select {
		case <-finishFirst:
		default:
			close(finishFirst)
		}
	}()
	firstResult := make(chan error, 1)
	secondWaiting := make(chan struct{})
	var admissions atomic.Int32
	admit := services.AdmitWorkspace
	services.AdmitWorkspace = func(directory string, request map[string]any) (worker.WorkspaceAccess, error) {
		number := admissions.Add(1)
		if number == 2 {
			close(secondWaiting)
		}
		access, err := admit(directory, request)
		if err != nil {
			return access, err
		}
		messageIndex := access.Messages
		access.Messages = func(identity string) ([]workflow.TaskMessage, error) {
			if number == 1 {
				close(firstIndexed)
				<-finishFirst
			}
			return messageIndex(identity)
		}
		return access, nil
	}
	go func() {
		_, err := workertest.Tool(directory, "workspace", messageChild, json.RawMessage(`{"action":"list"}`), services)
		firstResult <- err
	}()
	select {
	case <-firstIndexed:
	case <-time.After(5 * time.Second):
		t.Fatal("original first call did not publish its facts before metadata")
	}
	secondResult := make(chan error, 1)
	go func() {
		_, err := workertest.Tool(directory, "workspace", messageChild, json.RawMessage(`{"action":"search","query":"app"}`), services)
		secondResult <- err
	}()
	select {
	case <-secondWaiting:
	case <-time.After(5 * time.Second):
		t.Fatal("second original call did not reach the admission window")
	}
	close(finishFirst)
	if firstErr, secondErr := <-firstResult, <-secondResult; firstErr != nil || secondErr != nil {
		t.Fatal("original concurrent calls failed", firstErr, secondErr)
	}
	var context struct{ Facts []map[string]any }
	if err := readNativeFactsSnapshot(directory, &context); err != nil {
		t.Fatal(err)
	}
	published, err := os.ReadFile(filepath.Join(filepath.Dir(directory), "tool-facts.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var originalFacts []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(published), []byte{'\n'}) {
		var fact map[string]any
		if err := json.Unmarshal(line, &fact); err != nil {
			t.Fatal(err)
		}
		originalFacts = append(originalFacts, fact)
	}
	if len(originalFacts) < 2 || !reflect.DeepEqual(context.Facts, originalFacts) {
		t.Fatal("parallel recordings changed published facts", len(context.Facts), len(originalFacts))
	}
	calls, err := os.ReadFile(filepath.Join(directory, "native-tool-calls.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(calls, []byte{'\n'}) != 2 || !bytes.Contains(calls, []byte(`"action":"list"`)) || !bytes.Contains(calls, []byte(`"query":"app"`)) {
		t.Fatal("actual original calls or input identities were lost", string(calls))
	}
}

func TestHostWorkerEvidenceRecordingSurvivesOriginalTaskClosure(t *testing.T) {
	requireEndToEnd(t)
	for _, boundary := range []string{"abort", "terminal"} {
		t.Run(boundary, func(t *testing.T) {
			f, material, directory, _, operation := messageHostWorker(t)
			issued, err := readWorkerMaterial(material)
			if err != nil {
				t.Fatal(err)
			}
			services := messageServices(f)
			arguments := json.RawMessage(`{"action":"list"}`)
			if _, err := workertest.Tool(directory, "workspace", messageChild, arguments, services); err != nil {
				t.Fatal("original tool call failed", err)
			}
			if boundary == "abort" {
				request, err := f.PrepareControl(ControlInput{Request: workflow.ControlAbort})
				if err != nil {
					t.Fatal(err)
				}
				request.Event.Request.Adoption = nil
				_, current, err := f.SubmitUserControl(host.Call{}, request, func(any) error { return nil })
				if err != nil {
					t.Fatal(err)
				}
				decision, err := f.PrepareControl(ControlInput{Ask: askPosition(t, current, workflow.ControlAbort), Choice: "abort", Reason: "Cancel the original fixture execution"})
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := f.SubmitUserControl(host.Call{}, decision, func(any) error { return nil }); err != nil {
					t.Fatal(err)
				}
			} else {
				operation, err := fixtureExecution(t, f, material.ActionID)
				if err != nil {
					t.Fatal(err)
				}
				ended := fixtureExecutionFact(t, f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, "original-execution-ended")
				if _, _, err := f.Submit(ended); err != nil {
					t.Fatal(err)
				}
			}
			reopened, err := f.dependencies.Open(f.root, f.runID)
			if err != nil {
				t.Fatal(err)
			}
			var request map[string]any
			if err := readCheckDocument(filepath.Join(directory, "native-request.json"), &request); err != nil {
				t.Fatal(err)
			}
			tools := nativeToolDeclarations(t, directory, messageServices(reopened))
			format, err := worker.ResultSchema(issued.Input)
			if err != nil {
				t.Fatal(err)
			}
			if request["prompt"] != fixturePrompt(t, operation, issued) || !jsonValuesEqual(tools[1]["inputSchema"], format) {
				t.Fatal("closed execution lost its original prompt and tools on reopen")
			}
			if access, err := reopened.dependencies.AdmitWorkspaceExecution(directory, request); err == nil {
				access.Release()
				t.Fatal("evidence recording granted new execution after closure")
			}
			proof, refusal := proofcodec.FileProof(filepath.Join(directory, "native-request.json"))
			if refusal != "" {
				t.Fatal(refusal)
			}
			access, err := reopened.dependencies.WorkerEvidenceWindow(directory, proof.SHA256, false)
			if err != nil {
				t.Fatal("closed task lost its original evidence window", err)
			}
			original, current, contextErr := access.Context()
			calls, err := os.ReadFile(filepath.Join(directory, "native-tool-calls.jsonl"))
			access.Release()
			if contextErr != nil || current != nil || !reflect.DeepEqual(original, issued) {
				t.Fatal("evidence-only read changed the signed material or projected current work", contextErr)
			}
			if err != nil || !bytes.Contains(calls, []byte(`"action":"list"`)) || !bytes.Contains(calls, []byte(`"isError":false`)) {
				t.Fatal("the actual original result was not retained", err, string(calls))
			}
		})
	}
}

func TestWorkerEvidenceWindowRejectsForeignJobAndRequest(t *testing.T) {
	requireEndToEnd(t)
	f, _, directory, _, _ := messageHostWorker(t)
	proof, refusal := proofcodec.FileProof(filepath.Join(directory, "native-request.json"))
	if refusal != "" {
		t.Fatal(refusal)
	}
	foreign := t.TempDir()
	request, err := os.ReadFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(foreign, "native-request.json"), request, 0600); err != nil {
		t.Fatal(err)
	}
	for _, input := range []struct{ directory, digest string }{{foreign, proof.SHA256}, {directory, strings.Repeat("0", 64)}} {
		if access, err := f.dependencies.WorkerEvidenceWindow(input.directory, input.digest, false); err == nil {
			access.Release()
			t.Fatal("foreign original job or request acquired the evidence window")
		}
	}
	access, err := f.dependencies.WorkerEvidenceWindow(directory, proof.SHA256, false)
	if err != nil {
		t.Fatal("rejected evidence left the original window unavailable", err)
	}
	access.Release()
}

func TestHostMessagesKeepOriginalReadAndDeliveryAcrossReplacement(t *testing.T) {
	requireEndToEnd(t)
	f, material, directory, path, _ := messageHostWorker(t)
	invocation, err := f.readNativeWorkerInvocation(directory)
	if err != nil {
		t.Fatal(err)
	}
	operation, err := f.ExecutionOperation(invocation.binding.Execution)
	if err != nil {
		t.Fatal(err)
	}
	var reference host.Invocation
	if err := json.Unmarshal(operation.Reference.Payload, &reference); err != nil {
		t.Fatal(err)
	}
	first, err := f.QueueWorkerMessage(1, "Original read text")
	if err != nil {
		t.Fatal(err)
	}
	page := callHostMessage(t, f, directory, map[string]any{"action": "message", "entry": 1})
	second, err := f.QueueWorkerMessage(1, "Unread text remains for the same original duty")
	if err != nil {
		t.Fatal(err)
	}
	originalDeliveries := map[string]workflow.TaskMessage{}
	for _, status := range []string{"ACCEPTED", "UNKNOWN"} {
		message, err := f.QueueWorkerMessage(1, "Original unread "+status+" text")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.engine.ClaimTaskMessage(operation.Ref, runstate.Observation{}, false, message.ID, nil); err != nil {
			t.Fatal(err)
		}
		sending := operation
		sending.Kind, sending.MessageID, sending.Message = workflow.ExecutionSend, message.ID, message.Text
		var fact workflow.ExecutionObservation
		if status == "ACCEPTED" {
			source, _ := json.Marshal(map[string]any{"method": "send_message", "arguments": map[string]any{"target": reference.AgentPath, "message": message.Text}, "returned": true, "result": ""})
			fact = workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest, Reference: operation.Reference, Kind: workflow.ExecutionMessageAccepted, MessageID: message.ID, Source: string(source)}
		} else {
			fact = harness.ExecutionOperationErrorFact(sending, errors.New("original message acknowledgement unavailable"))
		}
		if _, err := observeExecution(f, context.Background(), Session{ObserveOnly: true}, operation.Ref, fact, host.Call{Provider: operation.Provider, Session: operation.Parent}); err != nil {
			t.Fatal(err)
		}
		original, _ := f.engine.Load()
		originalDeliveries[message.ID] = original.State.TaskMessages[message.ID]
		if actual := original.State.TaskMessages[message.ID]; actual.Status != status || actual.Read {
			t.Fatal("native send outcome was mistaken for read", actual)
		}
	}
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "turn_aborted", "turn_id": messageTurn, "reason": "interrupted"})
	recordedHostWorker(t, f, operation, reference)
	replacement, err := fixtureExecution(t, f, material.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	next := codexWorkerSource(t, replacement, "44444444-dddd-4444-8444-444444444444", "replacement-turn")
	recordedHostWorker(t, f, replacement, next)
	invoke := func(args any) (map[string]any, error) {
		body, _ := json.Marshal(args)
		result, err := workertest.Tool(replacement.Directory, "workspace", next.Session, body, messageServices(f))
		if err != nil {
			return nil, err
		}
		return result.(map[string]any), nil
	}
	original, err := invoke(map[string]any{"action": "message", "entry": 1})
	if err != nil || strings.Join(original["lines"].([]string), "") != first.Text || original["historical"] != true {
		t.Fatal("replacement lost original read-only message context", original, err)
	}
	if _, err := invoke(map[string]any{"action": "message", "read": page["read"]}); err == nil {
		t.Fatal("replacement acknowledged the original recipient's read")
	}
	for entry, status := range []string{"ACCEPTED", "UNKNOWN"} {
		page, err := invoke(map[string]any{"action": "message", "entry": entry + 3})
		if err != nil || strings.Join(page["lines"].([]string), "") != "Original unread "+status+" text" {
			t.Fatal("replacement lost unread native delivery", status, err)
		}
	}
	unread, err := invoke(map[string]any{"action": "message", "entry": 2})
	if err != nil || strings.Join(unread["lines"].([]string), "") != second.Text {
		t.Fatal("replacement lost unread original text", err)
	}
	snapshot, _ := f.engine.Load()
	if snapshot.State.TaskMessages[first.ID].Execution != operation.Ref || !snapshot.State.TaskMessages[first.ID].Read || snapshot.State.TaskMessages[second.ID].Execution != replacement.Ref || !snapshot.State.TaskMessages[second.ID].Read || len(snapshot.State.TaskMessages[second.ID].Deliveries) != 1 {
		t.Fatal("replacement changed original delivery ownership or lost history")
	}
	for id, original := range originalDeliveries {
		actual := snapshot.State.TaskMessages[id]
		if actual.Execution != replacement.Ref || !actual.Read || actual.Text != original.Text || len(actual.Deliveries) != 1 {
			t.Fatal("unread replacement lost original text or exact recipient", actual)
		}
		delivery := actual.Deliveries[0]
		if delivery.Execution != original.Execution || delivery.Status != original.Status || delivery.Read != original.Read || delivery.Source != original.Source || delivery.DeliveryID != original.DeliveryID || delivery.Reason != original.Reason {
			t.Fatal("replacement changed original native acceptance evidence", delivery, original)
		}
	}

}

func TestSupplementarySourceReachesManagedEditsAndFrozenDevelopmentCandidate(t *testing.T) {
	requireEndToEnd(t)
	if testkit.RunNativePackageTest(t) {
		return
	}
	exerciseSupplementarySourceCandidate(t, false)
}

func TestSavedPayloadReachesManagedEditsAndFrozenDevelopmentCandidate(t *testing.T) {
	requireEndToEnd(t)
	if testkit.RunNativePackageTest(t) {
		return
	}
	exerciseSupplementarySourceCandidate(t, true)
}

func exerciseSupplementarySourceCandidate(t *testing.T, referenced bool) {
	f, root, product := hostWorkerFacade(t, messageParent)
	for _, arguments := range [][]string{{"config", "user.name", "Supplementary Source Fixture"}, {"config", "user.email", "supplementary@example.invalid"}} {
		if _, err := (vcs.ExecRunner{}).Run(root, "git", arguments...); err != nil {
			t.Fatal(err)
		}
	}
	material, err := readWorkerMaterial(product)
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{t: t, f: f, run: run, revision: material.Input.RequirementDocument.ContentDigest, provider: "codex", git: vcs.New(root, nil)}
	plan := commandPlan()
	plan.Batches[0].Artifacts = []string{"app.go", "helper.go"}
	plan.Batches[0].Checks = []developmentplan.DevelopmentCheck{{ID: "project-build", Purpose: developmentplan.CheckFullBuild, Command: `go build -o "` + filepath.ToSlash(filepath.Join(t.TempDir(), "command.exe")) + `" app.go helper.go`}}
	passPreDevelopmentReviews(t, d, plan)

	d.confirmRoute(routeDecisionForGates(nil))
	d.drive()
	action, input := planBatchAction(d, "command")
	ref := d.run.WorkerMaterials[action]
	issued, err := readWorkerMaterial(ref)
	if err != nil || issued.ReadOnly {
		t.Fatal("expected the original writable development action", err)
	}
	workspace := input.Workspace.Path
	if _, err := os.Stat(filepath.Join(workspace, "helper.go")); !os.IsNotExist(err) {
		t.Fatal("fixture source was already present in the original worker", err)
	}
	operation, err := fixtureExecution(t, f, ref.ActionID, messageControllerSession(t, d))
	if err != nil {
		t.Fatal(err)
	}
	reference := codexWorkerSource(t, operation, messageChild, messageTurn)
	recordedHostWorker(t, f, operation, reference)
	directory, path := operation.Directory, reference.Transcript
	originalRequest, _ := os.ReadFile(filepath.Join(directory, "native-request.json"))
	originalMaterial, _ := os.ReadFile(ref.Path)
	helperSource := "package main\n\nfunc run() string { return \"supplementary\" }\n"
	payload, position := savedWorkerText(t, f, ref, []byte(helperSource))
	bytesOfPayload, err := os.ReadFile(payload)
	if err != nil {
		t.Fatal(err)
	}
	var message workflow.TaskMessage
	if referenced {
		message, err = f.QueueWorkerPayloadReference(workerNumberForAction(d.run, action), position)
	} else {
		message, err = f.QueueWorkerMessage(workerNumberForAction(d.run, action), string(bytesOfPayload))
	}
	if err != nil {
		t.Fatal(err)
	}
	page := callHostMessage(t, f, directory, map[string]any{"action": "message", "entry": 1})
	messageRead := page["read"].(int)
	callHostMessage(t, f, directory, map[string]any{"action": "message", "read": messageRead})
	if referenced {
		page = callHostMessage(t, f, directory, map[string]any{"action": "payload", "read": messageRead})
	}
	if _, err := workertest.Tool(directory, "workspace", messageChild, json.RawMessage(fmt.Sprintf(`{"action":"replace","read":%d,"from":1,"to":1,"content":"invalid"}`, messageRead)), messageServices(f)); err == nil {
		t.Fatal("supplementary semantic read gained physical source authority")
	}
	callHostMessage(t, f, directory, map[string]any{"action": "create", "name": "helper.go", "content": strings.Join(page["lines"].([]string), "")})
	listing := callHostMessage(t, f, directory, map[string]any{"action": "list"})
	var entries []struct {
		Entry int
		Name  string
	}
	body, _ := json.Marshal(listing["entries"])
	if err := json.Unmarshal(body, &entries); err != nil {
		t.Fatal(err)
	}
	entry := 0
	for _, candidate := range entries {
		if candidate.Name == "app.go" {
			entry = candidate.Entry
		}
	}
	if entry == 0 {
		t.Fatal("the target must come from the original workspace listing", listing)
	}
	target := callHostMessage(t, f, directory, map[string]any{"action": "read", "listing": listing["listing"], "entry": entry})
	appSource := "package main\n\nfunc main() { println(run()) }\n"
	callHostMessage(t, f, directory, map[string]any{"action": "replace", "read": target["read"], "from": 1, "to": len(target["lines"].([]string)), "content": appSource})
	answer, err := json.Marshal(worker.Development{Summary: "Implemented the command using original supplementary source", Completion: &worker.Completion{DoD: []string{"The command uses the provided helper source"}, Handoff: "Managed helper creation and command replacement are ready for the original build", Requirements: []string{"The public command calls the supplied helper"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workertest.Tool(directory, "submit", messageChild, answer, messageServices(f)); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "task_complete", "turn_id": messageTurn})
	recordedHostWorker(t, f, operation, reference)
	if _, err := f.Drive(); err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	result := snapshot.State.Results[action]
	for _, path := range []string{"app.go", "helper.go"} {
		writers := snapshot.State.WorkspaceWrites[vcs.CanonicalPath(filepath.Join(root, path))]
		if !slices.Contains(writers, workflow.WorkspaceWriter{Session: messageChild, ActionID: action, Developer: true}) {
			t.Fatalf("managed source %s has no original native writer: %+v", path, writers)
		}
	}
	if result.Validation == nil || result.Validation.Development == nil || !slices.Equal(result.Validation.Development.Paths, []string{"app.go", "helper.go"}) || !snapshot.State.TaskMessages[message.ID].Read || snapshot.State.TaskMessages[message.ID].Status != "SENDING" {
		t.Fatal("managed source effects did not reach original DevelopmentEvidence.Paths", result.Validation)
	}
	frozen := false
	for _, receipt := range snapshot.State.HostActionReceipts {
		if receipt.AdapterOperation != "op.candidate" || receipt.Status != workflow.HostActionStatusExecuted {
			continue
		}
		var candidate workflow.CandidateEvidence
		if err := decodeReceiptEvidence(receipt, &candidate); err != nil {
			t.Fatal(err)
		}
		content, err := (vcs.ExecRunner{}).RunRaw(root, "git", nil, "show", candidate.Identity+":helper.go")
		if err == nil && string(content) == helperSource {
			appContent, err := (vcs.ExecRunner{}).RunRaw(root, "git", nil, "show", candidate.Identity+":app.go")
			if err != nil || string(appContent) != appSource || !slices.Contains(candidate.Paths, "helper.go") {
				t.Fatal("frozen candidate lost managed target source", appContent, err)
			}
			frozen = true
		}
	}
	if !frozen {
		t.Fatal("original candidate owner did not freeze the supplementary managed source")
	}
	requestAfter, _ := os.ReadFile(filepath.Join(directory, "native-request.json"))
	materialAfter, _ := os.ReadFile(ref.Path)
	if !bytes.Equal(originalRequest, requestAfter) || !bytes.Equal(originalMaterial, materialAfter) {
		t.Fatal("supplementary source rewrote the original input or request")
	}
	if !vcs.SamePath(root, workspace) {
		t.Fatal("single-workspace development did not use the project root")
	}
	if body, err := os.ReadFile(filepath.Join(root, "helper.go")); err != nil || string(body) != helperSource {
		t.Fatal("managed delivery lost the supplementary source", err)
	}
	// The development check launched by the drive owns files in the project;
	// it settles before the project is removed.
	d.drive()
}

// supplementaryText is a selected original text file, or a generated
// multi-page text with long and non-ASCII lines when none is selected.
func supplementaryText(t *testing.T) []byte {
	t.Helper()
	if path := os.Getenv("FORMAL_GATES_SUPPLEMENTARY_TEXT"); path != "" {
		original, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return original
	}
	var text strings.Builder
	for line := 1; line <= 900; line++ {
		fmt.Fprintf(&text, "第 %d 行 supplementary material %s\n", line, strings.Repeat("·", line%40))
	}
	return []byte(text.String())
}

func readNativeFactsSnapshot(directory string, target any) error {
	body, err := os.ReadFile(filepath.Join(directory, "native-tool-context.json"))
	if err != nil {
		return err
	}
	var metadata struct {
		Action     string
		FactCount  int
		FactDigest string
	}
	if err := json.Unmarshal(body, &metadata); err != nil {
		return err
	}
	path := filepath.Join(directory, "tool-facts.jsonl")
	if metadata.Action != "" {
		path = filepath.Join(filepath.Dir(directory), "tool-facts.jsonl")
	}
	body, err = os.ReadFile(path)
	if err != nil {
		return err
	}
	lines := bytes.SplitAfter(body, []byte{'\n'})
	if metadata.FactCount > len(lines) {
		return fmt.Errorf("fact snapshot is incomplete")
	}
	prefix := bytes.Join(lines[:metadata.FactCount], nil)
	sum := sha256.Sum256(prefix)
	if hex.EncodeToString(sum[:]) != metadata.FactDigest {
		return fmt.Errorf("fact snapshot proof differs")
	}
	facts := []json.RawMessage{}
	for _, line := range lines[:metadata.FactCount] {
		facts = append(facts, json.RawMessage(bytes.TrimSpace(line)))
	}
	body, err = json.Marshal(map[string]any{"facts": facts})
	if err != nil {
		return err
	}
	return json.Unmarshal(body, target)
}
