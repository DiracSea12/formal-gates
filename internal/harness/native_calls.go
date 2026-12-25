package harness

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"

	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
)

func acpToolUpdate(params any) map[string]any {
	update := objectOrEmpty(getOf(params, "update"))
	switch update["sessionUpdate"] {
	case "tool_call", "tool_call_update", "tool_call_content_chunk":
		return update
	}
	return nil
}

// ACP tools carry partial updates. Retaining their ordered subject fields
// preserves earlier content without inventing a terminal tool state.
func acpNativeCalls(directory, identity string, identify func(any) (string, string), promptID ...any) ([]host.InvocationToolCall, error) {
	binding, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return nil, err
	}
	if getOf(binding, "sessionId") != identity {
		return nil, fmt.Errorf("ACP tool source session differs from its original start")
	}
	calls := []host.InvocationToolCall{}
	byID := map[string]int{}
	updates := [][]any{}
	active := len(promptID) == 0
	err = forEachNativeEvent(directory, func(frame any) error {
		if len(promptID) != 0 {
			request := getOf(frame, "request")
			if getOf(request, "method") == "session/prompt" {
				active = proofcodec.ValuesEqual(getOf(request, "id"), promptID[0])
			} else if getOf(frame, "method") == nil && proofcodec.ValuesEqual(getOf(frame, "id"), promptID[0]) {
				active = false
			}
		}
		if !active || getOf(frame, "method") != "session/update" {
			return nil
		}
		params := getOf(frame, "params")
		if getOf(params, "sessionId") != identity {
			return fmt.Errorf("ACP tool event has another session")
		}
		update := acpToolUpdate(params)
		if update == nil {
			return nil
		}
		id, _ := update["toolCallId"].(string)
		if id == "" {
			return fmt.Errorf("ACP tool event has no original call identity")
		}
		i, exists := byID[id]
		if !exists {
			i = len(calls)
			byID[id] = i
			calls = append(calls, host.InvocationToolCall{Type: "tool_call", CallID: id})
			updates = append(updates, nil)
		}
		call := &calls[i]
		if namespace, name := identify(update); name != "" {
			call.Namespace, call.Name = namespace, name
		}
		if input, provided := update["rawInput"]; provided {
			body, err := json.Marshal(input)
			if err != nil {
				return err
			}
			call.Arguments = string(body)
		}
		call.Private = call.Private || update["kind"] == "think"
		updates[i] = append(updates[i], map[string]any{"sessionId": identity, "update": nativePickParams(update, "sessionUpdate", "toolCallId", "name", "title", "kind", "status", "rawInput", "rawOutput", "content", "locations")})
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

// ACP may send a tool's operation in notifications before requesting
// permission. The exact request ends the span relevant to that decision.
func nativePermissionOperation(directory string, record, operation map[string]any) map[string]any {
	if record["method"] != acpPermissionInteraction.method || operation["title"] != nil && operation["rawInput"] != nil {
		return operation
	}
	id := nativeSelectionString(operation["toolCallId"])
	if id == "" {
		return operation
	}
	binding, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	session := nativeSelectionString(getOf(binding, "sessionId"))
	if err != nil || session == "" {
		return operation
	}
	observed := map[string]any{}
	err = forEachNativeEvent(directory, func(frame any) error {
		params := getOf(frame, "params")
		if getOf(params, "sessionId") != session {
			return nil
		}
		switch getOf(frame, "method") {
		case "session/update":
			if update := acpToolUpdate(params); update["toolCallId"] == id {
				maps.Copy(observed, nativePickParams(update, "name", "title", "kind", "rawInput"))
			}
		case acpPermissionInteraction.method:
			if frameID := getOf(frame, "id"); frameID != nil && nativeSerializeID(frameID) == record["request_id"] &&
				proofcodec.ValuesEqual(getOf(params, "toolCall"), record["toolCall"]) &&
				proofcodec.ValuesEqual(getOf(params, "options"), record["options"]) {
				return fs.SkipAll
			}
		}
		return nil
	})
	if err != fs.SkipAll {
		return operation
	}
	maps.Copy(observed, operation)
	return observed
}

func nativeWorkspaceMutation(action string) bool {
	switch action {
	case "replace", "copy-range", "create", "mkdir", "remove", "copy", "move", "executable":
		return true
	default:
		return false
	}
}

// Claude and WorkBuddy publish the same root tool_use/tool_result blocks.
// Message metadata and non-tool blocks are not tool result evidence.
func streamNativeCalls(directory, identity string) ([]host.InvocationToolCall, error) {
	binding, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return nil, err
	}
	if getOf(binding, "sessionId") != identity {
		return nil, fmt.Errorf("stream tool source session differs from its original start")
	}
	calls := []host.InvocationToolCall{}
	byID := map[string]int{}
	err = forEachNativeEvent(directory, func(frame any) error {
		if streamSubagent(frame) {
			return nil
		}
		typeName := getOf(frame, "type")
		if typeName != "assistant" && typeName != "user" {
			return nil
		}
		if getOf(frame, "session_id") != identity {
			return fmt.Errorf("stream tool event has another session")
		}
		content, err := json.Marshal(getOf(getOf(frame, "message"), "content"))
		if err != nil {
			return err
		}
		blocks, err := host.ClaudeToolBlocks(content)
		if err != nil {
			return err
		}
		for _, block := range blocks {
			if typeName == "assistant" && block.Type == "tool_use" {
				id, name := block.ID, block.Name
				if id == "" || name == "" {
					return fmt.Errorf("stream tool call has no original identity or name")
				}
				if _, exists := byID[id]; exists {
					return fmt.Errorf("stream tool call identity was repeated")
				}
				byID[id] = len(calls)
				calls = append(calls, host.InvocationToolCall{Type: "tool_use", CallID: id, Name: name, Arguments: string(block.Input)})
			}
			if typeName == "user" && block.Type == "tool_result" {
				id := block.ToolUseID
				i, found := byID[id]
				if !found {
					return fmt.Errorf("stream tool result has no original call")
				}
				calls[i].Output = block.Result
			}
		}
		return nil
	})
	return calls, err
}
