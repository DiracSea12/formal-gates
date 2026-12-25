package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func operationReceiver(t *testing.T, f *app.Application, parent string) IO {
	t.Helper()
	connection, cancel := context.WithCancel(context.Background())
	waits := new(sync.WaitGroup)
	t.Cleanup(func() { cancel(); waits.Wait() })
	call := codexControllerCall(t, f, parent)
	return IO{Application: f.Dependencies(), Context: connection, consumerContext: connection, consumerRuns: &sync.Map{}, consumerWaits: waits, Stdout: io.Discard, Stderr: io.Discard, nativeCall: &call, nativeSource: &workflowNativeSource{Session: parent, Transport: codexCodeModeTransport}}
}

func receiveOriginalOperations(t *testing.T, streams IO, root, parent string) []workflow.ExecutionOperation {
	t.Helper()
	value, err := callWorkflowWorker(workflowWorkerInput{Root: root, Parent: parent, Operation: "operations"}, streams)
	return hostAnswer(t, value, err).issued()
}

func originalOperation(t *testing.T, operations []workflow.ExecutionOperation, kind workflow.ExecutionOperationKind) workflow.ExecutionOperation {
	t.Helper()
	var selected *workflow.ExecutionOperation
	for i := range operations {
		if operations[i].Kind == kind {
			if selected != nil {
				t.Fatalf("more than one %s: %+v", kind, operations)
			}
			selected = &operations[i]
		}
	}
	if selected == nil {
		t.Fatalf("missing %s: %+v", kind, operations)
	}
	return *selected
}

func registerOperation(t *testing.T, f *app.Application, operation workflow.ExecutionOperation) workflow.ExecutionObservation {
	t.Helper()
	source := filepath.Join(operation.Directory, "original-native.json")
	transcript := filepath.Join(operation.Directory, "original-rollout.jsonl")
	child := "11111111-1111-4111-8111-" + operation.Locator[:12]
	rows := fmt.Sprintf("{\"type\":\"session_meta\",\"payload\":{\"id\":%q,\"source\":{\"subagent\":{\"thread_spawn\":{\"parent_thread_id\":%q,\"agent_path\":%q}}}}}\n", child, operation.Parent, "/root/"+operation.Locator)
	rows += "{\"type\":\"event_msg\",\"payload\":{\"type\":\"task_started\",\"turn_id\":\"original-turn\"}}\n"
	if err := os.WriteFile(transcript, []byte(rows), 0600); err != nil {
		t.Fatal(err)
	}
	thread, err := host.ReadCodexThread(transcript)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := thread.Registration(operation.Parent, operation.Locator)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(handle)
	fact := workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest, EventID: operation.Ref.ExecutionID + ":started", Source: source, Kind: workflow.ExecutionStarted, Reference: workflow.NativeHandle{Provider: operation.Provider, Payload: payload}}
	submitOperationFact(t, f, fact)
	return fact
}

func submitOperationFact(t *testing.T, f *app.Application, fact workflow.ExecutionObservation) {
	t.Helper()
	body, err := json.Marshal(fact)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fact.Source, body, 0600); err != nil {
		t.Fatal(err)
	}
	event, err := workflow.NewExecutionObservationEvent(fact)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.Submit(event); err != nil {
		t.Fatal(err)
	}
}

func TestWorkflowNativeStartDistinguishesConnectionCancellation(t *testing.T) {
	for _, source := range []string{"connection", "operation"} {
		t.Run(source, func(t *testing.T) {
			f, root, streams := codexConsumer(t)
			view, err := consumeWorkflow(streams, f, root, f.RunID())
			if err != nil {
				t.Fatal(err)
			}
			start := originalOperation(t, view.Operations, workflow.ExecutionStart)
			connection, stop := context.WithCancel(t.Context())
			defer stop()
			streams.nativeChildAvailable = func(provider string) bool { return provider == host.Codex }
			streams.nativeChild = func(ctx context.Context, value any) (json.RawMessage, error) {
				op := value.(workflow.ExecutionOperation)
				if op.Ref != start.Ref || op.Kind != workflow.ExecutionStart || op.Parent != streams.nativeCall.Session {
					t.Fatal("dispatch changed the original start", op.Ref, op.Kind, op.Parent)
				}
				if source == "connection" {
					stop()
					return nil, ctx.Err()
				}
				return nil, context.Canceled
			}
			fact, err := workflowSession(streams, f).Perform(connection, start)
			if source == "connection" {
				files, readErr := filepath.Glob(filepath.Join(start.Directory, "native-observation-*.json"))
				if !errors.Is(err, context.Canceled) || fact.Kind != "" || readErr != nil || len(files) != 0 {
					t.Fatal("connection shutdown recorded a start failure", fact.Kind, err, files, readErr)
				}
				return
			}
			if err != nil || fact.Kind != workflow.ExecutionStartUncertain || fact.Ref != start.Ref || fact.Reason != context.Canceled.Error() {
				t.Fatal("lost the original operation failure", fact, err)
			}
			if body := readNativeConsumerFile(t, fact.Source); string(body) != `{"operation":"start","error":"context canceled"}` {
				t.Fatal("changed operation evidence", string(body))
			}
		})
	}
}

func TestCancelledOperationRequestLeavesStartForNextReceiver(t *testing.T) {
	f, session := workerCallbackApplication(t, host.Codex)
	dependencies := f.Dependencies()
	original := dependencies.NativeExecutionBinding
	preparing, release := make(chan struct{}), make(chan struct{})
	var start, finish sync.Once
	dependencies.NativeExecutionBinding = func(provider string, values settings.Values) (map[string]any, error) {
		start.Do(func() { close(preparing) })
		<-release
		return original(provider, values)
	}
	var err error
	f, err = dependencies.Open(f.Root(), "execution-run")
	if err != nil {
		t.Fatal(err)
	}
	streams := operationReceiver(t, f, session.Parent)
	t.Cleanup(func() { finish.Do(func() { close(release) }) })
	request, cancel := context.WithCancel(streams.Context)
	current := streams
	current.Context = request
	returned := make(chan workflowOutcome, 1)
	go func() {
		value, err := consumeWorkflow(current, f, f.Root(), "execution-run")
		returned <- workflowOutcome{value, err}
	}()
	select {
	case <-preparing:
	case <-time.After(5 * time.Second):
		t.Fatal("original native preparation did not begin")
	}
	before, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	var reserved workflow.ExecutionRef
	for _, attempt := range before.Attempts {
		for _, execution := range attempt.Executions {
			if execution.ClaimRevision != 0 {
				t.Fatal("preparation claimed before its native binding")
			}
			reserved = workflow.ExecutionRef{RunID: before.RunID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}
		}
	}
	cancel()
	select {
	case value := <-returned:
		if !errors.Is(value.err, context.Canceled) || len(value.result.Operations) != 0 {
			t.Fatal("cancelled request retained an operation", value.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("request cancellation waited for native binding")
	}
	finish.Do(func() { close(release) })
	operations := receiveOriginalOperations(t, streams, f.Root(), session.Parent)
	if len(operations) != 1 {
		t.Fatal("original receiver prepared its batch more than once", len(operations))
	}
	operation := originalOperation(t, operations, workflow.ExecutionStart)
	if operation.Ref != reserved {
		t.Fatal("new receiver replaced the unclaimed original reservation", operation.Ref, reserved)
	}
	after, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	originalClaim := after.Attempts[operation.Ref.Task].Executions[0].ClaimRevision
	if originalClaim == 0 {
		t.Fatal("new receiver did not claim its original Start")
	}
	body, err := os.ReadFile(filepath.Join(operation.Directory, "native-request.json"))
	if err != nil || !bytes.Equal(body, operation.Request) {
		t.Fatal("receiver changed signed original request", err)
	}
	repeated := receiveOriginalOperations(t, streams, f.Root(), session.Parent)
	for _, operation := range repeated {
		if operation.Kind == workflow.ExecutionStart {
			t.Fatal("lost acknowledgement caused another Start")
		}
	}
	after, err = f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if after.Attempts[operation.Ref.Task].Executions[0].ClaimRevision != originalClaim {
		t.Fatal("repeated receiver changed original claim")
	}
}

func TestBackgroundReceiverDeliversMessageReplacementAndStop(t *testing.T) {
	f, session := workerCallbackApplication(t, host.Codex)
	initial, err := f.AdmitAndAdvance(context.Background(), session)
	if err != nil {
		t.Fatal(err)
	}
	first := originalOperation(t, initial.Operations, workflow.ExecutionStart)
	fact := registerOperation(t, f, first)
	material, err := os.ReadFile(first.Material.Path)
	if err != nil {
		t.Fatal(err)
	}
	streams := operationReceiver(t, f, session.Parent)
	if _, err := consumeWorkflow(streams, f, f.Root(), first.Ref.RunID); err != nil {
		t.Fatal(err)
	}
	message, err := f.QueueWorkerMessage(1, "Keep the original supplementary instruction")
	if err != nil {
		t.Fatal(err)
	}
	send := originalOperation(t, receiveOriginalOperations(t, streams, f.Root(), session.Parent), workflow.ExecutionSend)
	if send.Ref != first.Ref || send.MessageID != message.ID || send.Message != message.Text {
		t.Fatal("message changed recipient or original content", send)
	}
	delivered, err := f.Show()
	if err != nil || delivered.TaskMessages[message.ID].Status != "SENDING" {
		t.Fatal("message became unknown before its original delivery", delivered.TaskMessages[message.ID], err)
	}
	for _, operation := range receiveOriginalOperations(t, streams, f.Root(), session.Parent) {
		if operation.Kind == workflow.ExecutionSend {
			t.Fatal("unknown Send acknowledgement was resent")
		}
	}
	current, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if current.TaskMessages[message.ID].Status != "UNKNOWN" || current.TaskMessages[message.ID].Read {
		t.Fatal("missing acknowledgement was invented", current.TaskMessages[message.ID])
	}
	fact.Kind, fact.Cause, fact.EventID = workflow.ExecutionEnded, workflow.ExecutionInterrupted, "original-interrupted"
	fact.Source = filepath.Join(first.Directory, "original-ended.json")
	submitOperationFact(t, f, fact)
	replacement := originalOperation(t, receiveOriginalOperations(t, streams, f.Root(), session.Parent), workflow.ExecutionStart)
	if replacement.Ref.AttemptID != first.Ref.AttemptID || replacement.Ref.ExecutionID == first.Ref.ExecutionID {
		t.Fatal("physical replacement changed the business attempt", replacement.Ref)
	}
	currentMaterial, err := os.ReadFile(replacement.Material.Path)
	if err != nil || !bytes.Equal(currentMaterial, material) {
		t.Fatal("replacement changed frozen material", err)
	}
	registerOperation(t, f, replacement)
	requestOperationAbort(t, f)
	stop := originalOperation(t, receiveOriginalOperations(t, streams, f.Root(), session.Parent), workflow.ExecutionStop)
	if stop.Ref != replacement.Ref || stop.ControlRequestID == "" {
		t.Fatal("stop lost original control or writer", stop)
	}
	for _, operation := range receiveOriginalOperations(t, streams, f.Root(), session.Parent) {
		if operation.Kind == workflow.ExecutionStart || operation.Kind == workflow.ExecutionStop {
			t.Fatal("same receiver repeated a delivered control", operation.Kind)
		}
	}
	current, err = f.Show()
	if err != nil || current.Status != "ABORTING" {
		t.Fatal("Stop delivery fabricated Ended", current.Status, err)
	}
}

func requestOperationAbort(t *testing.T, f *app.Application) {
	t.Helper()
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	if _, _, err := f.SubmitConversationControl(host.Call{}, request); err != nil {
		t.Fatal(err)
	}
	decision, err := f.PrepareControl(app.ControlInput{Ask: 1, Choice: "abort", Reason: "The user cancels the original active run."})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.SubmitConversationControl(host.Call{}, decision); err != nil {
		t.Fatal(err)
	}
}

func TestStopReceptionKeepsOriginalIntentAcrossConnections(t *testing.T) {
	for _, reply := range []string{"no-reply", "accepted", "error"} {
		t.Run(reply, func(t *testing.T) {
			f, session := workerCallbackApplication(t, host.Codex)
			initial, err := f.AdmitAndAdvance(context.Background(), session)
			if err != nil {
				t.Fatal(err)
			}
			start := originalOperation(t, initial.Operations, workflow.ExecutionStart)
			fact := registerOperation(t, f, start)
			requestOperationAbort(t, f)
			streams := operationReceiver(t, f, session.Parent)
			stop := originalOperation(t, receiveOriginalOperations(t, streams, f.Root(), session.Parent), workflow.ExecutionStop)
			if reply != "no-reply" {
				fact.Kind, fact.Operation = workflow.ExecutionStopAccepted, workflow.ExecutionStop
				fact.ControlRequestID = stop.ControlRequestID
				fact.StopDelivery = stop.StopDelivery
				fact.EventID, fact.Source = "original-stop-reply", filepath.Join(start.Directory, "original-stop-reply.json")
				if reply == "error" {
					fact.Kind, fact.Reason = workflow.ExecutionOperationError, "original native stop was unavailable"
				}
				submitOperationFact(t, f, fact)
			}
			opened, err := f.Dependencies().Open(f.Root(), start.Ref.RunID)
			if err != nil {
				t.Fatal(err)
			}
			reconnected := operationReceiver(t, opened, session.Parent)
			value, err := callWorkflowWorker(workflowWorkerInput{Root: f.Root(), Parent: session.Parent, Operation: "operations"}, reconnected)
			response := hostAnswer(t, value, err)
			operations := response.issued()
			observed := originalOperation(t, operations, workflow.ExecutionObserve)
			if len(operations) != 1 || observed.Ref != stop.Ref || observed.RequestDigest != stop.RequestDigest {
				t.Fatal("reconnection reissued stop or lost original observation", operations)
			}
			state := nativeConsumerState(t, opened)
			receipt := state.HostActionReceipts[stop.ControlRequestID]
			expected := workflow.HostActionStatusUnknown
			if reply == "accepted" {
				expected = workflow.HostActionStatusAccepted
			}
			if receipt.Status != expected || receipt.StopDelivery != stop.StopDelivery {
				t.Fatal("reconnection changed original stop delivery state", receipt)
			}
			if reply == "error" {
				if !strings.Contains(response.text, fact.Reason) {
					t.Fatal("reconnection lost the original stop failure", response.text)
				}
			}
			run, err := opened.Show()
			if err != nil || run.Status != "ABORTING" {
				t.Fatal("reconnection treated Stop as native Ended", run.Status, err)
			}
		})
	}
}

func TestCodexStopDoesNotTargetSubsequentTurn(t *testing.T) {
	f, session := workerCallbackApplication(t, host.Codex)
	initial, err := f.AdmitAndAdvance(context.Background(), session)
	if err != nil {
		t.Fatal(err)
	}
	start := originalOperation(t, initial.Operations, workflow.ExecutionStart)
	fact := registerOperation(t, f, start)
	var ref host.Invocation
	if err := json.Unmarshal(fact.Reference.Payload, &ref); err != nil {
		t.Fatal(err)
	}
	rows, err := os.ReadFile(ref.Transcript)
	if err != nil {
		t.Fatal(err)
	}
	rows = append(rows, []byte("{\"type\":\"event_msg\",\"payload\":{\"type\":\"turn_aborted\",\"turn_id\":\"original-turn\",\"reason\":\"interrupted\"}}\n"+
		"{\"type\":\"event_msg\",\"payload\":{\"type\":\"task_started\",\"turn_id\":\"subsequent-turn\"}}\n")...)
	if err := os.WriteFile(ref.Transcript, rows, 0600); err != nil {
		t.Fatal(err)
	}
	requestOperationAbort(t, f)
	operations := receiveOriginalOperations(t, operationReceiver(t, f, session.Parent), f.Root(), session.Parent)
	observe := originalOperation(t, operations, workflow.ExecutionObserve)
	if len(operations) != 1 || observe.Ref != start.Ref || observe.ControlRequestID == "" {
		t.Fatal("stale stop targeted the subsequent native turn", operations)
	}
}

func TestCodexStopReportsMissingOriginalWorkerWhileObserving(t *testing.T) {
	f, session := workerCallbackApplication(t, host.Codex)
	initial, err := f.AdmitAndAdvance(context.Background(), session)
	if err != nil {
		t.Fatal(err)
	}
	start := originalOperation(t, initial.Operations, workflow.ExecutionStart)
	requestOperationAbort(t, f)
	streams := operationReceiver(t, f, session.Parent)
	input := workflowWorkerInput{Root: f.Root(), Parent: session.Parent, Operation: "operations"}
	value, err := callWorkflowWorker(input, streams)
	response := hostAnswer(t, value, err)
	operations := response.issued()
	observe := originalOperation(t, operations, workflow.ExecutionObserve)
	if len(operations) != 1 || observe.Ref != start.Ref || observe.ControlRequestID == "" {
		t.Fatalf("uncertain stop changed the original observation: %+v", operations)
	}
	if !strings.Contains(response.text, "等待原生子代理身份") || !strings.Contains(response.text, "原宿主继续观察") {
		t.Fatalf("pending stop has no actionable reason: %s", response.text)
	}
	if continuation := response.NativeContinuation; continuation != nil {
		t.Fatalf("unresolved original stop kept the caller waiting: %+v", continuation)
	}
	state := nativeConsumerState(t, f)
	_, execution, err := state.Execution(start.Ref)
	if err != nil || execution.Observed != nil || execution.Stopped() || state.HostActionReceipts[observe.ControlRequestID].StopDelivery != 0 {
		t.Fatalf("pending observation invented a stop delivery or terminal fact: %+v, %v", execution, err)
	}

	fact := registerOperation(t, f, start)
	unavailable := operationReceiver(t, f, session.Parent)
	call := *unavailable.nativeCall
	call.Source.ChildOperationsUnavailable = true
	unavailable.nativeCall = &call
	withoutStop := receiveOriginalOperations(t, unavailable, f.Root(), session.Parent)
	observe = originalOperation(t, withoutStop, workflow.ExecutionObserve)
	state = nativeConsumerState(t, f)
	if len(withoutStop) != 1 || observe.Ref != start.Ref || observe.ControlRequestID == "" ||
		state.HostActionReceipts[observe.ControlRequestID].StopDelivery != 0 {
		t.Fatalf("receiver without child tools claimed a stop or hid the original observation: %+v", withoutStop)
	}

	value, err = callWorkflowWorker(input, streams)
	response = hostAnswer(t, value, err)
	stop := originalOperation(t, response.issued(), workflow.ExecutionStop)
	if stop.Ref != start.Ref || stop.ControlRequestID != observe.ControlRequestID || stop.StopDelivery == 0 ||
		stop.Reference.Provider != fact.Reference.Provider || !bytes.Equal(stop.Reference.Payload, fact.Reference.Payload) || strings.Contains(response.text, "等待原生子代理身份") {
		t.Fatalf("original worker evidence did not enable the same stop: %+v, %s", stop, response.text)
	}
	continuation := response.NativeContinuation
	if continuation == nil || continuation.Wait == nil || len(continuation.Wait.Executions) != 1 || continuation.Wait.Executions[0] != start.Ref {
		t.Fatalf("original stop delivery no longer waits for its terminal observation: %+v", continuation)
	}
}

func TestOperationReceiverRejectsDifferentParent(t *testing.T) {
	f, session := workerCallbackApplication(t, host.Codex)
	streams := operationReceiver(t, f, session.Parent)
	before, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := callWorkflowWorker(workflowWorkerInput{Root: f.Root(), Parent: "different-parent", Operation: "operations"}, streams); err == nil {
		t.Fatal("caller supplied another parent")
	}
	after, err := f.Show()
	if err != nil || after.Revision != before.Revision {
		t.Fatal("wrong parent changed original state", err)
	}
	originalOperation(t, receiveOriginalOperations(t, streams, f.Root(), session.Parent), workflow.ExecutionStart)
}

func TestSynchronousCancelledPreparationLeavesStartUnclaimed(t *testing.T) {
	f, session := workerCallbackApplication(t, host.Codex)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dependencies := f.Dependencies()
	binding := dependencies.NativeExecutionBinding
	dependencies.NativeExecutionBinding = func(provider string, values settings.Values) (map[string]any, error) {
		original, err := binding(provider, values)
		cancel()
		return original, err
	}
	f, err := dependencies.Open(f.Root(), "execution-run")
	if err != nil {
		t.Fatal(err)
	}
	streams := operationReceiver(t, f, session.Parent)
	streams.Context, streams.consumerContext = ctx, nil
	result, err := consumeWorkflow(streams, f, f.Root(), "execution-run")
	if !errors.Is(err, context.Canceled) || len(result.Operations) != 0 {
		t.Fatal("synchronous cancelled preparation retained an operation", err, len(result.Operations))
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	for _, attempt := range run.Attempts {
		if execution, ok := attempt.CurrentExecution(); ok && execution.ClaimRevision != 0 {
			t.Fatal("cancelled preparation claimed its original Start")
		}
	}
	streams.Context = context.Background()
	operations := receiveOriginalOperations(t, streams, f.Root(), session.Parent)
	if len(operations) != 1 || operations[0].Kind != workflow.ExecutionStart {
		t.Fatal("next synchronous receiver did not receive its original Start", len(operations))
	}
}
