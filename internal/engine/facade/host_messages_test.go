package facade

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/runtime"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/harness"
)

const messageParent = "11111111-aaaa-4111-8111-111111111111"
const messageChild = "22222222-bbbb-4222-8222-222222222222"
const messageTurn = "33333333-cccc-4333-8333-333333333333"

func messageHostWorker(t *testing.T) (*Facade, WorkerMaterial, string, string, string) {
	t.Helper()
	f, _, material := hostWorkerFacade(t, messageParent)
	home := t.TempDir()
	path := writeHostWorkerRollout(t, home, messageChild, messageParent, messageTurn, "worker-model", "high")
	recordedHostWorker(t, f, material, "", messageChild, home)
	directory, err := f.ClaimHostWorker(material, "", messageChild, home, "")
	if err != nil {
		t.Fatal(err)
	}
	return f, material, directory, path, home
}

func messageServices() harness.ExecutionServices {
	return harness.ExecutionServices{Admit: AdmitExecution, AdmitWorkspace: AdmitWorkspaceExecution, Messages: NativeTaskMessages, ReceiptMessage: RecordNativeMessage, EvidenceWindow: WorkerEvidenceWindow, Payload: NativeMessagePayload}
}

func callHostMessage(t *testing.T, directory string, arguments any) map[string]any {
	t.Helper()
	body, err := json.Marshal(arguments)
	if err != nil {
		t.Fatal(err)
	}
	value, err := harness.InvokeHostWorkerTool(directory, "workspace", messageChild, body, messageServices())
	if err != nil {
		t.Fatal(err)
	}
	return value.(map[string]any)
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
	text := strings.Repeat("冻结维护差异：原文和空格  \r\n", 245)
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
	if _, err := harness.HostWorkerMessageIndex(directory, messageChild, messageServices()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(directory), "tool-facts.jsonl")); !os.IsNotExist(err) {
		t.Fatal("claim index published delivery or business facts", err)
	}
	index := callHostMessage(t, directory, map[string]any{"action": "message"})
	if len(index["messages"].([]map[string]any)) != 2 {
		t.Fatal("original message index missing", index)
	}
	queued, _ := f.engine.Load()
	if queued.State.TaskMessages[first.ID].Status != "PENDING" || queued.State.TaskMessages[second.ID].Status != "PENDING" {
		t.Fatal("index acknowledged text without delivery")
	}
	for _, invalid := range []string{`{"action":"message","entry":3}`, `{"action":"message","entry":1,"to":246}`, `{"action":"message","read":1}`, `{"action":"message","query":"external-file"}`} {
		if _, err := harness.InvokeHostWorkerTool(directory, "workspace", messageChild, json.RawMessage(invalid), messageServices()); err == nil {
			t.Fatal("unpublished entry, read or range accepted", invalid)
		}
	}
	if _, err := harness.InvokeHostWorkerTool(directory, "workspace", messageParent, json.RawMessage(`{"action":"message"}`), messageServices()); err == nil {
		t.Fatal("parent acquired the original child's messages")
	}
	page := callHostMessage(t, directory, map[string]any{"action": "message", "entry": 2})
	if strings.Join(page["lines"].([]string), "") != second.Text {
		t.Fatal("original supplementary bytes changed", page)
	}
	read := page["read"].(int)
	reading, _ := f.engine.Load()
	if reading.State.TaskMessages[second.ID].Status != "SENDING" || reading.State.TaskMessages[first.ID].Status != "PENDING" {
		t.Fatal("selected message claimed other text or falsely acknowledged delivery")
	}
	callHostMessage(t, directory, map[string]any{"action": "message", "read": read})
	acknowledged, _ := f.engine.Load()
	callHostMessage(t, directory, map[string]any{"action": "message", "read": read})
	repeated, _ := f.engine.Load()
	if repeated.Revision != acknowledged.Revision || repeated.State.TaskMessages[second.ID].Status != "ACCEPTED" {
		t.Fatal("duplicate acknowledgement changed authoritative state")
	}
	page = callHostMessage(t, directory, map[string]any{"action": "message", "entry": 1})
	if page["from"] != 1 || page["to"] != 120 || strings.Join(page["lines"].([]string), "") != strings.Repeat("冻结维护差异：原文和空格  \r\n", 120) {
		t.Fatal("original text was not paged losslessly", page)
	}
	read = page["read"].(int)
	whole := callHostMessage(t, directory, map[string]any{"action": "message", "entry": 1, "to": 245})
	if strings.Join(whole["lines"].([]string), "") != text || whole["read"] != read {
		t.Fatal("explicit original range did not retain full original text and read identity")
	}
	f, err = Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	callHostMessage(t, directory, map[string]any{"action": "message"})
	interrupted, _ := f.engine.Load()
	if interrupted.State.TaskMessages[first.ID].Status != "SENDING" {
		t.Fatal("reopen resent or acknowledged uncertain delivery")
	}
	page = callHostMessage(t, directory, map[string]any{"action": "message", "entry": 1, "from": 241})
	if page["to"] != 245 || len(page["lines"].([]string)) != 5 || page["read"] != read {
		t.Fatal("later original page unavailable after reopen", page)
	}
	callHostMessage(t, directory, map[string]any{"action": "message", "read": read})
	after, _ := f.engine.Load()
	if after.State.TaskMessages[first.ID].Text != text || after.State.TaskMessages[first.ID].Status != "ACCEPTED" || !reflect.DeepEqual(before.State.PendingActions, after.State.PendingActions) || !reflect.DeepEqual(before.State.Attempts, after.State.Attempts) || !reflect.DeepEqual(before.State.Guard, after.State.Guard) {
		t.Fatal("message delivery changed text, original duty or budgets")
	}
	if _, err := harness.InvokeHostWorkerTool(directory, "workspace", messageChild, json.RawMessage(fmt.Sprintf(`{"action":"replace","read":%d,"from":1,"to":1,"content":"source"}`, read)), messageServices()); err == nil {
		t.Fatal("semantic message read became physical edit authority")
	}
	if _, err := NativeTaskMessages(directory, messageParent, 0); err == nil {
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
	var received []byte
	read := 0
	for from := 1; ; {
		page := callHostMessage(t, directory, map[string]any{"action": "message", "entry": 1, "from": from})
		if read == 0 {
			read = page["read"].(int)
		} else if page["read"] != read {
			t.Fatal("later pages duplicated original full-text evidence")
		}
		received = append(received, []byte(strings.Join(page["lines"].([]string), ""))...)
		if page["to"] == page["totalLines"] {
			break
		}
		from = page["to"].(int) + 1
	}
	if !bytes.Equal(received, original) {
		t.Fatal("selected original source material lost bytes across pages")
	}
	callHostMessage(t, directory, map[string]any{"action": "message", "read": read})
	snapshot, err := f.engine.Load()
	if err != nil || snapshot.State.TaskMessages[message.ID].Status != "ACCEPTED" {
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
	if _, err := harness.HostWorkerMessageIndex(directory, messageChild, messageServices()); err != nil {
		t.Fatal(err)
	}
	timings["index"] = float64(time.Since(start).Microseconds()) / 1000
	start = time.Now()
	first := callHostMessage(t, directory, map[string]any{"action": "message", "entry": 1})
	timings["firstPage"] = float64(time.Since(start).Microseconds()) / 1000
	factsPath := filepath.Join(filepath.Dir(directory), "tool-facts.jsonl")
	firstFacts, err := os.ReadFile(factsPath)
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	second := callHostMessage(t, directory, map[string]any{"action": "message", "entry": 1, "from": 121})
	timings["secondPage"] = float64(time.Since(start).Microseconds()) / 1000
	secondFacts, err := os.ReadFile(factsPath)
	if err != nil || !bytes.Equal(firstFacts, secondFacts) || second["read"] != first["read"] {
		t.Fatal("later pages duplicated original material evidence", err)
	}
	start = time.Now()
	complete := callHostMessage(t, directory, map[string]any{"action": "message", "entry": 1, "to": first["totalLines"]})
	timings["completeOriginalRange"] = float64(time.Since(start).Microseconds()) / 1000
	if strings.Join(complete["lines"].([]string), "") != string(original) || complete["read"] != first["read"] {
		t.Fatal("explicit full range changed original text or its delivery identity")
	}
	if output := os.Getenv("FORMAL_GATES_SUPPLEMENTARY_RESPONSE"); output != "" {
		response, err := json.Marshal(complete)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(output, response, 0600); err != nil {
			t.Fatal(err)
		}
	}
	start = time.Now()
	callHostMessage(t, directory, map[string]any{"action": "message", "read": first["read"]})
	timings["acknowledge"] = float64(time.Since(start).Microseconds()) / 1000
	start = time.Now()
	callHostMessage(t, directory, map[string]any{"action": "list"})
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
	page := callHostMessage(t, directory, map[string]any{"action": "message", "entry": 1})
	read := page["read"].(int)
	start := make(chan struct{})
	failures := make(chan error, 3)
	var group sync.WaitGroup
	for _, arguments := range []string{`{"action":"message","entry":1}`, fmt.Sprintf(`{"action":"message","read":%d}`, read)} {
		group.Add(1)
		go func(arguments string) {
			defer group.Done()
			<-start
			_, err := harness.InvokeHostWorkerTool(directory, "workspace", messageChild, json.RawMessage(arguments), messageServices())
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
	if len(snapshot.State.TaskMessages) != 2 || snapshot.State.TaskMessages[first.ID].Status != "ACCEPTED" {
		t.Fatal("parallel queue/read/ack lost original delivery")
	}
}

func TestHostWorkerRecordingKeepsNewerFactsWhenOriginalCallFinishesLater(t *testing.T) {
	requireEndToEnd(t)
	_, _, directory, _, _ := messageHostWorker(t)
	services := messageServices()
	firstIndexed := make(chan struct{})
	finishFirst := make(chan struct{})
	firstResult := make(chan error, 1)
	var indexes atomic.Int32
	services.Messages = func(directory, identity string, entry int) ([]protocol.TaskMessage, error) {
		if entry == 0 && indexes.Add(1) == 1 {
			close(firstIndexed)
			<-finishFirst
		}
		return NativeTaskMessages(directory, identity, entry)
	}
	go func() {
		_, err := harness.InvokeHostWorkerTool(directory, "workspace", messageChild, json.RawMessage(`{"action":"list"}`), services)
		firstResult <- err
	}()
	select {
	case <-firstIndexed:
	case <-time.After(5 * time.Second):
		t.Fatal("original first call did not publish its facts before metadata")
	}
	_, secondErr := harness.InvokeHostWorkerTool(directory, "workspace", messageChild, json.RawMessage(`{"action":"search","query":"app"}`), services)
	close(finishFirst)
	if firstErr := <-firstResult; firstErr != nil || secondErr != nil {
		t.Fatal("original concurrent calls failed", firstErr, secondErr)
	}
	var context struct{ Facts []map[string]any }
	if err := readCheckDocument(filepath.Join(directory, "native-tool-context.json"), &context); err != nil {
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
		t.Fatal("late original recording overwrote newer published facts", len(context.Facts), len(originalFacts))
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
			f, material, directory, _, _ := messageHostWorker(t)
			issued, err := readWorkerMaterial(material)
			if err != nil {
				t.Fatal(err)
			}
			services := messageServices()
			var closeOnce sync.Once
			services.Messages = func(directory, identity string, entry int) ([]protocol.TaskMessage, error) {
				messages, err := NativeTaskMessages(directory, identity, entry)
				if err != nil {
					return nil, err
				}
				closeOnce.Do(func() {
					if boundary == "abort" {
						request, prepareErr := f.PrepareControl(ControlInput{Request: protocol.ControlAbort})
						if prepareErr != nil {
							err = prepareErr
							return
						}
						var current Run
						_, current, err = f.SubmitUserControl(request, func(any) error { return nil })
						if err != nil {
							return
						}
						decision, prepareErr := f.PrepareControl(ControlInput{Ask: askPosition(t, current, protocol.ControlAbort), Choice: "abort", Reason: "Cancel the original fixture execution"})
						if prepareErr != nil {
							err = prepareErr
							return
						}
						_, _, err = f.SubmitUserControl(decision, func(any) error { return nil })
					} else {
						ended, prepareErr := protocol.NewTaskEvent("original-task-ended", issued.Input.Pending.Task, issued.Input.Pending.AttemptID, runtime.TaskTerminal)
						if prepareErr != nil {
							err = prepareErr
							return
						}
						_, _, err = f.Submit(ended)
					}
				})
				return messages, err
			}
			if _, err := harness.InvokeHostWorkerTool(directory, "workspace", messageChild, json.RawMessage(`{"action":"list"}`), services); err != nil {
				t.Fatal("an original completed API call lost its evidence after closure", err)
			}
			var request map[string]any
			if err := readCheckDocument(filepath.Join(directory, "native-request.json"), &request); err != nil {
				t.Fatal(err)
			}
			if release, err := AdmitExecution(directory, request); err == nil {
				release()
				t.Fatal("evidence recording granted new execution after closure")
			}
			calls, err := os.ReadFile(filepath.Join(directory, "native-tool-calls.jsonl"))
			if err != nil || !bytes.Contains(calls, []byte(`"action":"list"`)) || !bytes.Contains(calls, []byte(`"isError":false`)) {
				t.Fatal("the actual original result was not retained", err, string(calls))
			}
		})
	}
}

func TestWorkerEvidenceWindowRejectsForeignJobAndRequest(t *testing.T) {
	requireEndToEnd(t)
	_, _, directory, _, _ := messageHostWorker(t)
	proof, refusal := harness.FileProof(filepath.Join(directory, "native-request.json"))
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
		if release, err := WorkerEvidenceWindow(input.directory, input.digest); err == nil {
			release()
			t.Fatal("foreign original job or request acquired the evidence window")
		}
	}
	release, err := WorkerEvidenceWindow(directory, proof.SHA256)
	if err != nil {
		t.Fatal("rejected evidence left the original window unavailable", err)
	}
	release()
}

func TestHostMessagesUseOriginalSignedContinuationAndRetainUnknownDelivery(t *testing.T) {
	requireEndToEnd(t)
	f, material, directory, path, home := messageHostWorker(t)
	first, err := f.QueueWorkerMessage(1, "Retain delivery across original signed recovery")
	if err != nil {
		t.Fatal(err)
	}
	page := callHostMessage(t, directory, map[string]any{"action": "message", "entry": 1})
	read := page["read"].(int)
	second, err := f.QueueWorkerMessage(1, "Queued supplementary source for the same original worker")
	if err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "turn_aborted", "turn_id": messageTurn, "reason": "interrupted"})
	if _, err := harness.InvokeHostWorkerTool(directory, "workspace", messageChild, json.RawMessage(`{"action":"message","entry":2}`), messageServices()); err == nil {
		t.Fatal("terminated turn consumed queued text")
	}
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := f.PrepareControl(ControlInput{Ask: askPosition(t, run, protocol.ControlRecovery), Choice: "resume", Reason: "Continue the original interrupted child"})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = submitControlWithHost(t, f, candidate)
	if err != nil {
		t.Fatal(err)
	}
	resume := ""
	for _, intent := range run.AdapterIntents {
		if intent.Resume != nil && intent.Resume.Identity == messageChild {
			resume = intent.ActionID
		}
	}
	if resume == "" {
		t.Fatal("recovery did not issue an original same-child continuation")
	}
	const continued = "44444444-dddd-4444-8444-444444444444"
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "task_started", "turn_id": continued})
	appendHostWorkerRecord(t, path, "turn_context", map[string]any{"turn_id": continued, "model": "worker-model", "effort": "high"})
	_, _, nextDirectory, current, err := f.WorkerExecutionRequest(material, resume)
	if err != nil {
		t.Fatal(err)
	}
	recordedHostWorker(t, f, current, resume, messageChild, home)
	if _, err := f.ClaimHostWorker(current, resume, messageChild, home, ""); err != nil {
		t.Fatal(err)
	}
	callHostMessage(t, nextDirectory, map[string]any{"action": "message"})
	snapshot, _ := f.engine.Load()
	if snapshot.State.TaskMessages[first.ID].Status != "SENDING" || snapshot.State.TaskMessages[second.ID].Status != "PENDING" {
		t.Fatal("continuation automatically resent uncertain text or claimed its menu")
	}
	callHostMessage(t, nextDirectory, map[string]any{"action": "message", "read": read})
	page = callHostMessage(t, nextDirectory, map[string]any{"action": "message", "entry": 2})
	callHostMessage(t, nextDirectory, map[string]any{"action": "message", "read": page["read"]})
	snapshot, _ = f.engine.Load()
	if snapshot.State.TaskMessages[first.ID].Status != "ACCEPTED" || snapshot.State.TaskMessages[second.ID].Status != "ACCEPTED" {
		t.Fatal("original continuation lost message delivery ownership")
	}
}

func TestSupplementarySourceReachesManagedEditsAndFrozenDevelopmentCandidate(t *testing.T) {
	requireEndToEnd(t)
	exerciseSupplementarySourceCandidate(t, false)
}

func TestSavedPayloadReachesManagedEditsAndFrozenDevelopmentCandidate(t *testing.T) {
	requireEndToEnd(t)
	exerciseSupplementarySourceCandidate(t, true)
}

func exerciseSupplementarySourceCandidate(t *testing.T, referenced bool) {
	previous := NativeSourceVerifier
	NativeSourceVerifier = func(provider, directory string, source map[string]any) ([]byte, string, string, error) {
		if source["source"] == "host" {
			return harness.NativeResultEvidence(provider, directory, source)
		}
		return previous(provider, directory, source)
	}
	t.Cleanup(func() { NativeSourceVerifier = previous })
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
	plan.Batches[0].Checks = []protocol.DevelopmentCheck{{ID: "project-build", Purpose: protocol.CheckFullBuild, Command: `go build -o "` + filepath.ToSlash(filepath.Join(t.TempDir(), "command.exe")) + `" app.go helper.go`}}
	passPreDevelopmentReviews(t, d, plan)
	d.control(protocol.ControlConfirmTopology, "no-split", protocol.ReviewDecisionPayload{Topology: &protocol.TopologyDecision{Decision: "no-split", Note: "One command source contract"}})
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
	home := t.TempDir()
	choice := issued.Input.Execution
	model, effort := choice.Model, choice.ReasoningEffort
	if model == "" {
		model = "worker-model"
	}
	if effort == "" {
		effort = "high"
	}
	path := writeHostWorkerRollout(t, home, messageChild, messageParent, messageTurn, model, effort)
	recordedHostWorker(t, f, ref, "", messageChild, home)
	directory, err := f.ClaimHostWorker(ref, "", messageChild, home, "")
	if err != nil {
		t.Fatal(err)
	}
	originalRequest, _ := os.ReadFile(filepath.Join(directory, "native-request.json"))
	originalMaterial, _ := os.ReadFile(ref.Path)
	helperSource := "package main\n\nfunc run() string { return \"supplementary\" }\n"
	payload, position := savedWorkerText(t, f, ref, []byte(helperSource))
	bytesOfPayload, err := os.ReadFile(payload)
	if err != nil {
		t.Fatal(err)
	}
	var message protocol.TaskMessage
	if referenced {
		message, err = f.QueueWorkerPayloadReference(workerNumberForAction(d.run, action), position)
	} else {
		message, err = f.QueueWorkerMessage(workerNumberForAction(d.run, action), string(bytesOfPayload))
	}
	if err != nil {
		t.Fatal(err)
	}
	page := callHostMessage(t, directory, map[string]any{"action": "message", "entry": 1})
	messageRead := page["read"].(int)
	callHostMessage(t, directory, map[string]any{"action": "message", "read": messageRead})
	if referenced {
		page = callHostMessage(t, directory, map[string]any{"action": "payload", "read": messageRead})
	}
	if _, err := harness.InvokeHostWorkerTool(directory, "workspace", messageChild, json.RawMessage(fmt.Sprintf(`{"action":"replace","read":%d,"from":1,"to":1,"content":"invalid"}`, messageRead)), messageServices()); err == nil {
		t.Fatal("supplementary semantic read gained physical source authority")
	}
	callHostMessage(t, directory, map[string]any{"action": "create", "name": "helper.go", "content": strings.Join(page["lines"].([]string), "")})
	listing := callHostMessage(t, directory, map[string]any{"action": "list"})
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
	target := callHostMessage(t, directory, map[string]any{"action": "read", "listing": listing["listing"], "entry": entry})
	appSource := "package main\n\nfunc main() { println(run()) }\n"
	callHostMessage(t, directory, map[string]any{"action": "replace", "read": target["read"], "from": 1, "to": len(target["lines"].([]string)), "content": appSource})
	answer, err := json.Marshal(worker.Development{Summary: "Implemented the command using original supplementary source", Completion: &worker.Completion{DoD: []string{"The command uses the provided helper source"}, Handoff: "Managed helper creation and command replacement are ready for the original build", Requirements: []string{"The public command calls the supplied helper"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := harness.InvokeHostWorkerTool(directory, "submit", messageChild, answer, messageServices()); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "task_complete", "turn_id": messageTurn})
	if err := f.ObserveWorkerStart(ref, directory, f.HostWorkerStartEvidence); err != nil {
		t.Fatal(err)
	}
	source, err := harness.HostWorkerResultSource(directory)
	if err != nil {
		t.Fatal(err)
	}
	accepted, _, err := f.SubmitWorkerResult(WorkerResultEventID(ref, ""), ref, directory, source, harness.NativeWorkerResultEvidence)
	if err != nil || accepted.Status != "ACCEPTED" {
		t.Log(CostSourceBridge(root, f.runID, harness.NativeResultEvidence)(protocol.CostSourceRef{RunID: f.runID, ActionID: action, Provider: "codex"}))
		t.Fatal("original managed source result was not admitted", accepted, err)
	}
	freezeErr := func() error {
		release, err := f.acquireWriteWindow()
		if err != nil {
			return err
		}
		defer release()
		if _, _, err := f.engine.Drive(protocol.Observation{}); err != nil {
			return err
		}
		snapshot, err := f.engine.Load()
		if err != nil {
			return err
		}
		for _, intent := range snapshot.State.PendingHostActions {
			if intent.Adapter != nil && intent.Adapter.Operation == "op.candidate" {
				_, err := f.completeNativeIntent(snapshot.State, intent, true)
				return err
			}
		}
		return fmt.Errorf("the original result did not issue a source candidate")
	}()
	if freezeErr != nil {
		t.Fatal(freezeErr)
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	result := snapshot.State.Results[action]
	if result.Validation == nil || result.Validation.Development == nil || !slices.Equal(result.Validation.Development.Paths, []string{"app.go", "helper.go"}) || snapshot.State.TaskMessages[message.ID].Status != "ACCEPTED" {
		t.Fatal("managed source effects did not reach original DevelopmentEvidence.Paths", result.Validation)
	}
	frozen := false
	for _, receipt := range snapshot.State.HostActionReceipts {
		if receipt.AdapterOperation != "op.candidate" || receipt.Status != protocol.HostActionStatusExecuted {
			continue
		}
		var candidate protocol.CandidateEvidence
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
	if _, err := os.Stat(filepath.Join(root, "helper.go")); !os.IsNotExist(err) {
		t.Fatal("managed delivery wrote the root instead of its original worktree", err)
	}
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
	for line := 1; line <= 300; line++ {
		fmt.Fprintf(&text, "第 %d 行 supplementary material %s\n", line, strings.Repeat("·", line%40))
	}
	return []byte(text.String())
}
