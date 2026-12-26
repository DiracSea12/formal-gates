package harness

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

type workbuddyNativeTurn struct {
	id, prompt     string
	started        bool
	initialization any
	terminal       map[string]any
	tools          map[string]*workbuddyToolUse
	semanticCalls  int
}

type workbuddyToolUse struct {
	id, name, message string
	hooks             []workbuddyCommandHook
}

func (turn *workbuddyNativeTurn) toolUse(id, message, name string) *workbuddyToolUse {
	key := id
	if id == "" {
		key = "\x00" + message + "\x00" + name
	}
	if turn.tools == nil {
		turn.tools = make(map[string]*workbuddyToolUse)
	}
	if turn.tools[key] == nil {
		turn.tools[key] = &workbuddyToolUse{id: id}
	}
	return turn.tools[key]
}

// The journal folds WorkBuddy's original outbound input and root stdout.
// Its request and terminal identities also bind the independent MCP pipe.
type workbuddyTurnJournal struct {
	request        any
	continuation   workbuddyContinuation
	session, cwd   string
	initialization any
	turns          []workbuddyNativeTurn
	interrupt      string
	stopped        bool
}

func newWorkbuddyTurnJournal(request any, cwd string) (*workbuddyTurnJournal, error) {
	continuation, err := workbuddyContinuationBinding(request)
	if err != nil {
		return nil, err
	}
	return &workbuddyTurnJournal{request: request, continuation: continuation, cwd: cwd}, nil
}

func (journal *workbuddyTurnJournal) current() *workbuddyNativeTurn {
	if len(journal.turns) == 0 {
		return nil
	}
	return &journal.turns[len(journal.turns)-1]
}

func workbuddyTurnInputID(request any, prior string, stamp []byte) string {
	seed := workbuddyExecutionID(request)
	if prior != "" {
		seed += "\x00" + prior
	}
	return workbuddyInputID(seed, stamp)
}

func (journal *workbuddyTurnJournal) sent(frame any) error {
	if jsondoc.Get(frame, "type") == "control_request" && jsondoc.Get(jsondoc.Get(frame, "request"), "subtype") == "interrupt" {
		if jsondoc.Get(jsondoc.Get(frame, "request"), "session_id") != journal.session || journal.interrupt != "" {
			return &bindingError{message: "WORKBUDDY_BINDING: interrupt differs from the original native session"}
		}
		journal.interrupt = nativeSelectionString(jsondoc.Get(frame, "request_id"))
		return nil
	}
	if jsondoc.Get(frame, "type") != "user" {
		return nil
	}
	input := nativeSelectionString(jsondoc.Get(jsondoc.Get(frame, "_meta"), "codebuddy.ai/conversationRequestId"))
	raw, err := hex.DecodeString(input)
	message := jsondoc.Get(frame, "message")
	prompt, promptOK := jsondoc.Get(message, "content").(string)
	session := nativeSelectionString(jsondoc.Get(frame, "session_id"))
	if err != nil || len(raw) != 16 || !promptOK || jsondoc.Get(message, "role") != "user" ||
		!workbuddyResumeID(session) || streamSubagent(frame) || workbuddyExecutionID(journal.request) == "" {
		return &bindingError{message: "WORKBUDDY_BINDING: native input has no issued user request identity"}
	}
	var expected string
	if prior := journal.current(); prior != nil {
		if prior.terminal == nil || journal.interrupt != "" || session != journal.session {
			return &bindingError{message: "WORKBUDDY_BINDING: continuation has no original released input"}
		}
		expected = workbuddyTurnInputID(journal.request, prior.id, workbuddyResultClock(nativeSelectionString(prior.terminal["uuid"])))
	} else {
		if prompt != jsondoc.Get(journal.request, "prompt") || journal.continuation.Session != "" && journal.continuation.Session != session {
			return &bindingError{message: "WORKBUDDY_BINDING: first user input differs from the issued execution"}
		}
		expected = workbuddyTurnInputID(journal.request, "", raw[:6])
		if journal.continuation.Session != "" {
			expected = journal.continuation.requestID(journal.request)
		}
		journal.session = session
	}
	if input != expected {
		return &bindingError{message: "WORKBUDDY_BINDING: user request identity differs from its issued input"}
	}
	journal.turns = append(journal.turns, workbuddyNativeTurn{id: input, prompt: prompt})
	return nil
}

func (journal *workbuddyTurnJournal) observe(frame any) error {
	if outgoing := jsondoc.Get(frame, "request"); outgoing != nil && jsondoc.Get(frame, "type") == nil {
		return journal.sent(outgoing)
	}
	turn := journal.current()
	if turn == nil || streamSubagent(frame) {
		return nil
	}
	if workbuddyIsCommandHook(frame) {
		if hook, err := journal.commandHook(frame); err == nil {
			use := turn.toolUse(hook.call, "", "")
			use.hooks = append(use.hooks, hook)
		}
		return nil
	}
	if jsondoc.Get(frame, "type") == "control_response" && journal.interrupt != "" {
		response := jsondoc.Get(frame, "response")
		if jsondoc.Get(response, "request_id") == journal.interrupt && jsondoc.Get(response, "subtype") == "success" {
			body := jsondoc.Get(response, "response")
			journal.stopped = jsondoc.Get(body, "interrupted") == true && jsondoc.Get(body, "session_id") == journal.session
		}
		return nil
	}
	session := jsondoc.Get(frame, "session_id")
	if session != nil && session != journal.session {
		return &bindingError{message: "WORKBUDDY_BINDING: native turn frame has another session"}
	}
	typ, subtype := jsondoc.Get(frame, "type"), jsondoc.Get(frame, "subtype")
	if typ == "system" && subtype == "init" {
		if err := journal.initialize(frame); err != nil {
			return err
		}
		if !turn.started && turn.initialization == nil {
			turn.initialization = frame
		}
		return nil
	}
	if session != journal.session || jsondoc.Get(frame, "_requestId") != turn.id || turn.terminal != nil {
		return nil
	}
	if typ == "system" && subtype == "status" {
		turn.started = journal.initialization != nil
	}
	if !turn.started {
		return nil
	}
	switch typ {
	case "assistant":
		for _, block := range jsondoc.List(jsondoc.Get(jsondoc.Get(frame, "message"), "content")) {
			if jsondoc.Get(block, "type") != "tool_use" {
				continue
			}
			message, name := nativeSelectionString(jsondoc.Get(frame, "_messageId")), nativeSelectionString(jsondoc.Get(block, "name"))
			if message == "" || name == "" {
				return &bindingError{message: "WORKBUDDY_BINDING: native tool has no original message identity"}
			}
			id := ""
			if signedGrant(journal.request).Method == host.GrantHandoff {
				id = nativeSelectionString(jsondoc.Get(block, "id"))
			}
			use := turn.toolUse(id, message, name)
			if use.message != "" && (use.message != message || use.name != name) {
				return &bindingError{message: "WORKBUDDY_BINDING: original tool identity belongs to another assistant call"}
			}
			if (id == "" || use.name == "") && name == taskToolPrefix+nativeSemanticTool {
				turn.semanticCalls++
			}
			use.name, use.message = name, message
		}
	case "result":
		if _, ok := jsondoc.Get(frame, "is_error").(bool); !ok || !workbuddyResumeID(nativeSelectionString(jsondoc.Get(frame, "uuid"))) ||
			jsondoc.Get(jsondoc.Get(frame, "_meta"), "codebuddy.ai/requestId") != turn.id {
			return &bindingError{message: "WORKBUDDY_BINDING: native terminal does not identify the acknowledged input"}
		}
		turn.terminal = jsondoc.Object(frame)
	}
	return nil
}

func (journal *workbuddyTurnJournal) initialize(frame any) error {
	if jsondoc.Get(frame, "session_id") != journal.session ||
		!vcs.SamePath(journal.cwd, nativeSelectionString(jsondoc.Get(frame, "cwd"))) {
		return &bindingError{message: "WORKBUDDY_BINDING: native init has another session or work directory"}
	}
	if err := workbuddyVerifyStart(journal.request, frame, journal.session); err != nil {
		return err
	}
	if err := workbuddyCheckSelection(journal.request, workbuddySelection(journal.request, frame)); err != nil {
		return err
	}
	if journal.initialization == nil {
		journal.initialization = frame
		return nil
	}
	for _, option := range []string{"model", "effort", "permissionMode"} {
		if !jsondoc.ValuesEqual(jsondoc.Get(journal.initialization, option), jsondoc.Get(frame, option)) {
			return &bindingError{message: "WORKBUDDY_BINDING: native continuation changed selection " + option}
		}
	}
	return nil
}

func readWorkbuddyTurnJournal(directory string, request any, live bool) (*workbuddyTurnJournal, error) {
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return nil, err
	}
	cwd := nativeSelectionString(jsondoc.Get(source, "nativeWorkspace"))
	journal, err := newWorkbuddyTurnJournal(request, cwd)
	if err != nil {
		return nil, err
	}
	if live {
		var body []byte
		body, err = atomicfile.ReadFile(filepath.Join(directory, "native-events.jsonl"))
		if err == nil {
			err = forEachEventLineReader(bytes.NewReader(host.CompleteTranscriptPrefix(body)), func(line string) error {
				frame, decodeErr := jsondoc.Decode([]byte(line))
				if decodeErr != nil {
					return decodeErr
				}
				return journal.observe(frame)
			})
		}
	} else {
		err = forEachNativeEvent(directory, journal.observe)
	}
	if err == nil && journal.current() != nil {
		published := nativeSelectionString(jsondoc.Get(source, "sessionId"))
		workspace := nativeSelectionString(jsondoc.Get(source, "workspace"))
		if published != journal.session && (!live || published != "") ||
			!vcs.SamePath(workspace, nativeSelectionString(jsondoc.Get(request, "workspace"))) {
			err = &bindingError{message: "WORKBUDDY_BINDING: native turns differ from the original session or workspace"}
		}
	}
	return journal, err
}

func workbuddyTurnFailure(directory, session string, turn *workbuddyNativeTurn, services ExecutionServices) error {
	if turn == nil || turn.terminal == nil {
		return &bindingError{message: "WORKBUDDY_BINDING: native result has no original acknowledged input"}
	}
	terminal := turn.terminal
	if terminal["is_error"] == true {
		raw := jsondoc.Text(terminal["errors"])
		failed := &blockedError{message: "WORKBUDDY_RESULT: native result failed: " + raw}
		for _, detail := range jsondoc.List(terminal["errors_info"]) {
			if jsondoc.ValuesEqual(jsondoc.Get(detail, "status"), 401) && jsondoc.Get(detail, "category") == "custom_model_auth" {
				failed.host = true
				return &nativeTurnError{turnID: turn.id, err: failed, failureClass: definition.FailureTransientEngine}
			}
		}
		if malformed := nativeModelOutputFailure("WORKBUDDY", terminal); malformed != nil {
			return &nativeTurnError{turnID: turn.id, err: malformed, failureClass: definition.FailureAgentRecoverable}
		}
		return failed
	}
	if terminal["subtype"] != "success" {
		return &blockedError{message: "WORKBUDDY_RESULT: successful original native terminal required"}
	}
	_, err := submittedToolFacts(directory, turn.id, services)
	if !errors.Is(err, ErrSemanticSubmissionMissing) {
		return err
	}
	if turn.semanticCalls > 0 {
		reason, evidenceErr := nativeSemanticRejection(directory, turn.semanticCalls, func(params any) string {
			meta := jsondoc.Get(params, "_meta")
			message := nativeSelectionString(jsondoc.Get(meta, "workbuddy.ai/messageId"))
			if jsondoc.Get(meta, "workbuddy.ai/conversationId") == session && jsondoc.Get(meta, "workbuddy.ai/requestId") == turn.id &&
				workbuddyMCPMessage(*turn, message, nativeSemanticTool) {
				return message
			}
			return ""
		})
		if evidenceErr != nil {
			return evidenceErr
		}
		if reason == "" {
			return err
		}
		err = &modelOutputError{prefix: "WORKBUDDY", output: reason}
		return &nativeTurnError{turnID: turn.id, err: err, failureClass: definition.FailureAgentRecoverable}
	}
	return streamSemanticOmission("WORKBUDDY", turn.id, turn.initialization)
}

func workbuddyReadTurn(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, services ExecutionServices) (workflow.ExecutionObservation, error) {
	directory := operation.Directory
	identity, err := runnerStartEvidence(host.WorkBuddy, directory)
	if err != nil {
		return fact, err
	}
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return fact, err
	}
	journal, err := readWorkbuddyTurnJournal(directory, request, false)
	if err != nil {
		return fact, err
	}
	if journal.session == identity && journal.interrupt == "" {
		for index := range journal.turns {
			turn := &journal.turns[index]
			if turn.id != fact.TurnID || !turn.started {
				continue
			}
			verified := workflow.ExecutionObservation{Kind: fact.Kind, TurnID: turn.id, Source: filepath.Join(directory, "native-events.jsonl")}
			var failure *nativeTurnError
			if fact.Kind == workflow.ExecutionTurnStarted && index > 0 {
				prior := &journal.turns[index-1]
				if errors.As(workbuddyTurnFailure(directory, identity, prior, services), &failure) && turn.prompt == nativeRetryPrompt("WorkBuddy", prior.id, failure.Error()) {
					verified.RetryOf = prior.id
					return verified, nil
				}
			}
			if fact.Kind == workflow.ExecutionTurnFailed && errors.As(workbuddyTurnFailure(directory, identity, turn, services), &failure) {
				verified.FailureClass, verified.Reason = failure.failureClass, failure.Error()
				return verified, nil
			}
		}
	}
	return fact, &bindingError{message: "WORKBUDDY_BINDING: original acknowledged turn evidence is unavailable"}
}

func workbuddyToolTurn(ctx context.Context, directory, tool string, metadata json.RawMessage, expectedTurn string) (string, error) {
	turn, _, err := workbuddyMCPToolTurn(ctx, directory, tool, metadata, expectedTurn, nil)
	return turn, err
}

func workbuddyMCPToolTurn(ctx context.Context, directory, tool string, metadata json.RawMessage, expectedTurn string, receipt *workbuddyCommandHook) (string, string, error) {
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil || workbuddyExecutionID(request) == "" {
		return "", "", err
	}
	journal, err := readWorkbuddyTurnJournal(directory, request, true)
	if os.IsNotExist(err) {
		return "", "", nil
	}
	if err != nil || journal.current() == nil {
		return "", "", err
	}
	fields, err := jsondoc.Decode(metadata)
	if err != nil {
		return "", "", err
	}
	input := nativeSelectionString(jsondoc.Get(fields, "workbuddy.ai/requestId"))
	message := nativeSelectionString(jsondoc.Get(fields, "workbuddy.ai/messageId"))
	session := nativeSelectionString(jsondoc.Get(fields, "workbuddy.ai/conversationId"))
	if expectedTurn != "" && input != expectedTurn {
		return "", "", nil
	}
	if session != journal.session || message == "" {
		return "", "", &bindingError{message: "WORKBUDDY_BINDING: MCP tool lacks original session or message identity"}
	}
	if expectedTurn != "" {
		for _, turn := range journal.turns {
			if turn.id == input && workbuddyMCPMessage(turn, message, tool) {
				return input, "", nil
			}
		}
		return "", "", nil
	}
	for {
		current := journal.current()
		if current == nil || input != current.id || current.terminal != nil || journal.interrupt != "" {
			return "", "", &bindingError{message: "WORKBUDDY_BINDING: MCP tool differs from the current native input"}
		}
		if receipt != nil {
			call, err := current.commandUse(message, *receipt)
			if err != nil || call != "" {
				return input, call, err
			}
		} else if workbuddyMCPMessage(*current, message, tool) {
			return input, "", nil
		}
		// The original assistant tool block is published on a separate pipe.
		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-time.After(nativeAnswerPollInterval):
		}
		journal, err = readWorkbuddyTurnJournal(directory, request, true)
		if err != nil {
			return "", "", err
		}
	}
}

func workbuddyMCPMessage(turn workbuddyNativeTurn, message, tool string) bool {
	for _, use := range turn.tools {
		if use.message == message && use.name == taskToolPrefix+tool {
			return true
		}
	}
	return false
}

type workbuddyLiveTurns struct {
	journal  *workbuddyTurnJournal
	services ExecutionServices
}

func (live *workbuddyLiveTurns) prepare(client *nativeClient, request any, _ string, prompt string, _ map[string]any) error {
	journal, err := newWorkbuddyTurnJournal(request, client.cmd.Dir)
	if err != nil {
		return err
	}
	live.journal = journal
	if err := workbuddyConfigure(client, request, journal.continuation.Session != ""); err != nil {
		return err
	}
	client.hooks.recordRequest = func(frame map[string]any) bool {
		return frame["type"] == "user" || frame["type"] == "control_request" && jsondoc.Get(frame["request"], "subtype") == "interrupt"
	}
	id := workbuddyTurnInputID(request, "", workbuddyInputClock(time.Now().UnixMilli()))
	if journal.continuation.Session != "" {
		id = journal.continuation.requestID(request)
	}
	return live.send(client, workbuddyInputFrame(prompt, workbuddySessionIdentity(client), id))
}

func (live *workbuddyLiveTurns) send(client *nativeClient, frame map[string]any) error {
	if err := live.journal.sent(frame); err != nil {
		return err
	}
	return client.send(frame)
}

func (live *workbuddyLiveTurns) receive(client *nativeClient, frame any) error {
	if workbuddyIsCommandHook(frame) {
		return live.answerCommandHook(client, frame)
	}
	journal := live.journal
	turn := journal.current()
	wasStarted, wasTerminal := turn.started, turn.terminal != nil
	if err := journal.observe(frame); err != nil {
		return err
	}
	if !wasStarted && turn.started && len(journal.turns) > 1 {
		prior := journal.turns[len(journal.turns)-2].id
		if _, err := live.services.TurnBoundary(context.Background(), client.directory,
			workflow.ExecutionObservation{Kind: workflow.ExecutionTurnStarted, TurnID: turn.id, RetryOf: prior}); err != nil {
			return err
		}
	}
	if !wasTerminal && turn.terminal != nil {
		client.invalidatePendings("")
	}
	if turn.started && turn.terminal == nil && journal.interrupt == "" {
		return workbuddyHoldInteraction(client, frame)
	}
	return nil
}

func (live *workbuddyLiveTurns) continueTurn(client *nativeClient) (bool, error) {
	journal := live.journal
	turn := journal.current()
	if err := journal.interruption(); err != nil {
		return false, err
	}
	if turn.terminal == nil {
		return true, nil // History or another request's terminal cannot stop this input.
	}
	return streamContinueTurn(client, live.services, workbuddyTurnFailure(client.directory, journal.session, turn, live.services),
		func() bool { return true },
		func(reason string) error {
			id := workbuddyTurnInputID(journal.request, turn.id, workbuddyResultClock(nativeSelectionString(turn.terminal["uuid"])))
			return live.send(client, workbuddyInputFrame(nativeRetryPrompt("WorkBuddy", turn.id, reason), journal.session, id))
		})
}

func workbuddyReadFrames(directory string, request any, visit func(any) error) (string, error) {
	journal, err := readWorkbuddyTurnJournal(directory, request, false)
	if err != nil {
		return "", err
	}
	turn := journal.current()
	if turn == nil {
		return "", forEachNativeEvent(directory, visit)
	}
	if err := journal.interruption(); err != nil {
		return "", err
	}
	if turn.terminal == nil {
		return "", &bindingError{message: "WORKBUDDY_BINDING: native result has no original acknowledged input"}
	}
	if err := forEachNativeEvent(directory, func(frame any) error {
		if jsondoc.Get(frame, "type") == "result" ||
			jsondoc.Get(frame, "_requestId") != nil && jsondoc.Get(frame, "_requestId") != turn.id {
			return nil
		}
		return visit(frame)
	}); err != nil {
		return "", err
	}
	return turn.id, visit(turn.terminal)
}

func (journal *workbuddyTurnJournal) interruption() error {
	if journal.stopped {
		return context.Canceled
	}
	if journal.interrupt != "" {
		return &bindingError{message: "WORKBUDDY_BINDING: native stop lacks its original acknowledgement"}
	}
	return nil
}

func (journal *workbuddyTurnJournal) usage() ([]any, error) {
	var projected []any
	for _, turn := range journal.turns {
		if turn.terminal == nil {
			continue
		}
		snapshot := jsondoc.Get(jsondoc.Get(turn.terminal, "_meta"), "codebuddy.ai/turnUsage")
		if jsondoc.Get(snapshot, "requestId") != turn.id || !jsondoc.ValuesEqual(jsondoc.Get(snapshot, "version"), 1) ||
			jsondoc.Get(snapshot, "scope") != "turn" || jsondoc.Get(snapshot, "kind") != "snapshot" {
			return nil, fmt.Errorf("WorkBuddy native usage snapshot differs from its acknowledged input")
		}
		seen := make(map[string]bool)
		for _, stage := range jsondoc.List(jsondoc.Get(snapshot, "stages")) {
			id := nativeSelectionString(jsondoc.Get(stage, "id"))
			usage := jsondoc.Object(jsondoc.Get(stage, "usage"))
			if id == "" || seen[id] || usage["input_tokens"] == nil || usage["output_tokens"] == nil {
				return nil, fmt.Errorf("WorkBuddy native usage stage has no unique identity or token data")
			}
			seen[id] = true
			values := map[string]any{"inputTokens": usage["input_tokens"], "outputTokens": usage["output_tokens"]}
			raw := nativePickParams(usage, "cache_read_input_tokens", "cache_creation_input_tokens")
			raw["prompt_tokens"] = usage["input_tokens"]
			projected = append(projected, map[string]any{"id": turn.id + ":" + id, "session_id": journal.session,
				"providerData": map[string]any{"usage": values, "rawUsage": raw}})
		}
	}
	return projected, nil
}
