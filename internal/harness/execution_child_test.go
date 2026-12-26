package harness_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"formal-gates/internal/installation"
	"formal-gates/internal/mcp"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/cli"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
	"formal-gates/internal/testservice"
)

func TestRegisteredNativeChildUsesPublicApplicationAndOriginalChannel(t *testing.T) {
	if os.Getenv("FORMAL_GATES_REGISTERED_CHILD_PEER") != "1" {
		root, err := filepath.Abs("../..")
		if err != nil {
			t.Fatal(err)
		}
		sourcePath := filepath.Join(root, "internal", "installation", "platform_adapter.go")
		source, err := os.ReadFile(sourcePath)
		if err != nil {
			t.Fatal(err)
		}
		const mapStart = "platformAdapters = map[string]platformAdapter{"
		const declaration = "\n\t\t\"local-execution-peer\": {hook: genericHook},"
		if bytes.Count(source, []byte(mapStart)) != 1 {
			t.Fatal("native peer installation map is not uniquely declared")
		}
		projected := bytes.Replace(source, []byte(mapStart), []byte(mapStart+declaration), 1)
		if bytes.Count(projected, []byte(declaration)) != 1 || !bytes.Equal(bytes.Replace(projected, []byte(declaration), nil, 1), source) {
			t.Fatal("native peer installation projection changed more than its declaration")
		}
		directory := t.TempDir()
		backing := filepath.Join(directory, "platform_adapter.go")
		if err := os.WriteFile(backing, projected, 0600); err != nil {
			t.Fatal(err)
		}
		overlay := filepath.Join(directory, "overlay.json")
		writeExecutionJSON(t, overlay, map[string]any{"Replace": map[string]string{sourcePath: backing}})
		binary := filepath.Join(directory, "native-child.test.exe")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		command := exec.Command("go", "test", "-c", "-overlay="+overlay, "-o", binary, "./internal/harness")
		command.Dir = root
		if body, err := testservice.CombinedOutput(t, ctx, command); err != nil {
			t.Fatalf("compile native peer installation: %v\n%s", err, body)
		}
		t.Logf("native peer installation source=%x projection=%x", sha256.Sum256(source), sha256.Sum256(projected))
		command = exec.Command(binary, "-test.run=^TestRegisteredNativeChildUsesPublicApplicationAndOriginalChannel$", "-test.v", "-test.timeout=5m")
		command.Env = append(os.Environ(), "FORMAL_GATES_REGISTERED_CHILD_PEER=1")
		if body, err := testservice.CombinedOutput(t, ctx, command); err != nil {
			t.Fatalf("registered native child: %v\n%s", err, body)
		} else {
			t.Log(string(body))
		}
		return
	}
	const provider = "local-execution-peer"
	decodedCalls := make(chan host.Call, 2)
	if err := harness.RegisterExecutionPeer(func(fields map[string]json.RawMessage, _ *host.CallSource) (host.Call, error) {
		raw := fields["local-execution-peer/call"]
		if len(raw) == 0 {
			return host.Call{}, nil
		}
		var call host.Call
		if err := json.Unmarshal(raw, &call); err != nil {
			return host.Call{}, err
		}
		call.Provider = provider
		decodedCalls <- call
		return call, nil
	}); err != nil {
		t.Fatal(err)
	}
	f, dependencies, services, root, controller := newNativeExecutionApplication(t, provider, `["local","peer"]`, provider)
	var start app.StartRequest
	readExecutionJSON(t, filepath.Join(root, ".gates", "engine", "native-execution", "request.json"), &start)
	if _, err := installation.ResolveEngineAdmissionForRun(root, start.InstalledTargetIdentity, start.AdmissionRegistryPath); err != nil {
		t.Fatalf("original fixture installation record=%s registry=%s launcher=%s: %v", start.InstalledTargetIdentity, start.AdmissionRegistryPath, os.Args[0], err)
	}
	parentCall := host.Call{Provider: provider, Session: controller.Parent, Turn: "original-turn", CallID: "original-drive"}
	otherCall := host.Call{Provider: provider, Session: "other-parent", Turn: "other-turn", CallID: "other-operations"}
	verifiedCalls := make(chan host.Call, 4)
	dependencies.VerifyExecutionObservation = func(op workflow.ExecutionOperation, fact workflow.ExecutionObservation, caller host.Call) (workflow.ExecutionObservation, error) {
		verified, err := harness.VerifyExecutionObservation(op, fact, caller, services)
		if err == nil && caller != (host.Call{}) {
			verifiedCalls <- caller
		}
		return verified, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	in, input := io.Pipe()
	output, out := io.Pipe()
	defer in.Close()
	defer input.Close()
	defer output.Close()
	defer out.Close()
	var stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- cli.Run("formal-gates", []string{"workflow", "serve", "--root", root}, cli.IO{
			Application: dependencies, Services: services, Context: ctx, Stdin: in, Stdout: out, Stderr: &stderr,
		})
	}()
	encoder, decoder := json.NewEncoder(input), json.NewDecoder(output)
	write := func(value any) {
		t.Helper()
		if err := encoder.Encode(value); err != nil {
			t.Fatal(err)
		}
	}
	write(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{"experimental": map[string]any{"formal-gates/nativeChild": map[string]any{"provider": provider, "version": 1}}}}})
	var frame struct {
		ID     json.RawMessage
		Method string
		Params json.RawMessage
		Result json.RawMessage
		Error  json.RawMessage
	}
	if err := decoder.Decode(&frame); err != nil || string(frame.ID) != "1" {
		t.Fatal("original initialize", err)
	}
	write(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/call", "params": map[string]any{"name": "worker", "arguments": map[string]any{"root": root, "operation": "operations"}, "_meta": map[string]any{"local-execution-peer/call": otherCall}}})
	if err := decoder.Decode(&frame); err != nil || string(frame.ID) != "3" || len(frame.Error) != 0 || strings.Contains(string(frame.Result), `"isError":true`) {
		t.Fatalf("other original caller projection: %+v %v", frame, err)
	}
	write(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{
		"name": "drive", "arguments": map[string]any{"root": root}, "_meta": map[string]any{
			"local-execution-peer/call": parentCall, "formal-gates/related-request-id": 2, "formal-gates/native-child-start": true,
		},
	}})
	var operation workflow.ExecutionOperation
	var starts, completions int
	for {
		frame = struct {
			ID     json.RawMessage
			Method string
			Params json.RawMessage
			Result json.RawMessage
			Error  json.RawMessage
		}{}
		if err := decoder.Decode(&frame); err != nil {
			t.Fatal(err)
		}
		if string(frame.ID) == "2" {
			if len(frame.Error) != 0 {
				t.Fatalf("public drive failed: %s", frame.Error)
			}
			if text, work := readDriveReply(t, frame.Result); len(work) != 1 || work[0].Kind != app.WorkVerify || !strings.HasPrefix(work[0].Item, "native-execution/") {
				t.Fatalf("public original review verification successor=%s", text)
			}
			if evidence := os.Getenv("FORMAL_GATES_EXECUTION_EVIDENCE"); evidence != "" {
				if err := os.WriteFile(filepath.Join(evidence, "public-response.json"), frame.Result, 0600); err != nil {
					t.Fatal(err)
				}
			}
			break
		}
		if frame.Method != "formal-gates/nativeChild" {
			t.Fatalf("unexpected original method %s", frame.Method)
		}
		if err := json.Unmarshal(frame.Params, &operation); err != nil {
			t.Fatal(err)
		}
		if operation.Provider != provider || operation.Parent != parentCall.Session || operation.Ref.Validate() != nil {
			t.Fatalf("issued child identity=%+v", operation)
		}
		if starts == 0 {
			archiveExecutionEvidence(t, root, operation.Directory)
		}
		fact, err := performLocalChild(f, operation, services)
		if err != nil {
			t.Fatal(err)
		}
		if operation.Kind == workflow.ExecutionStart {
			var related struct {
				Metadata map[string]json.RawMessage `json:"_meta"`
			}
			if err := json.Unmarshal(frame.Params, &related); err != nil || string(related.Metadata["formal-gates/related-request-id"]) != "2" {
				t.Fatalf("native start must refer to its original drive request: %+v %v", related, err)
			}
			starts++
		} else if fact.Kind == workflow.ExecutionEnded {
			completions++
		}
		write(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": fact})
	}
	input.Close()
	if code := <-done; code != 0 {
		t.Fatal("public transport exit", code, stderr.String())
	}
	for _, want := range []host.Call{otherCall, parentCall} {
		select {
		case got := <-decodedCalls:
			if got != want {
				t.Fatalf("native metadata changed: got=%+v want=%+v", got, want)
			}
		default:
			t.Fatalf("original tools/call was not decoded: %+v", want)
		}
	}
	if len(verifiedCalls) != 2 {
		t.Fatalf("original child source calls=%d", len(verifiedCalls))
	}
	for len(verifiedCalls) > 0 {
		if got := <-verifiedCalls; got != parentCall {
			t.Fatalf("source verifier lost original caller: %+v", got)
		}
	}
	if starts != 1 || completions != 1 {
		t.Fatalf("original operations start=%d complete=%d", starts, completions)
	}
	reopened, err := dependencies.Open(root, "native-execution")
	if err != nil {
		t.Fatal(err)
	}
	view, err := reopened.AdmitAndAdvance(ctx, app.Session{ObserveOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	attempt := view.Run.EndedAttempts[operation.Ref.Task]
	if len(attempt.Executions) != 1 || attempt.Executions[0].ID != operation.Ref.ExecutionID || attempt.Executions[0].Observed == nil || attempt.Executions[0].Observed.Kind != workflow.ExecutionEnded || attempt.Executions[0].Observed.Cause != workflow.ExecutionCompleted || view.Run.Next.Operator == nil {
		t.Fatalf("original public completion lost: %+v %v", attempt, view.Run.Next.Operator)
	}
	if operation.Reference.Provider != provider || !bytes.Equal(attempt.Executions[0].Reference.Payload, operation.Reference.Payload) {
		t.Fatal("completed execution did not retain the platform's exact handle", attempt.Executions[0].Reference, operation.Reference)
	}
	var stored struct{ Content workflow.State }
	readExecutionJSON(t, filepath.Join(root, ".gates", "engine", "native-execution", "state.json"), &stored)
	ended := stored.Content
	result := ended.Results[attempt.ActionID]
	digest := sha256.Sum256(operation.Request)
	if len(ended.StagedResults) != 0 || result.Execution != operation.Ref || result.Outcome != workflow.OutcomePass || result.Review == nil || result.Review.Message != fmt.Sprintf("Original child input %x", digest) || len(view.Run.ReviewVerifications) != 1 {
		t.Fatalf("original result or verification successor lost: result=%+v staged=%+v next=%+v", result, ended.StagedResults, view.Run.Next)
	}
	if original, err := os.ReadFile(filepath.Join(operation.Directory, "native-request.json")); err != nil || !bytes.Equal(original, operation.Request) {
		t.Fatal("native child changed its original signed request", err)
	}
	var checks []string
	for _, check := range review.RequiredVerificationChecks() {
		checks = append(checks, fmt.Sprintf("Verified %s against the issued review material and native result %s", check, result.Digest))
	}
	candidate, err := reopened.PrepareControl(app.ControlInput{ReviewVerification: &app.ReviewVerificationInput{Digest: result.Digest, Verification: checks}})
	if err != nil || candidate.Event.Observation == nil || candidate.Event.Observation.Subject != attempt.ActionID ||
		candidate.Event.Observation.Review.ResultDigest != result.Digest {
		t.Fatal("verification could not bind the actual original result", err)
	}
	accepted, successor, err := reopened.SubmitControl(host.Call{}, candidate, nil)
	if err != nil || accepted.Status != "ACCEPTED" || accepted.EventID != string(candidate.Event.ID) ||
		len(successor.ReviewVerifications) != 0 || len(accepted.Refill) != 1 {
		t.Fatalf("original operator proof did not dispatch its successor: acceptance=%+v next=%+v error=%v",
			accepted, successor.Next, err)
	}
	action := successor.PendingActions[accepted.Refill[0]]
	if action.ActionID == "" || action.ActionID == attempt.ActionID || action.ReviewSeries != review.StartReadiness ||
		action.AttemptID == "" || action.AttemptID == attempt.ID {
		t.Fatalf("accepted original proof did not issue independent readiness work: %+v", action)
	}
	prepared, err := reopened.Drive()
	material := prepared.WorkerMaterials[action.ActionID]
	if err != nil || prepared.PendingActions[action.ActionID] != action || material.ActionID != action.ActionID ||
		material.AttemptID != action.AttemptID || material.Digest == "" {
		t.Fatalf("dispatched successor lost its signed material: %+v %v", material, err)
	}
	if body, err := os.ReadFile(material.Path); err != nil || fmt.Sprintf("sha256:%x", sha256.Sum256(body)) != material.Digest {
		t.Fatal("successor material differs from its signed original bytes", err)
	}
	t.Logf("accepted operator event=%s original result=%s automatic successor=%s material=%s", accepted.EventID, result.Digest, action.ActionID, material.Digest)
	t.Logf("registered provider=%s exact=%+v start=%d completed=%d next=%+v", provider, operation.Ref, starts, completions, view.Run.Next.Operator)
	t.Run("stop after reconnect", func(t *testing.T) { testLocalChildStop(t, provider) })
}

func performLocalChild(application *app.Application, operation workflow.ExecutionOperation, services harness.ExecutionServices) (workflow.ExecutionObservation, error) {
	ref := host.Invocation{Provider: operation.Provider, Session: operation.Locator, Parent: operation.Parent, RunID: "activation-" + operation.Ref.ExecutionID, Transcript: filepath.Join(operation.Directory, "native-session.jsonl"), UsageTranscript: filepath.Join(operation.Directory, "native-events.jsonl")}
	handle, _ := json.Marshal(map[string]any{"worker": ref.Session, "issuer": ref.Parent, "epoch": ref.RunID, "threadLog": ref.Transcript, "usageLog": ref.UsageTranscript})
	fact := workflow.ExecutionObservation{Ref: operation.Ref, RequestDigest: operation.RequestDigest, Reference: workflow.NativeHandle{Provider: operation.Provider, Payload: handle}, Kind: workflow.ExecutionStarted}
	if operation.Kind != workflow.ExecutionStart && (operation.Reference.Provider != operation.Provider || !bytes.Equal(operation.Reference.Payload, handle)) {
		return fact, fmt.Errorf("signed %s does not carry the exact original peer handle", operation.Kind)
	}
	var records []any
	records = append(records, map[string]any{"header": map[string]any{"id": ref.Session, "parentSession": ref.Parent, "origin": "subagent", "isSeeded": false, "cwd": operation.Workspace}, "inheritedEventCount": 0})
	event := func(kind string, data any) {
		records = append(records, map[string]any{"sessionId": ref.Session, "event": map[string]any{"seq": len(records) - 1, "type": kind, "data": data}})
	}
	event("turn/start", map[string]any{"turn": 0})
	event("subagent/descriptor", map[string]any{"version": 3, "mode": "continuable"})
	event("request/header", map[string]any{"header": map[string]any{"config": map[string]any{"provider": "local", "model": "peer"}}})
	event("user/message", map[string]any{"role": "user", "content": string(operation.Request)})
	writeRecords := func() error {
		file, err := os.Create(ref.Transcript)
		if err != nil {
			return err
		}
		defer file.Close()
		usage, err := os.Create(ref.UsageTranscript)
		if err != nil {
			return err
		}
		defer usage.Close()
		for _, record := range records {
			if err := json.NewEncoder(file).Encode(record); err != nil {
				return err
			}
			if row, ok := record.(map[string]any); ok {
				if event, ok := row["event"].(map[string]any); ok && event["type"] == "assistant/message" {
					if err := json.NewEncoder(usage).Encode(record); err != nil {
						return err
					}
				}
			}
		}
		return nil
	}
	if err := writeRecords(); err != nil {
		return workflow.ExecutionObservation{}, err
	}
	native := map[string]any{"id": ref.Session, "runId": ref.RunID}
	if operation.Kind == workflow.ExecutionObserve {
		caller := host.Call{Provider: operation.Provider, Session: ref.Session, Parent: ref.Parent}
		_, registered, err := application.Dependencies().ResolveCallingWorker(context.Background(), application.Root(), caller, true)
		if err != nil || registered.Ref != operation.Ref || !bytes.Equal(registered.Reference.Payload, handle) {
			return fact, fmt.Errorf("original caller registration differs: %v %w", registered.Ref, err)
		}
		wrong := caller
		wrong.Session += "-other"
		if _, err := application.WorkerExecution(operation.Ref, wrong); err == nil {
			return fact, fmt.Errorf("another native caller acquired the original worker")
		}
		if _, _, err := application.Dependencies().ResolveCallingWorker(context.Background(), application.Root(), wrong, true); err == nil {
			return fact, fmt.Errorf("another native caller discovered the original worker")
		}
		if _, err := application.WorkerExecution(operation.Ref, caller); err != nil {
			return fact, err
		}
		digest := sha256.Sum256(operation.Request)
		semantic, _ := json.Marshal(map[string]any{"findings": []any{}, "message": fmt.Sprintf("Original child input %x", digest)})
		if _, err := workertest.Tool(operation.Directory, "submit", ref.Session, semantic, services); err != nil {
			return fact, err
		}
		live, err := application.AdmitAndAdvance(context.Background(), app.Session{ObserveOnly: true})
		if err != nil {
			return fact, err
		}
		active := live.Run.Attempts[operation.Ref.Task]
		if len(active.Executions) != 1 || active.Executions[0].ID != operation.Ref.ExecutionID || active.Executions[0].Observed == nil || active.Executions[0].Observed.Kind != workflow.ExecutionStarted || active.Executions[0].Termination() != nil || active.Ended || live.Run.Next.Operator != nil || len(live.Run.ReviewVerifications) != 0 {
			return fact, fmt.Errorf("semantic submission changed the original live execution or created its successor: %+v", active)
		}
		statePath := filepath.Join(application.Root(), ".gates", "engine", operation.Ref.RunID, "state.json")
		beforeBody, err := os.ReadFile(statePath)
		if err != nil {
			return fact, err
		}
		var beforeEnvelope struct{ Content workflow.State }
		if err := json.Unmarshal(beforeBody, &beforeEnvelope); err != nil {
			return fact, err
		}
		before := beforeEnvelope.Content
		staged := before.StagedResults[operation.Ref.ExecutionID]
		if staged.Execution != operation.Ref || staged.Outcome != workflow.OutcomePass || staged.Review == nil || staged.Review.Message != fmt.Sprintf("Original child input %x", digest) || len(before.Results) != 0 {
			return fact, fmt.Errorf("live submission lost its original staged semantic result: %+v", staged)
		}
		stagedReceipt := false
		for _, record := range before.Events {
			stagedReceipt = stagedReceipt || record.Acceptance.Status == "STAGED"
		}
		if !stagedReceipt {
			return fact, fmt.Errorf("original live submission has no STAGED receipt")
		}
		if output := os.Getenv("FORMAL_GATES_EXECUTION_EVIDENCE"); output != "" {
			if err := os.WriteFile(filepath.Join(output, "staged-state.json"), beforeBody, 0600); err != nil {
				return fact, err
			}
		}
		if _, err := workertest.Tool(operation.Directory, "submit", ref.Session, semantic, services); err != nil {
			return fact, fmt.Errorf("original submission replay: %w", err)
		}
		afterBody, err := os.ReadFile(statePath)
		if err != nil {
			return fact, err
		}
		var after struct{ Content workflow.State }
		if err := json.Unmarshal(afterBody, &after); err != nil {
			return fact, err
		}
		if !reflect.DeepEqual(before, after.Content) {
			return fact, fmt.Errorf("replayed original submission changed state before native termination")
		}
		event("assistant/message", map[string]any{"turn": 0, "step": 0, "usage": map[string]any{"inputTokens": len(operation.Request), "cacheReadTokens": 0, "outputTokens": len(semantic)}, "message": map[string]any{"role": "assistant", "content": string(semantic)}})
		event("turn/end", map[string]any{"turn": 0, "reason": map[string]any{"kind": "completed"}})
		if err := writeRecords(); err != nil {
			return fact, err
		}
		fact.Kind, fact.Cause = workflow.ExecutionEnded, workflow.ExecutionCompleted
		native["stopReason"] = "completed"
	} else if operation.Kind == workflow.ExecutionStop {
		event("turn/end", map[string]any{"turn": 0, "reason": map[string]any{"kind": "aborted"}})
		if err := writeRecords(); err != nil {
			return fact, err
		}
		fact.Kind, fact.Cause = workflow.ExecutionEnded, workflow.ExecutionInterrupted
		native["stopReason"] = "aborted"
	} else if operation.Kind != workflow.ExecutionStart {
		return fact, fmt.Errorf("unexpected local native operation %s", operation.Kind)
	}
	fact.Source = filepath.Join(operation.Directory, "native-observation-"+string(fact.Kind)+".json")
	body, err := json.Marshal(struct {
		workflow.ExecutionObservation
		Native any `json:"native"`
	}{fact, native})
	if err == nil {
		err = os.WriteFile(fact.Source, body, 0600)
	}
	return fact, err
}

func testLocalChildStop(t *testing.T, provider string) {
	t.Helper()
	f, dependencies, services, root, controller := newNativeExecutionApplication(t, provider, `["local","peer"]`, provider)
	caller := host.Call{Provider: provider, Session: controller.Parent, Turn: "original-turn", CallID: "original-drive"}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	session := app.Session{Provider: provider, Parent: caller.Session, Caller: caller, NativeStart: func() bool { return true }, ReceiveOperations: func() bool { return true }}
	issued, err := f.AdmitAndAdvance(ctx, session)
	if err != nil || len(issued.Operations) != 1 || issued.Operations[0].Kind != workflow.ExecutionStart {
		t.Fatal("original peer start was not issued", issued.Operations, err)
	}
	start := issued.Operations[0]
	verify := func(op workflow.ExecutionOperation, fact workflow.ExecutionObservation, caller host.Call) (workflow.ExecutionObservation, error) {
		return harness.VerifyExecutionObservation(op, fact, caller, services)
	}
	dependencies.VerifyExecutionObservation = verify
	f, err = dependencies.Open(root, start.Ref.RunID)
	if err != nil {
		t.Fatal(err)
	}
	running, err := performLocalChild(f, start, services)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := observeExecution(f, ctx, app.Session{ObserveOnly: true}, start.Ref, running, caller); err != nil {
		t.Fatal("original peer start was not registered", err)
	}
	request, err := f.PrepareControl(app.ControlInput{Request: workflow.ControlAbort, Reason: "Cancel the original native peer execution."})
	if err != nil {
		t.Fatal(err)
	}
	if accepted, current, err := f.SubmitConversationControl(host.Call{}, request); err != nil || accepted.Status != "ACCEPTED" || current.Status == "ABORTED" {
		t.Fatal("accepted cancellation prematurely settled an active native peer", accepted.Status, current.Status, err)
	}
	stops := make(chan workflow.ExecutionOperation, 2)
	var attempts atomic.Int32
	session.Perform = func(callCtx context.Context, op workflow.ExecutionOperation) (workflow.ExecutionObservation, error) {
		if op.Ref != start.Ref || op.RequestDigest != start.RequestDigest || op.Parent != start.Parent ||
			op.Reference.Provider != provider || !bytes.Equal(op.Reference.Payload, running.Reference.Payload) {
			return workflow.ExecutionObservation{}, fmt.Errorf("original native stop scope changed: %s %v", op.Kind, op.Ref)
		}
		switch op.Kind {
		case workflow.ExecutionObserve:
			return verify(op, running, caller)
		case workflow.ExecutionStop:
			if op.StopDelivery == 0 || op.ControlRequestID == "" {
				return workflow.ExecutionObservation{}, fmt.Errorf("original stop lacks its delivery or control")
			}
			count := attempts.Add(1)
			if count > 2 {
				return workflow.ExecutionObservation{}, fmt.Errorf("unexpected repeated native stop")
			}
			stops <- op
			if count == 1 {
				var disconnected mcp.HostChannel
				_, err := disconnected.NativeChild(callCtx, op)
				return verify(op, harness.ExecutionOperationErrorFact(op, err), caller)
			}
			ended, err := performLocalChild(f, op, services)
			if err != nil {
				return workflow.ExecutionObservation{}, err
			}
			return verify(op, ended, caller)
		default:
			return workflow.ExecutionObservation{}, fmt.Errorf("unexpected native operation %s", op.Kind)
		}
	}
	before, err := f.AdmitAndAdvance(ctx, session)
	if err != nil || len(stops) != 1 || before.Run.Status == "ABORTED" {
		t.Fatal("undelivered stop did not preserve its original live peer", attempts.Load(), before.Run.Status, before.Blocked, err)
	}
	first := <-stops
	f, err = dependencies.Open(root, start.Ref.RunID)
	if err != nil {
		t.Fatal(err)
	}
	after, err := f.AdmitAndAdvance(ctx, session)
	if err != nil || len(stops) != 1 || after.Run.Status != "ABORTED" {
		t.Fatal("reconnected stop did not settle against the original peer", attempts.Load(), after.Run.Status, after.Blocked, err)
	}
	retry := <-stops
	if retry.StopDelivery <= first.StopDelivery || retry.ControlRequestID != first.ControlRequestID || attempts.Load() != 2 {
		t.Fatal("original stop authority changed on reconnect", first.StopDelivery, retry.StopDelivery, attempts.Load())
	}
	t.Logf("original peer stop %s recovered on delivery %d with unchanged execution and handle", retry.ControlRequestID, retry.StopDelivery)
}

// observeExecution admits an observed native fact and advances the run, as the
// worker entry does.
func observeExecution(f *app.Application, ctx context.Context, session app.Session, ref workflow.ExecutionRef, fact workflow.ExecutionObservation, caller host.Call) (app.AdvanceResult, error) {
	event, err := f.ExecutionObservation(ref, fact, caller)
	if err != nil {
		return app.AdvanceResult{}, err
	}
	return f.AdmitAndAdvance(ctx, session, event)
}
