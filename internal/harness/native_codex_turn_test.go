package harness

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/requirement"
)

func TestCodexFailedTurnContinuesOnOriginalConnection(t *testing.T) {
	for _, scenario := range []string{"completed", "omitted submission", "external recovery", "previous submission only", "continuation refused", "connection lost", "unrelated early tool"} {
		t.Run(scenario, func(t *testing.T) {
			const thread, first, second = "original-thread", "failed-turn", "continuation-turn"
			const original = "Original task with signed options"
			directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
			operation := fixtureOperation(directory)
			operation.Provider = "codex"
			input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec,
				Handler: "engine.gate.v3", Provider: "codex", Pending: workflow.PendingAction{ActionID: "issued-action", AttemptID: operation.Ref.AttemptID},
				RequirementDocument: requirement.FrozenRequirementProjection{Content: "# Confirmed requirement\n"}, Validation: &workflow.ValidationInput{}}
			request := map[string]any{"provider": "codex", "workspace": workspace, "read_only": true,
				"prompt": original, "model": "peer-model", "reasoning_effort": "low",
				"engine": map[string]any{"execution": operation.Ref, "workerMaterial": map[string]any{
					"path": filepath.Join(directory, "material.json"), "actionId": input.Pending.ActionID, "attemptId": operation.Ref.AttemptID}}}
			if err := writeAtomicJSON(filepath.Join(directory, "material.json"), worker.Material{Input: input, ReadOnly: true}); err != nil {
				t.Fatal(err)
			}
			configuration := map[string]any{"thread": map[string]any{"id": thread, "ephemeral": false, "cwd": workspace},
				"cwd": workspace, "model": "peer-model", "reasoningEffort": "low", "sandbox": map[string]any{"type": "readOnly"},
				"approvalPolicy": "never", "approvalsReviewer": "user"}
			diagnostic := map[string]any{"message": "tool input is invalid JSON\nexact Codex diagnostic", "codexErrorInfo": "other"}
			external := scenario == "external recovery"
			if external {
				diagnostic = map[string]any{"message": "original service is overloaded", "codexErrorInfo": "serverOverloaded"}
			}
			failed := map[string]any{"id": first, "status": "failed", "error": diagnostic}
			notify := func(method string, params map[string]any) string {
				return string(mustJSON(t, map[string]any{"method": method, "params": params}))
			}
			complete := func(turn any) string {
				return notify("turn/completed", map[string]any{"threadId": thread, "turn": turn})
			}
			submit := func(turn, call string) string {
				return string(mustJSON(t, map[string]any{"id": call, "method": "item/tool/call", "params": map[string]any{
					"threadId": thread, "turnId": turn, "callId": call, "tool": "submit_semantics", "arguments": map[string]any{"findings": []any{}}}}))
			}
			ack := func(turn string) string {
				return `{"id":"@ID@","result":{"turn":{"id":"` + turn + `","status":"inProgress"}}}`
			}
			failNotification := notify("error", map[string]any{"threadId": thread, "turnId": first, "error": diagnostic, "willRetry": false})
			firstFailure := failNotification + "\n" + complete(failed)
			wantReason := "ModelOutput: CODEX_OUTPUT: " + string(mustJSON(t, diagnostic))
			wantClass := definition.FailureAgentRecoverable
			omitted := scenario == "omitted submission"
			if omitted {
				wantReason = "RuntimeBlocked: NATIVE_RESULT: current invocation has no submitted semantic tool evidence"
			}
			if external {
				wantReason = "RuntimeBlocked: CODEX_RESULT: original turn did not complete: " + string(mustJSON(t, failed))
				wantClass = definition.FailureTransientEngine
			}
			wantContinuation := "Continue the original task from its current progress. If its context has a ruling section, follow it. Codex turn failed-turn failed with this original error:\n" + wantReason
			params := func(prompt string) map[string]any {
				return map[string]any{"threadId": thread, "model": "peer-model", "effort": "low", "input": []any{map[string]any{"type": "text", "text": prompt}}}
			}
			lateReceipt := `{"id":"message:original-note","result":{"turnId":"failed-turn"}}`
			after := ack(second) + "\n" + lateReceipt
			steps := []peerStep{
				{On: `"method":"initialize"`, Send: `{"id":"@ID@","result":{}}`},
				{On: `"method":"thread/start"`, Send: `{"id":"@ID@","result":` + string(mustJSON(t, configuration)) + `}`},
				{On: `"text":"Original task with signed options"`, Params: params(original), Send: ack(first)},
				{On: `"method":"turn/steer"`, Params: map[string]any{"threadId": thread, "expectedTurnId": first,
					"input": []any{map[string]any{"type": "text", "text": "original note", "text_elements": []any{}}}}, Send: firstFailure},
				{On: `"method":"thread/unsubscribe"`, Params: map[string]any{"threadId": thread}, Send: `{"id":"@ID@","result":{}}`},
			}
			next := peerStep{On: `"text":"Continue the original task`, Params: params(wantContinuation)}
			switch scenario {
			case "completed", "external recovery", "omitted submission":
				if omitted {
					read := map[string]any{"action": "requirement"}
					steps[3].Send = string(mustJSON(t, map[string]any{"id": "read", "method": "item/tool/call", "params": map[string]any{
						"threadId": thread, "turnId": first, "callId": "read", "tool": nativeWorkspaceTool, "arguments": read}}))
					readDone := notify("item/completed", map[string]any{"threadId": thread, "turnId": first, "item": map[string]any{
						"type": "dynamicToolCall", "id": "read", "tool": nativeWorkspaceTool, "arguments": read, "status": "completed", "success": "@SUCCESS@", "contentItems": "@CONTENT_ITEMS@"}})
					message := notify("item/completed", map[string]any{"threadId": thread, "turnId": first, "item": map[string]any{
						"type": "agentMessage", "id": "answer", "phase": "final_answer", "text": "I finished the review."}})
					steps = append(steps, peerStep{On: `"id":"read"`, Send: readDone + "\n" + message + "\n" + complete(map[string]any{"id": first, "status": "completed"})})
				}
				next.Send = submit(second, "final-submit") + "\n" + after
				steps = append(steps, peerStep{On: `"id":"final-submit"`, Send: complete(map[string]any{"id": second, "status": "completed"})})
			case "previous submission only":
				steps[3].Send = submit(first, "failed-submit")
				steps = append(steps, peerStep{On: `"id":"failed-submit"`, Send: firstFailure})
				next.Send = complete(map[string]any{"id": second, "status": "completed"}) + "\n" +
					complete(map[string]any{"id": "unrelated-turn", "status": "failed", "error": diagnostic}) + "\n" +
					`{"id":999,"result":{"turn":{"id":"unrelated-turn","status":"inProgress"}}}` + "\n" + after
			case "continuation refused":
				next.Send = `{"id":"@ID@","error":{"code":-32600,"message":"original continuation refused"}}`
			case "connection lost":
				next.Close = true
			case "unrelated early tool":
				next.Send = submit("unrelated-turn", "unrelated-submit") + "\n" + after
			}
			steps = append(steps, next)
			arguments, err := codexToolArguments(directory)
			if err != nil {
				t.Fatal(err)
			}
			peer, frames := startPeer(t, peerScript{Workspace: workspace, Args: append([]string{"app-server", "--stdio"}, arguments...), Steps: steps})
			request["binding"], err = buildCaptureBinding("codex", map[string]any{"executable": peer})
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(directory, "native-request.json")
			if err := writeAtomicJSON(path, request); err != nil {
				t.Fatal(err)
			}
			originalRequest := readTestFile(t, path)
			originalRequestValue, err := jsondoc.Decode([]byte(originalRequest))
			if err != nil {
				t.Fatal(err)
			}
			operation.Request = []byte(originalRequest)
			operation.RequestDigest = definition.Digest(operation.Request)

			var attempts, resumed, receipts int
			var process []byte
			claimed := false
			source, err := codexNative.run(request, directory, ExecutionServices{
				AdmitWorkspace: func(dir string, actual map[string]any) (worker.WorkspaceAccess, error) {
					if dir != directory || !jsondoc.ValuesEqual(originalRequestValue, actual) {
						t.Fatalf("dynamic call changed the original workspace request: %s", dir)
					}
					return worker.WorkspaceAccess{Release: func() {}, CheckSubmission: checkFixtureSubmission}, nil
				},
				ClaimMessage: func(dir, recipient string, _ bool) (*workflow.TaskMessage, error) {
					if dir != directory || recipient != thread {
						t.Fatalf("supplement has the wrong original recipient: %s %s", dir, recipient)
					}
					if claimed {
						return nil, nil
					}
					claimed = true
					return &workflow.TaskMessage{ID: "original-note", Execution: operation.Ref, Text: "original note"}, nil
				},
				ReceiptMessage: func(_ string, message string, delivery workflow.TaskMessageDelivery) error {
					if message != "original-note" || delivery.Execution != operation.Ref || delivery.Read {
						t.Fatalf("supplement receipt lost original delivery: %+v", delivery)
					}
					if scenario != "completed" && scenario != "previous submission only" && !external && !omitted {
						if delivery.Status != "FAILED" || delivery.DeliveryID != "" || !strings.Contains(delivery.Reason, "delivery outcome unknown") {
							t.Fatalf("unacknowledged supplement acquired a native receipt: %+v", delivery)
						}
					} else if delivery.Status != "ACCEPTED" {
						t.Errorf("late acknowledgement was assigned to the new turn: %+v", delivery)
					}
					receipts++
					return nil
				},
				TurnBoundary: func(_ context.Context, dir string, fact workflow.ExecutionObservation) (workflow.ExecutionTurnClaim, error) {
					if dir != directory || readTestFile(t, path) != originalRequest {
						t.Fatal("continuation changed the issued request")
					}
					pid := []byte(readTestFile(t, filepath.Join(directory, "native-process.json")))
					if process == nil {
						process = pid
					} else if !bytes.Equal(process, pid) {
						t.Fatal("continuation changed the process")
					}
					verified, err := codexReadTurn(operation, fact, ExecutionServices{})
					if err != nil {
						return nil, err
					}
					if fact.Kind == workflow.ExecutionTurnStarted {
						resumed++
						if verified.TurnID != second || verified.RetryOf != first {
							t.Fatalf("wrong continuation acknowledgement: %+v", verified)
						}
					} else {
						if verified.TurnID != first || verified.Reason != wantReason || verified.FailureClass != wantClass {
							t.Fatalf("original failure was classified incorrectly: %+v", verified)
						}
						if omitted {
							_, err := codexObserve(directory, ExecutionServices{})
							var failure *nativeTurnError
							if !errors.As(err, &failure) || !errors.Is(err, ErrSemanticSubmissionMissing) || failure.turnID != first ||
								failure.failureClass != wantClass || failure.Error() != wantReason {
								t.Fatalf("reread did not recover the original omission: %v", err)
							}
						}
						return func() (workflow.ExecutionTurnDirective, error) {
							attempts++
							if strings.Count(readTestFile(t, frames), `"method":"turn/start"`) != 1 {
								t.Fatal("continuation input went forward while the original decision was pending")
							}
							if attempts == 1 {
								return workflow.ExecutionTurnDirective{Disposition: workflow.ExecutionTurnWait}, nil
							}
							return workflow.ExecutionTurnDirective{Disposition: workflow.ExecutionTurnResume, RetryOf: first, Reason: wantReason}, nil
						}, nil
					}
					return nil, nil
				},
			})
			wire := readTestFile(t, frames)
			if attempts != 2 || receipts != 1 || strings.Count(wire, `"method":"turn/start"`) != 2 ||
				strings.Count(wire, `"method":"thread/start"`) != 1 || strings.Count(wire, `"method":"turn/steer"`) != 1 ||
				strings.Contains(wire, `"method":"thread/resume"`) {
				t.Fatalf("unexpected live history: decisions=%d starts=%d receipts=%d, error=%v\n%s", attempts, resumed, receipts, err, wire)
			}
			switch scenario {
			case "completed", "external recovery", "omitted submission":
				if err != nil || resumed != 1 || source["identity"] != thread || source["native_turn"] != second ||
					strings.Count(wire, `"id":"final-submit"`) != 1 {
					t.Fatalf("final result did not come from the acknowledged second turn: %+v %v\n%s", source, err, wire)
				}
				if _, err := codexVerifySource(directory, source, ExecutionServices{}); err != nil {
					t.Fatal(err)
				}
				if omitted {
					rollout := []byte(`{"type":"session_meta","payload":{"id":"original-thread"}}
{"type":"token_usage_record","payload":{"turn_id":"unrelated-turn","response_id":"other","usage":{"output_tokens":99}}}
{"type":"token_usage_record","payload":{"turn_id":"failed-turn","response_id":"first","usage":{"output_tokens":3}}}
{"type":"token_usage_record","payload":{"turn_id":"continuation-turn","response_id":"second","usage":{"output_tokens":7}}}
`)
					usage, err := codexExecutionUsage(directory, rollout, os.ReadFile)
					if err != nil || usage.OutputTokens != 10 || readTestFile(t, path) != originalRequest {
						t.Fatalf("omitted submission changed the original request or metering: %+v %v", usage, err)
					}
				}
				reopened, err := codexNative.reconcile(directory, map[string]any{"exit_code": 0}, ExecutionServices{})
				if err != nil || !jsondoc.ValuesEqual(source, reopened) || readTestFile(t, frames) != wire {
					t.Fatalf("cold observation did not reconstruct the same native result without a send: %v %v", reopened, err)
				}
				var recovered int
				if err := codexMessageReceipts(operation, ExecutionServices{ReceiptMessage: func(_ string, _ string, receipt workflow.TaskMessageDelivery) error {
					if receipt.Status != "ACCEPTED" || receipt.DeliveryID != "message:original-note" {
						t.Fatalf("old supplementary receipt changed on replay: %+v", receipt)
					}
					recovered++
					return nil
				}}); err != nil || recovered != 1 {
					t.Fatalf("old supplementary receipt was not recovered: %d %v", recovered, err)
				}
			case "previous submission only":
				if !errors.Is(err, ErrSemanticSubmissionMissing) || resumed != 1 || source != nil {
					t.Fatalf("failed turn's submission became a completed result: %+v %v", source, err)
				}
				submitted := false
				if err := forEachEventLine(frames, func(_ string, line string) error {
					frame, err := jsondoc.Decode([]byte(line))
					if jsondoc.Get(frame, "id") == "failed-submit" && jsondoc.Get(jsondoc.Get(frame, "result"), "success") == true {
						submitted = true
					}
					return err
				}); err != nil || !submitted {
					t.Fatalf("the first native turn did not actually submit its original result: %t %v", submitted, err)
				}
			case "connection lost":
				if !errors.Is(err, errNativeOutputClosed) || resumed != 0 || source != nil {
					t.Fatalf("unacknowledged continuation became a result: %+v %v", source, err)
				}
			case "continuation refused":
				if err == nil || !strings.Contains(err.Error(), "-32600") || !strings.Contains(err.Error(), "original continuation refused") || resumed != 0 || source != nil {
					t.Fatalf("native refusal lost its original reply: %+v %v", source, err)
				}
			case "unrelated early tool":
				if err == nil || !strings.Contains(err.Error(), "dynamic tool differs from original thread/turn/registration") ||
					resumed != 1 || source != nil || strings.Contains(wire, `"id":"unrelated-submit"`) {
					t.Fatalf("an unrelated tool call acquired the acknowledged turn: %+v %v", source, err)
				}
			}
		})
	}
}

func TestCodexOmissionRequiresFinalAnswerAndAvailableTool(t *testing.T) {
	const thread, turn = "issued-thread", "issued-turn"
	configuration := map[string]any{"thread": map[string]any{"id": thread, "ephemeral": false}}
	ack := map[string]any{"id": turn, "status": "inProgress"}
	input := map[string]any{"threadId": thread, "input": []any{map[string]any{"type": "text", "text": "Read the requirement"}}}
	issued := map[string]any{"dynamicTools": []any{map[string]any{"name": nativeSemanticTool, "inputSchema": map[string]any{"type": "object"}}}}
	resumed := map[string]any{"threadId": thread, "excludeTurns": true}
	message := func(owner, id, phase string) any {
		return map[string]any{"method": "item/completed", "params": map[string]any{"threadId": owner, "turnId": id,
			"item": map[string]any{"type": "agentMessage", "id": "answer", "phase": phase, "text": `{"findings":[]}`}}}
	}
	final := message(thread, turn, "final_answer")
	call := func(tool string) any {
		return map[string]any{"id": "rpc", "method": "item/tool/call", "params": map[string]any{
			"threadId": thread, "turnId": turn, "callId": "tool", "tool": tool, "arguments": map[string]any{}}}
	}
	done := func(tool, status string, success bool) any {
		return map[string]any{"method": "item/completed", "params": map[string]any{"threadId": thread, "turnId": turn,
			"item": map[string]any{"id": "tool", "type": "dynamicToolCall", "tool": tool, "status": status, "success": success, "arguments": map[string]any{}}}}
	}
	decision := func(method string) any {
		return map[string]any{"id": "ask", "method": method, "params": map[string]any{"threadId": thread, "turnId": turn, "itemId": "ask"}}
	}
	terminal := func(status string) any {
		return map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": thread, "turn": map[string]any{"id": turn, "status": status}}}
	}
	complete := terminal("completed")
	denied := map[string]any{"method": "item/completed", "params": map[string]any{"threadId": thread, "turnId": turn,
		"item": map[string]any{"id": "command", "type": "commandExecution", "status": "declined"}}}
	for _, test := range []struct {
		name    string
		request any
		frames  []any
		omitted bool
	}{
		{"final text only", issued, []any{final, complete}, true},
		{"original resumed thread", resumed, []any{final, complete}, true},
		{"no declaration", map[string]any{}, []any{final, complete}, false},
		{"different resumed thread", map[string]any{"threadId": "other"}, []any{final, complete}, false},
		{"different thread", issued, []any{message("other", turn, "final_answer"), complete}, false},
		{"different turn", issued, []any{message(thread, "other", "final_answer"), complete}, false},
		{"commentary", issued, []any{message(thread, turn, "commentary"), complete}, false},
		{"incomplete turn", issued, []any{final}, false},
		{"interrupted turn", issued, []any{final, terminal("interrupted")}, false},
		{"failed turn", issued, []any{final, terminal("failed")}, false},
		{"late answer", issued, []any{complete, final}, false},
		{"pending question", issued, []any{decision("item/tool/requestUserInput"), final, complete}, false},
		{"permission", issued, []any{decision("item/permissions/requestApproval"), final, complete}, false},
		{"denied command", issued, []any{denied, final, complete}, false},
		{"unfinished tool", issued, []any{call(nativeWorkspaceTool), final, complete}, false},
		{"unknown tool result", issued, []any{done(nativeWorkspaceTool, "completed", true), final, complete}, false},
		{"refused tool", issued, []any{call(nativeWorkspaceTool), done(nativeWorkspaceTool, "failed", false), final, complete}, false},
		{"refused submission", issued, []any{call(nativeSemanticTool), done(nativeSemanticTool, "failed", false), final, complete}, false},
		{"submitted", issued, []any{call(nativeSemanticTool), done(nativeSemanticTool, "completed", true), final, complete}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := map[string]any{"threadId": thread, "turnId": turn, "thread_request": test.request, "configuration": configuration, "turn_request": input, "turn_ack": ack}
			frames := []any{
				map[string]any{"id": 1, "result": configuration},
				map[string]any{"request": map[string]any{"id": 2, "method": "turn/start", "params": input}},
				map[string]any{"id": 2, "result": map[string]any{"turn": ack}},
			}
			current, turns, err := parseCodexTurnJournal(source, nil, func(visit func(any) error) error {
				for _, frame := range append(frames, test.frames...) {
					if err := visit(frame); err != nil {
						return err
					}
				}
				return nil
			}, nil)
			if err != nil || current != turn || len(turns) != 1 {
				t.Fatal("lost original turn identity", current, err)
			}
			class, err := turns[current].failure()
			if codexContinuableTurn(class) != test.omitted || errors.Is(err, ErrSemanticSubmissionMissing) != test.omitted {
				t.Fatalf("wrong continuation classification: %s %v", class, err)
			}
		})
	}
}

func TestCodexRetriesCompletedTurnAfterOriginalSemanticRefusal(t *testing.T) {
	const thread, first, next = "original-thread", "original-turn", "repair-turn"
	const job, refusal = "Original task", "ModelOutput: CODEX_OUTPUT: semantic submission requires an object"
	for _, scenario := range []string{"contract refusal", "admission refusal", "different completion", "native question"} {
		t.Run(scenario, func(t *testing.T) {
			directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
			operation := fixtureOperation(directory)
			operation.Provider = "codex"
			input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec,
				Handler: definition.HandlerGate, Provider: "codex", Pending: workflow.PendingAction{ActionID: "issued-action", AttemptID: operation.Ref.AttemptID},
				Validation: &workflow.ValidationInput{}}
			material := filepath.Join(directory, "material.json")
			if err := writeAtomicJSON(material, worker.Material{Input: input, ReadOnly: true}); err != nil {
				t.Fatal(err)
			}
			request := map[string]any{"provider": "codex", "workspace": workspace, "read_only": true, "prompt": job, "model": "peer-model", "reasoning_effort": "low",
				"engine": map[string]any{"execution": operation.Ref, "workerMaterial": map[string]any{"path": material, "actionId": input.Pending.ActionID, "attemptId": operation.Ref.AttemptID}}}
			parameters := func(prompt string) map[string]any {
				return map[string]any{"threadId": thread, "model": "peer-model", "effort": "low", "input": []any{map[string]any{"type": "text", "text": prompt}}}
			}
			configuration := map[string]any{"thread": map[string]any{"id": thread, "ephemeral": false, "cwd": workspace}, "cwd": workspace,
				"model": "peer-model", "reasoningEffort": "low", "sandbox": map[string]any{"type": "readOnly"}, "approvalPolicy": "never", "approvalsReviewer": "user"}
			ack := func(turn string) string {
				return `{"id":"@ID@","result":{"turn":{"id":"` + turn + `","status":"inProgress"}}}`
			}
			notify := func(method, turn string, fields map[string]any) string {
				fields["threadId"], fields["turnId"] = thread, turn
				return string(mustJSON(t, map[string]any{"method": method, "params": fields}))
			}
			call := func(turn, id string, arguments any) string {
				return string(mustJSON(t, map[string]any{"id": id, "method": "item/tool/call", "params": map[string]any{
					"threadId": thread, "turnId": turn, "callId": id, "tool": nativeSemanticTool, "arguments": arguments}}))
			}
			end := func(turn, id, status string, arguments any) string {
				return notify("item/completed", turn, map[string]any{"item": map[string]any{"id": id, "type": "dynamicToolCall", "tool": nativeSemanticTool,
					"arguments": arguments, "status": status, "success": "@SUCCESS@", "contentItems": "@CONTENT_ITEMS@"}}) + "\n" +
					notify("turn/completed", turn, map[string]any{"turn": map[string]any{"id": turn, "status": "completed"}})
			}
			invalid := []any{"not an object"}
			corrected := map[string]any{"findings": []any{}}
			completed := "refused"
			if scenario == "different completion" {
				completed = "unrelated"
			}
			firstEnd := end(first, completed, "failed", invalid)
			if scenario == "native question" {
				question := map[string]any{"method": "item/tool/requestUserInput", "id": "original-question", "params": map[string]any{"threadId": thread, "turnId": first,
					"questions": []any{map[string]any{"id": "choice", "header": "Choice", "question": "Choose an option", "options": []any{map[string]any{"label": "one", "description": "One option"}}}}}}
				firstEnd = string(mustJSON(t, question)) + "\n" + firstEnd
			}
			steps := []peerStep{
				{On: `"method":"initialize"`, Send: `{"id":"@ID@","result":{}}`},
				{On: `"method":"thread/start"`, Send: `{"id":"@ID@","result":` + string(mustJSON(t, configuration)) + `}`},
				{On: `"text":"Original task"`, Params: parameters(job), Send: ack(first) + "\n" + call(first, "refused", invalid)},
				{On: `"id":"refused"`, Send: firstEnd},
				{On: `"method":"thread/unsubscribe"`, Params: map[string]any{"threadId": thread}, Send: `{"id":"@ID@","result":{}}`},
			}
			if scenario == "contract refusal" {
				prompt := nativeRetryPrompt("Codex", first, refusal)
				steps = append(steps, peerStep{On: `"text":"Continue the original task`, Params: parameters(prompt), Send: ack(next) + "\n" + call(next, "corrected", corrected)},
					peerStep{On: `"id":"corrected"`, Send: end(next, "corrected", "completed", corrected)})
			}
			arguments, err := codexToolArguments(directory)
			if err != nil {
				t.Fatal(err)
			}
			peer, frames := startPeer(t, peerScript{Workspace: workspace, Args: append([]string{"app-server", "--stdio"}, arguments...), Steps: steps})
			request["binding"], err = buildCaptureBinding("codex", map[string]any{"executable": peer})
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(directory, "native-request.json")
			if err := writeAtomicJSON(path, request); err != nil {
				t.Fatal(err)
			}
			operation.Request = []byte(readTestFile(t, path))
			operation.RequestDigest = definition.Digest(operation.Request)
			original, err := jsondoc.Decode(operation.Request)
			if err != nil {
				t.Fatal(err)
			}
			var failed, started int
			source, err := codexNative.run(request, directory, ExecutionServices{
				AdmitWorkspace: func(dir string, actual map[string]any) (worker.WorkspaceAccess, error) {
					if dir != directory || !jsondoc.ValuesEqual(original, actual) {
						t.Fatal("dynamic tool did not use the original issued request")
					}
					if scenario == "admission refusal" {
						return worker.WorkspaceAccess{}, fmt.Errorf("original workspace admission denied")
					}
					return worker.WorkspaceAccess{Release: func() {}, CheckSubmission: checkFixtureSubmission}, nil
				},
				TurnBoundary: func(_ context.Context, dir string, fact workflow.ExecutionObservation) (workflow.ExecutionTurnClaim, error) {
					if dir != directory || scenario != "contract refusal" {
						t.Fatal("an unqualified or different execution attempted to continue")
					}
					verified, err := codexReadTurn(operation, fact, ExecutionServices{})
					if err != nil {
						return nil, err
					}
					if fact.Kind == workflow.ExecutionTurnFailed {
						failed++
						if verified.TurnID != first || verified.FailureClass != definition.FailureAgentRecoverable || verified.Reason != refusal {
							t.Fatalf("rejection did not identify the original completed turn: %+v", verified)
						}
						return func() (workflow.ExecutionTurnDirective, error) {
							return workflow.ExecutionTurnDirective{Disposition: workflow.ExecutionTurnResume, RetryOf: first, Reason: refusal}, nil
						}, nil
					}
					started++
					if verified.TurnID != next || verified.RetryOf != first {
						t.Fatalf("repair reply does not acknowledge the new turn: %+v", verified)
					}
					return nil, nil
				},
			})
			wire := readTestFile(t, frames)
			if scenario != "contract refusal" {
				if source != nil || !errors.Is(err, ErrSemanticSubmissionMissing) || strings.Count(wire, `"method":"turn/start"`) != 1 {
					t.Fatalf("unqualified refusal changed recovery: %+v, %v", source, err)
				}
				if scenario == "native question" {
					pending, err := readNativePendings(directory)
					if err != nil || len(pending) != 1 || jsondoc.Get(pending[0], "turnId") != first || jsondoc.Get(pending[0], "actualAnswerDigest") != nil {
						t.Fatalf("unanswered native request did not retain its original authority: %+v, %v", pending, err)
					}
				}
				return
			}
			if err != nil || failed != 1 || started != 1 || source["identity"] != thread || source["native_turn"] != next || strings.Count(wire, `"method":"turn/start"`) != 2 ||
				strings.Count(wire, `"method":"thread/start"`) != 1 || strings.Contains(wire, `"method":"thread/resume"`) {
				t.Fatalf("original connection did not finish its corrected semantic turn: %+v, %v", source, err)
			}
			if _, err := codexVerifySource(directory, source, ExecutionServices{}); err != nil {
				t.Fatal(err)
			}
			recovered, err := codexNative.reconcile(directory, map[string]any{"exit_code": 0}, ExecutionServices{})
			if err != nil || !jsondoc.ValuesEqual(source, recovered) || readTestFile(t, frames) != wire {
				t.Fatalf("recovery changed the original acknowledged turn: %+v, %v", recovered, err)
			}
		})
	}
}

func TestCodexPollsSupplementaryMessagesDuringStreamingAndHeldInput(t *testing.T) {
	const thread, turn = "original-thread", "original-turn"
	const burst = 10
	directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	execution := fixtureOperation(directory).Ref
	materialPath := filepath.Join(directory, "material.json")
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec,
		Handler: definition.HandlerGate, Provider: "codex", Pending: workflow.PendingAction{ActionID: "issued-action", AttemptID: execution.AttemptID},
		RequirementDocument: requirement.FrozenRequirementProjection{Content: "# Confirmed requirement\n"}, Validation: &workflow.ValidationInput{}}
	if err := writeAtomicJSON(materialPath, worker.Material{Input: input, ReadOnly: true}); err != nil {
		t.Fatal(err)
	}
	request := map[string]any{"provider": "codex", "workspace": workspace, "read_only": true, "prompt": "Original signed prompt",
		"engine": map[string]any{"execution": execution, "workerMaterial": map[string]any{"path": materialPath, "actionId": input.Pending.ActionID, "attemptId": execution.AttemptID}}}
	configuration := map[string]any{"thread": map[string]any{"id": thread, "ephemeral": false, "cwd": workspace}, "cwd": workspace,
		"model": "peer-model", "reasoningEffort": "low", "sandbox": map[string]any{"type": "readOnly"}, "approvalPolicy": "never", "approvalsReviewer": "user"}
	turnAck := `{"id":"@ID@","result":{"turn":{"id":"original-turn","status":"inProgress"}}}`
	output := turnAck + strings.Repeat("\n"+`{"method":"item/agentMessage/delta","params":{"threadId":"original-thread","turnId":"original-turn","itemId":"agent","delta":"original output"}}`, 16)
	for i := 1; i <= burst; i++ {
		callID := fmt.Sprintf("read-%d", i)
		output += "\n" + string(mustJSON(t, map[string]any{"id": callID, "method": "item/tool/call", "params": map[string]any{
			"threadId": thread, "turnId": turn, "callId": callID, "tool": nativeWorkspaceTool, "arguments": map[string]any{"action": "requirement"}}}))
	}
	taskQuestion := `{"id":"native-question","method":"item/tool/requestUserInput","params":{"threadId":"original-thread","turnId":"original-turn","itemId":"native-input","isBlocking":true,"questions":[{"id":"next","header":"Original question","question":"Which value?","options":null}]}}`
	terminal := `{"method":"turn/completed","params":{"threadId":"original-thread","turn":{"id":"original-turn","status":"failed","error":{"message":"original diagnostic"}}}}`
	steps := []peerStep{
		{On: `"method":"initialize"`, Send: `{"id":"@ID@","result":{}}`},
		{On: `"method":"thread/start"`, Send: `{"id":"@ID@","result":` + string(mustJSON(t, configuration)) + `}`},
		{On: `"method":"turn/start"`, Send: output},
		{On: fmt.Sprintf(`"id":"read-%d"`, burst), Send: taskQuestion},
		{On: fmt.Sprintf(`"id":"read-%d"`, burst), SleepSecs: 0.7, Send: terminal},
		{On: `"method":"thread/unsubscribe"`, Params: map[string]any{"threadId": thread}, Send: `{"id":"@ID@","result":{}}`},
	}
	for _, id := range []string{"stream-note", "held-note"} {
		steps = append(steps, peerStep{On: `"id":"message:` + id + `"`, Send: `{"id":"@ID@","result":{"turnId":"original-turn"}}`,
			Params: map[string]any{"threadId": thread, "expectedTurnId": turn, "input": []any{map[string]any{"type": "text", "text": id, "text_elements": []any{}}}}})
	}
	hook, err := codexToolArguments(directory)
	if err != nil {
		t.Fatal(err)
	}
	peer, frames := startPeer(t, peerScript{Workspace: workspace, Args: append([]string{"app-server", "--stdio"}, hook...), Steps: steps})
	request["binding"], err = buildCaptureBinding("codex", map[string]any{"executable": peer})
	if err != nil {
		t.Fatal(err)
	}
	requestPath := filepath.Join(directory, "native-request.json")
	if err := writeAtomicJSON(requestPath, request); err != nil {
		t.Fatal(err)
	}
	issued, err := readJSONFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}

	var checks, reads, checksBeforeFirst int
	started := time.Now()
	var firstRead time.Duration
	claimed, receipts := map[string]bool{}, map[string]int{}
	_, err = codexNative.run(request, directory, ExecutionServices{
		AdmitWorkspace: func(dir string, original map[string]any) (worker.WorkspaceAccess, error) {
			if dir != directory || !jsondoc.ValuesEqual(original, issued) {
				t.Fatal("read lost the original issued request")
			}
			if reads == 0 {
				checksBeforeFirst, firstRead = checks, time.Since(started)
			}
			reads++
			time.Sleep(30 * time.Millisecond)
			return worker.WorkspaceAccess{Release: func() {}}, nil
		},
		ClaimMessage: func(dir, recipient string, begin bool) (*workflow.TaskMessage, error) {
			if dir != directory || recipient != thread || begin {
				t.Fatalf("message claim lost its original recipient: %s %t", recipient, begin)
			}
			checks++
			time.Sleep(15 * time.Millisecond)
			id := ""
			if reads >= 3 && reads < burst {
				id = "stream-note"
			} else if records, _ := readNativePendings(directory); len(records) == 1 && jsondoc.Get(records[0], "status") == "pending" && jsondoc.Get(records[0], "request_id") == "native-question" {
				id = "held-note"
			}
			if id == "" || claimed[id] {
				return nil, nil
			}
			claimed[id] = true
			return &workflow.TaskMessage{ID: id, Execution: execution, Text: id}, nil
		},
		ReceiptMessage: func(dir, id string, delivery workflow.TaskMessageDelivery) error {
			if dir != directory || delivery.Execution != execution || delivery.DeliveryID != "message:"+id || delivery.Status != "ACCEPTED" || delivery.Read {
				t.Fatalf("supplement lost the original acknowledgement: %+v", delivery)
			}
			receipts[id]++
			return nil
		},
	})
	t.Logf("claims before first read: %d, first read: %s, total claims: %d", checksBeforeFirst, firstRead, checks)
	if err == nil || !strings.Contains(err.Error(), "original diagnostic") || reads != burst || checksBeforeFirst > 3 {
		t.Errorf("frame burst stalled before the original reads or lost the terminal: reads=%d claims=%d error=%v", reads, checksBeforeFirst, err)
	}
	wire := readTestFile(t, frames)
	if strings.Count(wire, `"success":true`) != burst {
		t.Error("the peer did not receive every original workspace read result")
	}
	for _, id := range []string{"stream-note", "held-note"} {
		if receipts[id] != 1 || strings.Count(wire, `"id":"message:`+id+`"`) != 1 {
			t.Errorf("supplement %s did not settle once on the original turn: %v", id, receipts)
		}
	}
}

func TestCodexKeepsReceivingAfterQACommandCheckpoint(t *testing.T) {
	const thread, turn, call = "original-thread", "original-turn", "original-checkpoint"
	directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	execution := fixtureOperation(directory).Ref
	materialPath := filepath.Join(directory, "material.json")
	input := nativeSchemaRoleInputs()["execution-commands"]
	input.Provider = "codex"
	input.Pending = workflow.PendingAction{ActionID: "issued-action", AttemptID: execution.AttemptID}
	if err := writeAtomicJSON(materialPath, worker.Material{Input: input, ReadOnly: true}); err != nil {
		t.Fatal(err)
	}
	request := map[string]any{"provider": "codex", "workspace": workspace, "read_only": true, "prompt": "Original signed prompt",
		"engine": map[string]any{"execution": execution, "workerMaterial": map[string]any{"path": materialPath, "actionId": input.Pending.ActionID, "attemptId": execution.AttemptID}}}
	configuration := map[string]any{"thread": map[string]any{"id": thread, "ephemeral": false, "cwd": workspace}, "cwd": workspace,
		"model": "peer-model", "reasoningEffort": "low", "sandbox": map[string]any{"type": "readOnly"}, "approvalPolicy": "never", "approvalsReviewer": "user"}
	arguments := map[string]any{"commands": []any{map[string]any{"case": 1, "operations": []any{map[string]any{"kind": "ARGV", "argv": []string{"./original-command", "original input"}}}}}}
	submit := string(mustJSON(t, map[string]any{"id": call, "method": "item/tool/call", "params": map[string]any{
		"threadId": thread, "turnId": turn, "callId": call, "tool": nativeSemanticTool, "arguments": arguments}}))
	terminal := `{"method":"turn/completed","params":{"threadId":"original-thread","turn":{"id":"original-turn","status":"completed"}}}`
	hook, err := codexToolArguments(directory)
	if err != nil {
		t.Fatal(err)
	}
	peer, frames := startPeer(t, peerScript{Workspace: workspace, Args: append([]string{"app-server", "--stdio"}, hook...), Steps: []peerStep{
		{On: `"method":"initialize"`, Send: `{"id":"@ID@","result":{}}`},
		{On: `"method":"thread/start"`, Send: `{"id":"@ID@","result":` + string(mustJSON(t, configuration)) + `}`},
		{On: `"method":"turn/start"`, Send: `{"id":"@ID@","result":{"turn":{"id":"original-turn","status":"inProgress"}}}` + "\n" + submit},
		{On: `"id":"original-checkpoint"`, SleepSecs: 0.45, Send: terminal},
		{On: `"method":"thread/unsubscribe"`, Params: map[string]any{"threadId": thread}, Send: `{"id":"@ID@","result":{}}`},
	}})
	request["binding"], err = buildCaptureBinding("codex", map[string]any{"executable": peer})
	if err != nil {
		t.Fatal(err)
	}
	requestPath := filepath.Join(directory, "native-request.json")
	if err := writeAtomicJSON(requestPath, request); err != nil {
		t.Fatal(err)
	}
	issued, err := readJSONFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	polledAfterCheckpoint := false
	source, err := codexNative.run(request, directory, ExecutionServices{
		AdmitWorkspace: func(dir string, original map[string]any) (worker.WorkspaceAccess, error) {
			if dir != directory || !jsondoc.ValuesEqual(issued, original) {
				t.Fatal("checkpoint lost its original native request")
			}
			return worker.WorkspaceAccess{Release: func() {}, CheckSubmission: checkFixtureSubmission}, nil
		},
		ClaimMessage: func(dir, recipient string, begin bool) (*workflow.TaskMessage, error) {
			if dir != directory || recipient != thread || begin {
				t.Fatal("poll lost its original native recipient", dir, recipient, begin)
			}
			wire, err := os.ReadFile(frames)
			if err == nil && bytes.Contains(wire, []byte(`"id":"original-checkpoint"`)) && bytes.Contains(wire, []byte(`"success":true`)) {
				polledAfterCheckpoint = true
			}
			return nil, nil
		},
		ReceiptMessage: func(string, string, workflow.TaskMessageDelivery) error {
			t.Fatal("empty poll sent a supplementary message")
			return nil
		},
	})
	if err != nil || !polledAfterCheckpoint || source["native_turn"] != turn || jsondoc.Get(source["native_result"], "status") != "completed" {
		t.Fatal("checkpoint wait did not record the original terminal", polledAfterCheckpoint, source, err)
	}
}

func TestCodexTurnFailureClassificationUsesOriginalDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		name string
		info any
		want definition.FailureClass
	}{
		{"malformed model output", "other", definition.FailureAgentRecoverable},
		{"expired authentication", "unauthorized", definition.FailureUserActionRequired},
		{"upstream limit", "usageLimitExceeded", definition.FailureUserActionRequired},
		{"lost original connection", map[string]any{"responseStreamDisconnected": map[string]any{"httpStatusCode": 503}}, definition.FailureTransientEngine},
		{"connection lost without HTTP response", map[string]any{"responseStreamDisconnected": map[string]any{"httpStatusCode": nil}}, definition.FailureTransientEngine},
		{"invalid upstream authorization", map[string]any{"responseStreamConnectionFailed": map[string]any{"httpStatusCode": 401}}, definition.FailureUserActionRequired},
		{"unknown failure with quoted tool text", "other", definition.FailureUserActionRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			message := "tool input is invalid JSON"
			if strings.HasPrefix(tc.name, "unknown") {
				message = "native error of unknown origin"
			}
			terminal := map[string]any{"status": "failed", "error": map[string]any{"message": message, "codexErrorInfo": tc.info},
				"items": []any{map[string]any{"text": "tool input is invalid JSON"}}}
			inbound, err := jsondoc.Decode(mustJSON(t, terminal))
			if err != nil {
				t.Fatal(err)
			}
			class, err := codexTurnFailure(inbound)
			if class != tc.want || err == nil || !strings.Contains(err.Error(), message) {
				t.Fatalf("original diagnostic changed class or text: %s %v", class, err)
			}
		})
	}
}
