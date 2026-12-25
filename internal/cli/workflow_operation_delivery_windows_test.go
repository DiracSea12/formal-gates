//go:build windows

package cli

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func operationChildren(t *testing.T, f *app.Application, root string, dependencies app.Dependencies) (app.Run, []string) {
	t.Helper()
	reviseWorkflowSliceDeliverables(t, f, root)
	parent, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	var children []string
	for _, id := range parent.SliceChildren {
		child, err := dependencies.Open(root, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := child.RequestWorkflowChoice(); err != nil {
			t.Fatal(err)
		}
		candidate, err := child.PrepareControl(app.ControlInput{Ask: 1, Choice: "approve"})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := child.SubmitConversationControl(host.Call{}, candidate); err != nil {
			t.Fatal(err)
		}
		children = append(children, id)
	}
	return parent, children
}

func TestOperationResponseKeepsParallelChildrenAfterCancellation(t *testing.T) {
	operationResponseKeepsParallelChildren(t, true)
}

func TestSynchronousOperationResponseKeepsParallelChildrenAfterCancellation(t *testing.T) {
	operationResponseKeepsParallelChildren(t, false)
}

func operationResponseKeepsParallelChildren(t *testing.T, hosted bool) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, streams := workflowHostBoundaryFixture(t, false)
	parent, children := operationChildren(t, f, root, streams.Application)
	dependencies := streams.Application
	binding := dependencies.NativeExecutionBinding
	preparing, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	var released sync.Once
	dependencies.NativeExecutionBinding = func(provider string, values settings.Values) (map[string]any, error) {
		if provider == host.Codex && calls.Add(1) == 2 {
			close(preparing)
			<-release
		}
		if binding == nil {
			return nil, nil
		}
		return binding(provider, values)
	}
	f, err := dependencies.Open(root, parent.RunID)
	if err != nil {
		t.Fatal(err)
	}
	streams = operationReceiver(t, f, os.Getenv("CODEX_THREAD_ID"))
	if !hosted {
		streams.consumerContext = nil
	}
	t.Cleanup(func() { released.Do(func() { close(release) }) })
	request, cancel := context.WithCancel(streams.Context)
	current := streams
	current.Context = request
	returned := make(chan workflowOutcome, 1)
	go func() {
		value, err := consumeWorkflow(current, f, root, parent.RunID)
		returned <- workflowOutcome{value, err}
	}()
	select {
	case <-preparing:
	case <-time.After(15 * time.Second):
		t.Fatal("second child's original native preparation did not begin")
	}
	currentExecution := func(id string) workflow.Execution {
		t.Helper()
		child, err := dependencies.Open(root, id)
		if err != nil {
			t.Fatal(err)
		}
		run, err := child.Show()
		if err != nil || len(run.Attempts) != 1 {
			t.Fatal("child lost its original duty", id, run.Attempts, err)
		}
		for _, attempt := range run.Attempts {
			if execution, ok := attempt.CurrentExecution(); ok {
				return execution
			}
		}
		return workflow.Execution{}
	}
	claimed := map[string]workflow.Execution{}
	for _, id := range children {
		if execution := currentExecution(id); execution.ClaimRevision != 0 {
			claimed[id] = execution
		}
	}
	if len(claimed) != 1 {
		t.Fatalf("barrier must follow exactly one real child Claim, got %d", len(claimed))
	}
	cancel()
	childResults := make(chan workflowOutcome, 1)
	child, err := dependencies.Open(root, children[0])
	if err != nil {
		t.Fatal(err)
	}
	if hosted {
		go func() {
			receiver := streams
			receiver.consumerClaimOnly = true
			value, err := consumeWorkflow(receiver, child, root, children[0])
			childResults <- workflowOutcome{value, err}
		}()
	}
	select {
	case value := <-returned:
		t.Fatalf("cancel discarded responsibility for the remaining child: %+v %v", value.result.Operations, value.err)
	default:
	}
	released.Do(func() { close(release) })
	starts := map[string]workflow.ExecutionOperation{}
	var projected map[string]workflowConsumption
	select {
	case value := <-returned:
		if value.err != nil {
			for _, operation := range value.result.Operations {
				t.Log(operation.Kind, operation.Ref)
			}
			t.Fatal(value.err)
		}
		for _, operation := range value.result.Operations {
			if operation.Kind == workflow.ExecutionStart && operation.Parent != "" {
				starts[operation.Ref.RunID] = operation
			}
		}
		projected = value.result.Children
		if !hosted && value.result.Blocked[parent.RunID] != context.Canceled.Error() {
			t.Fatal("synchronous response lost its original cancellation", value.result.Blocked)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("accepted original response did not complete its local batch")
	}
	if !hosted {
		assertCancelledResponseLeavesSiblingIssued(t, f, root, parent.RunID, children, claimed, starts, projected, currentExecution)
		return
	}
	if len(starts) != len(children) {
		t.Fatalf("response lost parallel children: %v", starts)
	}
	for _, id := range children {
		if starts[id].Ref.RunID != id {
			t.Fatal("response changed original child identity", id)
		}
	}
	select {
	case value := <-childResults:
		if value.err != nil {
			t.Fatal(value.err)
		}
		if value.result.Run.RunID != children[0] {
			t.Fatal("child response changed target")
		}
		for _, operation := range value.result.Operations {
			if operation.Ref.RunID != children[0] || operation.Kind == workflow.ExecutionStart {
				t.Fatal("child response consumed a sibling or repeated Start", operation.Kind, operation.Ref)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("queued child receiver did not return its original target")
	}
}

// A cancelled synchronous request claims no further Start. The claimed child
// keeps its original execution; the sibling stays issued without an owner
// until the original session's next drive claims it.
func assertCancelledResponseLeavesSiblingIssued(t *testing.T, f *app.Application, root, parent string, children []string, claimed map[string]workflow.Execution, starts map[string]workflow.ExecutionOperation, projected map[string]workflowConsumption, current func(string) workflow.Execution) {
	t.Helper()
	var sibling string
	for _, id := range children {
		execution := current(id)
		view, ok := projected[id]
		if !ok || view.Run.RunID != id || len(view.Run.Attempts) != 1 {
			t.Fatal("cancelled response lost a child projection", id)
		}
		for _, attempt := range view.Run.Attempts {
			if shown, _ := attempt.CurrentExecution(); shown.ID != execution.ID || shown.ClaimRevision != execution.ClaimRevision {
				t.Fatal("child projection differs from its persisted execution", id, shown, execution)
			}
		}
		if original, ok := claimed[id]; ok {
			if execution.ID != original.ID || execution.ClaimRevision != original.ClaimRevision || starts[id].Ref.ExecutionID != original.ID {
				t.Fatal("cancelled response changed the claimed child", id, execution, starts[id].Ref)
			}
			continue
		}
		sibling = id
		if _, returned := starts[id]; returned || execution.ID == "" || execution.ClaimRevision != 0 || execution.RetiredReason != "" {
			t.Fatal("cancelled request claimed or withdrew the issued sibling", id, execution)
		}
	}
	if len(starts) != 1 {
		t.Fatal("cancelled response returned an unclaimed Start", starts)
	}
	issued := current(sibling)
	next := operationReceiver(t, f, os.Getenv("CODEX_THREAD_ID"))
	next.consumerContext = nil
	value, err := consumeWorkflow(next, f, root, parent)
	if err != nil {
		t.Fatal(err)
	}
	var resumed []workflow.ExecutionOperation
	for _, operation := range value.Operations {
		if operation.Kind == workflow.ExecutionStart {
			resumed = append(resumed, operation)
		}
	}
	if len(resumed) != 1 || resumed[0].Ref.RunID != sibling || resumed[0].Ref.ExecutionID != issued.ID || resumed[0].Parent != next.nativeCall.Session {
		t.Fatal("next drive did not claim the issued sibling for its original session", resumed)
	}
	if execution := current(sibling); execution.ID != issued.ID || execution.ClaimRevision == 0 {
		t.Fatal("next drive did not record the sibling's claim", execution)
	}
}

func TestOperationPullPreservesIndependentConsumersAndCancelledDiagnosis(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, fixture := workflowHostBoundaryFixture(t, false)
	parent, children := operationChildren(t, f, root, fixture.Application)
	dependencies := fixture.Application
	binding := dependencies.NativeExecutionBinding
	preparing, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	var released sync.Once
	dependencies.NativeExecutionBinding = func(provider string, values settings.Values) (map[string]any, error) {
		if provider == host.Codex && calls.Add(1) == 2 {
			close(preparing)
			<-release
		}
		if binding == nil {
			return nil, nil
		}
		return binding(provider, values)
	}
	f, err := dependencies.Open(root, parent.RunID)
	if err != nil {
		t.Fatal(err)
	}
	streams := operationReceiver(t, f, os.Getenv("CODEX_THREAD_ID"))
	t.Cleanup(func() { released.Do(func() { close(release) }) })
	child, err := dependencies.Open(root, children[0])
	if err != nil {
		t.Fatal(err)
	}
	observer := streams
	observer.consumerObserveOnly = true
	if _, err := consumeWorkflow(observer, child, root, children[0]); err != nil {
		t.Fatal(err)
	}
	withoutReceiver := streams
	withoutReceiver.nativeSource = nil
	if _, err := consumeWorkflow(withoutReceiver, f, root, parent.RunID); err != nil {
		t.Fatal(err)
	}
	childOwner, _ := streams.consumerRuns.Load(child.Root() + "\x00" + children[0])
	parentOwner, _ := streams.consumerRuns.Load(f.Root() + "\x00" + parent.RunID)
	if childOwner == nil || parentOwner == nil || childOwner == parentOwner {
		t.Fatal("fixture did not establish independent original consumers")
	}
	in, feed := io.Pipe()
	var output, diagnostics lockedTestBuffer
	finished := make(chan int, 1)
	go func() {
		finished <- harness.ServeToolsWithContext(streams.Context, in, &output, &diagnostics, nil,
			func(ctx context.Context, name string, raw json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
				var input workflowWorkerInput
				if err := json.Unmarshal(raw, &input); err != nil {
					return nil, err
				}
				current := streams
				current.Context, current.nativeTool, current.nativeArguments = ctx, name, raw
				return callWorkflowWorker(input, current)
			}, nil, nil)
	}()
	t.Cleanup(func() {
		feed.Close()
		in.Close()
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Error("original MCP server did not finish")
		}
	})
	write := func(frame any) {
		t.Helper()
		if err := json.NewEncoder(feed).Encode(frame); err != nil {
			t.Fatal(err)
		}
	}
	read := func(id float64) map[string]any {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for {
			for _, line := range strings.Split(output.String(), "\n") {
				var frame map[string]any
				if json.Unmarshal([]byte(line), &frame) == nil && frame["id"] == id {
					return frame
				}
			}
			if time.Now().After(deadline) {
				t.Fatal("missing original MCP response", id, output.String(), diagnostics.String())
			}
			time.Sleep(time.Millisecond)
		}
	}
	pull := func(id int) {
		write(map[string]any{"id": id, "method": "tools/call", "params": map[string]any{"name": "worker", "arguments": workflowWorkerInput{Root: root, Parent: streams.nativeCall.Session, Operation: "operations"}}})
	}
	decode := func(id float64) ([]workflow.ExecutionOperation, string) {
		t.Helper()
		frame := read(id)
		result, ok := frame["result"].(map[string]any)
		if !ok || frame["error"] != nil || result["isError"] != false {
			t.Fatal("MCP discarded the claimed batch or original diagnosis", frame)
		}
		return dispatchedOperations(replyFacts(t, result).Operations), replyText(t, result)
	}
	write(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{}}})
	read(1)
	pull(2)
	select {
	case <-preparing:
	case <-time.After(10 * time.Second):
		for _, id := range children {
			owner, _ := dependencies.Open(root, id)
			run, readErr := owner.Show()
			t.Logf("child=%s run=%+v err=%v", id, run.PendingActions, readErr)
		}
		t.Fatal("independent consumers were not both prepared concurrently", calls.Load(), output.String(), diagnostics.String())
	}
	deadline := time.Now().Add(5 * time.Second)
	claimed := 0
	for claimed == 0 {
		for _, id := range children {
			owner, _ := dependencies.Open(root, id)
			run, err := owner.Show()
			if err != nil {
				t.Fatal(err)
			}
			for _, attempt := range run.Attempts {
				if execution, ok := attempt.CurrentExecution(); ok && execution.ClaimRevision != 0 {
					claimed++
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("first original consumer did not claim independently")
		}
		time.Sleep(time.Millisecond)
	}
	if claimed != 1 {
		t.Fatal("expected one claimed child before cancellation", claimed)
	}
	write(map[string]any{"method": "notifications/cancelled", "params": map[string]any{"requestId": 2}})
	operations, told := decode(2)
	first := originalOperation(t, operations, workflow.ExecutionStart)
	if !strings.Contains(told, context.Canceled.Error()) {
		t.Fatal("aggregate lost the other original consumer's cancellation", told)
	}
	released.Do(func() { close(release) })
	pull(3)
	operations, _ = decode(3)
	second := originalOperation(t, operations, workflow.ExecutionStart)
	if first.Ref.RunID == second.Ref.RunID {
		t.Fatal("next receiver repeated Start instead of taking the cancelled child")
	}
	seen := map[workflow.ExecutionRef]bool{}
	for _, operation := range operations {
		if seen[operation.Ref] {
			t.Fatal("parent pull consumed a shared child twice", operation.Ref)
		}
		seen[operation.Ref] = true
	}
	pull(4)
	operations, _ = decode(4)
	for _, operation := range operations {
		if operation.Kind != workflow.ExecutionObserve {
			t.Fatal("repeated receiver resent an operation with unknown native outcome", operation.Kind)
		}
	}
}

func TestOperationPullTargetsChildWithoutConsumingSibling(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, fixture := workflowHostBoundaryFixture(t, false)
	parent, children := operationChildren(t, f, root, fixture.Application)
	streams := operationReceiver(t, f, os.Getenv("CODEX_THREAD_ID"))
	withoutReceiver := streams
	withoutReceiver.nativeSource = nil
	if _, err := consumeWorkflow(withoutReceiver, f, root, parent.RunID); err != nil {
		t.Fatal(err)
	}
	value, err := callWorkflowWorker(workflowWorkerInput{Root: root, RunID: children[0], Parent: streams.nativeCall.Session, Operation: "operations"}, streams)
	operations := hostAnswer(t, value, err).issued()
	first := originalOperation(t, operations, workflow.ExecutionStart)
	if first.Ref.RunID != children[0] {
		t.Fatal("child receiver changed its original target", first.Ref)
	}
	for _, operation := range operations {
		if operation.Ref.RunID != children[0] {
			t.Fatal("child receiver consumed a sibling", operation.Ref)
		}
	}
	sibling, err := fixture.Application.Open(root, children[1])
	if err != nil {
		t.Fatal(err)
	}
	run, err := sibling.Show()
	if err != nil {
		t.Fatal(err)
	}
	for _, attempt := range run.Attempts {
		if execution, ok := attempt.CurrentExecution(); ok && execution.ClaimRevision != 0 {
			t.Fatal("child receiver claimed its unreceived sibling", execution.ID)
		}
	}
	operations = receiveOriginalOperations(t, streams, root, streams.nativeCall.Session)
	second := originalOperation(t, operations, workflow.ExecutionStart)
	if second.Ref.RunID != children[1] {
		t.Fatal("parent did not receive the remaining original child", second.Ref)
	}
	seen := map[workflow.ExecutionRef]bool{}
	for _, operation := range operations {
		if seen[operation.Ref] {
			t.Fatal("parent pull consumed one shared child twice", operation.Ref)
		}
		seen[operation.Ref] = true
	}
}
