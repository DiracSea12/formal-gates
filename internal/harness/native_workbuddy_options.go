package harness

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"formal-gates/internal/host"
)

// WorkBuddy consumes contextWindow only when it is one of the selected model's
// supported lengths. The compression trigger is a separate CLI setting.
func workbuddyValidateOptions(request any) error {
	_, err := workbuddyOptionConfig(request)
	return err
}

func workbuddyOptionConfig(request any) (map[string]any, error) {
	body, err := json.Marshal(getOf(request, "options"))
	if err != nil {
		return nil, err
	}
	var options map[string]string
	if err = json.Unmarshal(body, &options); err != nil {
		return nil, fmt.Errorf("WORKBUDDY_CONFIG: options must contain string values: %w", err)
	}
	config := map[string]any{}
	for key, value := range options {
		nativeKey := key
		switch key {
		case "context_window":
			nativeKey = "contextWindow"
		case "autoCompactWindow":
		default:
			return nil, fmt.Errorf("WORKBUDDY_CONFIG: unsupported native option %s", key)
		}
		number, err := strconv.ParseInt(value, 10, 64)
		if err != nil || number <= 0 || number > 9007199254740991 {
			return nil, fmt.Errorf("WORKBUDDY_CONFIG: %s must be a positive safe integer", key)
		}
		config[nativeKey] = number
	}
	return config, nil
}

func workbuddyContextOptions(catalogue *host.SelectionCatalogue, raw any) {
	for _, entry := range listOf(getOf(raw, "rawModels")) {
		id := nativeSelectionString(getOf(entry, "id"))
		for index := range catalogue.Models {
			model := &catalogue.Models[index]
			if model.Value != id {
				continue
			}
			if number, err := strconv.Atoi(textOf(getOf(entry, "maxInputTokens"))); err == nil {
				model.ContextTokens = number
			}
			if number, err := strconv.Atoi(textOf(getOf(entry, "maxOutputTokens"))); err == nil {
				model.OutputTokens = number
			}
			lengths := workbuddyContextLengths(entry)
			if len(lengths) < 2 {
				continue
			}
			option := host.SelectionOption{ID: "context_window", Label: "上下文预算（tokens）", Kind: "select"}
			current := textOf(getOf(getOf(entry, "contextWindow"), "defaultLength"))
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
	maximumValue, hasMaximum := entryOf(entry, "maxInputTokens")
	maximum, _ := strconv.ParseInt(textOf(maximumValue), 10, 64)
	for _, value := range listOf(getOf(getOf(entry, "contextWindow"), "supportedLengths")) {
		number, err := strconv.ParseInt(textOf(value), 10, 64)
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
func workbuddyPrepareInput(client *nativeClient, request any, directory, prompt string) error {
	config, err := workbuddyOptionConfig(request)
	if err != nil {
		return err
	}
	if len(config) == 0 {
		return workbuddySendPrompt(client, prompt)
	}
	initialized, err := nativeControlRequest(client, "initialize")
	if err != nil {
		return err
	}
	if requested, ok := config["contextWindow"]; ok {
		raw, err := nativeControlRequest(client, "get_available_models")
		if err != nil {
			return err
		}
		model := nativeSelectionString(getOf(request, "model"))
		if model == "" {
			model = nativeSelectionString(getOf(initialized, "currentModelId"))
		}
		valid := false
		for _, entry := range listOf(getOf(raw, "rawModels")) {
			lengths := workbuddyContextLengths(entry)
			if getOf(entry, "id") == model && len(lengths) >= 2 && slices.Contains(lengths, fmt.Sprint(requested)) {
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
	for {
		frame, err := client.receive(nil)
		if err != nil {
			return err
		}
		response := getOf(frame, "response")
		if getOf(frame, "type") != "control_response" || getOf(response, "request_id") != "workbuddy-options" {
			return fmt.Errorf("WORKBUDDY_CONFIG: unexpected native message before configuration acknowledgement")
		}
		body, err := CanonicalJSON(frame)
		if err != nil {
			return err
		}
		events, err := os.OpenFile(filepath.Join(directory, "native-events.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = events.Write(append(body, '\n'))
		closeErr := events.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
		if getOf(getOf(response, "response"), "session_id") != identity {
			return fmt.Errorf("WORKBUDDY_CONFIG: configuration acknowledgement has another session identity")
		}
		if err := workbuddyCheckOptionAcknowledgement(config, response); err != nil {
			return err
		}
		break
	}
	return workbuddySendPrompt(client, prompt)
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

func workbuddySendPrompt(client *nativeClient, prompt string) error {
	identity := workbuddySessionIdentity(client)
	if identity == "" {
		return fmt.Errorf("WORKBUDDY_CONFIG: exact native session identity is required")
	}
	return client.send(map[string]any{"type": "user", "session_id": identity, "message": map[string]any{"role": "user", "content": prompt}, "parent_tool_use_id": nil})
}

func workbuddyCheckOptionAcknowledgement(config map[string]any, response any) error {
	if getOf(response, "subtype") != "success" {
		return fmt.Errorf("WORKBUDDY_CONFIG: %s", textOf(getOf(response, "error")))
	}
	result := getOf(response, "response")
	if nativeSelectionString(getOf(result, "session_id")) == "" {
		return fmt.Errorf("WORKBUDDY_CONFIG: acknowledgement has no native session identity")
	}
	if len(objectOrEmpty(getOf(result, "errors"))) > 0 {
		return fmt.Errorf("WORKBUDDY_CONFIG: native set_config rejected options: %s", textOf(getOf(result, "errors")))
	}
	for key, value := range config {
		if !valuesEqual(getOf(getOf(result, "updated"), key), value) {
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
	config, err := workbuddyOptionConfig(request)
	if err != nil || len(config) == 0 {
		return err
	}
	found := false
	acknowledgedIdentity := ""
	observedIdentity := nativeSelectionString(getOf(request, "identity"))
	err = forEachNativeEvent(directory, func(frame any) error {
		response := getOf(frame, "response")
		if getOf(frame, "type") == "system" && getOf(frame, "subtype") == "init" && !streamSubagent(frame) {
			observedIdentity = nativeSelectionString(getOf(frame, "session_id"))
		}
		if getOf(frame, "type") == "control_response" && getOf(response, "request_id") == "workbuddy-options" {
			if found {
				return fmt.Errorf("WORKBUDDY_CONFIG: duplicate configuration acknowledgement")
			}
			found = true
			acknowledgedIdentity = nativeSelectionString(getOf(getOf(response, "response"), "session_id"))
			return workbuddyCheckOptionAcknowledgement(config, response)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("WORKBUDDY_CONFIG: native configuration acknowledgement is missing")
	}
	if observedIdentity != "" && acknowledgedIdentity != observedIdentity {
		return fmt.Errorf("WORKBUDDY_CONFIG: acknowledged options belong to another native session")
	}
	return nil
}

func workbuddyCompressionCurrent(launch map[string]any, workspace string, environment map[string]string) (string, error) {
	argv := nativeArgv(launch, "config", "get", "autoCompactWindow")
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = workspace
	cmd.Env = nativeChildEnvironment(environment)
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
