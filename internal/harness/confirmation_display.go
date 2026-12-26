package harness

import (
	"fmt"
	"strings"

	"formal-gates/internal/jsondoc"
)

// ConfirmationMessage states the decision and the operation it permits.
func (candidate NativeAnswerCandidate) ConfirmationMessage() string {
	record := candidate.Pending
	decision := "取消"
	if !candidate.Selection.Cancel {
		choice := candidate.Selection.Choice
		option, _ := nativeOption(record["options"], choice)
		decision = jsondoc.Text(nativeOptionLabel(option, choice))
	}
	request := "提交权限决定「" + decision + "」（请求 " + strings.Join(strings.Fields(fmt.Sprint(record["request_id"])), " ") + "）"
	projection, err := readNativeInteractionProjection(candidate.Directory, record)
	if err != nil {
		return request
	}
	operation := nativePermissionOperation(candidate.Directory, record, projection.operation)
	tool := nativePermissionField(operation, "title", "name", "toolName", "tool_name", "kind")
	var action string
	for _, input := range []any{operation, operation["rawInput"], operation["input"]} {
		action = nativePermissionField(input, "command", "file_path", "filePath", "path", "url")
		if action != "" {
			break
		}
	}
	if action == "" && record["reason"] != nil {
		action = strings.TrimSpace(nativeSelectionString(projection.summary))
	}
	if tool == "" && action == "" {
		tool = nativePermissionField(operation, "toolCallId", "tool_use_id")
	}
	parts := []string{request}
	if tool != "" && tool != action {
		parts = append(parts, confirmationExcerpt(tool, 48))
	}
	if action != "" {
		parts = append(parts, confirmationExcerpt(action, 144))
	}
	return strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ").Replace(strings.Join(parts, " · "))
}

func nativePermissionField(input any, keys ...string) string {
	for _, key := range keys {
		if text := strings.TrimSpace(nativeSelectionString(jsondoc.Get(input, key))); text != "" {
			return text
		}
	}
	return ""
}

func confirmationExcerpt(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	if limit < 5 {
		return "…"
	}
	head := (limit - 3) / 2
	return string(runes[:head]) + " … " + string(runes[len(runes)-(limit-3-head):])
}
