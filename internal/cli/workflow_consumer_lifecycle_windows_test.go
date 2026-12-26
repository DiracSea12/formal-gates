//go:build windows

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
	"slices"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/app"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
	"formal-gates/internal/mcp"
)

func TestWorkflowChildFailureKeepsIndependentConsumerUntilServiceEOF(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, streams := workflowHostBoundaryFixture(t, false)
	reviseWorkflowSliceDeliverables(t, f, root)
	parent, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	childIDs := make([]string, 0, len(parent.SliceChildren))
	issued := map[string]string{}
	for _, id := range parent.SliceChildren {
		childIDs = append(childIDs, id)
		child, err := testDependencies().Open(root, id)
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
		current, err := child.Drive()
		if err != nil {
			t.Fatal(err)
		}
		for _, material := range current.WorkerMaterials {
			issued[material.Path] = id
		}
	}
	slices.Sort(childIDs)
	failed, healthy := childIDs[0], childIDs[1]
	serviceCtx, stopService := context.WithCancel(context.Background())
	defer stopService()
	var consumers sync.WaitGroup
	streams.consumerContext, streams.consumerWaits = serviceCtx, &consumers
	streams.consumerRuns = &sync.Map{}
	streams.nativeCall = &host.Call{Provider: host.Codex, Session: os.Getenv("CODEX_THREAD_ID")}
	streams.owner = &app.OwnerBinding{Session: os.Getenv("CODEX_THREAD_ID")}
	streams.nativeChildAvailable = func(provider string) bool {
		return provider == host.Codex
	}
	healthyStarted, healthyStopped := make(chan struct{}), make(chan struct{})
	failedArrived, releaseFailure := make(chan struct{}), make(chan struct{})
	var startOnce, failedOnce, stoppedOnce sync.Once
	streams.nativeChild = func(ctx context.Context, request any) (json.RawMessage, error) {
		op, ok := request.(workflow.ExecutionOperation)
		id := issued[op.Material.Path]
		if !ok || op.Ref.Validate() != nil || id == "" || op.Parent != streams.nativeCall.Session || op.Workspace == "" || op.Kind != workflow.ExecutionStart && op.Kind != workflow.ExecutionObserve {
			return nil, fmt.Errorf("native request lost original execution")
		}
		if id == failed {
			failedOnce.Do(func() { close(failedArrived) })
			select {
			case <-releaseFailure:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return nil, errors.New("original failed child could not submit its result")
		}
		startOnce.Do(func() {
			close(healthyStarted)
		})
		<-ctx.Done()
		stoppedOnce.Do(func() { close(healthyStopped) })
		return nil, ctx.Err()
	}
	in, feed := io.Pipe()
	defer in.Close()
	defer feed.Close()
	var output, diagnostics lockedTestBuffer
	served := make(chan int, 1)
	go func() {
		code := mcp.ServeToolsWithContext(serviceCtx, in, &output, &diagnostics, nil, func(callCtx context.Context, _ string, _ json.RawMessage, _ func(any) error, _ json.RawMessage) (any, error) {
			current := streams
			current.Context = callCtx
			return consumeWorkflow(current, f, root, parent.RunID)
		}, nil, nil)
		stopService()
		consumers.Wait()
		served <- code
	}()
	fmt.Fprintln(feed, `{"id":1,"method":"tools/call","params":{"name":"drive","arguments":{}}}`)
	// Inject the failure only after both original native calls have arrived.
	waitNativeCalls(t, testWaitContext(t, t.Context()), serviceCtx.Done(), failedArrived, healthyStarted)
	close(releaseFailure)
	waitSelectionOutputUntil(t, &output, `original failed child could not submit its result`, serviceCtx.Done())
	select {
	case <-healthyStarted:
	default:
		t.Fatal("known child error returned before the independent native handoff")
	}
	select {
	case <-healthyStopped:
		t.Fatal("foreground failure stopped the independent consumer")
	default:
	}
	for _, id := range []string{parent.RunID, healthy} {
		if _, active := streams.consumerRuns.Load(f.Root() + "\x00" + id); !active {
			t.Fatal("foreground released original connection owner", id)
		}
	}
	var response struct {
		Result struct{ Content []struct{ Text string } }
	}
	if err := json.Unmarshal([]byte(output.String()), &response); err != nil {
		t.Fatal(err, output.String())
	}
	var result workflowConsumption
	if len(response.Result.Content) != 1 || json.Unmarshal([]byte(response.Result.Content[0].Text), &result) != nil {
		t.Fatal(output.String())
	}
	if len(result.Children[failed].Blocked) != 1 || result.Children[healthy].Run.RunID != healthy {
		t.Fatal("snapshot lost per-child attribution", result.Blocked, result.Children[failed].Blocked, result.Children[healthy].Blocked)
	}
	// The returned value is detached from the running consumer's projection.
	result.Children[failed] = workflowConsumption{Boundary: "changed returned copy"}
	feed.Close()
	wait := testWaitContext(t, t.Context())
	select {
	case code := <-served:
		if code != 0 || diagnostics.String() != "" {
			t.Fatal(code, diagnostics.String())
		}
	case <-wait.Done():
		t.Fatal("service EOF did not settle original consumers", wait.Err())
	}
	select {
	case <-healthyStopped:
	default:
		t.Fatal("service EOF did not cancel its original native wait")
	}
	for _, id := range append(childIDs, parent.RunID) {
		if _, active := streams.consumerRuns.Load(f.Root() + "\x00" + id); active {
			t.Fatal("EOF retained original connection owner", id)
		}
	}
}

func TestWorkflowChildFailureDoesNotBlockIndependentSuccessor(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	f, root, streams := workflowHostBoundaryFixture(t, false)
	for _, pair := range [][]string{{"user.name", "Native Command"}, {"user.email", "native@example.invalid"}} {
		if _, err := (vcs.ExecRunner{}).Run(root, "git", append([]string{"config"}, pair...)...); err != nil {
			t.Fatal(err)
		}
	}
	reviseWorkflowSliceDeliverables(t, f, root, func(plan *developmentplan.GranularityReview) {
		for i := range plan.Batches {
			plan.Batches[i].Checks = []developmentplan.DevelopmentCheck{{ID: plan.Batches[i].ID + "-build", Purpose: developmentplan.CheckFullBuild, Goal: "Inspect the available native Git command"}}
			if plan.Batches[i].Owner == "master-merge" {
				plan.Notes = append(plan.Notes, developmentplan.PlanNote{Batch: plan.Batches[i].ID, Reason: "The integration contract verifies the available native Git command for successor execution"})
			}
		}
		next := plan.Batches[0]
		next.ID = "core-following"
		next.Owner = "core"
		next.DependsOn = []string{"core"}
		next.Artifacts = []string{"following.go"}
		next.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "following-entry", Description: "Implement the following public command"}}
		next.DoD = []developmentplan.DevelopmentCriterion{{ID: "following-contract", Description: "Following public command is available"}}
		next.Checks = []developmentplan.DevelopmentCheck{{ID: "following-build", Purpose: developmentplan.CheckFullBuild, Goal: "Inspect the available native Git command"}}
		plan.Batches = append(plan.Batches, next)
	})
	parent, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	failedID, healthyID := parent.SliceChildren["tooling"], parent.SliceChildren["core"]
	if len(parent.SliceChildren) != 2 || failedID == "" || healthyID == "" || failedID == healthyID {
		t.Fatal("fixture requires distinct failed and healthy children", parent.SliceChildren)
	}
	children := map[string]*app.Application{}
	for _, id := range parent.SliceChildren {
		child, err := testDependencies().Open(root, id)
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
		children[id] = child
	}
	// The bound cancels the consumers too, so a missed wait stops them before it fails.
	ctx, cancel := context.WithCancel(testWaitContext(t, t.Context()))
	var consumers sync.WaitGroup
	defer func() {
		cancel()
		consumers.Wait()
	}()
	streams.Context, streams.consumerContext, streams.consumerWaits = ctx, ctx, &consumers
	streams.consumerRuns = &sync.Map{}
	streams.owner = &app.OwnerBinding{Session: os.Getenv("CODEX_THREAD_ID")}
	streams.nativeCall = &host.Call{Provider: host.Codex, Session: streams.owner.Session}
	streams.nativeChildAvailable = func(provider string) bool {
		return provider == host.Codex
	}
	var diagnostics lockedTestBuffer
	streams.Stderr = &diagnostics
	const failure = "original sibling result is blocked"
	release, successor := make(chan struct{}), make(chan struct{})
	failedArrived, healthyArrived, releaseFailure := make(chan struct{}), make(chan struct{}), make(chan struct{})
	developmentResult := make(chan struct{}, 1)
	gateResults := make(chan struct{}, 2)
	var peerMu sync.Mutex
	var trace []string
	counter, observations := 0, 0
	type nativeTurn struct {
		request      workflow.ExecutionOperation
		fact         workflow.ExecutionObservation
		complete     func() error
		terminal     bool
		failure      error
		observations int
	}
	turns := map[string]nativeTurn{}
	streams.nativeChild = func(callCtx context.Context, request any) (json.RawMessage, error) {
		input, ok := request.(workflow.ExecutionOperation)
		if !ok || input.Ref.Validate() != nil {
			err := fmt.Errorf("native call lost its exact issued execution")
			t.Error(err)
			return nil, err
		}
		if input.Kind == workflow.ExecutionObserve {
			peerMu.Lock()
			defer peerMu.Unlock()
			turn, exists := turns[input.Directory]
			expected := turn.request
			expected.Kind, expected.Reference = workflow.ExecutionObserve, turn.fact.Reference
			if !exists || !bytes.Equal(mustJSON(t, input), mustJSON(t, expected)) {
				err := fmt.Errorf("observation differs from its original native request: %v", input.Ref)
				t.Error(err)
				return nil, err
			}
			turn.observations++
			turns[input.Directory] = turn
			if turn.failure != nil {
				return nil, turn.failure
			}
			if !turn.terminal {
				if err := turn.complete(); err != nil {
					return nil, err
				}
				turn.terminal = true
				turns[input.Directory] = turn
			}
			observations++
			fact := turn.fact
			fact.Kind, fact.Cause = workflow.ExecutionEnded, workflow.ExecutionCompleted
			return json.Marshal(fact)
		}
		if input.Kind != workflow.ExecutionStart {
			err := fmt.Errorf("unsupported native operation %s", input.Kind)
			t.Error(err)
			return nil, err
		}
		var original worker.Material
		if err := readJSONFileInto(input.Material.Path, &original); err != nil {
			return nil, err
		}
		owner := children[original.Input.RunID]
		if owner == nil || input.Ref.RunID != original.Input.RunID ||
			input.Ref.Task != original.Input.Pending.Task || input.Ref.AttemptID != original.Input.Pending.AttemptID ||
			input.Material.ActionID != original.Input.Pending.ActionID || input.Material.AttemptID != original.Input.Pending.AttemptID ||
			input.Provider != original.Input.Provider || !input.Choice.Equal(original.Input.Execution) || input.Parent != streams.nativeCall.Session {
			err := fmt.Errorf("native start differs from its original child input: %v", input.Ref)
			t.Error(err)
			return nil, err
		}
		peerMu.Lock()
		_, exists := turns[input.Directory]
		if !exists {
			turns[input.Directory] = nativeTurn{request: input}
		}
		peerMu.Unlock()
		if exists {
			err := fmt.Errorf("original native worker was started twice: %v", input.Ref)
			t.Error(err)
			return nil, err
		}
		if original.Input.Validation.Development != nil && original.Input.Validation.Development.Batch.Owner == "tooling" {
			peerMu.Lock()
			turn := turns[input.Directory]
			turn.failure = errors.New(failure)
			turns[input.Directory] = turn
			peerMu.Unlock()
			close(failedArrived)
			select {
			case <-releaseFailure:
			case <-callCtx.Done():
				return nil, callCtx.Err()
			}
			return nil, errors.New(failure)
		}
		if original.Input.Validation.Development != nil && original.Input.Validation.Development.Batch.ID == "core" {
			close(healthyArrived)
		}
		if original.Input.Validation.Development != nil && original.Input.Validation.Development.Batch.ID == "core-following" {
			peerMu.Lock()
			trace = append(trace, "batch:core-following")
			peerMu.Unlock()
			close(successor)
			<-callCtx.Done()
			return nil, callCtx.Err()
		}
		select {
		case <-release:
		case <-callCtx.Done():
			return nil, callCtx.Err()
		}
		peerMu.Lock()
		defer peerMu.Unlock()
		counter++
		var complete func() error
		fact, err := runWorkflowLifecycleNativePeer(t, owner, input, original, counter, &trace, &complete, streams.Services)
		if err != nil {
			return nil, err
		}
		completionSignal := developmentResult
		if original.Input.Validation.Gate != nil {
			completionSignal = gateResults
		}
		{
			completeNativeTurn := complete
			complete = func() error {
				if err := completeNativeTurn(); err != nil {
					return err
				}
				completionSignal <- struct{}{}
				return nil
			}
		}
		turns[input.Directory] = nativeTurn{request: input, fact: fact, complete: complete}

		return json.Marshal(fact)
	}

	type outcome struct {
		result workflowConsumption
		err    error
	}
	done := make(chan outcome, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		result, err := consumeWorkflow(streams, f, root, parent.RunID)
		done <- outcome{result, err}
	}()
	// Native preparation precedes the sibling failure being tested.
	waitNativeCalls(t, ctx, finished, failedArrived, healthyArrived)
	close(releaseFailure)
	peerMu.Lock()
	var failedRequest workflow.ExecutionOperation
	for _, turn := range turns {
		if turn.request.Ref.RunID == failedID {
			failedRequest = turn.request
		}
	}
	peerMu.Unlock()
	select {
	case value := <-done:
		failed, healthy := value.result.Children[failedID], value.result.Children[healthyID]
		if value.err != nil || value.result.Boundary != workflowBlocked || value.result.Run.RunID != parent.RunID {
			t.Fatal("foreground lost the original failure boundary", value.result, value.err)
		}
		if len(value.result.Blocked) != 1 || value.result.Blocked[failedID+":"+failedRequest.Ref.ExecutionID] != failure ||
			failed.Run.RunID != failedID || len(failed.Blocked) != 1 || failed.Blocked[failedRequest.Ref.ExecutionID] != failure {
			t.Fatal("foreground lost the original failure or its child attribution", value.result.Blocked, failed)
		}
		if healthy.Run.RunID != healthyID || len(healthy.Blocked) != 0 {
			t.Fatal("sibling failure was attributed to the healthy child", healthy)
		}
	case <-ctx.Done():
		t.Fatal("known sibling fault was hidden", ctx.Err())
	}
	for _, id := range []string{parent.RunID, healthyID} {
		if _, active := streams.consumerRuns.Load(f.Root() + "\x00" + id); !active {
			t.Fatal("foreground released original connection owner", id)
		}
	}
	close(release)
	unexpected := make(chan string, 1)
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-successor:
				return
			case <-ticker.C:
				for _, child := range children {
					current, err := child.Show()
					if err != nil {
						unexpected <- err.Error()
						return
					}
					for _, ask := range current.PendingAsks {
						body, _ := json.Marshal(ask)
						unexpected <- string(body)
						return
					}
				}
			}
		}
	}()
	// Each wait ends on the original completion, a consumer outcome or cancellation.
	waitCompletion := func(signal <-chan struct{}, duty string) {
		t.Helper()
		select {
		case <-signal:
		case reason := <-unexpected:
			t.Fatal("independent native result reached an unexpected real decision", reason)
		case value := <-done:
			t.Fatal("consumer stopped before the original completion", duty, value.result.Boundary, value.result.Blocked, value.err)
		case <-ctx.Done():
			t.Fatal("original native completion was cancelled", duty, ctx.Err())
		}
	}
	waitCompletion(developmentResult, "development")
	for range 2 {
		waitCompletion(gateResults, "gate")
	}

	// The consumer must accept the terminal gate records and dispatch the successor.
	select {
	case reason := <-unexpected:
		t.Fatal("independent native result reached an unexpected real decision", reason)
	case <-successor:
	case value := <-done:
		t.Fatal("consumer stopped before the independent successor", value.result.Boundary, value.result.Blocked, value.err)
	case <-ctx.Done():
		t.Fatal("independent successor wait was cancelled", ctx.Err())
	}
	peerMu.Lock()
	observed := append([]string(nil), trace...)
	observedCalls := observations
	peerMu.Unlock()
	if observedCalls < 3 {
		t.Fatal("original development and both gates were not observed", observedCalls)
	}
	if len(observed) != 4 || observed[0] != "batch:core" || observed[3] != "batch:core-following" {
		t.Fatal("successor did not follow original development and both gates", observed)
	}
	gates := append([]string(nil), observed[1:3]...)
	slices.Sort(gates)
	if !slices.Equal(gates, []string{"gate:complexity-gate", "gate:implementation-quality-gate"}) {
		t.Fatal("successor did not follow each original gate exactly once", observed)
	}
	peerMu.Lock()
	if len(turns) != 5 {
		t.Error("original workers were not each started exactly once", len(turns))
	}
	for _, turn := range turns {
		if turn.failure != nil {
			if turn.request.Ref != failedRequest.Ref || turn.failure.Error() != failure || turn.observations == 0 || turn.terminal {
				t.Error("failed start lost its original nonterminal observation", turn)
			}
		} else if turn.request.Ref.RunID != healthyID || turn.complete != nil && (!turn.terminal || turn.observations == 0) {
			t.Error("healthy completion lost its original observation or child", turn)
		}
	}
	peerMu.Unlock()
	if destination := os.Getenv("FORMAL_GATES_TEST_EVIDENCE"); destination != "" {
		if err := os.MkdirAll(destination, 0700); err != nil {
			t.Fatal(err)
		}
		peerMu.Lock()
		for directory, turn := range turns {
			files := map[string]string{}
			for _, path := range []string{filepath.Join(directory, "native-request.json"), turn.request.Material.Path, turn.fact.Source, filepath.Join(directory, "source.json"), filepath.Join(directory, "native-tool-calls.jsonl"), filepath.Join(directory, "tool-facts.jsonl"), filepath.Join(root, app.EngineNamespace, turn.request.Ref.RunID, "state.json")} {
				if path == "" {
					continue
				}
				body, err := os.ReadFile(path)
				if os.IsNotExist(err) {
					continue
				}
				if err != nil {
					peerMu.Unlock()
					t.Fatal(err)
				}
				files[path] = string(body)
			}
			body, err := json.Marshal(map[string]any{"operation": turn.request, "registered": turn.fact, "terminal": turn.terminal, "observations": turn.observations, "files": files})
			if err != nil {
				peerMu.Unlock()
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(destination, turn.request.Ref.RunID+"-"+filepath.Base(directory)+".json"), body, 0600); err != nil {
				peerMu.Unlock()
				t.Fatal(err)
			}
		}
		peerMu.Unlock()
	}
	cancel()
	consumers.Wait()
}

// The peer supplies original native turn records and uses only the managed
// workspace/submission tools; the real consumer accepts the resulting evidence.
func runWorkflowLifecycleNativePeer(t *testing.T, owner *app.Application, input workflow.ExecutionOperation, original worker.Material, sequence int, trace *[]string, complete *func() error, services harness.ExecutionServices) (workflow.ExecutionObservation, error) {
	t.Helper()
	if input.Kind != workflow.ExecutionStart || input.Ref.RunID != original.Input.RunID || input.Parent != os.Getenv("CODEX_THREAD_ID") {
		return workflow.ExecutionObservation{}, fmt.Errorf("native call changed original input")
	}
	session := fmt.Sprintf("01900000-0000-7000-8000-%012d", sequence)
	turn := fmt.Sprintf("native-turn-%d", sequence)
	reference := nativeConsumerSource(t, input, session, turn)
	fact := nativeConsumerFact(t, input, reference, workflow.ExecutionStarted, "")
	event, err := owner.ExecutionObservation(input.Ref, fact, host.Call{Provider: host.Codex, Session: input.Parent})
	if err != nil {
		return workflow.ExecutionObservation{}, err
	}
	if _, _, err := owner.Submit(event); err != nil {
		return workflow.ExecutionObservation{}, err
	}
	semantic := map[string]any{"findings": []any{}}
	if development := original.Input.Validation.Development; development != nil {
		batch := development.Batch
		*trace = append(*trace, "batch:"+batch.ID)
		for _, path := range batch.Artifacts {
			if _, err := os.Stat(filepath.Join(input.Workspace, path)); os.IsNotExist(err) {
				edit, _ := json.Marshal(map[string]any{"action": "create", "name": path, "content": "package command\n"})
				if _, err := workertest.Tool(input.Directory, "workspace", session, edit, services); err != nil {
					return workflow.ExecutionObservation{}, err
				}
			}
		}
		dod := make([]string, len(batch.DoD))
		for i := range dod {
			dod[i] = "The original public behavior is implemented"
		}
		semantic = map[string]any{"summary": "Implemented the isolated command component", "commands": []string{"git --version"}, "completion": map[string]any{"dod": dod, "handoff": "Ready for the original checks and gates"}}
	} else if gate := original.Input.Validation.Gate; gate != nil {
		*trace = append(*trace, "gate:"+gate.Gate)
	} else {
		return workflow.ExecutionObservation{}, fmt.Errorf("unexpected original handler %s", original.Input.Handler)
	}
	body, _ := json.Marshal(semantic)
	if _, err := workertest.Tool(input.Directory, "submit", session, body, services); err != nil {
		return workflow.ExecutionObservation{}, err
	}
	nativeConsumerRecord(t, reference.Transcript, map[string]any{"type": "token_usage_record", "payload": map[string]any{"thread_id": session, "turn_id": turn, "response_id": "response-" + turn, "usage": map[string]int{"input_tokens": 13, "cached_input_tokens": 5, "output_tokens": 3}, "thread_token_usage": map[string]int{"input_tokens": 13, "cached_input_tokens": 5, "output_tokens": 3}}})
	*complete = func() error {
		nativeConsumerRecord(t, reference.Transcript, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "task_complete", "turn_id": turn}})
		return nil
	}
	return *event.Execution, nil
}
