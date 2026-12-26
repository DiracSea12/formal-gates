package harness

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

func zcodeTurnJournal(directory string, binding any) ([]*zcodeTurnEvidence, error) {
	identity, input := jsondoc.Get(binding, "sessionId"), jsondoc.Get(binding, "inputId")
	if nativeSelectionString(identity) == "" || nativeSelectionString(input) == "" {
		return nil, &blockedError{message: "ZCODE_BINDING: missing original session or input"}
	}
	previous := nativeSelectionString(jsondoc.Get(binding, "previousTurn"))
	var turns []*zcodeTurnEvidence
	var current *zcodeTurnEvidence
	var pending any
	seen := map[string]bool{previous: true}
	err := forEachNativeEvent(directory, func(frame any) error {
		request := jsondoc.Get(frame, "request")
		if jsondoc.Get(request, "method") == "session/send" {
			params := jsondoc.Get(request, "params")
			id := nativeSelectionString(jsondoc.Get(params, "inputId"))
			if pending != nil || id == "" || jsondoc.Get(params, "sessionId") != identity || jsondoc.Get(request, "id") == nil {
				return &blockedError{message: "ZCODE_BINDING: original input request differs"}
			}
			if current == nil {
				if id != input {
					return &blockedError{message: "ZCODE_BINDING: first input differs from its original binding"}
				}
			} else {
				previous = nativeSelectionString(current.turn)
				if !current.released || previous == "" || id != zcodeRetryInput(directory, previous) {
					return &blockedError{message: "ZCODE_BINDING: new input does not follow the original released turn"}
				}
			}
			current = newZcodeTurnEvidence(identity, id, nil)
			current.previousTurn = previous
			current.content, _ = jsondoc.Get(params, "content").(string)
			pending = jsondoc.Get(request, "id")
			turns = append(turns, current)
			return nil
		}
		if pending != nil && jsondoc.ValuesEqual(jsondoc.Get(frame, "id"), pending) && !isLiveMethod(jsondoc.Get(frame, "method")) {
			current.accept(jsondoc.Get(frame, "result"))
			pending = nil
			return nil
		}
		event := zcodeRootEvent(frame, identity)
		if event == nil || current == nil {
			return nil
		}
		started := current.turn != ""
		if err := current.observe(event); err != nil {
			return err
		}
		if id := nativeSelectionString(current.turn); !started && id != "" {
			if seen[id] {
				return &blockedError{message: "ZCODE_BINDING: original execution repeated a native turn"}
			}
			seen[id] = true
		}
		return nil
	})
	if err == nil && current == nil {
		err = &blockedError{message: "ZCODE_BINDING: original input request is missing"}
	}
	return turns, err
}

func zcodeIssuedTurnJournal(directory, identity string, request any) ([]*zcodeTurnEvidence, error) {
	binding, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return nil, err
	}
	if jsondoc.Get(binding, "sessionId") != identity {
		return nil, &blockedError{message: "ZCODE_BINDING: turn journal differs from the original session"}
	}
	turns, err := zcodeTurnJournal(directory, binding)
	if err != nil {
		return nil, err
	}
	if jsondoc.Get(request, "engine") != nil && turns[0].content != jsondoc.Get(request, "prompt") {
		return nil, &blockedError{message: "ZCODE_BINDING: original input differs from the issued execution"}
	}
	return turns, nil
}

func zcodeObservedTurn(directory string, binding any) (*zcodeTurnEvidence, error) {
	turns, err := zcodeTurnJournal(directory, binding)
	if err != nil {
		return nil, err
	}
	return turns[len(turns)-1], nil
}

func zcodeRetryInput(directory, previous string) string {
	return "formal-gates-" + filepath.Base(directory) + "-" + previous
}

func zcodeSemanticTurn(directory string, turn *zcodeTurnEvidence) (string, error) {
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return "", err
	}
	if jsondoc.Get(request, "engine") == nil {
		return "", nil
	}
	if turn.ack == nil {
		return "", &blockedError{message: "ZCODE_BINDING: original input was not acknowledged"}
	}
	return nativeSelectionString(turn.turn), nil
}

func zcodeTurnFailure(directory string, turn *zcodeTurnEvidence, services ExecutionServices) error {
	err := turn.terminalError()
	turnID, proofErr := zcodeSemanticTurn(directory, turn)
	if proofErr != nil {
		return proofErr
	}
	if turnID == "" {
		return err
	}
	if err == nil {
		_, err = submittedToolFacts(directory, turnID, services)
		if errors.Is(err, ErrSemanticSubmissionMissing) {
			return &nativeTurnError{turnID: turnID, err: err, failureClass: definition.FailureAgentRecoverable}
		}
		return err
	}
	var malformed *modelOutputError
	if errors.As(err, &malformed) {
		return &nativeTurnError{turnID: turnID, err: malformed, failureClass: definition.FailureAgentRecoverable}
	}
	if jsondoc.Get(turn.end, "type") == "turn.failed" && zcodeExternalFailure(jsondoc.Get(jsondoc.Get(turn.end, "payload"), "error")) {
		return &nativeTurnError{turnID: turnID, err: err, failureClass: definition.FailureTransientEngine}
	}
	return err
}

func zcodeExternalFailure(failure any) bool {
	attribution := jsondoc.Get(failure, "attribution")
	status, ok := zcodeRevision(jsondoc.Get(attribution, "statusCode"))
	if jsondoc.Get(attribution, "source") == "provider" && ok {
		return (status == 401 || status == 403) && jsondoc.Get(attribution, "reason") == "auth_failed" ||
			status == 429 || status >= 500 && status <= 599
	}
	return jsondoc.Get(attribution, "source") == "network" && nativeSelectionString(jsondoc.Get(attribution, "reason")) != ""
}

func zcodeReadTurn(operation workflow.ExecutionOperation, fact workflow.ExecutionObservation, services ExecutionServices) (workflow.ExecutionObservation, error) {
	directory := operation.Directory
	identity, err := runnerStartEvidence(host.ZCode, directory)
	if err != nil {
		return fact, err
	}
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return fact, err
	}
	turns, err := zcodeIssuedTurnJournal(directory, identity, request)
	if err != nil {
		return fact, err
	}
	for index, turn := range turns {
		if turn.ack == nil || turn.turn != fact.TurnID {
			continue
		}
		verified := workflow.ExecutionObservation{Kind: fact.Kind, TurnID: fact.TurnID, Source: filepath.Join(directory, "native-events.jsonl")}
		if fact.Kind == workflow.ExecutionTurnStarted && index > 0 {
			previous := turns[index-1]
			var failure *nativeTurnError
			if errors.As(zcodeTurnFailure(directory, previous, services), &failure) && turn.content == nativeRetryPrompt("ZCode", failure.turnID, failure.Error()) {
				verified.RetryOf = failure.turnID
				return verified, nil
			}
		}
		if fact.Kind == workflow.ExecutionTurnFailed && turn.released {
			var failure *nativeTurnError
			if errors.As(zcodeTurnFailure(directory, turn, services), &failure) {
				verified.FailureClass, verified.Reason = failure.failureClass, failure.Error()
				return verified, nil
			}
		}
	}
	return fact, &blockedError{message: "ZCODE_BINDING: original acknowledged native turn evidence is unavailable"}
}

func zcodeToolTurn(directory string, metadata json.RawMessage, expectedTurn string) (string, error) {
	turn, _, err := zcodeToolScope(directory, metadata, expectedTurn)
	return turn, err
}

func zcodeCommandToolCall(_ context.Context, directory, _ string, metadata, arguments json.RawMessage) (json.RawMessage, string, string, error) {
	turn, call, err := zcodeToolScope(directory, metadata, "")
	if err != nil {
		return nil, "", "", err
	}
	if turn == "" || strings.TrimSpace(call) == "" {
		return nil, "", "", &blockedError{message: "ZCODE_BINDING: command requires its original native call"}
	}
	return arguments, turn, call, nil
}

func zcodeToolScope(directory string, metadata json.RawMessage, expectedTurn string) (string, string, error) {
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil || jsondoc.Get(request, "engine") == nil {
		return "", "", err
	}
	params, err := jsondoc.Decode(metadata)
	if err != nil {
		return "", "", err
	}
	if scope, present := jsondoc.Entry(params, "com.zcode/request-context"); present {
		params = scope
	}
	identity, turnID := nativeSelectionString(jsondoc.Get(params, "session_id")), nativeSelectionString(jsondoc.Get(params, "turn_id"))
	if expectedTurn != "" && expectedTurn != turnID {
		return "", "", nil
	}
	workspace := nativeSelectionString(jsondoc.Get(request, "workspace"))
	actual, key := nativeSelectionString(jsondoc.Get(params, "workspace_path")), nativeSelectionString(jsondoc.Get(params, "workspace_key"))
	if turnID == "" || identity == "" || jsondoc.Get(params, "runtime_scope") != "main" ||
		!filepath.IsAbs(actual) || !filepath.IsAbs(key) || !vcs.SamePath(actual, workspace) || !vcs.SamePath(key, workspace) {
		return "", "", &blockedError{message: "ZCODE_BINDING: tool metadata differs from its original workspace and turn"}
	}
	binding, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return "", "", err
	}
	turns, err := zcodeTurnJournal(directory, binding)
	if err != nil {
		return "", "", err
	}
	for index, turn := range turns {
		if turn.ack != nil && turn.identity == identity && turn.turn == turnID &&
			(expectedTurn != "" || index == len(turns)-1 && turn.end == nil) {
			return turnID, nativeSelectionString(jsondoc.Get(params, "span_id")), nil
		}
	}
	return "", "", &blockedError{message: "ZCODE_BINDING: tool did not come from the original native turn"}
}

func (s *zcodeSession) runTurn(request any, services ExecutionServices) error {
	if err := s.sendTurn(request); err != nil {
		return err
	}
	managed := jsondoc.Get(request, "engine") != nil && services.TurnBoundary != nil
	ctx := context.Background()
	var previous string
	for {
		var onStart func() error
		if previous != "" {
			onStart = func() error {
				_, err := services.TurnBoundary(ctx, s.directory, workflow.ExecutionObservation{Kind: workflow.ExecutionTurnStarted, TurnID: jsondoc.Text(s.turn.turn), RetryOf: previous})
				return err
			}
		}
		if err := s.awaitTurn(onStart); err != nil {
			if previous != "" {
				return nativeTurnTransportFailure(previous, err)
			}
			return err
		}
		err := zcodeTurnFailure(s.directory, s.turn, services)
		var failure *nativeTurnError
		if !managed || !errors.As(err, &failure) {
			return err
		}
		if err := s.awaitTurnRelease(); err != nil {
			return nativeTurnTransportFailure(failure.turnID, err)
		}
		if err := s.client.client.awaitTurnContinuation(ctx, failure, services); err != nil {
			return err
		}
		previous = failure.turnID
		s.inputID = zcodeRetryInput(s.directory, previous)
		if err := s.sendInput(nativeRetryPrompt("ZCode", previous, failure.Error()), previous); err != nil {
			return err
		}
	}
}

func (s *zcodeSession) awaitTurnRelease() error {
	for !s.turn.released {
		if err := s.consumeTurnEvents(nil); err != nil {
			return err
		}
		if !s.turn.released {
			if _, err := s.client.client.receive(nil); err != nil {
				return err
			}
		}
	}
	return nil
}
