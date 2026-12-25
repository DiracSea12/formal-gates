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

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
)

func TestCodexRequiredReadContinuesOnOriginalConnection(t *testing.T) {
	t.Run("rejected interruption", func(t *testing.T) { testCodexRequiredRead(t, "", false) })
	t.Run("reported material loss", func(t *testing.T) { testCodexRequiredRead(t, "MATERIAL_CONTAMINATION", false) })
	t.Run("same turn correction", func(t *testing.T) { testCodexRequiredRead(t, "", true) })
}

func testCodexRequiredRead(t *testing.T, blockingFact string, sameTurn bool) {
	const thread = "01a1e412-4ebf-7c83-8799-b6dd454090d3"
	const first, next = "original-turn", "continuation-turn"
	const canceled = "dynamic tool call was cancelled before receiving a response"
	const job = "Read the original QA revision"
	directory, workspace := resolveNativePath(t.TempDir()), resolveNativePath(t.TempDir())
	operation := fixtureOperation(directory)
	operation.Provider = "codex"
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec,
		Handler: definition.HandlerQADesign, Provider: "codex", Pending: workflow.PendingAction{ActionID: "issued-action", AttemptID: operation.Ref.AttemptID},
		Validation: &workflow.ValidationInput{
			AffectedCases:       []string{"original-case"},
			Manifest:            qa.AcceptanceManifest{Cases: []qa.AcceptanceCase{{CaseID: "original-case", Oracle: "Original oracle"}}},
			RevisionInstruction: &workflow.QARevisionInstruction{Decision: &workflow.RecordedDecision{Choice: "approve"}},
		}}
	materialPath, rollout := filepath.Join(directory, "material.json"), filepath.Join(directory, "rollout.jsonl")
	if err := writeAtomicJSON(materialPath, worker.Material{Input: input, ReadOnly: true}); err != nil {
		t.Fatal(err)
	}
	request := map[string]any{"provider": "codex", "workspace": workspace, "read_only": true, "prompt": job,
		"model": "peer-model", "reasoning_effort": "low",
		"engine": map[string]any{"execution": operation.Ref, "workerMaterial": workflow.WorkerMaterial{
			Path: materialPath, ActionID: input.Pending.ActionID, AttemptID: input.Pending.AttemptID,
			Digest: definition.Digest([]byte(readTestFile(t, materialPath))), ReadOnly: true,
		}}}
	configuration := map[string]any{"thread": map[string]any{"id": thread, "path": rollout, "ephemeral": false, "cwd": workspace}, "cwd": workspace,
		"sandbox": map[string]any{"type": "readOnly"}, "approvalPolicy": "never", "approvalsReviewer": "user", "model": "peer-model", "reasoningEffort": "low"}
	params := func(prompt string) map[string]any {
		return map[string]any{"threadId": thread, "model": "peer-model", "effort": "low", "input": []any{map[string]any{"type": "text", "text": prompt}}}
	}
	call := func(turn, id, tool string, arguments any) string {
		return string(mustJSON(t, map[string]any{"id": id, "method": "item/tool/call", "params": map[string]any{
			"threadId": thread, "turnId": turn, "callId": id, "tool": tool, "arguments": arguments}}))
	}
	event := func(method, turn string, fields map[string]any) string {
		fields["threadId"], fields["turnId"] = thread, turn
		return string(mustJSON(t, map[string]any{"method": method, "params": fields}))
	}
	complete := func(turn string) string {
		return event("turn/completed", turn, map[string]any{"turn": map[string]any{"id": turn, "status": "completed"}})
	}
	ack := func(turn string) string {
		return `{"id":"@ID@","result":{"turn":{"id":"` + turn + `","status":"inProgress"}}}`
	}
	read := map[string]any{"action": "context", "from": 1, "to": 1}
	interruption := map[string]any{"interruptionReason": "The original revision page never reached this turn"}
	status := "failed"
	if blockingFact != "" {
		interruption["blockingFact"] = blockingFact
		status = "completed"
	}
	result := map[string]any{"cases": []any{map[string]any{"case": 1, "oracle": "The output matches the approved result"}}}
	if _, err := worker.DecodeSubmission(input, mustJSON(t, result), nil, nil); err != nil {
		t.Fatal(err)
	}
	loss := map[string]any{"id": "required-read", "type": "dynamicToolCall", "tool": nativeWorkspaceTool,
		"arguments": read, "status": "failed", "success": false, "contentItems": []any{}}
	toolEnd := func(turn, id, tool, status string, body any) string {
		return event("item/completed", turn, map[string]any{"item": map[string]any{"id": id, "type": "dynamicToolCall", "tool": tool,
			"arguments": body, "status": status, "success": "@SUCCESS@", "contentItems": "@CONTENT_ITEMS@"}}) + "\n"
	}

	var transcript bytes.Buffer
	rolloutEvent := func(kind string, kv map[string]any) {
		transcript.Write(mustJSON(t, map[string]any{"type": kind, "payload": kv}))
		transcript.WriteByte('\n')
	}
	rolloutEvent("session_meta", map[string]any{"id": thread, "source": "app_server"})
	rolloutEvent("event_msg", map[string]any{"type": "task_started", "turn_id": first})
	rolloutItem := map[string]any{"id": "required-read", "type": "DynamicToolCall", "tool": nativeWorkspaceTool, "arguments": read,
		"status": "failed", "success": false, "error": canceled}
	rolloutEvent("event_msg", map[string]any{"type": "item_completed", "thread_id": thread, "turn_id": first, "item": rolloutItem})
	rolloutEvent("event_msg", map[string]any{"type": "task_complete", "turn_id": first})

	const reason = "required context: " + canceled
	resultTurn := next
	if sameTurn {
		resultTurn = first
	}
	reread := call(resultTurn, "reread", nativeWorkspaceTool, read)
	afterSubmit := toolEnd(first, "blocked-submit", nativeSemanticTool, status, interruption)
	steps := []peerStep{
		{On: `"method":"initialize"`, Send: `{"id":"@ID@","result":{}}`},
		{On: `"method":"thread/start"`, Send: `{"id":"@ID@","result":` + string(mustJSON(t, configuration)) + `}`},
		{On: `"text":"Read the original QA revision"`, Params: params(job), Send: ack(first) + "\n" + call(first, "required-read", nativeWorkspaceTool, read)},
		{On: `"id":"required-read"`, Send: event("item/completed", first, map[string]any{"item": loss}) + "\n" + call(first, "blocked-submit", nativeSemanticTool, interruption)},
	}
	files := []peerFile{{Path: rollout, Body: transcript.String()}}
	if sameTurn {
		steps = append(steps, peerStep{On: `"id":"blocked-submit"`, Files: files, Send: afterSubmit + reread})
	} else {
		steps = append(steps,
			peerStep{On: `"id":"blocked-submit"`, Files: files, Send: afterSubmit + complete(first)},
			peerStep{On: `"text":"Continue the original task`, Params: params(nativeRetryPrompt("Codex", first, reason)), Send: ack(next) + "\n" + reread})
	}
	steps = append(steps,
		peerStep{On: `"id":"reread"`, Send: toolEnd(resultTurn, "reread", nativeWorkspaceTool, "completed", read) + call(resultTurn, "completed-submit", nativeSemanticTool, result)},
		peerStep{On: `"id":"completed-submit"`, Send: toolEnd(resultTurn, "completed-submit", nativeSemanticTool, "completed", result) + complete(resultTurn)},
		peerStep{On: `"method":"thread/unsubscribe"`, Params: map[string]any{"threadId": thread}, Send: `{"id":"@ID@","result":{}}`})
	arguments, err := codexToolArguments(directory)
	if err != nil {
		t.Fatal(err)
	}
	peer, frames := startPeer(t, peerScript{Workspace: workspace, Args: append([]string{"app-server", "--stdio"}, arguments...), Steps: steps})
	request["binding"], err = buildCaptureBinding("codex", map[string]any{"executable": peer})
	if err != nil {
		t.Fatal(err)
	}
	requestPath := filepath.Join(directory, "native-request.json")
	if err := writeAtomicJSON(requestPath, request); err != nil {
		t.Fatal(err)
	}
	operation.Request = []byte(readTestFile(t, requestPath))
	operation.RequestDigest = definition.Digest(operation.Request)
	original, err := decodeNativeJSON(operation.Request)
	if err != nil {
		t.Fatal(err)
	}
	var observations []workflow.ExecutionObservation
	services := ExecutionServices{
		AdmitWorkspace: func(dir string, actual map[string]any) (worker.WorkspaceAccess, error) {
			if dir != directory || !proofcodec.ValuesEqual(actual, original) {
				t.Fatal("the original tool request changed")
			}
			return worker.WorkspaceAccess{Release: func() {}, CheckSubmission: checkFixtureSubmission}, nil
		},
		TurnBoundary: func(_ context.Context, dir string, fact workflow.ExecutionObservation) (workflow.ExecutionTurnClaim, error) {
			if dir != directory || readTestFile(t, requestPath) != string(operation.Request) {
				t.Fatal("the continuation changed the original execution request")
			}
			verified, err := codexReadTurn(operation, fact, ExecutionServices{})
			if err != nil {
				return nil, err
			}
			if fact.Kind == workflow.ExecutionTurnFailed && blockingFact == "" {
				_, err := codexObserve(directory, ExecutionServices{})
				var failure *nativeTurnError
				if !errors.As(err, &failure) || failure.turnID != first || failure.failureClass != definition.FailureTransientEngine || failure.Error() != reason {
					t.Fatalf("reopening a rejected submission lost the original delivery failure: %v", err)
				}
			}
			observations = append(observations, verified)
			return func() (workflow.ExecutionTurnDirective, error) {
				return workflow.ExecutionTurnDirective{Disposition: workflow.ExecutionTurnResume, RetryOf: first, Reason: reason}, nil
			}, nil
		},
	}
	source, err := codexNative.run(request, directory, services)
	wire := readTestFile(t, frames)
	if sameTurn {
		if len(observations) != 0 || strings.Count(wire, `"method":"turn/start"`) != 1 || strings.Contains(wire, `"method":"thread/resume"`) {
			t.Fatalf("same-turn correction started another turn: %+v", observations)
		}
	} else if len(observations) != 2 || observations[0].Kind != workflow.ExecutionTurnFailed || observations[0].TurnID != first ||
		observations[0].FailureClass != definition.FailureTransientEngine || observations[0].Reason != reason ||
		observations[1].Kind != workflow.ExecutionTurnStarted || observations[1].TurnID != next || observations[1].RetryOf != first ||
		strings.Count(wire, `"method":"thread/start"`) != 1 || strings.Count(wire, `"method":"turn/start"`) != 2 ||
		strings.Index(wire, `"text":"Continue the original task`) > strings.Index(wire, `"method":"thread/unsubscribe"`) ||
		strings.Contains(wire, `"method":"thread/resume"`) {
		_, afterRead, _ := strings.Cut(wire, `"id":"required-read"`)
		t.Fatalf("original connection did not continue the proven lost read: %+v, %v\n%s", observations, err, afterRead)
	}
	if err != nil || source["identity"] != thread || source["native_turn"] != resultTurn {
		t.Fatalf("the result did not come from the continued turn: %+v, %v", source, err)
	}
	answer, err := readJSONFile(filepath.Join(directory, "answer.json"))
	if err != nil || !proofcodec.ValuesEqual(answer, result) {
		t.Fatalf("recovered answer does not match the corrected submission: %v, %v", answer, err)
	}
	if _, err := codexVerifySource(directory, source, ExecutionServices{}); err != nil {
		t.Fatal(err)
	}
	replayed, err := codexNative.reconcile(directory, map[string]any{"exit_code": 0}, services)
	if err != nil || !proofcodec.ValuesEqual(source, replayed) || readTestFile(t, frames) != wire {
		t.Fatalf("reopen changed the accepted turn or resent native input: %+v, %v", replayed, err)
	}
}

func TestCodexRequiredContextInterruptionUsesOriginalDelivery(t *testing.T) {
	const thread = "01a1e412-4ebf-7c83-8799-b6dd454090d3"
	const turn = "01a1e412-4f29-7653-ae2b-89a3c98296ca"
	const canceled = "dynamic tool call was cancelled before receiving a response"
	const rejected = `{"requirementRejected":true,"error":"Incomplete case design"}`
	for _, test := range []struct {
		name           string
		optional       bool
		rejected       bool
		noDiagnostic   bool
		missingOrigin  bool
		wrongArguments bool
		aborted        bool
		laterRead      bool
		pages          [][2]int
		workAfterRead  bool
		businessResult bool
		earlierSubmit  bool
		submitLost     bool
		otherAnswer    bool
		blockingFact   string
		submitError    string
		pendingSubmit  bool
		wrongReply     bool
		otherThread    bool
		want           bool
	}{
		{name: "required delivery lost", want: true},
		{name: "material report after required delivery lost", blockingFact: "MATERIAL_CONTAMINATION", want: true},
		{name: "host refusal retains its own route", blockingFact: workflow.BlockingHostPermissionDenied},
		{name: "missing business decision", blockingFact: "MISSING_CONFIRMED_DECISION"},
		{name: "recovered material before report", blockingFact: "MATERIAL_CONTAMINATION", laterRead: true},
		{name: "material report not acknowledged", blockingFact: "MATERIAL_CONTAMINATION", submitLost: true},
		{name: "submit delivery differs from original reply", wrongReply: true},
		{name: "submit reply belongs to another thread", otherThread: true},
		{name: "correctable refusal after a lost read", submitError: rejected, want: true},
		{name: "refusal belongs to another thread", submitError: rejected, otherThread: true},
		{name: "refusal reply was not delivered", submitError: rejected, submitLost: true},
		{name: "later correction has no acknowledgement", submitError: rejected, pendingSubmit: true},
		{name: "delivered refusal has a different diagnostic", submitError: rejected, wrongReply: true},
		{name: "prior successful checkpoint remains authoritative", submitError: rejected, earlierSubmit: true},
		{name: "missing cancellation proof after refusal", submitError: rejected, noDiagnostic: true},
		{name: "workspace admission refused", submitError: `{"error":"workspace admission denied"}`},
		{name: "partial input still missing", pages: [][2]int{{1, 1}}, want: true},
		{name: "all original lines delivered in other pages", pages: [][2]int{{1, 1}, {2, 3}}},
		{name: "later delivery succeeded", laterRead: true},
		{name: "optional material lost", optional: true},
		{name: "ordinary workspace rejection", rejected: true, noDiagnostic: true},
		{name: "failed event has no host diagnostic", noDiagnostic: true},
		{name: "legacy record has no original turn", missingOrigin: true},
		{name: "host diagnostic has different parameters", wrongArguments: true},
		{name: "user stopped the original turn", aborted: true},
		{name: "worker continued to other tasks", workAfterRead: true},
		{name: "completed role result", businessResult: true},
		{name: "earlier role checkpoint", earlierSubmit: true},
		{name: "unacknowledged interruption after a successful role submission", earlierSubmit: true, submitLost: true},
		{name: "published answer differs from the original interruption", otherAnswer: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			rolloutFile := filepath.Join(dir, "rollout.jsonl")
			source := map[string]any{"identity": thread, "native_turn": turn}
			original := map[string]any{"threadId": thread, "thread": map[string]any{"path": rolloutFile}}
			if err := writeAtomicJSON(filepath.Join(dir, "native-source.json"), original); err != nil {
				t.Fatal(err)
			}
			var protocol, tools, rollout bytes.Buffer
			write := func(out *bytes.Buffer, value any) {
				out.Write(mustJSON(t, value))
				out.WriteByte('\n')
			}
			event := func(name string, body map[string]any) {
				body["type"] = name
				write(&rollout, map[string]any{"type": "event_msg", "payload": body})
			}
			write(&rollout, map[string]any{"type": "session_meta", "payload": map[string]any{"id": thread, "source": "app_server"}})
			event("task_started", map[string]any{"turn_id": turn})
			sequence := 0
			call := func(tool string, args any, response string, generated, delivered bool) map[string]any {
				sequence++
				id := fmt.Sprintf("exec-%d", sequence)
				params := map[string]any{"threadId": thread, "turnId": turn, "callId": id, "tool": tool, "arguments": args}
				write(&protocol, map[string]any{"method": "item/tool/call", "id": sequence, "params": params})
				content := []any{map[string]any{"type": "inputText", "text": response}}
				if tool == nativeSemanticTool && test.otherThread {
					params["threadId"] = "another-thread"
				}
				write(&tools, map[string]any{
					"request": map[string]any{"method": "item/tool/call", "params": params},
					"result":  map[string]any{"success": generated, "contentItems": content},
				})
				item := map[string]any{"type": "dynamicToolCall", "id": id, "tool": tool, "arguments": args, "success": delivered && generated}
				item["status"], item["contentItems"] = "completed", content
				if tool == nativeSemanticTool && test.wrongReply {
					other := `{"submitted":true,"fact":17}`
					if test.submitError != "" {
						other = `{"requirementRejected":true,"error":"Another refusal"}`
					}
					item["contentItems"] = []any{map[string]any{"type": "inputText", "text": other}}
				}
				if !delivered {
					item["contentItems"] = []any{}
				}
				if !delivered || !generated {
					item["status"] = "failed"
				}
				write(&protocol, map[string]any{"method": "item/completed", "params": map[string]any{"threadId": thread, "turnId": turn, "item": item}})
				return item
			}
			lines := []string{"{\n", "  \"reason\": \"keep approved scope\"\n", "}\n"}
			read := func(section string, from, to int, generated, delivered bool) map[string]any {
				args := map[string]any{"action": "context", "from": from, "to": to}
				if section != "" {
					args["section"] = section
				}
				page := map[string]any{"from": from, "to": to, "total": len(lines), "lines": lines[from-1 : to]}
				response := string(mustJSON(t, page))
				if !generated {
					response = "from、to 超出范围，共 3 项"
				}
				return call(nativeWorkspaceTool, args, response, generated, delivered)
			}
			if test.earlierSubmit {
				call(nativeSemanticTool, map[string]any{"cases": []any{}, "checkpoint": true}, `{"submitted":true}`, true, true)
			}
			for _, page := range test.pages {
				read("", page[0], page[1], true, true)
			}
			requested := ""
			if test.optional {
				requested = "coverage"
			}
			lost := read(requested, 1, 3, !test.rejected, test.rejected)
			lost["type"] = "DynamicToolCall"
			if !test.noDiagnostic {
				lost["error"] = canceled
			}
			if test.wrongArguments {
				lost["arguments"] = map[string]any{"action": "context", "from": 1, "to": 2}
			}
			originalTurn := turn
			if test.missingOrigin {
				originalTurn = ""
			}
			event("item_completed", map[string]any{"thread_id": thread, "turn_id": originalTurn, "item": lost})
			if test.laterRead {
				read("", 1, 3, true, true)
			}
			if test.workAfterRead {
				read("coverage", 1, 3, true, true)
			}
			answer := map[string]any{"interruptionReason": "Unable to finish the issued duty"}
			if test.blockingFact != "" {
				answer["blockingFact"] = test.blockingFact
			}
			if test.businessResult {
				answer = map[string]any{"cases": []any{map[string]any{"oracle": "stdout matches the approved output"}}}
			}
			if test.submitError == "" {
				call(nativeSemanticTool, answer, `{"submitted":true}`, true, !test.submitLost)
			} else {
				call(nativeSemanticTool, answer, test.submitError, false, !test.submitLost)
			}
			if test.pendingSubmit {
				write(&protocol, map[string]any{"method": "item/tool/call", "id": sequence + 1, "params": map[string]any{
					"threadId": thread, "turnId": turn, "callId": "correction", "tool": nativeSemanticTool,
					"arguments": map[string]any{"cases": []any{map[string]any{"oracle": "stdout matches the approved output"}}}}})
			}
			if test.otherAnswer {
				answer = map[string]any{"cases": []any{map[string]any{"oracle": "the actual delivered outcome"}}}
			}
			terminal := "task_complete"
			if test.aborted {
				terminal = "turn_aborted"
			}
			event(terminal, map[string]any{"turn_id": turn})
			files := map[string][]byte{
				"native-events.jsonl": protocol.Bytes(), worker.ToolCallsFile: tools.Bytes(),
				"rollout.jsonl": rollout.Bytes(),
			}
			if test.submitError == "" {
				files["answer.json"] = mustJSON(t, answer)
			}
			for name, body := range files {
				if err := os.WriteFile(filepath.Join(dir, name), body, 0600); err != nil {
					t.Fatal(err)
				}
			}
			parsed, err := host.ReadCodexThread(rolloutFile)
			if err != nil || parsed.ID != thread || len(parsed.Turns) != 1 || len(parsed.Turns[0].Tools) != 0 || len(parsed.NativeCalls) != 0 {
				t.Fatalf("supplemental diagnostics changed the public invocation: %+v %v", parsed, err)
			}
			if test.submitError != "" {
				var reads codexReadEvidence
				if err := forEachNativeEvent(dir, func(frame any) error {
					reads.observe(frame)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				reason := reads.interruption(newCodexReadProof(dir, original, os.ReadFile))
				if test.want && reason != "required context: "+canceled || !test.want && reason != "" {
					t.Fatalf("rejected submission interruption = %q, want observed=%t", reason, test.want)
				}
				return
			}
			resolvedTurn, reason := codexResultInterruption(dir, source)
			if test.want && (resolvedTurn != turn || reason != "required context: "+canceled) ||
				!test.want && (resolvedTurn != "" || reason != "") {
				t.Fatalf("completion interruption = %q / %q, want observed=%t", resolvedTurn, reason, test.want)
			}
		})
	}
}
