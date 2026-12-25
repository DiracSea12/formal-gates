package harness

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
)

func TestDSHFailedTurnContinuesOnOriginalACPConnection(t *testing.T) {
	for _, outcome := range []string{"complete", "previous semantics only", "unclaimed input", "unrelated rejection", "external failure", "external recovery", "external disconnect"} {
		t.Run(outcome, func(t *testing.T) {
			const session = "native-dsh-session"
			const original = "Inspect the original signed material."
			const message = "原工具输入无法解析\nExact DSH diagnostic"
			external := strings.HasPrefix(outcome, "external ")
			disconnected := outcome == "external disconnect"
			originalReason := "ModelOutput: DSH_OUTPUT: " + message
			if external {
				originalReason = "RuntimeBlocked: DSH_RESULT: " + message
			}
			continuation := "Continue the original task from its current progress. If its context has a ruling section, follow it. DSH turn 1 failed with this original error:\n" + originalReason
			directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
			operation := fixtureOperation(directory)
			operation.Provider = "deepseek-harness"
			input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec,
				Handler: "engine.gate.v3", Provider: operation.Provider, Pending: workflow.PendingAction{ActionID: "issued-action", AttemptID: operation.Ref.AttemptID},
				Validation: &workflow.ValidationInput{}}
			material := filepath.Join(directory, "material.json")
			if err := writeAtomicJSON(material, worker.Material{Input: input, ReadOnly: true}); err != nil {
				t.Fatal(err)
			}
			params := func(prompt string) map[string]any {
				return map[string]any{"sessionId": session, "prompt": []any{map[string]any{"type": "text", "text": prompt}}}
			}
			claim := func(number int, inputID, prompt string) (string, any) {
				content := params(prompt)["prompt"]
				data := map[string]any{"inputId": inputID, "turn": number, "content": content}
				return peerEvent(session, "agent/inbox/claimed", data) + "\n", map[string]any{"sessionId": session, "inputId": inputID, "turn": number, "content": content}
			}
			firstEvents, firstSource := claim(1, "input-1", original)
			nativeCode := "MALFORMED_RESPONSE"
			if external {
				nativeCode = "SERVER"
			}
			firstEvents += peerEvent(session, "turn/end", map[string]any{"turn": 1, "reason": map[string]any{"kind": "error", "error": map[string]any{"code": nativeCode, "message": message}}}) + "\n"
			replyMessage := "Internal error: turn failed: " + message
			if outcome == "unrelated rejection" {
				replyMessage = "ACP request was not allowed"
			}
			end := map[string]any{"stopReason": "end_turn"}
			steps := []peerStep{
				{On: `"method":"initialize"`, Send: `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"close":{}}}}}`},
				{On: `"method":"session/new"`, Params: map[string]any{"cwd": workspace, "mcpServers": []any{}}, Send: `{"id":"@ID@","result":{"sessionId":"` + session + `","configOptions":[{"id":"model","currentValue":"native-model","options":[{"value":"native-model"}]}]}}`},
				{On: `"text":"Inspect the original signed material.`, Params: params(original), Send: string(mustJSON(t, map[string]any{"id": "@ID@", "error": map[string]any{"code": -32603, "message": replyMessage}})), Files: []peerFile{
					{Path: filepath.Join(directory, "native-source.json"), Body: string(mustJSON(t, firstSource))},
					{Path: filepath.Join(directory, nativeSessionEventsFile), Body: firstEvents},
				}},
				{On: `"method":"session/close"`, Params: map[string]any{"sessionId": session}, Send: `{"id":"@ID@","result":{}}`},
			}
			steps[2].Close = disconnected
			if outcome != "external failure" && outcome != "unrelated rejection" && !disconnected {
				secondEvents, secondSource := claim(2, "input-2", continuation)
				secondEvents += peerEvent(session, "assistant/message", map[string]any{"turn": 2, "step": 1, "usage": map[string]any{"inputTokens": 11, "outputTokens": 5, "cacheReadTokens": 2}}) + "\n"
				secondEvents += peerEvent(session, "turn/end", map[string]any{"turn": 2, "reason": map[string]any{"kind": "completed"}}) + "\n"
				next := peerStep{On: `"text":"Continue the original task`, Params: params(continuation), Send: string(mustJSON(t, map[string]any{"id": "@ID@", "result": end}))}
				if outcome != "unclaimed input" {
					next.Files = []peerFile{{Path: filepath.Join(directory, "native-source.json"), Body: string(mustJSON(t, secondSource))},
						{Path: filepath.Join(directory, nativeSessionEventsFile), Body: firstEvents + secondEvents}}
				}
				steps = append(steps, next)
			}
			peer, wire := startPeer(t, peerScript{Workspace: workspace, DSHDefault: map[string]any{"provider": "fixture", "model": "native-model"}, Steps: steps})
			binding, err := buildCaptureBinding("dsh", map[string]any{"executable": peer})
			if err != nil {
				t.Fatal(err)
			}
			request := map[string]any{"provider": "dsh", "package_root": nativeTestPackage(t), "workspace": workspace, "read_only": true,
				"prompt": original, "model": "native-model", "binding": binding,
				"engine": map[string]any{"execution": operation.Ref, "workerMaterial": map[string]any{"path": material, "actionId": input.Pending.ActionID, "attemptId": operation.Ref.AttemptID}}}
			requestPath := filepath.Join(directory, "native-request.json")
			if err := writeAtomicJSON(requestPath, request); err != nil {
				t.Fatal(err)
			}
			originalBytes := []byte(readTestFile(t, requestPath))
			operation.Request, operation.RequestDigest = originalBytes, definition.Digest(originalBytes)
			bound := decodeTestJSON(t, string(originalBytes))
			var decisions, started int
			var process []byte
			services := ExecutionServices{AdmitWorkspace: func(dir string, actual map[string]any) (worker.WorkspaceAccess, error) {
				if dir != directory || !proofcodec.ValuesEqual(getOf(actual, "engine"), getOf(bound, "engine")) {
					t.Fatal("semantic call lost its original execution")
				}
				return nativeToolAdmission(dir, actual)
			}}
			submit := func(turn int, inputID string, wantError bool) {
				t.Helper()
				call := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{
					"name": "submit_semantics", "arguments": map[string]any{"findings": []any{}}, "_meta": map[string]any{"formal-gates/native-turn": map[string]any{"sessionId": session, "inputId": inputID, "turn": turn}}}}
				var out, stderr bytes.Buffer
				if code := NativeTools(directory, strings.NewReader(string(mustJSON(t, call))+"\n"), &out, &stderr, services); code != 0 {
					t.Fatalf("semantic tool exited %d: %s", code, stderr.String())
				}
				if got := strings.Contains(out.String(), "semantic tool call differs"); got != wantError || (!got && !strings.Contains(out.String(), "submitted")) {
					t.Fatalf("semantic tool output = %s", out.String())
				}
			}
			services.TurnBoundary = func(_ context.Context, dir string, fact workflow.ExecutionObservation) (workflow.ExecutionTurnClaim, error) {
				if dir != directory || !bytes.Equal(originalBytes, []byte(readTestFile(t, requestPath))) {
					t.Fatal("continuation changed its signed input")
				}
				current := []byte(readTestFile(t, filepath.Join(directory, "native-process.json")))
				if process == nil {
					process = current
				} else if !bytes.Equal(process, current) {
					t.Fatal("continuation changed the original process")
				}
				verified, err := dshReadTurn(operation, fact, ExecutionServices{})
				if err != nil {
					return nil, err
				}
				if fact.Kind == workflow.ExecutionTurnStarted {
					started++
					if verified.TurnID != "2" || verified.RetryOf != "1" {
						t.Fatalf("continuation has wrong turn proof: %+v", verified)
					}
					submit(1, "input-1", true)
					if outcome == "complete" || outcome == "external recovery" {
						submit(2, "input-2", false)
					}
					return nil, nil
				}
				if strings.Count(readTestFile(t, wire), `"method":"session/prompt"`) != 1 || verified.TurnID != "1" {
					t.Fatalf("original failure already triggered another input: %+v", verified)
				}
				if external {
					if verified.FailureClass != definition.FailureTransientEngine || verified.Reason != originalReason {
						t.Fatalf("external fault misclassified: %+v", verified)
					}
					waitStarted := time.Now()
					return func() (workflow.ExecutionTurnDirective, error) {
						decisions++
						if time.Since(waitStarted) < nativeStartBackoff {
							t.Fatal("external failure skipped its original native recovery backoff")
						}
						if outcome == "external recovery" {
							return workflow.ExecutionTurnDirective{Disposition: workflow.ExecutionTurnResume, RetryOf: "1", Reason: originalReason}, nil
						}
						return workflow.ExecutionTurnDirective{Disposition: workflow.ExecutionTurnInactive}, nil
					}, nil
				}
				if verified.FailureClass != definition.FailureAgentRecoverable || verified.Reason != originalReason {
					t.Fatalf("model failure lost its original error: %+v", verified)
				}
				return func() (workflow.ExecutionTurnDirective, error) {
					decisions++
					if decisions == 1 {
						submit(1, "input-1", false)
						return workflow.ExecutionTurnDirective{Disposition: workflow.ExecutionTurnWait}, nil
					}
					return workflow.ExecutionTurnDirective{Disposition: workflow.ExecutionTurnResume, RetryOf: "1", Reason: originalReason}, nil
				}, nil
			}
			source, err := dshNative.run(request, directory, services)
			frames := readTestFile(t, wire)
			if disconnected {
				var failure *nativeTurnError
				if !errors.Is(err, errNativeOutputClosed) || !errors.As(err, &failure) || failure.failureClass != definition.FailureTransientEngine || failure.turnID != "1" ||
					strings.Count(frames, `"method":"session/prompt"`) != 1 || started != 0 || decisions != 0 {
					t.Fatalf("a disconnected original session advanced or lost its external classification: %v", err)
				}
				return
			}
			if strings.Count(frames, `"method":"session/new"`) != 1 || strings.Count(frames, `"method":"session/close"`) != 1 {
				t.Fatalf("continuation replaced or leaked its native session: %s", frames)
			}
			if outcome == "unrelated rejection" {
				if err == nil || (&nativeInvocationError{err}).failureClass() != definition.FailureUserActionRequired || decisions != 0 || started != 0 || strings.Count(frames, `"method":"session/prompt"`) != 1 {
					t.Fatalf("unrelated rejection gained continuation authority: %v, starts = %d, decisions = %d", err, started, decisions)
				}
				return
			}
			if outcome == "external failure" {
				var failure *nativeTurnError
				if !errors.As(err, &failure) || failure.turnID != "1" || failure.failureClass != definition.FailureTransientEngine || started != 0 || decisions != 1 {
					t.Fatalf("external interruption = %v, starts = %d, decisions = %d", err, started, decisions)
				}
				return
			}
			wantDecisions := 2
			if outcome == "external recovery" {
				wantDecisions = 1
			}
			if strings.Count(frames, `"method":"session/prompt"`) != 2 || decisions != wantDecisions {
				t.Fatalf("wrong continuation calls, decisions = %d: %s", decisions, frames)
			}
			if outcome == "unclaimed input" {
				if err == nil || !strings.Contains(err.Error(), "original inbox claim") || started != 0 {
					t.Fatalf("ACP result falsely proved a start: %v, starts = %d", err, started)
				}
				return
			}
			if started != 1 {
				t.Fatalf("wrong accepted original starts: %d, err = %v", started, err)
			}
			if outcome == "previous semantics only" {
				if !errors.Is(err, ErrSemanticSubmissionMissing) || source != nil {
					t.Fatalf("failed turn's semantics became a success: %v, source = %v", err, source)
				}
				return
			}
			if err != nil || source["identity"] != session || !proofcodec.ValuesEqual(source["native_turn"], 2) || len(listOf(source["usage_evidence"])) != 1 {
				t.Fatalf("successful continuation lost its source or usage: %v, %v", source, err)
			}
			reopened, err := dshNative.reconcile(directory, map[string]any{"exit_code": 0}, services)
			if err != nil || !proofcodec.ValuesEqual(reopened, source) || readTestFile(t, wire) != frames {
				t.Fatalf("read-only recovery changed the original ACP result or resent input: %v, %v", reopened, err)
			}
		})
	}
}
