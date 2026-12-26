package harness

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
)

// Turn identity and host selection come from the issued native request.
func codexTurnParameters(request any, thread string) (map[string]any, error) {
	prompt, ok := jsondoc.Get(request, "prompt").(string)
	if !ok {
		return nil, fmt.Errorf("prompt must be a string")
	}
	model, _ := jsondoc.Get(request, "model").(string)
	effort, _ := jsondoc.Get(request, "reasoning_effort").(string)
	return codexTextTurn(thread, prompt, model, effort), nil
}

func codexTextTurn(thread, prompt, model, effort string) map[string]any {
	params := map[string]any{"threadId": thread, "input": []any{map[string]any{"type": "text", "text": prompt}}}
	if model != "" {
		params["model"] = model
	}
	if effort != "" {
		params["effort"] = effort
	}
	return params
}

func codexContinuationParameters(original map[string]any, failedTurn, reason string) map[string]any {
	params := maps.Clone(original)
	prompt := nativeRetryPrompt("Codex", failedTurn, reason)
	params["input"] = []any{map[string]any{"type": "text", "text": prompt}}
	return params
}

func codexTurnFailure(terminal any) (definition.FailureClass, error) {
	if jsondoc.Get(terminal, "status") == "completed" {
		return "", nil
	}
	err := &blockedError{message: "CODEX_RESULT: original turn did not complete: " + jsondoc.Text(terminal)}
	if jsondoc.Get(terminal, "status") != "failed" {
		return definition.FailureUserActionRequired, err
	}
	diagnostic := jsondoc.Get(terminal, "error")
	info := jsondoc.Get(diagnostic, "codexErrorInfo")
	switch info {
	case "internalServerError", "serverOverloaded", "flexUnavailable", "policyCapacityUnavailable":
		return definition.FailureTransientEngine, err
	case "unauthorized", "modelNotFound", "badRequest", "usageLimitExceeded", "rateLimitExceeded", "sessionBudgetExceeded", "contextWindowExceeded":
		return definition.FailureUserActionRequired, err
	}
	for _, variant := range []string{"httpConnectionFailed", "responseStreamConnectionFailed", "responseStreamDisconnected", "responseTooManyFailedAttempts"} {
		if details := jsondoc.Get(info, variant); details != nil {
			status := jsondoc.Get(details, "httpStatusCode")
			if code := intOf(status); status == nil || code == 408 || code >= 500 {
				return definition.FailureTransientEngine, err
			}
			return definition.FailureUserActionRequired, err
		}
	}
	if malformed := nativeModelOutputFailure("CODEX", diagnostic); malformed != nil {
		return definition.FailureAgentRecoverable, malformed
	}
	return definition.FailureUserActionRequired, err
}

func codexContinuableTurn(class definition.FailureClass) bool {
	return class == definition.FailureAgentRecoverable || class == definition.FailureTransientEngine
}

type codexTurnEvidence struct {
	retryOf     string
	request     map[string]any
	terminal    any
	usage       any
	semantic    map[string]codexSemanticCall
	rejection   string
	finalAnswer bool
	blocked     bool
	reads       codexReadEvidence
	proveRead   codexReadProof
}

type codexSemanticCall struct {
	arguments any
	rejected  bool
}

func codexEventTurn(frame any, thread, current string) string {
	params := jsondoc.Get(frame, "params")
	if thread == "" || jsondoc.Get(params, "threadId") != thread {
		return ""
	}
	method := jsondoc.Text(jsondoc.Get(frame, "method"))
	switch method {
	case "turn/completed":
		return nativeSelectionString(jsondoc.Get(jsondoc.Get(params, "turn"), "id"))
	case "thread/tokenUsage/updated", "item/tool/call", "item/completed", "hook/completed":
		return nativeSelectionString(jsondoc.Get(params, "turnId"))
	default:
		if codexInteractions.lookup(method, jsondoc.Object(params)) != nil {
			if turn := nativeSelectionString(jsondoc.Get(params, "turnId")); turn != "" {
				return turn
			}
			return current
		}
	}
	return ""
}

func codexSubmissionOffered(source any) bool {
	request := jsondoc.Get(source, "thread_request")
	// thread/resume uses the original declarations after codexExecute checks
	// their digest against the issued continuation.
	if thread := nativeSelectionString(jsondoc.Get(request, "threadId")); thread != "" {
		return thread == jsondoc.Get(source, "threadId")
	}
	for _, tool := range jsondoc.List(jsondoc.Get(request, "dynamicTools")) {
		if jsondoc.Get(tool, "name") == nativeSemanticTool && jsondoc.Get(tool, "namespace") == nil {
			return true
		}
	}
	return false
}

func (t *codexTurnEvidence) observe(frame, source any) error {
	params := jsondoc.Get(frame, "params")
	method := jsondoc.Get(frame, "method")
	if t.terminal != nil && method != "turn/completed" && method != "thread/tokenUsage/updated" {
		return nil
	}
	toolSucceeded := t.reads.observe(frame)
	switch method {
	case "turn/completed":
		terminal := jsondoc.Get(params, "turn")
		if t.terminal != nil && !jsondoc.ValuesEqual(t.terminal, terminal) {
			return fmt.Errorf("CODEX_BINDING: original native turn has conflicting terminal evidence")
		}
		t.terminal = terminal
	case "thread/tokenUsage/updated":
		t.usage = jsondoc.Get(params, "tokenUsage")
	case "item/tool/call":
		namespace := jsondoc.Get(params, "namespace")
		if id := nativeSelectionString(jsondoc.Get(params, "callId")); jsondoc.Get(params, "tool") == nativeSemanticTool && id != "" && (namespace == nil || namespace == "") {
			if t.semantic == nil {
				t.semantic = make(map[string]codexSemanticCall)
			}
			t.semantic[id] = codexSemanticCall{arguments: jsondoc.Get(params, "arguments")}
		}
	case "item/completed":
		item := jsondoc.Get(params, "item")
		if jsondoc.Get(item, "type") == "agentMessage" {
			t.finalAnswer = jsondoc.Get(item, "phase") == "final_answer" &&
				nativeSelectionString(jsondoc.Get(item, "text")) != "" && codexSubmissionOffered(source)
			break
		}
		if jsondoc.Get(item, "type") != "dynamicToolCall" {
			t.blocked = t.blocked || jsondoc.Get(item, "status") == "failed" || jsondoc.Get(item, "status") == "declined"
			break
		}
		namespace := jsondoc.Get(item, "namespace")
		if jsondoc.Get(item, "tool") != nativeSemanticTool || (namespace != nil && namespace != "") {
			t.blocked = t.blocked || !toolSucceeded
			break
		}
		id := nativeSelectionString(jsondoc.Get(item, "id"))
		call, called := t.semantic[id]
		if t.semantic == nil {
			t.semantic = make(map[string]codexSemanticCall)
		}
		call.rejected = false
		if !t.blocked && called && jsondoc.ValuesEqual(call.arguments, jsondoc.Get(item, "arguments")) {
			if rejection := codexContractRejection(item); rejection != "" {
				call.rejected = true
				t.rejection = rejection
			}
		}
		t.semantic[id] = call
	default:
		// Native user decisions have their own receipt and must remain on that boundary.
		t.blocked = true
	}
	return nil
}

func codexContractRejection(item any) string {
	if jsondoc.Get(item, "success") != false || jsondoc.Get(item, "status") != "failed" {
		return ""
	}
	content := jsondoc.List(jsondoc.Get(item, "contentItems"))
	if len(content) != 1 || jsondoc.Get(content[0], "type") != "inputText" {
		return ""
	}
	value, err := jsondoc.DecodeUnique([]byte(nativeSelectionString(jsondoc.Get(content[0], "text"))))
	if err != nil || jsondoc.Get(value, "requirementRejected") != true {
		return ""
	}
	reason, _ := jsondoc.Get(value, "error").(string)
	return reason
}

// A published interruption is checked against answer.json by codexResultInterruption.
// A rejected submission leaves only the original turn and its tool replies.
func (t *codexTurnEvidence) terminalFailure() (definition.FailureClass, error) {
	if t.blocked && t.reads.submissions != 0 {
		return codexTurnFailure(t.terminal)
	}
	return t.failure()
}

func (t *codexTurnEvidence) failure() (definition.FailureClass, error) {
	class, err := codexTurnFailure(t.terminal)
	if err == nil && t.blocked {
		if reason := t.reads.interruption(t.proveRead); reason != "" {
			return definition.FailureTransientEngine, errors.New(reason)
		}
	}
	if err != nil || t.blocked {
		return class, err
	}
	if t.finalAnswer && len(t.semantic) == 0 && len(t.reads.requests) == 0 && jsondoc.Get(t.terminal, "error") == nil {
		return definition.FailureAgentRecoverable, ErrSemanticSubmissionMissing
	}
	if t.rejection == "" {
		return class, err
	}
	for _, call := range t.semantic {
		if !call.rejected {
			return class, err
		}
	}
	return definition.FailureAgentRecoverable, &modelOutputError{prefix: "CODEX", output: t.rejection}
}

// The first turn is bound by native-source.json. Each continuation is bound by
// the same thread's completed failure, its exact outgoing request and its reply.
func readCodexTurnJournal(directory string, source any, visit func(any, map[string]*codexTurnEvidence) error) (string, map[string]*codexTurnEvidence, error) {
	return parseCodexTurnJournal(source, newCodexReadProof(directory, source, atomicfile.ReadFile), func(handle func(any) error) error { return forEachNativeEvent(directory, handle) }, visit)
}

func parseCodexTurnJournal(source any, proveRead codexReadProof, events func(func(any) error) error, visit func(any, map[string]*codexTurnEvidence) error) (string, map[string]*codexTurnEvidence, error) {
	thread := jsondoc.Text(jsondoc.Get(source, "threadId"))
	first := jsondoc.Text(jsondoc.Get(source, "turnId"))
	original := jsondoc.Object(jsondoc.Get(source, "turn_request"))
	turns := make(map[string]*codexTurnEvidence)
	current := ""
	var pending any
	early := make(map[string]*codexTurnEvidence)
	configured := false
	accept := func(id, retryOf string, request map[string]any) {
		turn := early[id]
		if turn == nil {
			turn = &codexTurnEvidence{proveRead: proveRead}
		}
		turn.retryOf, turn.request = retryOf, request
		turns[id], current, pending = turn, id, nil
		clear(early)
	}
	observation := func(id string) *codexTurnEvidence {
		if turn := turns[id]; turn != nil {
			return turn
		}
		if pending == nil || id == "" {
			return nil
		}
		if early[id] == nil {
			early[id] = &codexTurnEvidence{proveRead: proveRead}
		}
		return early[id]
	}
	err := events(func(frame any) error {
		if request := jsondoc.Get(frame, "request"); jsondoc.Get(request, "method") == "turn/start" {
			expected := original
			if previous := turns[current]; previous != nil {
				class, failure := previous.failure()
				if !codexContinuableTurn(class) {
					return fmt.Errorf("CODEX_BINDING: continuation has no original continuable failure")
				}
				expected = codexContinuationParameters(original, current, nativeErrorText(failure))
			}
			if pending != nil || jsondoc.Get(request, "id") == nil || !jsondoc.ValuesEqual(expected, jsondoc.Get(request, "params")) {
				return fmt.Errorf("CODEX_BINDING: native turn request differs from its original input")
			}
			pending = request
		}
		if result := jsondoc.Get(frame, "result"); !isLiveMethod(jsondoc.Get(frame, "method")) {
			configured = configured || jsondoc.ValuesEqual(result, jsondoc.Get(source, "configuration"))
			ack := jsondoc.Get(result, "turn")
			matches := pending != nil && jsondoc.ValuesEqual(jsondoc.Get(frame, "id"), jsondoc.Get(pending, "id"))
			switch {
			case configured && current == "" && matches && jsondoc.ValuesEqual(ack, jsondoc.Get(source, "turn_ack")):
				accept(first, "", original)
			case matches && current != "" && ack != nil:
				id, _ := jsondoc.Get(ack, "id").(string)
				if id == "" || turns[id] != nil {
					return fmt.Errorf("CODEX_BINDING: continuation acknowledgement must name a new native turn")
				}
				accept(id, current, jsondoc.Object(jsondoc.Get(pending, "params")))
			}
		}
		if turn := observation(codexEventTurn(frame, thread, current)); turn != nil {
			if err := turn.observe(frame, source); err != nil {
				return err
			}
		}
		if visit != nil {
			return visit(frame, turns)
		}
		return nil
	})
	if err == nil && current == "" {
		err = fmt.Errorf("CODEX_BINDING: original native configuration/turn response is missing")
	}
	return current, turns, err
}

func codexReadTurn(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, _ ExecutionServices) (workflow.ExecutionObservation, error) {
	source, err := codexOriginalTurn(operation.Directory)
	if err != nil {
		return fact, err
	}
	_, turns, err := readCodexTurnJournal(operation.Directory, source, nil)
	if err != nil {
		return fact, err
	}
	turn := turns[fact.TurnID]
	if turn == nil {
		return fact, fmt.Errorf("CODEX_BINDING: original native turn acknowledgement is missing")
	}
	verified := workflow.ExecutionObservation{Kind: fact.Kind, TurnID: fact.TurnID, Source: filepath.Join(operation.Directory, "native-events.jsonl")}
	switch fact.Kind {
	case workflow.ExecutionTurnStarted:
		verified.RetryOf = turn.retryOf
	case workflow.ExecutionTurnFailed:
		class, failure := turn.failure()
		if !codexContinuableTurn(class) {
			return fact, fmt.Errorf("CODEX_BINDING: original native turn did not report a continuable failure")
		}
		verified.FailureClass, verified.Reason = class, nativeErrorText(failure)
	}
	return verified, nil
}
