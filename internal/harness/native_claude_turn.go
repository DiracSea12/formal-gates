package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"time"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
)

type claudeTurn struct {
	input, prompt string
	started       bool
	init          any
	terminal      map[string]any
	released      bool
	semanticTools []string
}

func (turn *claudeTurn) ready() bool { return turn.started && turn.init != nil }

type claudeTurnJournal struct {
	request     any
	session     string
	initialized any
	supported   bool
	turns       []claudeTurn
	tools       map[string]claudeToolUse
}

type claudeToolUse struct{ input, name string }

func (journal *claudeTurnJournal) current() *claudeTurn {
	if len(journal.turns) == 0 {
		return nil
	}
	return &journal.turns[len(journal.turns)-1]
}

func claudeUserInput(prompt, session, input string) map[string]any {
	message := map[string]any{"type": "user", "session_id": session, "parent_tool_use_id": nil,
		"message": map[string]any{"role": "user", "content": prompt}}
	if input != "" {
		message["uuid"] = input
	}
	return message
}

func claudeRetryInput(request any, prior string) string {
	return claudeInputUUID(claudeExecutionID(request) + "\x00" + prior)
}

func (journal *claudeTurnJournal) sent(frame any) error {
	input := nativeSelectionString(getOf(frame, "uuid"))
	prompt, ok := getOf(getOf(frame, "message"), "content").(string)
	if !ok || getOf(getOf(frame, "message"), "role") != "user" || streamSubagent(frame) ||
		!claudeUUID.MatchString(input) || claudeExecutionID(journal.request) == "" {
		return &bindingError{message: "CLAUDE_BINDING: original input requires its issued execution and a user UUID"}
	}
	if previous := journal.current(); previous != nil {
		if !previous.released || input != claudeRetryInput(journal.request, previous.input) || getOf(frame, "session_id") != journal.session {
			return &bindingError{message: "CLAUDE_BINDING: continuation does not follow the original released input"}
		}
	} else {
		continuation, err := claudeContinuationBinding(journal.request)
		if err != nil {
			return err
		}
		if continuation != nil {
			journal.session = continuation.Session
		}
		if input != claudeContinuationInputID(journal.request) || prompt != getOf(journal.request, "prompt") ||
			getOf(frame, "session_id") != journal.session {
			return &bindingError{message: "CLAUDE_BINDING: first native input differs from its signed request"}
		}
	}
	journal.turns = append(journal.turns, claudeTurn{input: input, prompt: prompt})
	return nil
}

func (journal *claudeTurnJournal) observe(frame any) error {
	if sent := getOf(frame, "request"); getOf(frame, "type") == nil && getOf(sent, "type") == "user" {
		return journal.sent(sent)
	}
	turn := journal.current()
	if turn == nil || streamSubagent(frame) {
		return nil
	}
	switch getOf(frame, "type") {
	case "command_lifecycle":
		return journal.lifecycle(turn, frame)
	case "system":
		if getOf(frame, "subtype") == "init" {
			return journal.initialize(turn, frame)
		}
	case "assistant":
		if journal.supported {
			return journal.assistant(turn, frame)
		}
	case "result":
		if !journal.supported {
			return nil
		}
		terminal := objectOrEmpty(frame)
		_, resultKnown := terminal["is_error"].(bool)
		if !turn.ready() || turn.terminal != nil || terminal["session_id"] != journal.session ||
			terminal["user_message_uuid"] != turn.input || !claudeInputEcho(terminal, turn.input) || !resultKnown {
			return &bindingError{message: "CLAUDE_BINDING: native result differs from the current acknowledged input"}
		}
		turn.terminal = terminal
	}
	return nil
}

func claudeInputEcho(frame any, input string) bool {
	ids := getOf(frame, "user_message_uuids")
	return ids == nil || proofcodec.ValuesEqual(ids, []any{input})
}

func (journal *claudeTurnJournal) lifecycle(turn *claudeTurn, frame any) error {
	session := nativeSelectionString(getOf(frame, "session_id"))
	if !claudeUUID.MatchString(session) || journal.session != "" && journal.session != session ||
		getOf(frame, "command_uuid") != turn.input {
		return &bindingError{message: "CLAUDE_BINDING: command lifecycle differs from the original input or session"}
	}
	journal.session = session
	switch state := getOf(frame, "state"); state {
	case "queued":
		if !turn.started {
			return nil
		}
	case "started":
		if !turn.started {
			turn.started, journal.supported = true, true
			return nil
		}
	case "completed", "cancelled":
		if turn.terminal != nil && !turn.released && (state == "completed" || turn.terminal["is_error"] == true) {
			turn.released = true
			return nil
		}
	}
	return &bindingError{message: "CLAUDE_BINDING: command lifecycle is outside its acknowledged input"}
}

func (journal *claudeTurnJournal) initialize(turn *claudeTurn, frame any) error {
	journal.supported = journal.supported || slices.Contains(listOf(getOf(frame, "capabilities")), any("msg_lifecycle_v1"))
	if !journal.supported {
		turn.init = frame
		return nil
	}
	session := nativeSelectionString(getOf(frame, "session_id"))
	if !claudeUUID.MatchString(session) || journal.session != "" && journal.session != session ||
		!claudeInitWorkspace(frame, nativeSelectionString(getOf(journal.request, "workspace"))) {
		return &bindingError{message: "CLAUDE_BINDING: native init differs from the original session or workspace"}
	}
	if err := claudeVerifyStart(journal.request, frame, session); err != nil {
		return err
	}
	journal.session = session
	if turn.init != nil || !claudeInputEcho(frame, turn.input) {
		return &bindingError{message: "CLAUDE_BINDING: native init differs from the current input"}
	}
	if journal.initialized == nil {
		journal.initialized = frame
	} else {
		for _, key := range []string{"model", "permissionMode"} {
			if !proofcodec.ValuesEqual(getOf(frame, key), getOf(journal.initialized, key)) {
				return &bindingError{message: "CLAUDE_BINDING: retry changed the original native " + key}
			}
		}
	}
	turn.init = frame
	return nil
}

func (journal *claudeTurnJournal) assistant(turn *claudeTurn, frame any) error {
	for _, block := range listOf(getOf(getOf(frame, "message"), "content")) {
		if getOf(block, "type") != "tool_use" {
			continue
		}
		id, name := nativeSelectionString(getOf(block, "id")), nativeSelectionString(getOf(block, "name"))
		echo := getOf(frame, "user_message_uuid")
		if !turn.ready() || turn.terminal != nil || getOf(frame, "session_id") != journal.session ||
			echo != nil && echo != turn.input || !claudeInputEcho(frame, turn.input) || id == "" || name == "" {
			return &bindingError{message: "CLAUDE_BINDING: native tool use has no current acknowledged input"}
		}
		if _, exists := journal.tools[id]; exists {
			return &bindingError{message: "CLAUDE_BINDING: native tool use identity was repeated"}
		}
		if journal.tools == nil {
			journal.tools = make(map[string]claudeToolUse)
		}
		journal.tools[id] = claudeToolUse{input: turn.input, name: name}
		if name == taskToolPrefix+nativeSemanticTool {
			turn.semanticTools = append(turn.semanticTools, id)
		}
	}
	return nil
}

func claudeToolTurn(ctx context.Context, directory, tool string, metadata json.RawMessage, expectedTurn string) (string, error) {
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil || claudeExecutionID(request) == "" {
		return "", err
	}
	var original any
	if len(metadata) != 0 {
		original, err = decodeNativeJSON(metadata)
		if err != nil {
			return "", err
		}
	}
	toolID := nativeSelectionString(getOf(original, "claudecode/toolUseId"))
	for {
		body, err := atomicfile.ReadFile(filepath.Join(directory, "native-events.jsonl"))
		if os.IsNotExist(err) {
			return "", nil // No original turn journal for a single-turn worker.
		}
		if err != nil {
			return "", err
		}
		journal, err := decodeClaudeTurnJournal(request, host.CompleteTranscriptPrefix(body))
		if err != nil {
			return "", err
		}
		current := journal.current()
		if current == nil || !journal.supported && current.init != nil {
			return "", nil
		}
		use, known := journal.tools[toolID]
		if expectedTurn != "" {
			if known && use.name == taskToolPrefix+tool && use.input == expectedTurn {
				return expectedTurn, nil
			}
			return "", nil
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if toolID == "" || current.terminal != nil || known && (use.input != current.input || use.name != taskToolPrefix+tool) {
			return "", &bindingError{message: "CLAUDE_BINDING: MCP tool call differs from the current native input or tool use"}
		}
		if known && current.ready() {
			return current.input, nil
		}
		if NativeJobStopped(directory) {
			return "", &bindingError{message: "CLAUDE_BINDING: original MCP input is no longer live"}
		}
		// The independent MCP pipe can reach the command before its matching
		// assistant frame has been published to the native journal.
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(nativeAnswerPollInterval):
		}
	}
}

func readClaudeTurnJournal(directory string, request any) (*claudeTurnJournal, error) {
	journal := &claudeTurnJournal{request: request}
	err := forEachNativeEvent(directory, journal.observe)
	return journal, err
}

func claudeReadFrames(directory string, request any, visit func(any) error) (string, error) {
	journal := &claudeTurnJournal{request: request}
	err := forEachNativeEvent(directory, func(frame any) error {
		if err := journal.observe(frame); err != nil {
			return err
		}
		if journal.supported && !streamSubagent(frame) {
			switch getOf(frame, "type") {
			case "result", "command_lifecycle":
				return nil
			}
		}
		return visit(frame)
	})
	if err != nil || !journal.supported {
		return "", err
	}
	turn := journal.current()
	if turn.terminal == nil {
		return "", &bindingError{message: "CLAUDE_BINDING: native result lacks its original acknowledged input"}
	}
	if turn.terminal["is_error"] == false {
		if err := claudeCheckFastMode(request, turn.terminal); err != nil {
			return "", err
		}
	}
	return turn.input, visit(turn.terminal)
}

type claudeLiveTurns struct {
	journal  claudeTurnJournal
	services ExecutionServices
	// untracked answers a host that does not report message lifecycles.
	untracked func(*nativeClient, any) error
}

func (live *claudeLiveTurns) prepare(client *nativeClient, request any, _ string, prompt string, selection map[string]any) error {
	client.hooks.recordRequest = func(frame map[string]any) bool { return frame["type"] == "user" }
	frame, err := claudeFirstInput(client, request, prompt, selection, true)
	if err != nil {
		return err
	}
	return live.send(client, frame)
}

func (live *claudeLiveTurns) send(client *nativeClient, frame map[string]any) error {
	if err := live.journal.sent(frame); err != nil {
		return err
	}
	return client.send(frame)
}

func (live *claudeLiveTurns) receive(client *nativeClient, frame any) error {
	turn := live.journal.current()
	wasReady, wasReleased := turn.ready(), turn.released
	if err := live.journal.observe(frame); err != nil {
		return err
	}
	if !live.journal.supported {
		return live.untracked(client, frame)
	}
	if !wasReady && turn.ready() && len(live.journal.turns) > 1 {
		prior := live.journal.turns[len(live.journal.turns)-2].input
		if _, err := live.services.TurnBoundary(context.Background(), client.directory,
			workflow.ExecutionObservation{Kind: workflow.ExecutionTurnStarted, TurnID: turn.input, RetryOf: prior}); err != nil {
			return err
		}
	}
	if !wasReleased && turn.released {
		client.invalidatePendings("")
	}
	if getOf(frame, "type") == "control_request" && getOf(getOf(frame, "request"), "subtype") == "can_use_tool" {
		request := getOf(frame, "request")
		tool := live.journal.tools[nativeSelectionString(getOf(request, "tool_use_id"))]
		if !turn.ready() || turn.terminal != nil || tool.input != turn.input || getOf(request, "tool_name") != tool.name {
			id := nativeSelectionString(getOf(frame, "request_id"))
			if id == "" {
				return &bindingError{message: "CLAUDE_BINDING: permission request has no original identity"}
			}
			return client.send(map[string]any{"type": "control_response", "response": map[string]any{
				"subtype": "success", "request_id": id, "response": map[string]any{
					"behavior": "deny", "message": "Formal Gates: tool permission has no current acknowledged input",
				},
			}})
		}
	}
	return claudeHoldPermission(client, frame)
}

func (live *claudeLiveTurns) continueTurn(client *nativeClient) (bool, error) {
	if !live.journal.supported {
		return false, nil
	}
	turn := live.journal.current()
	return streamContinueTurn(client, live.services, claudeTurnFailure(client.directory, turn, live.services),
		func() bool { return turn.released }, func(reason string) error {
			frame := claudeUserInput(nativeRetryPrompt("Claude", turn.input, reason), live.journal.session, claudeRetryInput(live.journal.request, turn.input))
			return live.send(client, frame)
		})
}

func claudeReadTurn(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, services ExecutionServices) (workflow.ExecutionObservation, error) {
	directory := operation.Directory
	identity, err := runnerStartEvidence(claudeStream.provider, directory)
	if err != nil {
		return fact, err
	}
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return fact, err
	}
	journal, err := readClaudeTurnJournal(directory, request)
	if err != nil {
		return fact, err
	}
	if journal.session != identity {
		return fact, &bindingError{message: "CLAUDE_BINDING: native turns differ from the registered session"}
	}
	for index := range journal.turns {
		turn := &journal.turns[index]
		if turn.input != fact.TurnID || !turn.ready() {
			continue
		}
		verified := workflow.ExecutionObservation{Kind: fact.Kind, TurnID: turn.input, Source: filepath.Join(directory, "native-events.jsonl")}
		if fact.Kind == workflow.ExecutionTurnStarted && index > 0 {
			prior := &journal.turns[index-1]
			var failure *nativeTurnError
			if errors.As(claudeTurnFailure(directory, prior, services), &failure) && turn.prompt == nativeRetryPrompt("Claude", prior.input, failure.Error()) {
				verified.RetryOf = prior.input
				return verified, nil
			}
		}
		if fact.Kind == workflow.ExecutionTurnFailed && turn.released {
			var failure *nativeTurnError
			if errors.As(claudeTurnFailure(directory, turn, services), &failure) {
				verified.FailureClass, verified.Reason = failure.failureClass, failure.Error()
				return verified, nil
			}
		}
	}
	return fact, &bindingError{message: "CLAUDE_BINDING: original native turn evidence is unavailable"}
}

func claudeTurnFailure(directory string, turn *claudeTurn, services ExecutionServices) error {
	if !turn.ready() || turn.terminal == nil {
		return &bindingError{message: "CLAUDE_BINDING: native result lacks its original acknowledged input"}
	}
	if turn.terminal["is_error"] == true {
		var class definition.FailureClass
		reason := textOf(turn.terminal)
		err := &blockedError{message: "CLAUDE_RESULT: native result failed: " + reason}
		switch turn.terminal["terminal_reason"] {
		case "malformed_tool_use_exhausted", "structured_output_retry_exhausted":
			return &nativeTurnError{turnID: turn.input, err: &modelOutputError{prefix: "CLAUDE", output: reason}, failureClass: definition.FailureAgentRecoverable}
		case "api_error":
			class, err.host = definition.FailureTransientEngine, true
		default:
			return err
		}
		return &nativeTurnError{turnID: turn.input, err: err, failureClass: class}
	}
	_, err := submittedToolFacts(directory, turn.input, services)
	if !errors.Is(err, ErrSemanticSubmissionMissing) {
		return err
	}
	if len(turn.semanticTools) == 0 {
		return streamSemanticOmission("CLAUDE", turn.input, turn.init)
	}
	reason, evidenceErr := nativeSemanticRejection(directory, len(turn.semanticTools), func(params any) string {
		id := nativeSelectionString(getOf(getOf(params, "_meta"), "claudecode/toolUseId"))
		if slices.Contains(turn.semanticTools, id) {
			return id
		}
		return ""
	})
	if evidenceErr != nil {
		return evidenceErr
	}
	if reason == "" {
		return err
	}
	return &nativeTurnError{turnID: turn.input, err: &modelOutputError{prefix: "CLAUDE", output: reason}, failureClass: definition.FailureAgentRecoverable}
}

func decodeClaudeTurnJournal(request any, transcript []byte) (*claudeTurnJournal, error) {
	journal := &claudeTurnJournal{request: request}
	err := forEachEventLineReader(bytes.NewReader(transcript), func(line string) error {
		frame, err := decodeNativeJSON([]byte(line))
		if err != nil {
			return err
		}
		return journal.observe(frame)
	})
	return journal, err
}
