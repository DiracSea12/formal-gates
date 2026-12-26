package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/app/runstate"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

func TestWorkflowEventsFollowsRequestPublicationUntilClaim(t *testing.T) {
	f, root, streams := claudeConsumer(t)
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	var material workflow.WorkerMaterial
	for _, issued := range run.WorkerMaterials {
		material = issued
	}
	if material.Path == "" {
		t.Fatal("no issued worker material")
	}
	dir := filepath.Join(root, app.EngineNamespace, run.RunID)
	var envelope persistence.Envelope
	stateBody, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(stateBody, &envelope); err != nil {
		t.Fatal(err)
	}
	store, err := persistence.NewStore(dir, persistence.Config{Envelope: &envelope})
	if err != nil {
		t.Fatal(err)
	}
	compiled, err := definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
	if err != nil {
		t.Fatal(err)
	}
	engine, err := runstate.New(store, workflow.Config{Definition: compiled, Registry: definition.WorkflowRegistry()}, runstate.Sources{})
	if err != nil {
		t.Fatal(err)
	}
	ref, reservedRevision, err := engine.ReserveExecution(material.ActionID, "native-parent", runstate.Observation{})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, execution, err := snapshot.State.Execution(ref)
	if err != nil || execution.ClaimRevision != 0 {
		t.Fatal("scenario requires an unsigned reservation", execution, err)
	}
	var value worker.Material
	if err := readJSONFileInto(material.Path, &value); err != nil {
		t.Fatal(err)
	}
	choice, _ := snapshot.State.ActionExecutionChoice(material.ActionID)
	directory := app.ExecutionDirectory(material, ref)
	request := mustJSON(t, map[string]any{"engine": map[string]any{"root": root, "runId": run.RunID, "workerMaterial": material, "actionId": "", "execution": ref}, "provider": choice.Provider, "sourceResult": execution.SourceResult, "prompt": value.Prompt, "read_only": value.ReadOnly, "workspace": root, "model": choice.Model, "reasoning_effort": choice.ReasoningEffort, "options": choice.Options})
	operation := workflow.ExecutionOperation{Ref: ref, Kind: workflow.ExecutionStart, SourceResult: execution.SourceResult, RequestDigest: definition.Digest(request), Provider: choice.Provider, Parent: execution.Parent, Locator: execution.Locator, Directory: directory, Material: material, Choice: choice, Workspace: root, ReadOnly: value.ReadOnly, Request: request}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	type observation struct {
		code int
		err  error
	}
	finished := make(chan observation, 1)
	streams.Context, streams.Stdout = ctx, writer
	go func() {
		code, err := observeWorkflowEvents(streams, f, 0, true)
		writer.Close()
		finished <- observation{code, err}
	}()
	decoder := json.NewDecoder(reader)
	var initial struct {
		Revision uint64 `json:"revision"`
	}
	if err := decoder.Decode(&initial); err != nil {
		result := <-finished
		t.Fatalf("subscription did not open the original reservation: decode %v, exit %d, %v", err, result.code, result.err)
	}
	if initial.Revision != reservedRevision {
		t.Fatal("subscription did not observe the original reservation", initial, reservedRevision)
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := atomicfile.Publish(filepath.Join(directory, "native-request.json"), request, 0600, false); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-finished:
		t.Fatalf("subscription exited during request publication: exit %d: %v", result.code, result.err)
	case <-time.After(1200 * time.Millisecond):
	}
	claimed, _, err := engine.ClaimExecution(operation, runstate.Observation{})
	if err != nil || !claimed {
		t.Fatal("original reservation was not claimed", claimed, err)
	}
	if _, _, err := f.Submit(workflowExecutionEvent(t, operation, workflow.ExecutionStarted, "")); err != nil {
		t.Fatal(err)
	}
	var running struct {
		Revision uint64 `json:"revision"`
		Actions  []struct {
			Action string `json:"action"`
			Status string `json:"status"`
		} `json:"actions"`
	}
	if err := decoder.Decode(&running); err != nil || running.Revision <= reservedRevision || len(running.Actions) != 1 || running.Actions[0].Action != material.ActionID || running.Actions[0].Status != "RUNNING" {
		t.Fatal("subscription lost the claimed invocation", running, err)
	}
	cancel()
	if result := <-finished; result.err != nil || result.code != 0 {
		t.Fatal("subscription failed after the original claim", result)
	}
	after, err := engine.Load()
	if err != nil || after.Revision != running.Revision {
		t.Fatal("event subscription changed workflow state", after.Revision, running.Revision, err)
	}
	t.Logf("subscription crossed published reservation revision %d and continued to original running revision %d", reservedRevision, running.Revision)
}

func TestWorkflowObservationFailureStreamDoesNotDriveOrRepeatUnchangedState(t *testing.T) {
	f, _, streams := claudeConsumer(t)
	before, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2200*time.Millisecond)
	defer cancel()
	var output bytes.Buffer
	streams.Context, streams.Stdout = ctx, &output
	if code, err := observeWorkflowEvents(streams, f, 0, true); err != nil || code != 0 {
		t.Fatalf("event observation = %d, %v", code, err)
	}
	if got := strings.Count(output.String(), "\n"); got != 1 {
		t.Fatalf("unchanged state produced %d events: %s", got, output.String())
	}
	after, err := f.Show()
	if err != nil || after.Revision != before.Revision {
		t.Fatalf("event observation changed the workflow: %d -> %d, %v", before.Revision, after.Revision, err)
	}
}

func TestWorkflowObservationFailureStreamPreservesOriginalCauseAndCursor(t *testing.T) {
	f, _, streams := claudeConsumer(t)
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	var action string
	for id := range run.WorkerMaterials {
		action = id
		break
	}
	if action == "" {
		t.Fatal("no issued original worker")
	}
	operation := workflowExecutionFixture(t, f, action)
	if _, _, err := f.Submit(workflowExecutionEvent(t, operation, workflow.ExecutionStarted, "")); err != nil {
		t.Fatal(err)
	}
	const cause = "remote configuration: account expired"
	failure := workflowExecutionEvent(t, operation, workflow.ExecutionEnded, workflow.ExecutionFailed)
	failure.Execution.Reason = cause
	failure.Execution.FailureClass = definition.FailureUserActionRequired
	mustWriteCLI(t, failure.Execution.Source, string(mustJSON(t, failure.Execution)))
	if _, run, err = f.Submit(failure); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	streams.Stdout = &output
	if code, err := observeWorkflowEvents(streams, f, 0, false); err != nil || code != 0 {
		t.Fatalf("event observation = %d %v", code, err)
	}
	var first struct {
		Revision   uint64 `json:"revision"`
		Exceptions []struct {
			Action string `json:"action"`
			Reason string `json:"reason"`
		} `json:"exceptions"`
	}
	if err := json.Unmarshal(output.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, record := range first.Exceptions {
		found = found || record.Action == action && record.Reason == cause
	}
	if !found || first.Revision != run.Revision {
		t.Fatalf("original failure/revision was not delivered: %s", output.String())
	}
	output.Reset()
	if code, err := observeWorkflowEvents(streams, f, first.Revision, false); err != nil || code != 0 {
		t.Fatalf("cursor observation = %d %v", code, err)
	}
	var repeated map[string]json.RawMessage
	if err := json.Unmarshal(output.Bytes(), &repeated); err != nil || repeated["exceptions"] != nil {
		t.Fatalf("cursor repeated a delivered exception: %s %v", output.String(), err)
	}
	after, err := f.Show()
	if err != nil || after.Revision != run.Revision {
		t.Fatalf("observation wrote workflow state: %+v %v", after, err)
	}
}

func TestWorkflowWaitingDriveIncludesEventSubscription(t *testing.T) {
	for _, hosted := range []bool{false, true} {
		t.Run(map[bool]string{false: "foreground", true: "hosted"}[hosted], func(t *testing.T) {
			f, root, streams := claudeConsumer(t)
			if hosted {
				ctx, cancel := context.WithCancel(context.Background())
				var consumers sync.WaitGroup
				defer func() { cancel(); consumers.Wait() }()
				streams.consumerContext, streams.consumerWaits = ctx, &consumers
			}
			result, err := consumeWorkflow(streams, f, root, "native-consumer")
			if err != nil || result.Boundary != workflowHostActionBoundary || len(result.Operations) != 1 || result.Operations[0].Kind != workflow.ExecutionStart {
				t.Fatalf("waiting drive = %+v %v", result, err)
			}
			quotedRoot := "'" + strings.ReplaceAll(root, "'", "'\"'\"'") + "'"
			if runtime.GOOS == "windows" {
				quotedRoot = "'" + strings.ReplaceAll(root, "'", "''") + "'"
			}
			want := "formal-gates workflow events --root " + quotedRoot + " --run-id native-consumer --follow"
			for _, machine := range []bool{false, true} {
				var output bytes.Buffer
				presentation := streams
				presentation.Stdout, presentation.Stderr = &output, &bytes.Buffer{}
				if code, err := printCurrentWorkflowConsumption(presentation, f, result, machine, nil); err != nil || code != 0 {
					t.Fatalf("drive presentation = %d %v", code, err)
				}
				if machine {
					before, err := json.Marshal(result)
					if err != nil {
						t.Fatal(err)
					}
					var actual bytes.Buffer
					if err := json.Compact(&actual, output.Bytes()); err != nil || !bytes.Equal(actual.Bytes(), before) {
						t.Fatalf("machine presentation changed original projection: actual %s expected %s %v", output.String(), before, err)
					}
				} else {
					if !strings.Contains(output.String(), want) {
						t.Fatal("the reply omitted the subscription", output.String())
					}
				}
			}
		})
	}
}
