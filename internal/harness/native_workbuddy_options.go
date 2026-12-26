package harness

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

var workbuddyPermissionModes = []string{"default", "acceptEdits", "bypassPermissions", "plan", "dontAsk", "auto"}

// workbuddyTokenCount is a positive integer the CLI's JavaScript represents exactly.
var workbuddyTokenCount = nativeOptionRange{1, 1<<53 - 1}

func workbuddyPermissionMode(request any) string {
	if mode := requestOption(request, "permission_mode"); mode != "" {
		return mode
	}
	return "default"
}

// workbuddyOptionConfig holds the selected options the CLI takes as session
// configuration, by its own names.
func workbuddyOptionConfig(request any) map[string]any {
	config := map[string]any{}
	for option, name := range map[string]string{"context_window": "contextWindow", "autoCompactWindow": "autoCompactWindow"} {
		if tokens, err := strconv.ParseInt(requestOption(request, option), 10, 64); err == nil {
			config[name] = tokens
		}
	}
	return config
}

func workbuddyContextOptions(catalogue *host.SelectionCatalogue, raw any) {
	for _, entry := range jsondoc.List(jsondoc.Get(raw, "rawModels")) {
		id := nativeSelectionString(jsondoc.Get(entry, "id"))
		for index := range catalogue.Models {
			model := &catalogue.Models[index]
			if model.Value != id {
				continue
			}
			if number, err := strconv.Atoi(jsondoc.Text(jsondoc.Get(entry, "maxInputTokens"))); err == nil {
				model.ContextTokens = number
			}
			if number, err := strconv.Atoi(jsondoc.Text(jsondoc.Get(entry, "maxOutputTokens"))); err == nil {
				model.OutputTokens = number
			}
			lengths := workbuddyContextLengths(entry)
			if len(lengths) < 2 {
				continue
			}
			option := host.SelectionOption{ID: "context_window", Label: "上下文预算（tokens）", Kind: "select"}
			current := jsondoc.Text(jsondoc.Get(jsondoc.Get(entry, "contextWindow"), "defaultLength"))
			if !slices.Contains(lengths, current) {
				current = lengths[0]
			}
			option.Current = current
			for _, length := range lengths {
				option.Choices = append(option.Choices, host.SelectionOptionValue{Value: length, Label: length})
			}
			model.Options = append(model.Options, option)
			if id == catalogue.Current.Model {
				if catalogue.Current.Options == nil {
					catalogue.Current.Options = map[string]string{}
				}
				catalogue.Current.Options[option.ID] = current
			}
		}
	}
	catalogue.Options = append(catalogue.Options, host.SelectionOption{ID: "autoCompactWindow", Label: "自动压缩窗口（tokens）", Kind: "integer"})
}

func workbuddyContextLengths(entry any) []string {
	lengths := []int64{}
	maximumValue, hasMaximum := jsondoc.Entry(entry, "maxInputTokens")
	maximum, _ := strconv.ParseInt(jsondoc.Text(maximumValue), 10, 64)
	for _, value := range jsondoc.List(jsondoc.Get(jsondoc.Get(entry, "contextWindow"), "supportedLengths")) {
		number, err := strconv.ParseInt(jsondoc.Text(value), 10, 64)
		if err == nil && number > 0 && number <= 9007199254740991 && (!hasMaximum || number <= maximum) && !slices.Contains(lengths, number) {
			lengths = append(lengths, number)
		}
	}
	sort.Slice(lengths, func(i, j int) bool { return lengths[i] < lengths[j] })
	result := []string{}
	for _, number := range lengths {
		result = append(result, strconv.FormatInt(number, 10))
	}
	return result
}

// The same print process receives configuration before its first user turn.
// The native acknowledgement is evidence of acceptance, not a settings readback.
func workbuddyPrepareInput(client *nativeClient, request any, directory, prompt string, _ map[string]any) error {
	continuation, err := workbuddyContinuationBinding(request)
	if err != nil {
		return err
	}
	if err := workbuddyConfigure(client, request, continuation.Session != ""); err != nil {
		return err
	}
	inputID := ""
	if continuation.Session != "" {
		inputID = continuation.requestID(request)
	}
	session := workbuddySessionIdentity(client)
	if session == "" {
		return fmt.Errorf("WORKBUDDY_CONFIG: exact native session identity is required")
	}
	return client.send(workbuddyInputFrame(prompt, session, inputID))
}

func workbuddyConfigure(client *nativeClient, request any, hasPrompt bool) error {
	config := workbuddyOptionConfig(request)
	fields := map[string]any{"capabilities": map[string]any{
		"askUserQuestion": true, "elicitation": map[string]any{"form": true},
	}}
	if hooks := workbuddyCommandHooks(request); hooks != nil {
		fields["hooks"] = hooks
	}
	if hasPrompt {
		fields["hasPrompt"] = true
	}
	initialized, err := nativeControlRequest(client, "initialize", fields)
	if err != nil {
		return err
	}
	if len(config) == 0 {
		return nil
	}
	if requested, ok := config["contextWindow"]; ok {
		raw, err := nativeControlRequest(client, "get_available_models")
		if err != nil {
			return err
		}
		model := nativeSelectionString(jsondoc.Get(request, "model"))
		if model == "" {
			model = nativeSelectionString(jsondoc.Get(initialized, "currentModelId"))
		}
		valid := false
		for _, entry := range jsondoc.List(jsondoc.Get(raw, "rawModels")) {
			lengths := workbuddyContextLengths(entry)
			if jsondoc.Get(entry, "id") == model && len(lengths) >= 2 && slices.Contains(lengths, fmt.Sprint(requested)) {
				valid = true
			}
		}
		if !valid {
			return fmt.Errorf("WORKBUDDY_CONFIG: selected model does not offer requested context_window")
		}
	}
	identity := workbuddySessionIdentity(client)
	if identity == "" {
		return fmt.Errorf("WORKBUDDY_CONFIG: exact native session identity is required")
	}
	control := map[string]any{"subtype": "set_config", "session_id": identity, "config": config}
	if err := client.send(map[string]any{"type": "control_request", "request_id": "workbuddy-options", "request": control}); err != nil {
		return err
	}
	frame, err := client.receive(nil)
	if err != nil {
		return err
	}
	response := jsondoc.Get(frame, "response")
	if jsondoc.Get(frame, "type") != "control_response" || jsondoc.Get(response, "request_id") != "workbuddy-options" {
		return fmt.Errorf("WORKBUDDY_CONFIG: unexpected native message before configuration acknowledgement")
	}
	if jsondoc.Get(jsondoc.Get(response, "response"), "session_id") != identity {
		return fmt.Errorf("WORKBUDDY_CONFIG: configuration acknowledgement has another session identity")
	}
	return workbuddyCheckOptionAcknowledgement(config, response)
}

func workbuddySessionIdentity(client *nativeClient) string {
	return workbuddyIdentity(client.cmd.Args)
}

func workbuddyIdentity(argv []string) string {
	for index, arg := range argv {
		if (arg == "--session-id" || arg == "--resume") && index+1 < len(argv) {
			return argv[index+1]
		}
	}
	return ""
}

func workbuddyInputFrame(prompt, session, inputID string) map[string]any {
	frame := map[string]any{"type": "user", "session_id": session, "message": map[string]any{"role": "user", "content": prompt}, "parent_tool_use_id": nil}
	if inputID != "" {
		frame["_meta"] = map[string]any{"codebuddy.ai/conversationRequestId": inputID}
	}
	return frame
}

func workbuddyCheckOptionAcknowledgement(config map[string]any, response any) error {
	if jsondoc.Get(response, "subtype") != "success" {
		return fmt.Errorf("WORKBUDDY_CONFIG: %s", jsondoc.Text(jsondoc.Get(response, "error")))
	}
	result := jsondoc.Get(response, "response")
	if nativeSelectionString(jsondoc.Get(result, "session_id")) == "" {
		return fmt.Errorf("WORKBUDDY_CONFIG: acknowledgement has no native session identity")
	}
	if len(jsondoc.Object(jsondoc.Get(result, "errors"))) > 0 {
		return fmt.Errorf("WORKBUDDY_CONFIG: native set_config rejected options: %s", jsondoc.Text(jsondoc.Get(result, "errors")))
	}
	for key, value := range config {
		if !jsondoc.ValuesEqual(jsondoc.Get(jsondoc.Get(result, "updated"), key), value) {
			return fmt.Errorf("WORKBUDDY_CONFIG: native did not acknowledge %s", key)
		}
	}
	return nil
}

func workbuddyVerifyOptionEvidence(directory string) error {
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		return err
	}
	continuation, err := workbuddyContinuationBinding(request)
	if err != nil {
		return err
	}
	config := workbuddyOptionConfig(request)
	if len(config) == 0 && continuation.Session == "" {
		return nil
	}
	var checkResume func(any) error
	if continuation.Session != "" {
		checkResume = workbuddyResumeFrames(request, continuation)
	}
	found := false
	acknowledgedIdentity := ""
	observedIdentity := ""
	err = forEachNativeEvent(directory, func(frame any) error {
		if jsondoc.Get(frame, "type") == nil && jsondoc.Get(jsondoc.Get(frame, "request"), "type") == "user" {
			checkResume = nil // WorkBuddy's acknowledged input journal verifies resumed turns.
		}
		if checkResume != nil {
			if err := checkResume(frame); err != nil {
				return err
			}
		}
		if len(config) == 0 {
			return nil
		}
		response := jsondoc.Get(frame, "response")
		if jsondoc.Get(frame, "type") == "system" && jsondoc.Get(frame, "subtype") == "init" && !streamSubagent(frame) {
			observedIdentity = nativeSelectionString(jsondoc.Get(frame, "session_id"))
		}
		if jsondoc.Get(frame, "type") == "control_response" && jsondoc.Get(response, "request_id") == "workbuddy-options" {
			if found {
				return fmt.Errorf("WORKBUDDY_CONFIG: duplicate configuration acknowledgement")
			}
			found = true
			acknowledgedIdentity = nativeSelectionString(jsondoc.Get(jsondoc.Get(response, "response"), "session_id"))
			return workbuddyCheckOptionAcknowledgement(config, response)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(config) != 0 && !found {
		return fmt.Errorf("WORKBUDDY_CONFIG: native configuration acknowledgement is missing")
	}
	if observedIdentity != "" && acknowledgedIdentity != observedIdentity {
		return fmt.Errorf("WORKBUDDY_CONFIG: acknowledged options belong to another native session")
	}
	return nil
}

func workbuddyCompressionCurrent(launch map[string]any, workspace string, environment map[string]string) (string, error) {
	cmd := nativeCommand(nativeArgv(launch, "config", "get", "autoCompactWindow"), workspace, environment)
	output, err := cmd.Output()
	if err != nil {
		if failure, ok := err.(*exec.ExitError); ok {
			return "", fmt.Errorf("WorkBuddy config get autoCompactWindow: %w: %s", err, string(failure.Stderr[:min(len(failure.Stderr), 8*1024)]))
		}
		return "", err
	}
	current := ""
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		value := strings.TrimSpace(line)
		if value == "" {
			continue
		}
		number, err := strconv.ParseInt(value, 10, 64)
		if err != nil || number <= 0 || number > 9007199254740991 {
			return "", fmt.Errorf("WORKBUDDY_CONFIG: invalid native autoCompactWindow value")
		}
		if current != "" && current != value {
			return "", fmt.Errorf("WORKBUDDY_CONFIG: inconsistent native autoCompactWindow values")
		}
		current = value
	}
	return current, nil
}
