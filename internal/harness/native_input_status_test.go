package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
)

const nativeInputProgress = `{"summary":"Prepared the confirmed command","remainingWork":"Finish the original demonstration"}`

func nativeInputAdmissionFixture(t *testing.T) string {
	t.Helper()
	input := semanticAdmissionInput(definition.HandlerDevelopmentBatch)
	directory := nativeSchemaToolFixture(t, "", "devin", input)
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	jsondoc.Object(request)["binding"] = map[string]any{"provider": "devin", "files": map[string]any{}}
	workspace := jsondoc.Get(request, "workspace")
	for name, value := range map[string]any{
		"native-request.json": request,
		"identity.json":       map[string]any{"identity": "original-session", "workspace": workspace, "acknowledgement": map[string]any{"sessionId": "original-session"}},
		"native-source.json":  map[string]any{"sessionId": "original-session", "workspace": workspace, "selection": map[string]any{}},
	} {
		if err := writeAtomicJSON(filepath.Join(directory, name), value); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(directory, "native-events.jsonl"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	return directory
}

func appendNativeInputEvent(t *testing.T, directory string, frame any) {
	t.Helper()
	file, err := os.OpenFile(filepath.Join(directory, "native-events.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := json.NewEncoder(file).Encode(frame); err != nil {
		t.Fatal(err)
	}
}

func devinInputUpdate(session, id, tool, status string) map[string]any {
	return map[string]any{"method": "session/update", "params": map[string]any{"sessionId": session, "update": map[string]any{
		"sessionUpdate": "tool_call_update", "toolCallId": id, "status": status,
		"_meta":   map[string]any{"cognition.ai/inferenceToolName": tool},
		"content": []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": tool + " " + id + " " + status}}},
	}}}
}

func appendDevinInputCall(t *testing.T, directory, id, tool, status string) {
	t.Helper()
	input := map[string]any{"command": "false", "shell_id": "main"}
	if tool == "ask_user_question" {
		input = map[string]any{"questions": []any{map[string]any{"question": "Original?", "options": []any{map[string]any{"label": "First"}, map[string]any{"label": "Second"}}}}}
	}
	appendNativeInputEvent(t, directory, map[string]any{"method": "session/update", "params": map[string]any{"sessionId": "original-session", "update": map[string]any{
		"sessionUpdate": "tool_call", "toolCallId": id,
		"_meta":    map[string]any{"cognition.ai/inferenceToolName": tool},
		"rawInput": input,
	}}})
	appendNativeInputEvent(t, directory, devinInputUpdate("original-session", id, tool, status))
}

func requireNativeInputBlocked(t *testing.T, err error) {
	t.Helper()
	var blocked *blockedError
	if !errors.As(err, &blocked) || !blocked.host || blocked.model || !strings.Contains(err.Error(), "NATIVE_INPUT_UNAVAILABLE") {
		t.Fatalf("original native input failure lost its host classification: %v", err)
	}
	class := (&nativeInvocationError{err: blocked}).failureClass()
	if class != definition.FailureUserActionRequired || workflow.RouteFailure(class).Action != workflow.RecoveryAsk {
		t.Fatal("original native input failure did not use existing user-action routing", class)
	}
	t.Logf("original failure uses %s -> %s: %v", class, workflow.RouteFailure(class).Action, err)
}

func TestNativeInputFailureRejectsSemanticPublication(t *testing.T) {
	directory := nativeInputAdmissionFixture(t)
	appendDevinInputCall(t, directory, "original-question", "ask_user_question", "failed")
	for range 2 {
		reply := semanticAdmissionCall(t, directory, nativeInputProgress)
		if jsondoc.Get(reply, "isError") != true || !strings.Contains(string(mustJSON(t, reply)), "NATIVE_INPUT_UNAVAILABLE") {
			t.Fatal("failed original input became accepted continuation", reply)
		}
	}
	for _, fact := range semanticAdmissionFacts(t, directory) {
		if fact.Kind == "semantics" {
			t.Fatal("failed original input published a result fact")
		}
	}
	requireNativeInputBlocked(t, verifyNativeInput(directory))
}

func TestNativeInputFailureUsesSameSubmissionAndRecoveryAdmission(t *testing.T) {
	directory := nativeInputAdmissionFixture(t)
	if jsondoc.Get(semanticAdmissionCall(t, directory, nativeInputProgress), "isError") != false {
		t.Fatal("ordinary original continuation was rejected")
	}
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	sourcePath, err := tools.submissionSource(len(tools.facts))
	if err != nil {
		t.Fatal(err)
	}
	source, err := readJSONFile(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	accepted := readTestFileBytes(t, tools.evidence)
	frozen := readTestFileBytes(t, sourcePath)
	appendDevinInputCall(t, directory, "original-question", "ask_user_question", "failed")
	appendNativeInputEvent(t, directory, map[string]any{"id": 3, "result": map[string]any{"stopReason": "end_turn"}})
	if jsondoc.Get(semanticAdmissionCall(t, directory, nativeInputProgress), "isError") != true {
		t.Fatal("repeat success branch bypassed the current input failure")
	}
	for name, check := range map[string]func() error{
		"original semantic call": func() error { return verifySemanticCall(directory, tools.facts[0].Content, "", ExecutionServices{}) },
		"persistent semantics":   func() error { _, err := submittedSemantics(directory, ExecutionServices{}); return err },
		"submission source": func() error {
			_, err := nativeSubmissionEvidence("devin", directory, jsondoc.Object(source), ExecutionServices{})
			return err
		},
		"public source": func() error {
			_, _, _, err := NativeResultEvidence("devin", directory, jsondoc.Object(source), ExecutionServices{})
			return err
		},
		"worker source": func() error {
			_, err := NativeWorkerResultEvidence("devin", directory, jsondoc.Object(source), ExecutionServices{})
			return err
		},
		"native observation": func() error { _, err := devinObserve(directory, ExecutionServices{}); return err },
		"native reconciliation": func() error {
			_, err := devinNative.reconcile(directory, map[string]any{"exit_code": 0}, ExecutionServices{})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) { requireNativeInputBlocked(t, check()) })
	}
	if !bytes.Equal(accepted, readTestFileBytes(t, tools.evidence)) || !bytes.Equal(frozen, readTestFileBytes(t, sourcePath)) {
		t.Fatal("new input admission changed accepted historical evidence")
	}
	for _, name := range []string{"answer.json", "source.json"} {
		if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
			t.Fatal("failed recovery published a success source", name, err)
		}
	}
}

func TestNativeInputFailuresStayBoundToEachOriginalRequest(t *testing.T) {
	f := newDevinQuestionFixture(t, definition.HandlerDevelopmentBatch, false)
	if err := writeAtomicJSON(filepath.Join(f.job, "native-source.json"), map[string]any{"sessionId": "original-session"}); err != nil {
		t.Fatal(err)
	}
	input := devinOriginalQuestion("original-question", "Original?")
	done := f.start(input, nil)
	record := f.pending("original-question", "pending")
	appendDevinInputCall(t, f.job, "original-question", "ask_user_question", "failed")
	appendDevinInputCall(t, f.job, "another-question", "ask_user_question", "completed")
	requireNativeInputBlocked(t, verifyNativeInput(f.job))
	appendNativeInputEvent(t, f.job, devinInputUpdate("original-session", "original-question", "ask_user_question", "completed"))
	requireNativeInputBlocked(t, verifyNativeInput(f.job))
	candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, record}, nativeSelection{Responses: []nativeQuestionResponse{{Choices: []int{2}}, {Choices: []int{1}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := submitNativeAnswer(candidate, "original-host"); err != nil || !f.client.deliverOneAnswer() {
		t.Fatal("original input response was not delivered", err)
	}
	if result := awaitDevinHook(t, done); result.code != 0 {
		t.Fatal(result)
	}
	if err := verifyNativeInput(f.job); err != nil {
		t.Fatal("same completed original request lost its actual delivered response", err)
	}
	appendDevinInputCall(t, f.job, "unresolved-question", "ask_user_question", "failed")
	requireNativeInputBlocked(t, verifyNativeInput(f.job))
}

func TestNativeInputFailurePreservesDeliveredDeclineAndCancel(t *testing.T) {
	for _, transport := range []string{"hook", "acp"} {
		for _, action := range []string{"accept", "decline", "cancel"} {
			t.Run(transport+"/"+action, func(t *testing.T) {
				f := newDevinQuestionFixture(t, definition.HandlerGate, true)
				if err := writeAtomicJSON(filepath.Join(f.job, "native-source.json"), map[string]any{"sessionId": "original-session"}); err != nil {
					t.Fatal(err)
				}
				var record map[string]any
				var done <-chan devinHookResult
				if transport == "hook" {
					done = f.start(devinOriginalQuestion("original-question", "Original?"), nil)
					record = f.pending("original-question", "pending")
				} else {
					params := map[string]any{"sessionId": "original-session", "toolCallId": "original-question", "message": "Original?", "requestedSchema": map[string]any{"type": "object", "properties": map[string]any{}}}
					if err := f.client.holdInteraction(&devinFormInteraction, map[string]any{"method": "elicitation/create", "id": "original-frame"}, params); err != nil {
						t.Fatal(err)
					}
					records, err := readNativePendings(f.job)
					if err != nil {
						t.Fatal(err)
					}
					record = jsondoc.Object(records[0])
				}
				selection, err := nativeFormActionSelection(record, nativeTestProjection(t, f.job, record), action)
				if transport == "hook" && action == "accept" {
					selection, err = nativeSelection{Responses: []nativeQuestionResponse{{Choices: []int{1}}, {Choices: []int{1}}}}, nil
				}
				if err != nil {
					t.Fatal(err)
				}
				candidate, err := prepareNativeAnswerTest(t, nativeHeldQuestion{f.job, record}, selection)
				if err != nil {
					t.Fatal(err)
				}
				if err := submitNativeAnswer(candidate, "original-host"); err != nil {
					t.Fatal(err)
				}
				appendDevinInputCall(t, f.job, "original-question", "ask_user_question", "failed")
				requireNativeInputBlocked(t, verifyNativeInput(f.job))
				if !f.client.deliverOneAnswer() {
					t.Fatal("original action was not delivered")
				}
				if done != nil {
					result := awaitDevinHook(t, done)
					if result.code != 0 && action == "accept" || result.code != 2 && action != "accept" {
						t.Fatal(result)
					}
				}
				requireAnswerReceipt(t, candidate, "delivered")
				err = verifyNativeInput(f.job)
				if action == "accept" {
					requireNativeInputBlocked(t, err)
				} else if err != nil {
					t.Fatal("real delivered user action became a capability failure", err)
				}
				appendDevinInputCall(t, f.job, "unrelated-question", "ask_user_question", "failed")
				requireNativeInputBlocked(t, verifyNativeInput(f.job))
			})
		}
	}
}

func TestNativeInputAdmissionKeepsOrdinaryToolFailuresAndContinuations(t *testing.T) {
	directory := nativeInputAdmissionFixture(t)
	appendDevinInputCall(t, directory, "original-command", "exec", "failed")
	for range 2 {
		if jsondoc.Get(semanticAdmissionCall(t, directory, nativeInputProgress), "isError") != false {
			t.Fatal("ordinary tool failure changed the continuation contract")
		}
	}
	if _, err := submittedSemantics(directory, ExecutionServices{}); err != nil {
		t.Fatal("ordinary continuation no longer survives persistent reread", err)
	}
}

func TestDevinFailedQuestionStopsOriginalTurnWithUserAction(t *testing.T) {
	scenario := newDevinScenario(t, func(workspace, directory string) []peerStep {
		steps := devinModeSteps(t, []string{"bypass"}, "bypass", "")(workspace, directory)
		last := &steps[len(steps)-1]
		last.Semantics = nil
		last.Send = mustCanonical(t, map[string]any{"method": "session/update", "params": map[string]any{"sessionId": "d-1", "update": map[string]any{
			"sessionUpdate": "tool_call", "toolCallId": "original-question", "_meta": map[string]any{"cognition.ai/inferenceToolName": "ask_user_question"},
			"rawInput": map[string]any{"questions": []any{map[string]any{"question": "Original?", "options": []any{map[string]any{"label": "First"}, map[string]any{"label": "Second"}}}}},
		}}}) + "\n" + mustCanonical(t, devinInputUpdate("d-1", "original-question", "ask_user_question", "failed"))
		last.Close = true
		return steps
	}, func(request map[string]any) { request["options"] = map[string]any{"permission_mode": "bypass"} })
	_, err := devinNative.run(scenario.request, scenario.directory, ExecutionServices{})
	requireNativeInputBlocked(t, err)
	if len(semanticAdmissionFacts(t, scenario.directory)) != 0 {
		t.Fatal("failed original question needed a model result to stop")
	}
	if strings.Count(readTestFile(t, scenario.echoPath), `"method":"session/prompt"`) != 1 {
		t.Fatal("failed original question repeated its native prompt")
	}
}

func TestNativeInputFailureKeepsUserActionInCompletedProcessRecovery(t *testing.T) {
	directory := nativeInputAdmissionFixture(t)
	if jsondoc.Get(semanticAdmissionCall(t, directory, nativeInputProgress), "isError") != false {
		t.Fatal("ordinary original progress was not recorded")
	}
	appendDevinInputCall(t, directory, "original-question", "ask_user_question", "failed")
	appendNativeInputEvent(t, directory, map[string]any{"id": 3, "result": map[string]any{"stopReason": "end_turn"}})
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	request := map[string]any{"kind": "native", "engine": map[string]any{"actionId": "original-action"}, "argv": []string{executable, "-test.run=^TestExecutionProcessPeer$"}, "cwd": directory, "environment": map[string]string{"FORMAL_GATES_EXECUTION_PROCESS_PEER": "1"}}
	writeRequest(t, directory, request)
	services := ExecutionServices{AdmitWorkspace: func(string, map[string]any) (worker.WorkspaceAccess, error) {
		return worker.WorkspaceAccess{}, nil
	}}
	if code := Supervise(directory, services); code != 0 {
		t.Fatal("original process fixture did not complete", code)
	}
	originalExit := readTestFileBytes(t, filepath.Join(directory, "exit.json"))
	op := fixtureOperation(directory)
	op.Provider = "devin"
	for range 2 {
		observation, err := PerformExecution(context.Background(), op, services)
		if err != nil || observation.Kind != workflow.ExecutionEnded || observation.Cause != workflow.ExecutionFailed || observation.FailureClass != definition.FailureUserActionRequired || observation.SourceResult != "" || !strings.Contains(observation.Reason, "NATIVE_INPUT_UNAVAILABLE") {
			t.Fatal("completed process recovery changed the original input failure route", observation, err)
		}
		if workflow.RouteFailure(observation.FailureClass).Action != workflow.RecoveryAsk {
			t.Fatal("recovered native input failure did not retain existing Ask routing")
		}
	}
	if !bytes.Equal(originalExit, readTestFileBytes(t, filepath.Join(directory, "exit.json"))) {
		t.Fatal("input admission rewrote the original completion receipt")
	}
}
