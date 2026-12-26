//go:build !windows

package harness

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
)

const (
	supplementaryThread = "original-native-thread"
	supplementaryTurn   = "original-native-turn"
	supplementaryText   = "Original supplementary text\n原文  "
)

// The native peer accepts only input steered into its existing thread and turn.
// It then fails that turn, independently of whether the steer request was acknowledged.
func supplementaryCodexPeer(t *testing.T, delivery string) (string, string, map[string]any, workflow.TaskMessage) {
	t.Helper()
	directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	execution := fixtureOperation(directory).Ref
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.gate.v3", Provider: "codex", Pending: workflow.PendingAction{ActionID: "issued-action", AttemptID: execution.AttemptID}, Validation: &workflow.ValidationInput{}}
	materialPath := filepath.Join(directory, "material.json")
	if err := writeAtomicJSON(materialPath, worker.Material{ReadOnly: true, Input: input}); err != nil {
		t.Fatal(err)
	}
	request := map[string]any{"provider": "codex", "workspace": workspace, "read_only": true, "prompt": "Original signed task prompt",
		"engine": map[string]any{"execution": execution, "workerMaterial": map[string]any{"path": materialPath, "actionId": input.Pending.ActionID, "attemptId": input.Pending.AttemptID}}}
	thread := map[string]any{"id": supplementaryThread, "ephemeral": false, "cwd": workspace}
	configuration := map[string]any{"thread": thread, "cwd": workspace, "model": "peer-default", "reasoningEffort": "low", "sandbox": map[string]any{"type": "readOnly"}, "approvalPolicy": "never", "approvalsReviewer": "user"}
	terminal := `{"method":"turn/completed","params":{"threadId":"` + supplementaryThread + `","turn":{"id":"` + supplementaryTurn + `","status":"failed","error":{"message":"original model result failed"}}}}`
	steerReply := terminal
	acknowledgement := `{"id":"@ID@","result":{"turnId":"` + supplementaryTurn + `"}}`
	var afterSteer []peerStep
	switch delivery {
	case "acknowledged":
		steerReply = acknowledgement + "\n" + terminal
	case "late":
		steerReply = terminal + "\n" + acknowledgement
	case "refused":
		steerReply = `{"id":"@ID@","error":{"code":-32600,"message":"original steer denied"}}` + "\n" + terminal
	case "cached-result":
		steerReply = acknowledgement + "\n" + `{"id":"semantic-submit","method":"item/tool/call","params":{"threadId":"` + supplementaryThread + `","turnId":"` + supplementaryTurn + `","callId":"semantic-submit","tool":"` + nativeSemanticTool + `","arguments":{"findings":[]}}}`
		afterSteer = []peerStep{{On: `"success":true`, Send: `{"method":"turn/completed","params":{"threadId":"` + supplementaryThread + `","turn":{"id":"` + supplementaryTurn + `","status":"completed"}}}`}}
	}
	turnParams, err := codexTurnParameters(request, supplementaryThread)
	if err != nil {
		t.Fatal(err)
	}
	hook, err := codexToolArguments(directory)
	if err != nil {
		t.Fatal(err)
	}
	steps := []peerStep{
		{On: `"method":"initialize"`, Send: `{"id":"@ID@","result":{"userAgent":"local protocol peer"}}`},
		{On: `"method":"thread/start"`, Send: `{"id":"@ID@","result":` + string(mustJSON(t, configuration)) + `}`},
		{On: `"method":"turn/start"`, Params: turnParams, Send: `{"id":"@ID@","result":{"turn":{"id":"` + supplementaryTurn + `","status":"inProgress"}}}`},
		{On: `"method":"turn/steer"`, Params: map[string]any{"threadId": supplementaryThread, "expectedTurnId": supplementaryTurn, "input": []any{map[string]any{"type": "text", "text": supplementaryText, "text_elements": []any{}}}}, Send: steerReply},
		{On: `"method":"thread/unsubscribe"`, Params: map[string]any{"threadId": supplementaryThread}, Send: `{"id":"@ID@","result":{}}`},
	}
	peer, frames := startPeer(t, peerScript{Workspace: workspace, Args: append([]string{"app-server", "--stdio"}, hook...), Steps: append(steps, afterSteer...)})
	binding, err := buildCaptureBinding("codex", map[string]any{"executable": peer})
	if err != nil {
		t.Fatal(err)
	}
	request["binding"] = binding
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	message := workflow.TaskMessage{ID: "original-message", ActionID: input.Pending.ActionID, AttemptID: execution.AttemptID, Execution: execution, Text: supplementaryText, Status: "SENDING", Revision: 7}
	return directory, frames, request, message
}

func supplementaryCodexServices(t *testing.T, directory string, message workflow.TaskMessage, receipt func(workflow.TaskMessageDelivery) error) ExecutionServices {
	t.Helper()
	claimed := false
	return ExecutionServices{
		ClaimMessage: func(actual, session string, begin bool) (*workflow.TaskMessage, error) {
			if actual != directory || session != supplementaryThread || begin {
				t.Fatalf("message claim changed its original recipient: %s %s %t", actual, session, begin)
			}
			if claimed {
				return nil, nil
			}
			claimed = true
			return &message, nil
		},
		ReceiptMessage: func(actual, id string, delivered workflow.TaskMessageDelivery) error {
			if actual != directory || id != message.ID || delivered.Execution != message.Execution || delivered.Read {
				t.Fatalf("receipt changed its original task message: %s %+v", actual, delivered)
			}
			return receipt(delivered)
		},
	}
}

func assertSupplementaryWire(t *testing.T, frames, id string) {
	t.Helper()
	log := readTestFile(t, frames)
	for _, method := range []string{"thread/start", "turn/start", "turn/steer"} {
		if strings.Count(log, `"method":"`+method+`"`) != 1 {
			t.Fatalf("original message replayed or missed %s: %s", method, log)
		}
	}
	if strings.Contains(log, `"method":"thread/resume"`) || !strings.Contains(log, `"id":"message:`+id+`"`) {
		t.Fatalf("supplementary text differs from its original native send: %s", log)
	}
}

func assertOriginalSupplementaryACK(t *testing.T, directory, id string, receipt workflow.TaskMessageDelivery) {
	t.Helper()
	if receipt.Status != "ACCEPTED" || receipt.Read || receipt.Reason != "" || receipt.DeliveryID != "message:"+id || filepath.Dir(receipt.Source) != directory {
		t.Fatalf("acceptance does not represent the original native acknowledgement: %+v", receipt)
	}
	raw, err := readJSONFile(receipt.Source)
	if err != nil || jsondoc.Get(raw, "id") != receipt.DeliveryID || jsondoc.Get(jsondoc.Get(raw, "result"), "turnId") != supplementaryTurn {
		t.Fatalf("original acknowledgement differs: %v %v", raw, err)
	}
}

func TestNativeSupplementaryInputAcknowledgementPrecedesResult(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name        string
		acknowledge bool
	}{{"acknowledged", true}, {"late", true}, {"unknown", false}} {
		t.Run(test.name, func(t *testing.T) {
			directory, frames, request, message := supplementaryCodexPeer(t, test.name)
			var receipts []workflow.TaskMessageDelivery
			services := supplementaryCodexServices(t, directory, message, func(receipt workflow.TaskMessageDelivery) error {
				if _, err := os.Stat(filepath.Join(directory, "source.json")); !os.IsNotExist(err) {
					t.Fatal("message settlement was coupled to the business result", err)
				}
				receipts = append(receipts, receipt)
				return nil
			})
			_, err := codexNative.run(request, directory, services)
			if err == nil || !strings.Contains(err.Error(), "original model result failed") || len(receipts) != 1 {
				t.Fatalf("expected one independent delivery outcome before the original model failure: %+v %v", receipts, err)
			}
			assertSupplementaryWire(t, frames, message.ID)
			if test.acknowledge {
				assertOriginalSupplementaryACK(t, directory, message.ID, receipts[0])
				return
			}
			if receipt := receipts[0]; receipt.Status != "FAILED" || receipt.Source != "" || receipt.DeliveryID != "" || receipt.Read || !strings.Contains(receipt.Reason, "delivery outcome unknown; not automatically resent") {
				t.Fatalf("missing acknowledgement became a known delivery: %+v", receipt)
			}
		})
	}
}

func TestStandaloneNativeTurnDoesNotAcknowledgeAnUnsentSupplement(t *testing.T) {
	t.Parallel()
	for _, provider := range []string{"dsh", "zcode"} {
		t.Run(provider, func(t *testing.T) {
			var directory, frames, method, wantError string
			var request map[string]any
			var params map[string]any
			var execute func(any, string, bool, ExecutionServices) (map[string]any, error)
			if provider == "dsh" {
				steps := successSteps()
				steps[3] = peerStep{On: `"method":"session/prompt"`, Send: `{"id":"@ID@","result":{"stopReason":"max_tokens"}}`}
				s := newDSHScenario(t, steps, nil)
				directory, frames, request, execute = s.directory, s.echoPath, s.request, dshExecute
				method, wantError = "session/prompt", "DSH_STOP: max_tokens"
				params = map[string]any{"sessionId": "s-1", "prompt": []any{map[string]any{"type": "text", "text": dshTestPrompt}}}
			} else {
				s := newZcodeScenario(t, func(inputID string) []peerStep {
					steps := zcodeSuccessSteps(inputID)
					steps[5] = peerStep{On: `"method":"session/send"`, Close: true}
					return steps
				}, nil)
				directory, frames, request, execute = s.directory, s.echoPath, s.request, zcodeExecute
				method, wantError = "session/send", "ZCODE_TRANSPORT: Native output closed"
				params = map[string]any{"sessionId": "s-1", "inputId": s.inputID, "content": zcodeTestPrompt, "toolDenylist": zcodeTestDeniedTools}
			}
			op := fixtureOperation(directory)
			op.Provider, op.Kind, op.MessageID, op.Message = provider, workflow.ExecutionSend, "original-message", supplementaryText
			services := ExecutionServices{
				ClaimMessage: func(string, string, bool) (*workflow.TaskMessage, error) {
					t.Fatal("standalone transport claimed a message without a receiving channel")
					return nil, nil
				},
				ReceiptMessage: func(string, string, workflow.TaskMessageDelivery) error {
					t.Fatal("a native input acknowledgement became a supplementary delivery")
					return nil
				},
			}
			if fact, err := PerformExecution(context.Background(), op, services); err == nil || !strings.Contains(err.Error(), "NATIVE_SEND_UNAVAILABLE") || fact.Kind != "" {
				t.Fatalf("absent native receiver produced a delivery: %+v %v", fact, err)
			}
			if _, err := execute(request, directory, false, services); err == nil || err.Error() != wantError || (provider == "zcode" && !errors.Is(err, errNativeOutputClosed)) {
				t.Fatalf("supplementary text changed the original native error: got %v, want %q", err, wantError)
			}
			log := readTestFile(t, frames)
			frame := frameByMethod(t, log, method)
			if strings.Count(log, `"method":"`+method+`"`) != 1 || !jsondoc.ValuesEqual(jsondoc.Get(frame, "params"), params) {
				t.Fatalf("unavailable supplement changed the original native input: %s", log)
			}
			for _, name := range []string{"source.json", "answer.json"} {
				if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
					t.Fatalf("incomplete turn published %s: %v", name, err)
				}
			}
		})
	}
}

const supplementaryRecoveryDirectory = "FORMAL_GATES_SUPPLEMENTARY_RECOVERY_DIRECTORY"
const supplementarySupervisorDirectory = "FORMAL_GATES_SUPPLEMENTARY_SUPERVISOR_DIRECTORY"

func TestCodexSupplementaryRecoveryProcess(t *testing.T) {
	directory := os.Getenv(supplementaryRecoveryDirectory)
	if directory == "" {
		return
	}
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	message := workflow.TaskMessage{ID: "original-message", ActionID: "issued-action", AttemptID: "attempt", Execution: fixtureOperation(directory).Ref, Text: supplementaryText, Status: "SENDING", Revision: 7}
	services := supplementaryCodexServices(t, directory, message, func(receipt workflow.TaskMessageDelivery) error {
		if err := writeAtomicJSON(filepath.Join(directory, "unadmitted-delivery.json"), receipt); err != nil {
			t.Fatal(err)
		}
		if os.Getenv("FORMAL_GATES_SUPPLEMENTARY_RECOVERY_INTERRUPT") == "1" {
			return errors.New("original acknowledgement could not be admitted before interruption")
		}
		return nil
	})
	services.AdmitWorkspace = func(actual string, given map[string]any) (worker.WorkspaceAccess, error) {
		if actual != directory || !jsondoc.ValuesEqual(given, request) {
			t.Fatal("semantic tool uses another issued request")
		}
		return worker.WorkspaceAccess{Release: func() {}, CheckSubmission: checkFixtureSubmission}, nil
	}
	_, err = codexNative.run(request, directory, services)
	if err == nil {
		os.Exit(0)
	}
	writeNativeError(directory, &nativeInvocationError{err: err}, os.Stderr)
	os.Exit(1)
}

func TestCodexSupplementaryRecoverySupervisor(t *testing.T) {
	directory := os.Getenv(supplementarySupervisorDirectory)
	if directory == "" {
		return
	}
	os.Exit(Supervise(directory, ExecutionServices{AdmitWorkspace: func(string, map[string]any) (worker.WorkspaceAccess, error) {
		return worker.WorkspaceAccess{}, nil
	}}))
}

func TestCodexSupplementaryReceiptRecoversOriginalAcknowledgement(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, reply, status, reason string
		cause                       workflow.ExecutionEndCause
		interrupt, journalOnly      bool
	}{
		{"published-receipt", "acknowledged", "ACCEPTED", "original acknowledgement could not be admitted before interruption", workflow.ExecutionFailed, true, false},
		{"journaled-receipt", "late", "ACCEPTED", "original model result failed", workflow.ExecutionFailed, false, true},
		{"native-refusal", "refused", "FAILED", "original model result failed", workflow.ExecutionFailed, false, false},
		{"stopped-without-exit", "acknowledged", "ACCEPTED", "original supervisor and owned native process tree stopped without an exit receipt", workflow.ExecutionInterrupted, false, false},
		{"cached-result", "cached-result", "ACCEPTED", "", workflow.ExecutionCompleted, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory, frames, _, message := supplementaryCodexPeer(t, test.reply)
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			environment := map[string]string{supplementaryRecoveryDirectory: directory}
			if test.interrupt {
				environment["FORMAL_GATES_SUPPLEMENTARY_RECOVERY_INTERRUPT"] = "1"
			}
			supervised := map[string]any{"kind": "native", "engine": map[string]any{"execution": message.Execution},
				"argv": []string{executable, "-test.run=^TestCodexSupplementaryRecoveryProcess$"}, "cwd": directory, "environment": environment}
			writeRequest(t, directory, supervised)
			supervisor := exec.Command(executable, "-test.run=^TestCodexSupplementaryRecoverySupervisor$")
			supervisor.Env = append(os.Environ(), supplementarySupervisorDirectory+"="+directory)
			DetachSupervisor(supervisor)
			if output, err := supervisor.CombinedOutput(); err != nil {
				t.Fatalf("original supervision failed: %v %s", err, output)
			}
			if test.cause == workflow.ExecutionInterrupted {
				if err := os.Remove(filepath.Join(directory, "exit.json")); err != nil {
					t.Fatal(err)
				}
			}
			var original workflow.TaskMessageDelivery
			if err := json.Unmarshal(readBytes(t, filepath.Join(directory, "unadmitted-delivery.json")), &original); err != nil {
				t.Fatal(err)
			}
			if original.Status != test.status {
				t.Fatalf("original wire outcome differs: %+v", original)
			}
			if test.status == "ACCEPTED" {
				assertOriginalSupplementaryACK(t, directory, message.ID, original)
			} else if !strings.Contains(original.Reason, "original steer denied") {
				t.Fatalf("original refusal was lost: %+v", original)
			}
			if test.journalOnly {
				if err := os.Remove(original.Source); err != nil {
					t.Fatal(err)
				}
			}

			operation := fixtureOperation(directory)
			operation.Provider = "codex"
			operation.Request = readBytes(t, filepath.Join(directory, "native-request.json"))
			operation.RequestDigest = definition.Digest(operation.Request)
			sourcePath := filepath.Join(directory, "source.json")
			var source []byte
			if test.cause == workflow.ExecutionCompleted {
				source = readBytes(t, sourcePath)
				answer := readBytes(t, filepath.Join(directory, "answer.json"))
				if string(answer) != `{"findings":[]}` {
					t.Fatalf("original successful semantics missing: %s", answer)
				}
			}
			var recovered []workflow.TaskMessageDelivery
			recovery := supplementaryCodexServices(t, directory, message, func(receipt workflow.TaskMessageDelivery) error {
				recovered = append(recovered, receipt)
				return nil
			})
			for range 2 {
				fact, err := PerformExecution(context.Background(), operation, recovery)
				if err != nil || fact.Kind != workflow.ExecutionEnded || fact.Cause != test.cause || !strings.Contains(fact.Reason, test.reason) {
					t.Fatalf("message recovery changed the original process result: %+v %v", fact, err)
				}
				if source == nil && fact.SourceResult != "" || source != nil && fact.SourceResult != sourcePath {
					t.Fatalf("message recovery changed the original semantic source: %+v", fact)
				}
			}
			assertSupplementaryWire(t, frames, message.ID)
			if _, err := os.Stat(sourcePath); source == nil && !os.IsNotExist(err) {
				t.Fatal("interrupted invocation fabricated a completed result", err)
			}
			if source != nil && !reflect.DeepEqual(source, readBytes(t, sourcePath)) {
				t.Fatal("supplementary acknowledgement rewrote the original semantic result")
			}
			if !reflect.DeepEqual(recovered, []workflow.TaskMessageDelivery{original, original}) {
				t.Fatalf("recovery lost or changed the original acknowledgement: recovered=%+v original=%+v", recovered, original)
			}
		})
	}
}
