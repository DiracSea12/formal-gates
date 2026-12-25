package harness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
)

const nativeSessionEventsFile = "session-events.jsonl"
const nativeToolTurnMetadata = "formal-gates/native-turn"
const dshClaimEvent = "agent/inbox/claimed"

type dshTurn struct {
	number   any
	promptID any
	inputID  string
	content  any
	end      any
	reply    any
	retryOf  string
	usage    []any
}

func (t dshTurn) id() string { return textOf(t.number) }

func (t dshTurn) failure() *nativeTurnError {
	logged := getOf(t.end, "error")
	message, _ := getOf(logged, "message").(string)
	if getOf(t.end, "kind") != "error" || message == "" || !proofcodec.ValuesEqual(getOf(t.reply, "code"), -32603) || getOf(t.reply, "message") != "Internal error: turn failed: "+message {
		return nil
	}
	var class definition.FailureClass
	var err error
	switch getOf(logged, "code") {
	case "MALFORMED_RESPONSE":
		class = definition.FailureAgentRecoverable
		err = &modelOutputError{prefix: "DSH", output: message}
	case "SERVER", "STREAM_CLOSED", "TIMEOUT", "TRANSPORT":
		class = definition.FailureTransientEngine
		err = &blockedError{message: "DSH_RESULT: " + message, host: true}
	default:
		return nil
	}
	return &nativeTurnError{turnID: t.id(), err: err, failureClass: class}
}

// dshCommittedTurns reads the Agent's claims, endings and last turn's usage.
func dshCommittedTurns(directory, session string) ([]dshTurn, error) {
	var turns []dshTurn
	inputs := map[string]bool{}
	turnIDs := map[string]bool{}
	err := forEachSessionEvent(directory, session, func(record map[string]any) error {
		event, err := mustEntry(record, "event")
		if err != nil {
			return err
		}
		kind, err := mustEntry(event, "type")
		if err != nil {
			return err
		}
		data := getOf(event, "data")
		if kind == dshClaimEvent {
			number := getOf(data, "turn")
			input, _ := getOf(data, "inputId").(string)
			content, ok := getOf(data, "content").([]any)
			if !ok || !isIntegerLiteral(number) || input == "" || inputs[input] || turnIDs[textOf(number)] ||
				len(turns) != 0 && turns[len(turns)-1].end == nil {
				return fmt.Errorf("DSH_BINDING: native inbox claims do not match their original turns")
			}
			inputs[input] = true
			turnIDs[textOf(number)] = true
			if len(turns) != 0 {
				turns[len(turns)-1].usage = nil
			}
			turns = append(turns, dshTurn{number: number, inputID: input, content: content})
			return nil
		}
		if len(turns) == 0 || !proofcodec.ValuesEqual(turns[len(turns)-1].number, getOf(data, "turn")) {
			return nil
		}
		current := &turns[len(turns)-1]
		switch kind {
		case "turn/end":
			reason := getOf(data, "reason")
			if current.end != nil {
				return &blockedError{message: "DSH_RESULT: turn was not completed: " + textOf(reason)}
			}
			current.end = reason
		case "assistant/message", "assistant/attempt":
			if kind == "assistant/message" && current.end != nil {
				return fmt.Errorf("DSH_RESULT: message after turn ended")
			}
			if usage, ok := getOf(data, "usage").(map[string]any); ok && (kind == "assistant/message" || len(usage) != 0) {
				current.usage = append(current.usage, map[string]any{"turn": current.number, "step": getOf(data, "step"), "event": kind, "usage": usage})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(turns) == 0 {
		return nil, fmt.Errorf("DSH_BINDING: native inbox claim is missing")
	}
	return turns, nil
}

// dshTurns joins original Agent claims with ACP's serialized input and exact
// RPC receipts. A new turn is observable upon claim, before the terminal reply.
func dshTurns(directory, session string, request, acknowledgement any) ([]dshTurn, error) {
	if err := dshVerifyStart(request, acknowledgement, session); err != nil {
		return nil, err
	}
	continuation, err := dshContinuationBinding(request)
	if err != nil {
		return nil, err
	}
	turns, err := dshCommittedTurns(directory, session)
	if err != nil {
		return nil, err
	}
	prompt, _ := getOf(request, "prompt").(string)
	var pending any
	var pendingClaim *dshTurn
	var opened bool
	var resumeID any
	matched := 0
	if err := forEachNativeEvent(directory, func(frame any) error {
		outgoing := getOf(frame, "request")
		switch getOf(outgoing, "method") {
		case acpResumeMethod:
			params := acpResumeParams(session, resolveNativePath(nativeSelectionString(getOf(request, "workspace"))), []any{})
			if continuation == nil || resumeID != nil || opened ||
				getOf(outgoing, "id") == nil || !proofcodec.ValuesEqual(getOf(outgoing, "params"), params) {
				return fmt.Errorf("DSH_BINDING: original ACP resume differs from its issued continuation")
			}
			resumeID = getOf(outgoing, "id")
			return nil
		case "session/prompt":
			if pending != nil || getOf(outgoing, "id") == nil || !opened {
				return fmt.Errorf("DSH_BINDING: original ACP prompt has no available acknowledged session")
			}
			pending = getOf(outgoing, "id")
			if matched != 0 {
				previous := turns[matched-1]
				failure := previous.failure()
				if failure == nil {
					return fmt.Errorf("DSH_BINDING: continuation has no original native failure")
				}
				prompt = nativeRetryPrompt("DSH", previous.id(), failure.Error())
			}
			params := acpPromptParams(session, prompt)
			if !proofcodec.ValuesEqual(getOf(outgoing, "params"), params) {
				return fmt.Errorf("DSH_BINDING: original ACP input differs from the issued prompt")
			}
			if matched == len(turns) {
				return nil // The original next input has not been claimed.
			}
			current := &turns[matched]
			current.promptID = pending
			if matched == 0 && continuation != nil {
				if err := dshFollowingClaim(continuation, *current); err != nil {
					return err
				}
			}
			if !proofcodec.ValuesEqual(current.content, params["prompt"]) && !(prompt == "" && len(listOf(current.content)) == 0) {
				return fmt.Errorf("DSH_BINDING: original claimed input differs from the ACP request")
			}
			if matched != 0 {
				current.retryOf = turns[matched-1].id()
			}
			pendingClaim = current
			matched++
			return nil
		}
		if isLiveMethod(getOf(frame, "method")) {
			return nil
		}
		if !opened && getOf(frame, "error") == nil && acknowledgement != nil && proofcodec.ValuesEqual(acknowledgement, getOf(frame, "result")) {
			opened = continuation == nil || resumeID != nil && proofcodec.ValuesEqual(resumeID, getOf(frame, "id"))
		}
		if pending == nil || !proofcodec.ValuesEqual(pending, getOf(frame, "id")) {
			return nil
		}
		pending = nil
		if pendingClaim == nil {
			return nil
		}
		if failure := getOf(frame, "error"); failure != nil {
			pendingClaim.reply = failure
		} else {
			pendingClaim.reply = getOf(frame, "result")
		}
		pendingClaim = nil
		return nil
	}); err != nil {
		return nil, err
	}
	if matched != len(turns) {
		return nil, fmt.Errorf("DSH_BINDING: a native claim has no original ACP prompt")
	}
	return turns, nil
}

func dshAcknowledgedTurns(directory, session string, source any) ([]dshTurn, map[string]any, any, error) {
	start, request, err := readACPRecoveryInputs(directory, "DSH")
	if err != nil {
		return nil, nil, nil, err
	}
	turns, err := dshTurns(directory, session, request, getOf(start, "acknowledgement"))
	if err != nil {
		return nil, nil, nil, err
	}
	last := turns[len(turns)-1]
	if getOf(start, "identity") != session || getOf(source, "sessionId") != session ||
		getOf(source, "inputId") != last.inputID || !proofcodec.ValuesEqual(getOf(source, "turn"), last.number) ||
		getOf(last.reply, "stopReason") != "end_turn" {
		return nil, nil, nil, &blockedError{message: "DSH_BINDING: committed result does not match its original ACP prompt"}
	}
	return turns, objectOrEmpty(getOf(start, "selection")), request, nil
}

func dshReadTurn(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, _ ExecutionServices) (workflow.ExecutionObservation, error) {
	identity, request, err := readACPRecoveryInputs(operation.Directory, "DSH")
	if err != nil {
		return fact, err
	}
	session, _ := getOf(identity, "identity").(string)
	if session == "" {
		return fact, fmt.Errorf("DSH_BINDING: native session acknowledgement differs")
	}
	if err := checkACPSelection(request, getOf(identity, "selection"), "DSH_BINDING: original model selection differs"); err != nil {
		return fact, err
	}
	turns, err := dshTurns(operation.Directory, session, request, getOf(identity, "acknowledgement"))
	if err != nil {
		return fact, err
	}
	for _, turn := range turns {
		if turn.id() != fact.TurnID {
			continue
		}
		verified := workflow.ExecutionObservation{Kind: fact.Kind, TurnID: turn.id(), Source: filepath.Join(operation.Directory, nativeSessionEventsFile)}
		if fact.Kind == workflow.ExecutionTurnStarted && turn.retryOf != "" {
			verified.RetryOf = turn.retryOf
			return verified, nil
		}
		if fact.Kind == workflow.ExecutionTurnFailed {
			if failure := turn.failure(); failure != nil {
				verified.Reason, verified.FailureClass = failure.Error(), failure.failureClass
				return verified, nil
			}
		}
	}
	return fact, fmt.Errorf("DSH_BINDING: original native turn evidence is missing")
}

func dshToolTurn(directory string, metadata json.RawMessage, expectedTurn string) (string, error) {
	value, decodeErr := decodeNativeJSON(metadata)
	if expectedTurn != "" {
		if decodeErr != nil {
			return "", decodeErr
		}
		turn := getOf(getOf(value, nativeToolTurnMetadata), "turn")
		if turn == nil || textOf(turn) != expectedTurn {
			return "", nil
		}
		return expectedTurn, nil
	}
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if os.IsNotExist(err) {
		return "", nil // The host has claimed no input, so the call has no turn.
	}
	if err != nil {
		return "", err
	}
	if decodeErr != nil {
		return "", decodeErr
	}
	claim := getOf(value, nativeToolTurnMetadata)
	for _, key := range []string{"sessionId", "inputId", "turn"} {
		if getOf(claim, key) == nil || !proofcodec.ValuesEqual(getOf(claim, key), getOf(source, key)) {
			return "", fmt.Errorf("DSH_BINDING: semantic tool call differs from its original inbox claim")
		}
	}
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return "", err
	}
	continuation, err := dshContinuationBinding(request)
	if err != nil {
		return "", err
	}
	if continuation != nil {
		current := dshTurn{number: getOf(source, "turn"), inputID: nativeSelectionString(getOf(source, "inputId"))}
		if err := dshFollowingClaim(continuation, current); err != nil {
			return "", err
		}
	}
	return textOf(getOf(source, "turn")), nil
}

func (s *acpSession) dshTurn(services ExecutionServices) error {
	response, err := s.turn()
	ctx := context.Background()
	canContinue := services.TurnBoundary != nil && getOf(s.dispatch.request, "engine") != nil
	var prior string
	for err != nil {
		directory := s.dispatch.directory
		turns, readErr := dshTurns(directory, s.identity, s.dispatch.request, s.created)
		if readErr != nil {
			return dshUnverifiedPromptError(err)
		}
		turn := turns[len(turns)-1]
		failure := turn.failure()
		if failure == nil || prior == turn.id() {
			return dshUnverifiedPromptError(err)
		}
		if !canContinue {
			return failure
		}
		if err := s.client.awaitTurnContinuation(ctx, failure, services); err != nil {
			return err
		}
		prior = turn.id()
		original := s.client.hooks.received
		started := false
		s.client.hooks.received = func(frame any) error {
			if original != nil {
				if err := original(frame); err != nil {
					return err
				}
			}
			if started {
				return nil
			}
			claim, err := readJSONFile(filepath.Join(directory, "native-source.json"))
			if err != nil || getOf(claim, "sessionId") != s.identity || !isIntegerLiteral(getOf(claim, "turn")) {
				return err
			}
			next := textOf(getOf(claim, "turn"))
			if next == prior {
				return nil
			}
			_, err = services.TurnBoundary(ctx, directory, workflow.ExecutionObservation{Kind: workflow.ExecutionTurnStarted, TurnID: next, RetryOf: prior})
			started = err == nil
			return err
		}
		response, err = s.prompt(nativeRetryPrompt("DSH", prior, failure.Error()))
		s.client.hooks.received = original
		if errors.Is(err, errNativeOutputClosed) {
			return nativeTurnTransportFailure(prior, err)
		}
		if !started && err == nil {
			return fmt.Errorf("DSH_BINDING: continuation returned without its original inbox claim")
		}
	}
	return s.endTurn(response)
}

func dshUnverifiedPromptError(err error) error {
	var malformed *modelOutputError
	if !errors.As(err, &malformed) {
		return err
	}
	return &blockedError{message: malformed.Error(), host: true}
}

// forEachSessionEvent streams this session's evidence events one line at a
// time, rejecting mixed-session evidence.
// Only one decoded line is alive at a time: session evidence reaches tens
// of megabytes on a long turn, and the whole turn is never held in memory.
func forEachSessionEvent(directory string, identity any, handle func(record map[string]any) error) error {
	return forEachEventLine(filepath.Join(directory, nativeSessionEventsFile), func(path, line string) error {
		value, err := decodeNativeJSON([]byte(line))
		if err != nil {
			return fmt.Errorf("invalid JSON in %s: %w", path, err)
		}
		record, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("invalid event record in %s: not a JSON object", path)
		}
		if !proofcodec.ValuesEqual(record["sessionId"], identity) {
			return &blockedError{message: "BINDING: mixed session evidence"}
		}
		return handle(record)
	})
}
