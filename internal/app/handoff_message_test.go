package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
)

type handoffDeveloper struct {
	driver    *validationDriver
	operation workflow.ExecutionOperation
	reference host.Invocation
	turn      string
}

func startedHandoffDeveloper(t *testing.T) handoffDeveloper {
	t.Helper()
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	testkit.ConfigureNativePaths(t, root, host.Codex)
	base := snapshotRepoCommits(t, root)[0]
	d := plannedValidationDriverAtVCS(t, root, host.Codex, nil, base, nil, commandPlan(), "blackbox")
	action, _ := d.action("engine.development.batch.v6")
	bindHostWorkerDependencies(d.f)
	d.session = messageControllerSession(t, d)
	operation, err := d.f.prepareExecution(t.Context(), action, d.session)
	if err != nil || operation == nil {
		t.Fatal("developer not issued", err)
	}
	reference := codexWorkerSource(t, *operation, messageChild, messageTurn)
	d.run = recordedHostWorker(t, d.f, *operation, reference).Run
	return handoffDeveloper{d, *operation, reference, messageTurn}
}

func transferDeveloper(t *testing.T, fixture handoffDeveloper, sequence int) handoffDeveloper {
	t.Helper()
	d, original := fixture.driver, fixture.operation
	worker := workerNumberForAction(d.run, original.Material.ActionID)
	var err error
	d.run, err = d.f.RequestWorkerHandoff(d.session.Caller, worker, "Transfer the unfinished development responsibility")
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, workflow.ControlRecovery), Choice: "fresh", Reason: "Transfer the unfinished development responsibility"})
	if err != nil {
		t.Fatal(err)
	}
	if _, d.run, err = submitControlWithHost(t, d.f, candidate); err != nil {
		t.Fatal(err)
	}
	pending, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, execution, err := pending.State.Execution(original.Ref)
	if err != nil || execution.StopRequestID == "" || execution.Termination() != nil || pending.State.ObsoleteActions[original.Material.ActionID].ReplacedBy != "" {
		t.Fatal("handoff crossed the original writer before native stop", err)
	}
	var stop workflow.HostActionIntent
	for _, intent := range pending.State.PendingHostActions {
		if intent.Terminate != nil && intent.Terminate.Execution == original.Ref {
			stop = intent
		}
	}
	if stop.ActionID == "" {
		t.Fatal("handoff did not retain its original stop obligation")
	}
	observe := original
	observe.Kind = workflow.ExecutionObserve
	fact := harness.ExecutionOperationErrorFact(observe, fmt.Errorf("original native observation unavailable"))
	if _, err := observeExecution(d.f, context.Background(), Session{ObserveOnly: true}, original.Ref, fact, host.Call{Provider: host.Codex, Session: original.Parent}); err != nil {
		t.Fatal(err)
	}
	waiting, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, observed, err := waiting.State.Execution(original.Ref)
	if err != nil || observed.Termination() != nil || waiting.State.PendingHostActions[stop.ActionID].ActionID == "" {
		t.Fatal("an unavailable observation changed the original stop obligation", observed, err)
	}
	appendHostWorkerRecord(t, fixture.reference.Transcript, "event_msg", map[string]any{"type": "turn_aborted", "turn_id": fixture.turn, "reason": "authorized handoff"})
	d.run = recordedHostWorker(t, d.f, original, fixture.reference).Run
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	action := snapshot.State.ObsoleteActions[original.Material.ActionID].ReplacedBy
	if action == "" {
		t.Fatal("observed stop did not hand over original responsibility")
	}
	_, stopped, err := snapshot.State.Execution(original.Ref)
	if err != nil || stopped.Termination() == nil {
		t.Fatal("handoff lost the original native termination", stopped, err)
	}
	var evidence bytes.Buffer
	codec := json.NewEncoder(&evidence)
	codec.SetEscapeHTML(false)
	codec.SetIndent("", "  ")
	if err := codec.Encode(stopped.Observed); err != nil {
		t.Fatal(err)
	}
	effect := snapshot.State.ReconciledEffects[stop.ActionID]
	if effect.Status != "FULFILLED" || !reflect.DeepEqual(effect.Intent, &stop) || effect.ObservationDigest != definition.Digest(evidence.Bytes()) {
		t.Fatal("handoff settlement lost its original intent or native source", effect)
	}
	if _, pending := snapshot.State.PendingHostActions[stop.ActionID]; pending {
		t.Fatal("handoff retained a settled native stop")
	}
	nativeRoot := d.f.dependencies.NativeConfigRoot
	d.reopen()
	d.f.dependencies.NativeConfigRoot = nativeRoot
	d.f.dependencies.NativeExecutionBinding = harness.NativeBinding
	bindHostWorkerDependencies(d.f)
	operation, err := d.f.prepareExecution(t.Context(), action, d.session)
	if err != nil || operation == nil {
		t.Fatal("handoff successor not issued", err)
	}
	reference := codexWorkerSource(t, *operation, fmt.Sprintf("99999999-aaaa-4999-8999-%012d", sequence), fmt.Sprintf("handoff-turn-%d", sequence))
	d.run = recordedHostWorker(t, d.f, *operation, reference).Run
	return handoffDeveloper{d, *operation, reference, fmt.Sprintf("handoff-turn-%d", sequence)}
}

func TestHandoffPreservesOriginalMessagesAndPayload(t *testing.T) {
	requireEndToEnd(t)
	fixture := startedHandoffDeveloper(t)
	d, initial := fixture.driver, fixture.operation
	worker := workerNumberForAction(d.run, initial.Material.ActionID)
	read, err := d.f.QueueWorkerMessage(worker, "Already read original text\r\n")
	if err != nil {
		t.Fatal(err)
	}
	call := func(fixture handoffDeveloper, args any) (map[string]any, error) {
		value, err := workertest.Tool(fixture.operation.Directory, "workspace", fixture.reference.Session, mustPayloadJSON(t, args), hostWorkerServices(fixture.driver.f))
		if err != nil {
			return nil, err
		}
		return value.(map[string]any), nil
	}
	if _, err := call(fixture, map[string]any{"action": "message", "entry": 1}); err != nil {
		t.Fatal(err)
	}
	body := []byte("Original payload\r\n末行  ")
	path, position := savedWorkerText(t, d.f, initial.Material, body)
	payload, err := d.f.QueueWorkerPayloadReference(worker, position)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := d.f.QueueWorkerMessage(worker, "Pending original text; only the newest source should be applied")
	if err != nil {
		t.Fatal(err)
	}
	sent, err := d.f.QueueWorkerMessage(worker, "Native accepted, still unread")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.f.engine.ClaimTaskMessage(initial.Ref, runstate.Observation{}, false, sent.ID, nil); err != nil {
		t.Fatal(err)
	}
	source, _ := json.Marshal(map[string]any{"method": "send_message", "arguments": map[string]any{"target": fixture.reference.AgentPath, "message": sent.Text}, "returned": true, "result": ""})
	current, err := d.f.ExecutionOperation(initial.Ref)
	if err != nil {
		t.Fatal(err)
	}
	ack := workflow.ExecutionObservation{Ref: initial.Ref, RequestDigest: initial.RequestDigest, Reference: current.Reference, Kind: workflow.ExecutionMessageAccepted, MessageID: sent.ID, Source: string(source)}
	if _, err := observeExecution(d.f, context.Background(), Session{ObserveOnly: true}, initial.Ref, ack, host.Call{Provider: host.Codex, Session: initial.Parent}); err != nil {
		t.Fatal(err)
	}
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	for sequence := 1; sequence <= 2; sequence++ {
		fixture = transferDeveloper(t, fixture, sequence)
		snapshot, err := d.f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		for _, message := range []workflow.TaskMessage{payload, plain, sent} {
			retained := snapshot.State.TaskMessages[message.ID]
			if retained.Text != message.Text || retained.OriginalActionID != initial.Material.ActionID || retained.OriginalAttemptID != initial.Ref.AttemptID || retained.Read || retained.ActionID != fixture.operation.Material.ActionID {
				t.Fatal("handoff lost original pending content or archive owner", retained)
			}
		}
		if !reflect.DeepEqual(snapshot.State.TaskMessages[read.ID], before.State.TaskMessages[read.ID]) {
			t.Fatal("handoff changed the original read recipient")
		}
		if _, err := d.f.dependencies.NativeTaskMessages(initial.Directory, messageChild, 1); err == nil {
			t.Fatal("retired original worker read successor messages")
		}
	}
	response, err := call(fixture, map[string]any{"action": "message"})
	entries, _ := response["messages"].([]map[string]any)
	if err != nil || len(entries) != 4 {
		t.Fatal("handoff lost message index", entries, err)
	}
	historical, err := call(fixture, map[string]any{"action": "message", "entry": 1})
	if err != nil || historical["historical"] != true || strings.Join(historical["lines"].([]string), "") != read.Text {
		t.Fatal("historical read lost original content", err)
	}
	if _, err := call(fixture, map[string]any{"action": "message", "read": historical["read"]}); err == nil {
		t.Fatal("historical read created a new acknowledgement")
	}
	for entry := 2; entry <= 4; entry++ {
		page, err := call(fixture, map[string]any{"action": "message", "entry": entry})
		if err != nil {
			t.Fatal(err)
		}
		if entry == 2 {
			value, err := call(fixture, map[string]any{"action": "payload", "read": page["read"]})
			if err != nil || !bytes.Equal([]byte(strings.Join(value["lines"].([]string), "")), body) {
				t.Fatal("handoff lost original payload bytes", err)
			}
		}
	}
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range []workflow.TaskMessage{payload, plain, sent} {
		actual := snapshot.State.TaskMessages[message.ID]
		if !actual.Read || actual.Execution != fixture.operation.Ref || actual.Text != message.Text {
			t.Fatal("successor did not confirm exact original content", actual)
		}
	}
	if actual := snapshot.State.TaskMessages[sent.ID]; len(actual.Deliveries) != 1 || actual.Deliveries[0].Status != "ACCEPTED" || actual.Deliveries[0].Source != before.State.TaskMessages[sent.ID].Source {
		t.Fatal("original native delivery evidence was replaced", actual)
	}
	original, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(original, body) {
		t.Fatal("handoff changed original archive", err)
	}
	bytesBefore := readWorkerFile(t, filepath.Join(d.f.stateDir, "state.json"))
	d.reopen()
	if _, err := call(fixture, map[string]any{"action": "message"}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(bytesBefore, readWorkerFile(t, filepath.Join(d.f.stateDir, "state.json"))) {
		t.Fatal("reopen redelivered or changed original message facts")
	}
}

func TestLateNativeMessageReceiptPreservesCurrentRecipient(t *testing.T) {
	requireEndToEnd(t)
	f, material, directory, path, _ := messageHostWorker(t)
	message, err := f.QueueWorkerMessage(1, "Original text with a delayed native receipt")
	if err != nil {
		t.Fatal(err)
	}
	operation, err := f.ExecutionOperation(message.Execution)
	if err != nil {
		t.Fatal(err)
	}
	var reference host.Invocation
	if err := json.Unmarshal(operation.Reference.Payload, &reference); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.ClaimTaskMessage(operation.Ref, runstate.Observation{}, false, message.ID, nil); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "turn_aborted", "turn_id": messageTurn, "reason": "interrupted"})
	recordedHostWorker(t, f, operation, reference)
	next, err := fixtureExecution(t, f, material.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	replacement := codexWorkerSource(t, next, "77777777-aaaa-4777-8777-777777777777", "replacement-message-turn")
	recordedHostWorker(t, f, next, replacement)
	if _, err := workertest.Tool(next.Directory, "workspace", replacement.Session, json.RawMessage(`{"action":"message","entry":1}`), hostWorkerServices(f)); err != nil {
		t.Fatal(err)
	}
	before, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	current := before.State.TaskMessages[message.ID]
	if current.Execution != next.Ref || !current.Read || len(current.Deliveries) != 1 {
		t.Fatal("replacement read precondition missing", current)
	}
	source, _ := json.Marshal(map[string]any{"method": "send_message", "arguments": map[string]any{"target": reference.AgentPath, "message": message.Text}, "returned": true, "result": ""})
	fact := workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest, Reference: operation.Reference, Kind: workflow.ExecutionMessageAccepted, MessageID: message.ID, Source: string(source)}
	if _, err := observeExecution(f, context.Background(), Session{ObserveOnly: true}, operation.Ref, fact, host.Call{Provider: host.Codex, Session: operation.Parent}); err != nil {
		t.Fatal("late original native receipt was lost", err)
	}
	after, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	actual := after.State.TaskMessages[message.ID]
	if actual.Execution != current.Execution || actual.Read != current.Read || actual.Text != current.Text || actual.Status != current.Status || len(actual.Deliveries) != 1 || actual.Deliveries[0].Execution != operation.Ref || actual.Deliveries[0].Status != "ACCEPTED" || actual.Deliveries[0].Source == "" {
		t.Fatal("late receipt changed current recipient or lost historical evidence", actual)
	}
	f, err = f.dependencies.Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	bytesBefore := readWorkerFile(t, filepath.Join(f.stateDir, "state.json"))
	if _, err := observeExecution(f, context.Background(), Session{ObserveOnly: true}, operation.Ref, fact, host.Call{Provider: host.Codex, Session: operation.Parent}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(bytesBefore, readWorkerFile(t, filepath.Join(f.stateDir, "state.json"))) {
		t.Fatal("late receipt replay changed original facts")
	}
	if _, err := f.dependencies.NativeTaskMessages(directory, reference.Session, 1); err == nil {
		t.Fatal("late receipt revived the original reader")
	}
}

func TestDeclinedHandoffRetainsCurrentExecutionAndMessages(t *testing.T) {
	requireEndToEnd(t)
	fixture := startedHandoffDeveloper(t)
	d, op := fixture.driver, fixture.operation
	worker := workerNumberForAction(d.run, op.Material.ActionID)
	message, err := d.f.QueueWorkerMessage(worker, "Keep this original unfinished task input")
	if err != nil {
		t.Fatal(err)
	}
	d.run, err = d.f.RequestWorkerHandoff(d.session.Caller, worker, "User requested a different developer")
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, workflow.ControlRecovery), Choice: "fresh", Reason: "Transfer the developer"})
	if err != nil {
		t.Fatal(err)
	}
	before := readWorkerFile(t, filepath.Join(d.f.stateDir, "state.json"))
	for _, decision := range []string{"rejected", "cancelled"} {
		if _, _, err := d.f.SubmitControl(host.Call{}, candidate, func(any) error { return fmt.Errorf("original user confirmation %s", decision) }); err == nil {
			t.Fatal("rejected native confirmation handed off the writer")
		}
		if !bytes.Equal(before, readWorkerFile(t, filepath.Join(d.f.stateDir, "state.json"))) {
			t.Fatal("declined confirmation changed original responsibility")
		}
	}
	if _, err := d.f.WorkerExecution(op.Ref, host.Call{Provider: op.Provider, Session: fixture.reference.Session}); err != nil {
		t.Fatal("declined handoff revoked the current worker", err)
	}
	d.reopen()
	if d.run, err = d.f.RequestWorkerHandoff(d.session.Caller, worker, "User requested a different developer"); err != nil {
		t.Fatal(err)
	}
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, execution, err := snapshot.State.Execution(op.Ref)
	if err != nil || execution.StopRequestID != "" || execution.Termination() != nil || !reflect.DeepEqual(snapshot.State.TaskMessages[message.ID], message) {
		t.Fatal("declined handoff lost its original execution or input", err)
	}
}

func TestHandoffAndOriginalMessageReceiptShareOneNativeWindow(t *testing.T) {
	requireEndToEnd(t)
	fixture := startedHandoffDeveloper(t)
	d, op := fixture.driver, fixture.operation
	worker := workerNumberForAction(d.run, op.Material.ActionID)
	message, err := d.f.QueueWorkerMessage(worker, "Original in-flight native text")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.f.engine.ClaimTaskMessage(op.Ref, runstate.Observation{}, false, message.ID, nil); err != nil {
		t.Fatal(err)
	}
	d.run, err = d.f.RequestWorkerHandoff(d.session.Caller, worker, "Transfer unfinished work")
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, workflow.ControlRecovery), Choice: "fresh", Reason: "Transfer unfinished work"})
	if err != nil {
		t.Fatal(err)
	}
	current, err := d.f.ExecutionOperation(op.Ref)
	if err != nil {
		t.Fatal(err)
	}
	source, _ := json.Marshal(map[string]any{"method": "send_message", "arguments": map[string]any{"target": fixture.reference.AgentPath, "message": message.Text}, "returned": true, "result": ""})
	fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Reference: current.Reference, Kind: workflow.ExecutionMessageAccepted, MessageID: message.ID, Source: string(source)}
	start := make(chan struct{})
	received, controlled := make(chan error, 1), make(chan error, 1)
	go func() {
		<-start
		_, err := observeExecution(d.f, context.Background(), Session{ObserveOnly: true}, op.Ref, fact, host.Call{Provider: op.Provider, Session: op.Parent})
		received <- err
	}()
	go func() { <-start; _, _, err := submitControlWithHost(t, d.f, candidate); controlled <- err }()
	close(start)
	if err := <-received; err != nil {
		t.Fatal("original native receipt lost during handoff", err)
	}
	if err := <-controlled; err != nil {
		d.run, err = d.f.Show()
		if err != nil {
			t.Fatal(err)
		}
		candidate, err = d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, workflow.ControlRecovery), Choice: "fresh", Reason: "Transfer unfinished work"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = submitControlWithHost(t, d.f, candidate); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	actual := snapshot.State.TaskMessages[message.ID]
	_, execution, err := snapshot.State.Execution(op.Ref)
	if err != nil || actual.Status != "ACCEPTED" || actual.Read || actual.Execution != op.Ref || actual.Text != message.Text || actual.Source == "" || execution.StopRequestID == "" || execution.Termination() != nil {
		t.Fatal("handoff or receipt changed the original native facts", actual, err)
	}
}
