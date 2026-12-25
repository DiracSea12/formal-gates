package harness

import (
	"path/filepath"
	"strings"

	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/host"
)

func dshNativeCalls(directory, identity string) ([]host.InvocationToolCall, error) {
	return acpNativeCalls(directory, identity, dshNativeCallName)
}

func dshNativeCallName(update any) (string, string) {
	name, _ := getOf(update, "title").(string)
	if original, ok := getOf(update, "name").(string); ok {
		name = original
	}
	return host.DSHToolNamespace(name), name
}

func dshVerifiedFrozenWrite(directory, workspace string, receipt nativeToolFact) bool {
	source, err := readJSONFile(filepath.Join(directory, "native-source.json"))
	identity, _ := getOf(source, "sessionId").(string)
	if err != nil || identity == "" {
		return false
	}
	turns, _, _, err := dshAcknowledgedTurns(directory, identity, source)
	if err != nil {
		return false
	}
	turn := turns[len(turns)-1]
	if turn.promptID == nil || getOf(turn.end, "kind") != "completed" {
		return false
	}
	calls, err := acpNativeCalls(directory, identity, dshNativeCallName, turn.promptID)
	if err != nil {
		return false
	}
	return dshFrozenWriteInCalls(calls, workspace, receipt)
}

func dshFrozenWriteInCalls(calls []host.InvocationToolCall, workspace string, receipt nativeToolFact) bool {
	proved := false
	for _, call := range calls {
		args, _ := decodeNativeJSON([]byte(call.Arguments))
		target, _ := getOf(args, "file_path").(string)
		if target != "" && !filepath.IsAbs(target) {
			target = filepath.Join(workspace, target)
		}
		fileWrite := (call.Name == "edit" || call.Name == "write") && target != "" && vcs.SamePath(target, receipt.FrozenWrite.Target)
		if call.CallID == receipt.CallID {
			if !fileWrite && call.Name != nativeWorkspaceTool {
				return false
			}
			updates, err := decodeNativeJSON(call.Output)
			if err != nil {
				return false
			}
			for _, row := range listOf(updates) {
				update := getOf(row, "update")
				content := listOf(getOf(update, "content"))
				switch getOf(update, "status") {
				case "completed":
					proved = false
				case "failed":
					proved = false
					if len(content) != 1 {
						continue
					}
					text, _ := getOf(getOf(content[0], "content"), "text").(string)
					proved = strings.TrimSpace(text) == "Error: "+receipt.FrozenWrite.Error()
				}
			}
			continue
		}
		if proved && (fileWrite || call.Name == nativeWorkspaceTool && nativeWorkspaceMutation(textOf(getOf(args, "action")))) {
			return false
		}
	}
	return proved
}
