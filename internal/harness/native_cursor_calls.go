package harness

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

func cursorNativeCalls(directory, identity string) ([]host.InvocationToolCall, error) {
	binding, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return nil, err
	}
	if jsondoc.Get(binding, "sessionId") != identity {
		return nil, fmt.Errorf("Cursor tool source session differs from its original start")
	}
	root, _, err := cursorToolSource(directory)
	if err != nil {
		return nil, err
	}
	calls := []host.InvocationToolCall{}
	byID := map[string]int{}
	updates := [][]any{}
	err = forEachNativeEvent(directory, func(frame any) error {
		if jsondoc.Get(frame, "type") != "tool_call" {
			return nil
		}
		if jsondoc.Get(frame, "session_id") != identity {
			return fmt.Errorf("Cursor tool event has another session")
		}
		id, _ := jsondoc.Get(frame, "call_id").(string)
		tool := jsondoc.Object(jsondoc.Get(frame, "tool_call"))
		if id == "" || tool["toolCallId"] != id {
			return fmt.Errorf("Cursor tool event identities differ")
		}
		i, exists := byID[id]
		if !exists {
			i = len(calls)
			byID[id] = i
			calls = append(calls, host.InvocationToolCall{Type: "tool_call", CallID: id})
			updates = append(updates, nil)
		}
		call := &calls[i]
		for kind, raw := range tool {
			if !strings.HasSuffix(kind, "ToolCall") {
				continue
			}
			branch := jsondoc.Object(raw)
			args, provided := jsondoc.Entry(branch, "args")
			if kind == "mcpToolCall" {
				if namespace, ok := jsondoc.Get(args, "serverIdentifier").(string); ok {
					call.Namespace = strings.TrimPrefix(namespace, cursorPluginQualifier(root))
				}
				if name, ok := jsondoc.Get(args, "toolName").(string); ok {
					call.Name = name
				}
				args, provided = jsondoc.Entry(args, "args")
			} else {
				call.Name = kind
			}
			if provided {
				body, err := json.Marshal(args)
				if err != nil {
					return err
				}
				call.Arguments = string(body)
			}
			updates[i] = append(updates[i], map[string]any{"session_id": identity, "call_id": id, "subtype": jsondoc.Get(frame, "subtype"), "tool_call": map[string]any{kind: nativePickParams(branch, "args", "result")}})
		}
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
