package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
)

func TestIdleParentWakesForQuestionAndExternalCompletion(t *testing.T) {
	f, session := workerCallbackApplicationWithOwner(t, host.DeepSeek, host.DeepSeek, true)
	root := f.Root()
	parent := host.Call{Provider: session.Provider, Session: session.Parent}
	prepared, err := f.AdmitAndAdvance(t.Context(), app.Session{Provider: parent.Provider, Parent: parent.Session, Caller: runController(t, f),
		ReceiveOperations: func() bool { return true }, NativeStart: func() bool { return true }})
	if err != nil || len(prepared.Operations) != 1 || prepared.Operations[0].Kind != workflow.ExecutionStart {
		t.Fatalf("fixture lacks its issued operation: %d operations, %v", len(prepared.Operations), err)
	}
	original := prepared.Operations[0]
	makeFact := func(op workflow.ExecutionOperation, kind workflow.ExecutionObservationKind, cause workflow.ExecutionEndCause) workflow.ExecutionObservation {
		t.Helper()
		handle := host.Invocation{Provider: op.Provider, Parent: op.Parent, Session: op.Locator, RunID: op.Locator + "-activation",
			Transcript: filepath.Join(op.Directory, "native-session.jsonl"), UsageTranscript: filepath.Join(op.Directory, "native-events.jsonl")}
		fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Kind: kind, Cause: cause,
			EventID: op.Ref.ExecutionID + ":" + string(kind), Source: filepath.Join(op.Directory, "native-"+string(kind)+".json"),
			Reference: workflow.NativeHandle{Provider: op.Provider, Payload: mustJSON(t, handle)}}
		mustWriteCLI(t, fact.Source, string(mustJSON(t, fact)))
		return fact
	}
	deps := f.Dependencies()
	deps.VerifyExecutionObservation = func(op workflow.ExecutionOperation, fact workflow.ExecutionObservation, caller host.Call) (workflow.ExecutionObservation, error) {
		if caller == (host.Call{}) {
			// This child has no recorded host process.
			return workflow.ExecutionObservation{}, nil
		}
		body, err := os.ReadFile(fact.Source)
		want, _ := json.Marshal(fact)
		if err != nil || !bytes.Equal(body, want) || fact.Ref != op.Ref || fact.RequestDigest != op.RequestDigest ||
			caller.Session != parent.Session || caller.Provider != parent.Provider || op.Parent != parent.Session {
			return fact, fmt.Errorf("observation differs from its original fixture request: %v", err)
		}
		return fact, nil
	}
	external, err := deps.Open(root, original.Ref.RunID)
	if err != nil {
		t.Fatal(err)
	}
	running := makeFact(original, workflow.ExecutionRunning, "")
	admit := func(fact workflow.ExecutionObservation) {
		t.Helper()
		event, err := external.ExecutionObservation(fact.Ref, fact, parent)
		if err == nil {
			_, _, err = external.Submit(event)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	admit(makeFact(original, workflow.ExecutionStarted, ""))

	in, toService := io.Pipe()
	fromService, out := io.Pipe()
	done := make(chan int, 1)
	go func() {
		done <- Run("formal-gates", []string{"workflow", "serve", "--root", root}, IO{Application: deps, Services: testExecutionServices(), Stdin: in, Stdout: out, Stderr: io.Discard})
		_ = out.Close()
	}()
	t.Cleanup(func() {
		defer fromService.Close()
		_ = toService.Close()
		select {
		case code := <-done:
			if code != 0 {
				t.Errorf("serving connection ended with %d", code)
			}
		case <-time.After(5 * time.Second):
			t.Error("serving connection outlived EOF")
		}
	})
	encoder := json.NewEncoder(toService)
	send := func(frame any) {
		t.Helper()
		if err := encoder.Encode(frame); err != nil {
			t.Fatal(err)
		}
	}
	frames := make(chan map[string]any, 24)
	go func() {
		defer close(frames)
		decoder := json.NewDecoder(fromService)
		for {
			var frame map[string]any
			if decoder.Decode(&frame) != nil {
				return
			}
			select {
			case frames <- frame:
			case <-t.Context().Done():
				return
			}
		}
	}()
	read := func() map[string]any {
		t.Helper()
		select {
		case frame, ok := <-frames:
			if !ok {
				t.Fatal("serving connection ended before returning its frame")
			}
			return frame
		case <-time.After(8 * time.Second):
			t.Fatal("timed out waiting for the original serving connection")
			return nil
		}
	}
	const wakeMethod = harness.NativeWakeMethod
	capability := map[string]any{"provider": parent.Provider, "version": 1}
	send(map[string]any{"id": "initialize", "method": "initialize", "params": map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{
		"elicitation":  map[string]any{"form": map[string]any{}},
		"experimental": map[string]any{"formal-gates/nativeChild": capability, wakeMethod: capability}}}})
	if frame := read(); frame["id"] != "initialize" || frame["error"] != nil {
		t.Fatalf("fixture failed to initialize: %v", frame)
	}
	controller := runController(t, f)
	call := func(id, name, session string, arguments map[string]any) {
		send(map[string]any{"id": id, "method": "tools/call", "params": map[string]any{"name": name, "arguments": arguments,
			"_meta": map[string]any{"formal-gates/owner": map[string]string{"provider": parent.Provider, "session": session},
				"formal-gates/native-command-source": map[string]string{"turn": "parent-turn", "policy": controller.NativeCommandPolicy},
				"formal-gates/native-child-start":    true, "formal-gates/related-request-id": id}}})
	}
	decodeOperation := func(raw any) workflow.ExecutionOperation {
		t.Helper()
		var op workflow.ExecutionOperation
		if err := json.Unmarshal(mustJSON(t, raw), &op); err != nil || op.Ref.Validate() != nil {
			t.Fatalf("invalid native operation: %s %+v, %v", op.Kind, op.Ref, err)
		}
		return op
	}
	call("foreground", "drive", parent.Session, map[string]any{"root": root})
	for observations := 0; ; {
		frame := read()
		if frame["method"] == "formal-gates/nativeChild" {
			op := decodeOperation(frame["params"])
			if op.Kind != workflow.ExecutionObserve || op.Ref != original.Ref || op.RequestDigest != original.RequestDigest {
				t.Fatalf("foreground altered its original observation: %s %+v", op.Kind, op.Ref)
			}
			send(map[string]any{"id": frame["id"], "result": running})
			observations++
			if observations == 2 {
				send(map[string]any{"method": "notifications/cancelled", "params": map[string]any{"requestId": "foreground"}})
			}
			continue
		}
		result, _ := frame["result"].(map[string]any)
		if observations < 2 || frame["id"] != "foreground" || result["isError"] != true {
			t.Fatalf("drive did not wait for foreground cancellation: %v", frame)
		}
		break
	}

	assertWake := func(frame map[string]any) {
		t.Helper()
		var wake app.NativeStartRequirement
		if err := json.Unmarshal(mustJSON(t, frame["params"]), &wake); frame["method"] != wakeMethod || err != nil ||
			wake.Root != external.Root() || wake.RunID != original.Ref.RunID || wake.Provider != parent.Provider || wake.Parent != parent.Session {
			t.Fatalf("wake lost the original ready duty: %v %+v, %v", frame["method"], wake, err)
		}
	}

	// A question that arrives while the parent is idle wakes it once.
	question := filepath.Join(root, app.EngineNamespace, original.Ref.RunID, "jobs", "question")
	writeLiveNativePendingCLI(t, host.Codex, filepath.Join(question, "interaction-pending.json"), workerPendingQuestion)
	wakes := 0
	for quiet := time.After(1500 * time.Millisecond); quiet != nil; {
		select {
		case frame := <-frames:
			if frame["method"] == "formal-gates/nativeChild" {
				send(map[string]any{"id": frame["id"], "result": running})
				continue
			}
			assertWake(frame)
			wakes++
			send(map[string]any{"id": frame["id"], "result": map[string]any{}})
		case <-quiet:
			quiet = nil
		}
	}
	if wakes != 1 {
		t.Fatalf("one waiting question woke its idle parent %d times", wakes)
	}
	if err := os.RemoveAll(question); err != nil {
		t.Fatal(err)
	}

	// This publisher only writes the original terminal to the engine. It has no
	// connection, no foreground dispatch permission, and no worker observe reply.
	terminal := makeFact(original, workflow.ExecutionEnded, workflow.ExecutionInterrupted)
	admit(terminal)
	frame := read()
	if frame["method"] == "formal-gates/nativeChild" {
		// One observation already started before the terminal write can finish.
		op := decodeOperation(frame["params"])
		if op.Kind != workflow.ExecutionObserve || op.Ref != original.Ref {
			t.Fatalf("expired authority sent %s for %+v", op.Kind, op.Ref)
		}
		send(map[string]any{"id": frame["id"], "result": terminal})
		frame = read()
	}
	if frame["method"] != wakeMethod {
		t.Fatalf("terminal did not wake its original hosted consumer: %v", frame)
	}
	assertWake(frame)
	send(map[string]any{"id": frame["id"], "error": map[string]any{"code": -32603, "message": "temporary original receiver outage"}})
	retry := read()
	assertWake(retry)
	if frame["id"] == retry["id"] {
		t.Fatal("original connection reused the failed reply identity")
	}
	frame = retry
	send(map[string]any{"id": frame["id"], "result": map[string]any{}})
	admit(terminal)
	select {
	case extra := <-frames:
		t.Fatalf("unchanged published terminal triggered another frame: %v", extra)
	case <-time.After(550 * time.Millisecond):
	}
	call("fresh-authority", "worker", parent.Session, map[string]any{"root": root, "parent": parent.Session, "operation": "operations"})
	var started workflow.ExecutionObservation
	var observation map[string]any
	claimed := false
	for !claimed || observation == nil {
		frame := read()
		if frame["method"] == "formal-gates/nativeChild" {
			op := decodeOperation(frame["params"])
			if op.Parent != parent.Session || op.Provider != parent.Provider || op.Material.ActionID != original.Material.ActionID || op.Ref == original.Ref {
				t.Fatalf("fresh authority replaced the original parent or work: %s %s %s %+v", op.Provider, op.Parent, op.Material.ActionID, op.Ref)
			}
			if op.Kind == workflow.ExecutionStart {
				if started.Ref != (workflow.ExecutionRef{}) {
					t.Fatalf("more than one fresh start was issued: %+v", op.Ref)
				}
				meta := frame["params"].(map[string]any)["_meta"].(map[string]any)
				if meta["formal-gates/related-request-id"] != "fresh-authority" {
					t.Fatalf("start reused expired authorization: %v", meta)
				}
				started = makeFact(op, workflow.ExecutionStarted, "")
				send(map[string]any{"id": frame["id"], "result": started})
				continue
			}
			if op.Kind == workflow.ExecutionObserve && op.Ref == started.Ref && op.RequestDigest == started.RequestDigest {
				// The first observation follows startup admission. Hold its reply
				// until the control request is submitted against that revision.
				observation = frame
				continue
			}
			t.Fatalf("original startup was replaced by an unissued operation: %s %+v", op.Kind, op.Ref)
		}
		result, _ := frame["result"].(map[string]any)
		if claimed || frame["id"] != "fresh-authority" || result["isError"] != false {
			t.Fatalf("fresh original parent did not claim the ready duty: %v", frame)
		}
		claimed = true
	}

	candidate, err := external.PrepareControl(app.ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	candidate.Event.Request.Adoption = nil
	_, pending, err := external.SubmitConversationControl(host.Call{}, candidate)
	if err != nil || len(pending.PendingAsks) != 1 {
		t.Fatalf("fixture did not publish a genuine business Ask: %d pending, %v", len(pending.PendingAsks), err)
	}
	send(map[string]any{"id": observation["id"], "result": started})
	deadline := time.After(550 * time.Millisecond)
	for observing := true; observing; {
		select {
		case frame := <-frames:
			if frame["method"] != "formal-gates/nativeChild" {
				t.Fatalf("unanswered business Ask caused an additional request: %v", frame["method"])
			}
			op := decodeOperation(frame["params"])
			if op.Kind != workflow.ExecutionObserve || op.Ref != started.Ref || op.Parent != parent.Session {
				t.Fatalf("unanswered Ask changed original work: %s %+v", op.Kind, op.Ref)
			}
			send(map[string]any{"id": frame["id"], "result": started})
		case <-deadline:
			observing = false
		}
	}
	current, err := external.Show()
	if err != nil || !reflect.DeepEqual(current.PendingAsks, pending.PendingAsks) {
		t.Fatalf("hosted consumer changed the unanswered original Ask: %v, %v", current.PendingAsks, err)
	}
}
