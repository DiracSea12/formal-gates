package harness

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
)

// Turn identity and host selection come from the issued native request.
func codexTurnParameters(request any, thread string) (map[string]any, error) {
	prompt, ok := getOf(request, "prompt").(string)
	if !ok {
		return nil, fmt.Errorf("prompt must be a string")
	}
	model, _ := getOf(request, "model").(string)
	effort, _ := getOf(request, "reasoning_effort").(string)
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
	if getOf(terminal, "status") == "completed" {
		return "", nil
	}
	err := &blockedError{message: "CODEX_RESULT: original turn did not complete: " + textOf(terminal)}
	if getOf(terminal, "status") != "failed" {
		return definition.FailureUserActionRequired, err
	}
	diagnostic := getOf(terminal, "error")
	info := getOf(diagnostic, "codexErrorInfo")
	switch info {
	case "internalServerError", "serverOverloaded", "flexUnavailable", "policyCapacityUnavailable":
		return definition.FailureTransientEngine, err
	case "unauthorized", "modelNotFound", "badRequest", "usageLimitExceeded", "rateLimitExceeded", "sessionBudgetExceeded", "contextWindowExceeded":
		return definition.FailureUserActionRequired, err
	}
	for _, variant := range []string{"httpConnectionFailed", "responseStreamConnectionFailed", "responseStreamDisconnected", "responseTooManyFailedAttempts"} {
		if details := getOf(info, variant); details != nil {
			status := getOf(details, "httpStatusCode")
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
	params := getOf(frame, "params")
	if thread == "" || getOf(params, "threadId") != thread {
		return ""
	}
	method := textOf(getOf(frame, "method"))
	switch method {
	case "turn/completed":
		return nativeSelectionString(getOf(getOf(params, "turn"), "id"))
	case "thread/tokenUsage/updated", "item/tool/call", "item/completed", "hook/completed":
		return nativeSelectionString(getOf(params, "turnId"))
	default:
		if codexInteractions.lookup(method, objectOrEmpty(params)) != nil {
			if turn := nativeSelectionString(getOf(params, "turnId")); turn != "" {
				return turn
			}
			return current
		}
	}
	return ""
}

func codexSubmissionOffered(source any) bool {
	request := getOf(source, "thread_request")
	// thread/resume uses the original declarations after codexExecute checks
	// their digest against the issued continuation.
	if thread := nativeSelectionString(getOf(request, "threadId")); thread != "" {
		return thread == getOf(source, "threadId")
	}
	for _, tool := range listOf(getOf(request, "dynamicTools")) {
		if getOf(tool, "name") == nativeSemanticTool && getOf(tool, "namespace") == nil {
			return true
		}
	}
	return false
}

func (t *codexTurnEvidence) observe(frame, source any) error {
	params := getOf(frame, "params")
	method := getOf(frame, "method")
	if t.terminal != nil && method != "turn/completed" && method != "thread/tokenUsage/updated" {
		return nil
	}
	toolSucceeded := t.reads.observe(frame)
	switch method {
	case "turn/completed":
		terminal := getOf(params, "turn")
		if t.terminal != nil && !proofcodec.ValuesEqual(t.terminal, terminal) {
			return fmt.Errorf("CODEX_BINDING: original native turn has conflicting terminal evidence")
		}
		t.terminal = terminal
	case "thread/tokenUsage/updated":
		t.usage = getOf(params, "tokenUsage")
	case "item/tool/call":
		namespace := getOf(params, "namespace")
		if id := nativeSelectionString(getOf(params, "callId")); getOf(params, "tool") == nativeSemanticTool && id != "" && (namespace == nil || namespace == "") {
			if t.semantic == nil {
				t.semantic = make(map[string]codexSemanticCall)
			}
			t.semantic[id] = codexSemanticCall{arguments: getOf(params, "arguments")}
		}
	case "item/completed":
		item := getOf(params, "item")
		if getOf(item, "type") == "agentMessage" {
			t.finalAnswer = getOf(item, "phase") == "final_answer" &&
				nativeSelectionString(getOf(item, "text")) != "" && codexSubmissionOffered(source)
			break
		}
		if getOf(item, "type") != "dynamicToolCall" {
			t.blocked = t.blocked || getOf(item, "status") == "failed" || getOf(item, "status") == "declined"
			break
		}
		namespace := getOf(item, "namespace")
		if getOf(item, "tool") != nativeSemanticTool || (namespace != nil && namespace != "") {
			t.blocked = t.blocked || !toolSucceeded
			break
		}
		id := nativeSelectionString(getOf(item, "id"))
		call, called := t.semantic[id]
		if t.semantic == nil {
			t.semantic = make(map[string]codexSemanticCall)
		}
		call.rejected = false
		if !t.blocked && called && proofcodec.ValuesEqual(call.arguments, getOf(item, "arguments")) {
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
	if getOf(item, "success") != false || getOf(item, "status") != "failed" {
		return ""
	}
	content := listOf(getOf(item, "contentItems"))
	if len(content) != 1 || getOf(content[0], "type") != "inputText" {
		return ""
	}
	value, err := decodeUniqueKeys([]byte(nativeSelectionString(getOf(content[0], "text"))))
	if err != nil || getOf(value, "requirementRejected") != true {
		return ""
	}
	reason, _ := getOf(value, "error").(string)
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
	if t.finalAnswer && len(t.semantic) == 0 && len(t.reads.requests) == 0 && getOf(t.terminal, "error") == nil {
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
	thread := textOf(getOf(source, "threadId"))
	first := textOf(getOf(source, "turnId"))
	original := objectOrEmpty(getOf(source, "turn_request"))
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
		if request := getOf(frame, "request"); getOf(request, "method") == "turn/start" {
			expected := original
			if previous := turns[current]; previous != nil {
				class, failure := previous.failure()
				if !codexContinuableTurn(class) {
					return fmt.Errorf("CODEX_BINDING: continuation has no original continuable failure")
				}
				expected = codexContinuationParameters(original, current, nativeErrorText(failure))
			}
			if pending != nil || getOf(request, "id") == nil || !proofcodec.ValuesEqual(expected, getOf(request, "params")) {
				return fmt.Errorf("CODEX_BINDING: native turn request differs from its original input")
			}
			pending = request
		}
		if result := getOf(frame, "result"); !isLiveMethod(getOf(frame, "method")) {
			configured = configured || proofcodec.ValuesEqual(result, getOf(source, "configuration"))
			ack := getOf(result, "turn")
			matches := pending != nil && proofcodec.ValuesEqual(getOf(frame, "id"), getOf(pending, "id"))
			switch {
			case configured && current == "" && matches && proofcodec.ValuesEqual(ack, getOf(source, "turn_ack")):
				accept(first, "", original)
			case matches && current != "" && ack != nil:
				id, _ := getOf(ack, "id").(string)
				if id == "" || turns[id] != nil {
					return fmt.Errorf("CODEX_BINDING: continuation acknowledgement must name a new native turn")
				}
				accept(id, current, objectOrEmpty(getOf(pending, "params")))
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
