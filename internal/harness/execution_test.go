package harness

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

func fixtureOperation(directory string) workflow.ExecutionOperation {
	return workflow.ExecutionOperation{Ref: workflow.ExecutionRef{RunID: "run", Task: workflow.TaskKey{Node: "work", Step: "worker"}, Generation: 1, AttemptID: "attempt", ExecutionID: "execution"}, Kind: workflow.ExecutionObserve, Provider: "zcode", RequestDigest: "original-native-request", Directory: directory}
}

func TestExecutionProcessPeer(t *testing.T) {
	if os.Getenv("FORMAL_GATES_EXECUTION_PROCESS_PEER") != "1" {
		return
	}
	io.Copy(io.Discard, os.Stdin)
}

func TestExecutionRunnerRequiresIndependentOperation(t *testing.T) {
	op := fixtureOperation(t.TempDir())
	op.Kind, op.Parent = workflow.ExecutionStart, "original-parent"
	if _, err := PerformExecution(context.Background(), op, ExecutionServices{}); err == nil || !strings.Contains(err.Error(), "HOST_SUBAGENT_UNAVAILABLE") {
		t.Fatal("child operation acquired an independent runner", err)
	}
	entries, err := os.ReadDir(op.Directory)
	if err != nil || len(entries) != 0 {
		t.Fatal("rejected child operation wrote runner evidence", entries, err)
	}
}

func TestExecutionOperationErrorsRetainOriginalMessageAndControlSource(t *testing.T) {
	for _, test := range []struct {
		operation workflow.ExecutionOperationKind
		want      workflow.ExecutionObservationKind
	}{
		{workflow.ExecutionStart, workflow.ExecutionStartUncertain},
		{workflow.ExecutionObserve, workflow.ExecutionUnobservable},
		{workflow.ExecutionSend, workflow.ExecutionOperationError},
		{workflow.ExecutionStop, workflow.ExecutionOperationError},
	} {
		kind := test.operation
		t.Run(string(kind), func(t *testing.T) {
			op := fixtureOperation(t.TempDir())
			op.Provider, op.Parent, op.Kind = "codex", "original-parent", kind
			if kind == workflow.ExecutionSend {
				op.MessageID, op.Message = "issued-message", "original text"
			}
			if kind == workflow.ExecutionStop {
				op.ControlRequestID = "issued-control"
			}
			if kind == workflow.ExecutionSend || kind == workflow.ExecutionStop {
				op.Reference = workflow.NativeHandle{Provider: op.Provider, Payload: json.RawMessage(`{"session":"original-child","parent":"original-parent"}`)}
			}
			fact := ExecutionOperationErrorFact(op, errors.New("original native operation refused"))
			caller := host.Call{Provider: "codex", Session: op.Parent}
			got, err := VerifyExecutionObservation(op, fact, caller, ExecutionServices{})
			if err != nil || got.Kind != test.want || got.Reason != fact.Reason || got.Cause != "" || got.SourceResult != "" || !hostEvidenceEqual(got.Reference, op.Reference) {
				t.Fatalf("original operation error=%+v %v", got, err)
			}
			if kind == workflow.ExecutionSend || kind == workflow.ExecutionStop {
				if got.Kind != workflow.ExecutionOperationError || got.Operation != kind || got.MessageID != op.MessageID || got.ControlRequestID != op.ControlRequestID {
					t.Fatalf("operation error changed owner=%+v", got)
				}
			}
			// Start callbacks can reach the current Observe after the issued claim.
			if kind == workflow.ExecutionStart {
				op.Kind = workflow.ExecutionObserve
			}
			raw := fact
			raw.Kind = ""
			for _, report := range []workflow.ExecutionObservation{raw, fact, got} {
				repeated, err := VerifyExecutionObservation(op, report, caller, ExecutionServices{})
				if err != nil || !hostEvidenceEqual(repeated, got) {
					t.Fatalf("raw or already recorded source changed error=%+v %v", repeated, err)
				}
			}
			if source := string(readBytes(t, got.Source)); source != fact.Source {
				t.Fatalf("original native error source changed: %q", source)
			}
			wrongMethod := raw
			wrongMethod.Operation = workflow.ExecutionObserve
			if kind == workflow.ExecutionObserve {
				wrongMethod.Operation = workflow.ExecutionStart
			}
			if _, err := VerifyExecutionObservation(op, wrongMethod, caller, ExecutionServices{}); err == nil {
				t.Fatal("error from a different native method was accepted")
			}
			if _, err := VerifyExecutionObservation(op, fact, host.Call{Provider: "codex", Session: "other-parent"}, ExecutionServices{}); err == nil {
				t.Fatal("foreign parent operation accepted")
			}
		})
	}
}

func TestExecutionObservationsKeepStableIdentityAcrossNativeTermination(t *testing.T) {
	directory := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(executable, "-test.run=^TestExecutionProcessPeer$")
	child.Env = append(os.Environ(), "FORMAL_GATES_EXECUTION_PROCESS_PEER=1")
	in, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		if child.ProcessState == nil {
			child.Wait()
		}
	})
	created, ok := proofcodec.ProcessCreationTime(child.Process.Pid)
	if !ok {
		t.Fatal("original process creation time unavailable")
	}
	request := map[string]any{"argv": []any{executable}, "cwd": directory}
	writeRequest(t, directory, request)
	digest, err := jsondoc.CanonicalDigest(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "process.json"), map[string]any{"pid": child.Process.Pid, "started_at": float64(created.UnixNano()) / 1e9, "request_digest": digest}); err != nil {
		t.Fatal(err)
	}
	op := fixtureOperation(directory)
	first, err := PerformExecution(context.Background(), op, ExecutionServices{})
	if err != nil || first.Kind != workflow.ExecutionRunning {
		t.Fatalf("running=%+v %v", first, err)
	}
	repeated, err := PerformExecution(context.Background(), op, ExecutionServices{})
	if err != nil || repeated.EventID != first.EventID {
		t.Fatalf("same native fact changed identity: %+v %v", repeated, err)
	}
	in.Close()
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}
	unknown, err := PerformExecution(context.Background(), op, ExecutionServices{})
	if err != nil || unknown.Kind != workflow.ExecutionUnobservable || unknown.EventID == first.EventID {
		t.Fatalf("lost original process=%+v %v", unknown, err)
	}
	again, err := PerformExecution(context.Background(), op, ExecutionServices{})
	if err != nil || again.EventID != unknown.EventID {
		t.Fatalf("repeated unknown=%+v %v", again, err)
	}
}

func TestSupervisePreservesPublishedExitWhenApplicationObservationFails(t *testing.T) {
	for _, failAt := range []int{1, 2} {
		t.Run(string(rune('0'+failAt)), func(t *testing.T) {
			directory := t.TempDir()
			writeRequest(t, directory, map[string]any{"argv": []string{}, "cwd": directory, "engine": map[string]any{"execution": fixtureOperation(directory).Ref}})
			calls := 0
			services := ExecutionServices{AdmitWorkspace: func(string, map[string]any) (worker.WorkspaceAccess, error) { return worker.WorkspaceAccess{}, nil }, Observed: func(_ context.Context, actual string, _ ...string) error {
				calls++
				if actual != directory {
					t.Fatal("callback changed original job directory")
				}
				if calls == 1 {
					if _, err := os.Stat(filepath.Join(directory, "process.json")); err != nil {
						t.Fatal(err)
					}
				}
				if calls == failAt {
					return errors.New("application rejected original observation")
				}
				return nil
			}}
			if code := Supervise(directory, services); code != 1 {
				t.Fatalf("exit=%d", code)
			}
			before := readBytes(t, filepath.Join(directory, "exit.json"))
			if code := Supervise(directory, services); code != 2 || calls != failAt {
				t.Fatalf("published owner was rerun: code=%d callbacks=%d", code, calls)
			}
			if string(before) != string(readBytes(t, filepath.Join(directory, "exit.json"))) {
				t.Fatal("reentry replaced original exit")
			}
		})
	}
}

func TestSuperviseCheckKeepsAdapterCompletionOwner(t *testing.T) {
	directory := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	request := map[string]any{"argv": []any{executable, "-test.run=^TestExecutionProcessPeer$"}, "cwd": directory, "kind": "check", "engine": map[string]any{"actionId": "check-action"}}
	writeRequest(t, directory, request)
	services := ExecutionServices{
		AdmitWorkspace: func(string, map[string]any) (worker.WorkspaceAccess, error) { return worker.WorkspaceAccess{}, nil },
		Observed: func(context.Context, string, ...string) error {
			t.Error("adapter check entered worker observation")
			return errors.New("no worker native request")
		},
	}
	if code := Supervise(directory, services); code != 0 {
		t.Fatalf("original check supervisor exit=%d", code)
	}
	receipt, err := readJSONFile(filepath.Join(directory, "exit.json"))
	if err != nil || intOf(jsondoc.Get(receipt, "exit_code")) != 0 {
		t.Fatalf("original check receipt=%v %v", receipt, err)
	}
	if refusal := proofcodec.VerifyProcess(directory, jsondoc.Object(receipt), request); refusal != "" {
		t.Fatal(refusal)
	}
}

func TestPendingMessageIgnoresAnotherProvidersReceipt(t *testing.T) {
	op := fixtureOperation(t.TempDir())
	op.Kind, op.Parent, op.MessageID, op.Message = workflow.ExecutionSend, "parent", "issued", "original text"
	raw := `{"method":"send_message","arguments":{"target":"/root/worker","message":"original text"},"returned":true,"result":"","messageId":"issued"}`
	if err := os.WriteFile(messageEvidencePath(op), []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	for _, provider := range []string{host.DeepSeek, host.Claude} {
		op.Provider = provider
		op.Reference = workflow.NativeHandle{Provider: provider, Payload: mustJSON(t, host.Invocation{Provider: provider, Session: "worker", Parent: op.Parent})}
		got, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, host.Call{}, ExecutionServices{})
		if err != nil || got.Kind != "" || got.Source != "" {
			t.Fatalf("%s attempted to recover a Codex delivery: %+v %v", provider, got, err)
		}
	}
}

func TestCodexMessageAcceptancePreservesOriginalEmptyReplyAndSource(t *testing.T) {
	directory := t.TempDir()
	const parent = "22222222-2222-4222-8222-222222222222"
	const child = "11111111-1111-4111-8111-111111111111"
	transcript := filepath.Join(directory, "rollout.jsonl")
	meta := `{"type":"session_meta","payload":{"id":"` + child + `","source":{"subagent":{"thread_spawn":{"parent_thread_id":"` + parent + `","agent_path":"/root/worker"}}}}}`
	if err := os.WriteFile(transcript, []byte(meta+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	op := fixtureOperation(directory)
	op.Provider, op.Parent, op.Locator, op.Kind, op.MessageID, op.Message = "codex", parent, "worker", workflow.ExecutionSend, "message", "original text"
	thread, err := host.ReadCodexThread(transcript)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := thread.Registration(parent, "worker")
	if err != nil {
		t.Fatal(err)
	}
	op.Reference.Provider, op.Reference.Payload = "codex", mustJSON(t, ref)
	for _, raw := range []string{`null`, `""`, `{"content":[{"type":"text","text":""}]}`} {
		fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Kind: workflow.ExecutionMessageAccepted, Reference: op.Reference, MessageID: op.MessageID, Source: `{"method":"send_message","arguments":{"target":"/root/worker","message":"original text"},"returned":true,"result":` + raw + `}`}
		got, err := VerifyExecutionObservation(op, fact, host.Call{Provider: "codex", Session: parent}, ExecutionServices{})
		if err != nil || got.DeliveryID != "" || got.Kind != workflow.ExecutionMessageAccepted || filepath.Dir(got.Source) != directory {
			t.Fatalf("original send=%+v %v", got, err)
		}
		if !strings.Contains(string(readBytes(t, got.Source)), `"returned":true`) {
			t.Fatal("original successful return was not retained")
		}
		repeated, err := VerifyExecutionObservation(op, got, host.Call{Provider: "codex", Session: parent}, ExecutionServices{})
		if err != nil || repeated.EventID != got.EventID {
			t.Fatalf("same receipt changed: %+v %v", repeated, err)
		}
		if found, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, host.Call{}, ExecutionServices{}); err != nil || found.Kind != "" {
			t.Fatal("a reply without a message ID cannot identify an unconfirmed send", found.Kind, err)
		}
	}
	for _, result := range []string{`{"isError":true}`, `{"content":[{"type":"text","text":"failed"}]}`} {
		fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Kind: workflow.ExecutionMessageAccepted, Reference: op.Reference, MessageID: op.MessageID, Source: `{"method":"send_message","arguments":{"target":"/root/worker","message":"original text"},"returned":true,"result":` + result + `}`}
		if _, err := VerifyExecutionObservation(op, fact, host.Call{Provider: "codex", Session: parent}, ExecutionServices{}); err == nil {
			t.Fatal("failed native return became accepted")
		}
	}
	op.Kind, op.ControlRequestID = workflow.ExecutionStop, "original-stop"
	op.MessageID, op.Message = "", ""
	accepted := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Kind: workflow.ExecutionStopAccepted, Reference: op.Reference, ControlRequestID: op.ControlRequestID, Source: `{"method":"interrupt_agent","arguments":{"target":"/root/worker"},"returned":true,"result":{"previous_status":"running"}}`}
	got, err := VerifyExecutionObservation(op, accepted, host.Call{Provider: op.Provider, Session: parent}, ExecutionServices{})
	if err != nil || got.Kind != workflow.ExecutionStopAccepted || got.Cause != "" || got.ControlRequestID != op.ControlRequestID {
		t.Fatal("original interrupt ACK changed lifecycle", got.Kind, got.Cause, err)
	}
	repeated, err := VerifyExecutionObservation(op, got, host.Call{Provider: op.Provider, Session: parent}, ExecutionServices{})
	if err != nil || repeated.EventID != got.EventID || string(readBytes(t, got.Source)) != accepted.Source {
		t.Fatal("original interrupt ACK reread changed", err)
	}
	wrong := accepted
	wrong.ControlRequestID = "different-stop"
	if _, err := VerifyExecutionObservation(op, wrong, host.Call{Provider: op.Provider, Session: parent}, ExecutionServices{}); err == nil {
		t.Fatal("another Stop request supplied the ACK")
	}

	op.StopDelivery = 27
	accepted.StopDelivery = op.StopDelivery
	accepted.Source = `{"method":"interrupt_agent","arguments":{"target":"/root/worker"},"returned":true,"result":{"previous_status":"running"},"controlRequestId":"original-stop","stopDelivery":27}`
	caller := host.Call{Provider: op.Provider, Session: parent}
	saved, err := VerifyExecutionObservation(op, accepted, caller, ExecutionServices{})
	if err != nil || saved.Kind != workflow.ExecutionStopAccepted || saved.StopDelivery != op.StopDelivery {
		t.Fatal("issued stop acceptance did not publish its exact evidence", saved, err)
	}
	op.Kind = workflow.ExecutionObserve
	recovered, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, caller, ExecutionServices{})
	if err != nil || recovered.EventID != saved.EventID || recovered.StopDelivery != saved.StopDelivery || recovered.Reference.Provider != saved.Reference.Provider ||
		recovered.Kind != workflow.ExecutionStopAccepted || recovered.Cause != "" {
		t.Fatal("cold observation did not reconcile original acceptance", recovered, err)
	}
	op.StopDelivery++
	notRecovered, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, caller, ExecutionServices{})
	if err != nil || notRecovered.Kind != workflow.ExecutionStarted {
		t.Fatal("another delivery consumed the earlier original acceptance", notRecovered, err)
	}
	rows := meta + "\n" +
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"original-turn"}}` + "\n" +
		`{"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"original-turn","reason":"interrupted"}}` + "\n" +
		`{"type":"event_msg","payload":{"type":"task_started","turn_id":"subsequent-turn"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(rows), 0600); err != nil {
		t.Fatal(err)
	}
	ended, err := VerifyExecutionObservation(op, workflow.ExecutionObservation{}, caller, ExecutionServices{})
	if err != nil || ended.Kind != workflow.ExecutionEnded || ended.Cause != workflow.ExecutionInterrupted {
		t.Fatal("later turn masked the original controlled turn's actual terminal", ended, err)
	}
}

func mustJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestStoppedNativeExecutionRetainsSubmittedResult(t *testing.T) {
	for _, test := range []struct{ writable, failed bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
		writable := test.writable
		name := map[bool]string{false: "interrupted", true: "failed"}[test.failed] + "/" + map[bool]string{false: "read only", true: "workspace result"}[writable]
		t.Run(name, func(t *testing.T) {
			directory, workspace := nativeToolFixture(t)
			value, err := readJSONFile(filepath.Join(directory, "native-request.json"))
			if err != nil {
				t.Fatal(err)
			}
			request := jsondoc.Object(value)
			request["provider"], request["read_only"] = "claude", !writable
			request["binding"] = map[string]any{"provider": "claude", "files": map[string]any{}}
			materialPath := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "path"))
			material := worker.Material{ReadOnly: !writable, Input: workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.gate.v3", Provider: "claude", Pending: workflow.PendingAction{ActionID: "issued-action"}, Validation: &workflow.ValidationInput{Workspace: &workflow.NativeResource{Path: workspace}}}}
			if err := writeAtomicJSON(materialPath, material); err != nil {
				t.Fatal(err)
			}
			if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			identity := map[string]any{"identity": "original-session", "workspace": workspace, "acknowledgement": map[string]any{"type": "system", "subtype": "init", "session_id": "original-session"}}
			if err := writeAtomicJSON(filepath.Join(directory, "identity.json"), identity); err != nil {
				t.Fatal(err)
			}
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			child := exec.Command(executable, "-test.run=^TestExecutionProcessPeer$")
			child.Env = append(os.Environ(), "FORMAL_GATES_EXECUTION_PROCESS_PEER=1")
			in, err := child.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				in.Close()
				if child.ProcessState == nil {
					child.Wait()
				}
			})
			created, ok := proofcodec.ProcessCreationTime(child.Process.Pid)
			if !ok {
				t.Fatal("original process creation time unavailable")
			}
			outer := map[string]any{"argv": []any{executable, "-test.run=^TestExecutionProcessPeer$"}, "cwd": workspace}
			writeRequest(t, directory, outer)
			digest, err := jsondoc.CanonicalDigest(outer)
			if err != nil {
				t.Fatal(err)
			}
			if err := writeAtomicJSON(filepath.Join(directory, "process.json"), map[string]any{"pid": child.Process.Pid, "pgid": child.Process.Pid, "started_at": float64(created.UnixNano()) / 1e9, "request_digest": digest, "child_start_attempted": true}); err != nil {
				t.Fatal(err)
			}
			if err := writeAtomicJSON(filepath.Join(directory, "native-process.json"), map[string]any{"pid": child.Process.Pid, "pgid": child.Process.Pid}); err != nil {
				t.Fatal(err)
			}
			paths := 0
			services := ExecutionServices{WorkspacePaths: func(actual map[string]any) ([]string, error) {
				if !hostEvidenceEqual(actual, request) {
					t.Fatal("path query lost original request")
				}
				paths++
				return []string{"original.txt"}, nil
			}}
			if result := nativeSchemaSemanticRequest(t, directory, map[string]any{"findings": []any{}}); jsondoc.Get(result, "isError") != false {
				t.Fatalf("issued execution submission failed: %v", result)
			}
			if _, err := NativeJobSource("claude", directory, services); err == nil {
				t.Fatal("live writer produced a terminal source")
			}
			in.Close()
			if err := child.Wait(); err != nil {
				t.Fatal(err)
			}
			if test.failed {
				ensureEmptyStream(filepath.Join(directory, "stdout.log"))
				ensureEmptyStream(filepath.Join(directory, "stderr.log"))
				if _, err := publishExit(directory, outer, float64(created.UnixNano())/1e9, 1, "original provider failure", nil); err != nil {
					t.Fatal(err)
				}
			}
			source, err := NativeJobSource("claude", directory, services)
			if err != nil {
				t.Fatal(err)
			}
			answer, originalDigest, originalIdentity, err := NativeResultEvidence("claude", directory, source, services)
			if err != nil || string(answer) != `{"findings":[]}` || originalDigest == "" || originalIdentity != "original-session" || source["source"] != "managed" {
				t.Fatalf("original submitted result=%s %s %s %v", answer, originalDigest, originalIdentity, err)
			}
			repeated, err := NativeJobSource("claude", directory, services)
			if err != nil || !hostEvidenceEqual(source, repeated) || paths != map[bool]int{false: 0, true: 1}[writable] {
				t.Fatalf("source reentry=%v paths=%d error=%v", repeated, paths, err)
			}
			for _, name := range []string{"answer.json", "exit.json"} {
				if name == "exit.json" && test.failed {
					continue
				}
				if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
					t.Fatalf("synthesized %s: %v", name, err)
				}
			}
			if writable && !strings.Contains(string(readBytes(t, filepath.Join(directory, nativePathsFile))), "original.txt") {
				t.Fatal("original workspace paths were omitted")
			}
		})
	}
}

func TestCodexObservationChecksActualTurnSelection(t *testing.T) {
	for _, test := range []struct {
		name, model, effort string
		valid               bool
	}{
		{"matching", "worker-model", "high", true}, {"different model", "another-model", "high", false}, {"different effort", "worker-model", "low", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			const parent = "22222222-2222-4222-8222-222222222222"
			const child = "11111111-1111-4111-8111-111111111111"
			path := filepath.Join(directory, "rollout.jsonl")
			meta := `{"type":"session_meta","payload":{"id":"` + child + `","source":{"subagent":{"thread_spawn":{"parent_thread_id":"` + parent + `","agent_path":"/root/worker"}}}}}`
			if err := os.WriteFile(path, []byte(meta+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			thread, err := host.ReadCodexThread(path)
			if err != nil {
				t.Fatal(err)
			}
			ref, err := thread.Registration(parent, "worker")
			if err != nil {
				t.Fatal(err)
			}
			op := fixtureOperation(directory)
			op.Provider, op.Parent, op.Locator = "codex", parent, "worker"
			op.Choice.Model, op.Choice.ReasoningEffort = "worker-model", "high"
			op.Reference = workflow.NativeHandle{Payload: json.RawMessage("null")}
			fact := workflow.ExecutionObservation{Ref: op.Ref, RequestDigest: op.RequestDigest, Reference: workflow.NativeHandle{Provider: "codex", Payload: mustJSON(t, ref)}}
			started, err := VerifyExecutionObservation(op, fact, host.Call{Provider: "codex", Session: parent}, ExecutionServices{})
			if err != nil || started.Kind != workflow.ExecutionStarted || !hostEvidenceEqual(started.Reference, fact.Reference) {
				t.Fatalf("creation=%+v %v", started, err)
			}
			op.Reference = started.Reference
			body := meta + "\n" + `{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn"}}` + "\n" + `{"type":"turn_context","payload":{"turn_id":"turn","model":"` + test.model + `","effort":"` + test.effort + `"}}` + "\n"
			if err := os.WriteFile(path, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			observed, err := VerifyExecutionObservation(op, fact, host.Call{Provider: "codex", Session: parent}, ExecutionServices{})
			if (err == nil) != test.valid {
				t.Fatalf("actual selection accepted=%v error=%v", test.valid, err)
			}
			if !test.valid {
				return
			}
			if observed.Kind != workflow.ExecutionRunning {
				t.Fatalf("actual turn=%+v", observed)
			}
			repeated, err := VerifyExecutionObservation(op, observed, host.Call{Provider: "codex", Session: parent}, ExecutionServices{})
			if err != nil || repeated.EventID != observed.EventID || string(readBytes(t, path)) != body {
				t.Fatalf("repeat mutated original fact: %+v %v", repeated, err)
			}
		})
	}
}

func TestNativeFailureProcessPeer(t *testing.T) {
	directory := os.Getenv("FORMAL_GATES_FAILURE_PEER_DIRECTORY")
	if directory == "" {
		return
	}
	var failure error
	switch os.Getenv("FORMAL_GATES_FAILURE_PEER_KIND") {
	case "model":
		failure = &modelOutputError{prefix: "NATIVE", output: "original invalid model tool input"}
	case "turn-business":
		failure = &nativeTurnError{turnID: "failed-model-turn", err: &modelOutputError{prefix: "NATIVE", output: "original invalid model tool input"}}
	case "turn-external":
		failure = &nativeTurnError{turnID: "failed-service-turn", err: errors.New("original provider stream disconnected"), failureClass: definition.FailureTransientEngine}
	case "binding":
		failure = &bindingError{message: "original native binding differs"}
	case "host":
		failure = &blockedError{message: "original provider account unavailable", host: true}
	default:
		os.Exit(2)
	}
	writeNativeError(directory, &nativeInvocationError{failure}, os.Stderr)
	os.Exit(1)
}

func TestExecutionFailedRunnerPreservesNativeFailureClassification(t *testing.T) {
	for _, test := range []struct{ kind, class, turn string }{
		{"model", "AGENT_RECOVERABLE_SEMANTIC_ERROR", ""},
		{"binding", "INVARIANT_VIOLATION", ""},
		{"host", "USER_ACTION_REQUIRED", ""},
		{"turn-business", "AGENT_RECOVERABLE_SEMANTIC_ERROR", "failed-model-turn"},
		{"turn-external", "TRANSIENT_ENGINE_ERROR", "failed-service-turn"},
	} {
		t.Run(test.kind, func(t *testing.T) {
			directory := t.TempDir()
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			request := map[string]any{"kind": "native", "engine": map[string]any{"actionId": "original-worker"}, "argv": []string{executable, "-test.run=^TestNativeFailureProcessPeer$"}, "cwd": directory, "environment": map[string]string{"FORMAL_GATES_FAILURE_PEER_DIRECTORY": directory, "FORMAL_GATES_FAILURE_PEER_KIND": test.kind}}
			writeRequest(t, directory, request)
			if code := Supervise(directory, ExecutionServices{AdmitWorkspace: func(string, map[string]any) (worker.WorkspaceAccess, error) { return worker.WorkspaceAccess{}, nil }}); code != 0 {
				t.Fatalf("supervisor=%d", code)
			}
			original, err := readJSONFile(filepath.Join(directory, "native-error.json"))
			originalTurn, _ := jsondoc.Get(original, "turn_id").(string)
			if err != nil || jsondoc.Get(original, "failure_class") != test.class || jsondoc.Get(original, "invoked") != true ||
				originalTurn != test.turn {
				t.Fatal(original, err)
			}
			op := fixtureOperation(directory)
			fact, err := PerformExecution(context.Background(), op, ExecutionServices{})
			if err != nil || fact.Kind != workflow.ExecutionEnded || fact.Cause != workflow.ExecutionFailed || fact.TurnID != test.turn {
				t.Fatal(fact, err)
			}
			body := mustJSON(t, fact)
			var value map[string]any
			if err := json.Unmarshal(body, &value); err != nil {
				t.Fatal(err)
			}
			if value["failureClass"] != test.class || !strings.Contains(fact.Reason, jsondoc.Text(jsondoc.Get(original, "error"))) {
				t.Fatalf("original native class/reason lost: original=%v observation=%s", original, body)
			}
			again, err := PerformExecution(context.Background(), op, ExecutionServices{})
			if err != nil || !hostEvidenceEqual(fact, again) {
				t.Fatal("original failure changed on reread", again, err)
			}
		})
	}
}
