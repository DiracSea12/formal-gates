package harness

import (
	"encoding/json"
	"fmt"
	"path/filepath"

	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
)

func zcodeNativeCalls(directory, identity string) ([]host.InvocationToolCall, error) {
	binding, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return nil, err
	}
	inputID, _ := getOf(binding, "inputId").(string)
	if getOf(binding, "sessionId") != identity || inputID == "" {
		return nil, fmt.Errorf("ZCode tool source input/session differs from its original start")
	}
	turn, err := zcodeObservedTurn(directory, binding)
	if err != nil {
		return nil, err
	}
	if turn.end != nil {
		if err := turn.terminalError(); err != nil {
			return nil, err
		}
	}
	calls := []host.InvocationToolCall{}
	byID := map[string]int{}
	updates := [][]any{}
	lastSeq := int64(-1)
	err = forEachNativeEvent(directory, func(frame any) error {
		event := zcodeRootEvent(frame, identity)
		if event == nil || turn.turn == "" || !proofcodec.ValuesEqual(event["turnId"], turn.turn) {
			return nil
		}
		seq, ok := zcodeRevision(event["seq"])
		if !ok || seq <= lastSeq {
			return nil
		}
		lastSeq = seq
		payload := objectOrEmpty(event["payload"])
		streamed := event["type"] == "model.streaming" && payload["kind"] == "tool_call"
		if !streamed && event["type"] != "tool.updated" {
			return nil
		}
		if !streamed {
			switch payload["kind"] {
			case "scheduled", "started", "progress", "result", "error":
			default:
				return nil
			}
		}
		id, _ := payload["toolCallId"].(string)
		if id == "" {
			return fmt.Errorf("ZCode tool event has no original call identity")
		}
		i, exists := byID[id]
		if !exists {
			if !streamed && payload["kind"] != "scheduled" {
				return nil
			}
			i = len(calls)
			byID[id] = i
			calls = append(calls, host.InvocationToolCall{Type: "tool_call", CallID: id})
			updates = append(updates, nil)
		}
		call := &calls[i]
		if name, ok := payload["toolName"].(string); ok {
			call.Name = name
		}
		if input, provided := payload["input"]; provided {
			body, err := json.Marshal(input)
			if err != nil {
				return err
			}
			call.Arguments = string(body)
		}
		subject := nativePickParams(event, "sessionId", "turnId", "seq", "eventId", "type", "timestamp")
		subject["payload"] = nativePickParams(payload, "kind", "toolCallId", "toolName", "input", "inputOmitted", "inputRef", "inputByteLength", "status", "startedAt", "readOnly", "sideEffectScope", "progress", "result", "error", "duration")
		updates[i] = append(updates[i], subject)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i := range calls {
		calls[i].Output, err = json.Marshal(updates[i])
		if err != nil {
			return nil, err
		}
	}
	return calls, nil
}
