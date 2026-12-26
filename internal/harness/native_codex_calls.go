package harness

import (
	"encoding/json"
	"fmt"
	"path/filepath"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

func codexNativeCalls(directory, identity string) ([]host.InvocationToolCall, error) {
	binding, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	if err != nil {
		return nil, err
	}
	turn, _ := jsondoc.Get(binding, "turnId").(string)
	if jsondoc.Get(binding, "threadId") != identity || turn == "" || jsondoc.Get(jsondoc.Get(binding, "turn_ack"), "id") != turn {
		return nil, fmt.Errorf("Codex tool source thread/turn differs from its original start")
	}
	calls := []host.InvocationToolCall{}
	byID := map[string]int{}
	_, _, err = readCodexTurnJournal(directory, binding, func(frame any, turns map[string]*codexTurnEvidence) error {
		if jsondoc.Get(frame, "method") != "item/completed" {
			return nil
		}
		params := jsondoc.Get(frame, "params")
		turn := jsondoc.Text(jsondoc.Get(params, "turnId"))
		if jsondoc.Get(params, "threadId") != identity || turns[turn] == nil {
			return nil
		}
		item := jsondoc.Object(jsondoc.Get(params, "item"))
		typeName, _ := item["type"].(string)
		id, _ := item["id"].(string)
		call := host.InvocationToolCall{Type: typeName, ItemID: id}
		var subject any
		switch typeName {
		case "commandExecution":
			subject = nativePickParams(item, "type", "id", "command", "cwd", "processId", "status", "commandActions", "aggregatedOutput", "exitCode", "durationMs", "source", "pluginId", "scriptPath")
			if command, provided := item["command"]; provided {
				body, err := json.Marshal(command)
				if err != nil {
					return err
				}
				call.Arguments = string(body)
			}
		case "mcpToolCall":
			call.Namespace, _ = item["server"].(string)
			call.Name, _ = item["tool"].(string)
			if arguments, provided := item["arguments"]; provided {
				body, err := json.Marshal(arguments)
				if err != nil {
					return err
				}
				call.Arguments = string(body)
			}
			subject = nativePickParams(item, "type", "id", "server", "tool", "arguments", "status", "result", "error", "durationMs")
		default:
			return nil
		}
		if id == "" {
			return fmt.Errorf("Codex completed tool has no original item identity")
		}
		call.Output, err = json.Marshal(map[string]any{"threadId": identity, "turnId": turn, "item": subject})
		if err != nil {
			return err
		}
		key := turn + "\x00" + id
		if prior, exists := byID[key]; exists {
			if !hostEvidenceEqual(calls[prior], call) {
				return fmt.Errorf("Codex completed tool identity has conflicting native facts")
			}
			return nil
		}
		byID[key] = len(calls)
		calls = append(calls, call)
		return nil
	})
	return calls, err
}
