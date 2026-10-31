package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// RelayNativeInteractions delivers responses from the requesting host directly
// to the original native jobs. A written answer still awaits job consumption.
func RelayNativeInteractions(run, confirmationSource string, permission, nativeForm func(any) error, nativeOperation func(NativeAnswerCandidate) (NativeAnswerReceipt, error)) (bool, error) {
	questions, err := nativeRunQuestions(run)
	if err != nil {
		return false, err
	}
	changed := false
	for _, held := range questions {
		if active, err := nativeRelayJobActive(held.Directory); err != nil {
			return changed, err
		} else if !active {
			continue
		}
		if _, err := os.Stat(nativeAnswerPath(held.Directory)); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			return changed, err
		}
		selection, isPermission, err := nativePermissionSelection(held.Record)
		if err != nil && !isPermission {
			return changed, err
		}
		var candidate nativeAnswerCandidate
		if isPermission {
			if err != nil {
				return changed, fmt.Errorf("HOST_PERMISSION_UNAVAILABLE: %w", err)
			}
			candidate, err = prepareNativeAnswer(held, selection)
			if err != nil {
				return changed, err
			}
			if permission == nil {
				if nativeOperation == nil {
					return changed, fmt.Errorf("HOST_PERMISSION_UNAVAILABLE: the current host has no request-specific permission channel; the original native question remains pending")
				}
				receipt, callErr := nativeOperation(candidate)
				if callErr != nil {
					return changed, callErr
				}
				if receipt.Status == "queued" || receipt.Status == "delivered" || receipt.Status == "observed" {
					changed = true
					continue
				}
				return changed, fmt.Errorf("NATIVE_ANSWER_UNACCEPTED: the native operation has no exact original answer receipt")
			}
			if err := permission(candidate); err != nil {
				return changed, err
			}
		} else {
			if nativeForm == nil {
				return changed, fmt.Errorf("NATIVE_CONFIRMATION_UNAVAILABLE: original native question remains pending")
			}
			selection, err = readNativeInteraction(held.Record, nativeForm)
			if err != nil {
				return changed, err
			}
			candidate, err = prepareNativeAnswer(held, selection)
			if err != nil {
				return changed, err
			}
		}
		if active, err := nativeRelayJobActive(held.Directory); err != nil {
			return changed, err
		} else if !active {
			return changed, fmt.Errorf("native invocation stopped while awaiting its host response; the original answer remains unsubmitted")
		}
		if err := submitNativeAnswer(candidate, confirmationSource); err != nil {
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

func nativeRelayJobActive(directory string) (bool, error) {
	if !NativeJobAlive(directory) {
		return false, nil
	}
	_, err := os.Stat(filepath.Join(directory, "exit.json"))
	if err == nil {
		return false, nil
	}
	if os.IsNotExist(err) {
		return true, nil
	}
	return false, err
}

func nativeOncePermissionOption(options any) (int, map[string]any) {
	for i, option := range listOf(options) {
		if getOf(option, "kind") == "allow_once" {
			return i + 1, objectOrEmpty(option)
		}
	}
	return 0, nil
}

func nativePermissionSelection(record map[string]any) (nativeSelection, bool, error) {
	position := 0
	switch record["method"] {
	case "session/request_permission":
		position, _ = nativeOncePermissionOption(record["options"])
	case zcodePermissionMethod:
		for i, option := range listOf(record["options"]) {
			if getOf(option, "kind") == "allow_once" && getOf(getOf(option, "response"), "decision") == "allow" {
				position = i + 1
				break
			}
		}
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval", "item/permissions/requestApproval", "can_use_tool":
		for i, option := range listOf(record["options"]) {
			if getOf(option, "decision") == "accept" {
				position = i + 1
				break
			}
		}
	default:
		return nativeSelection{}, false, nil
	}
	if position == 0 {
		return nativeSelection{}, true, fmt.Errorf("native permission has no original allow-once option; the question remains pending")
	}
	return nativeSelection{Choice: position}, true, nil
}

// A relayed label is cut to relayLabelLength, and a long option list shares
// relayLabelsTotal so it stays readable; forms ask for relayFieldsPerPage
// fields at a time.
const (
	relayLabelLength   = 80
	relayLabelsTotal   = 500
	relayFieldsPerPage = 3
)

func nativeOrdinalProperty(options []any) map[string]any {
	values, labels := []string{}, []string{}
	budget := relayLabelLength
	if len(options) > 0 && len(options)*budget > relayLabelsTotal {
		budget = relayLabelsTotal / len(options)
	}
	for i, option := range options {
		values = append(values, strconv.Itoa(i+1))
		label := getOf(option, "label")
		if label == nil {
			label = getOrOf(option, "name", getOrOf(option, "decision", getOrOf(option, "value", i+1)))
		}
		labels = append(labels, confirmationExcerpt(textOf(label), budget))
	}
	return map[string]any{"type": "string", "title": "Choice", "enum": values, "enumNames": labels}
}

// readNativeRelayForm asks for a native question's fields a few at a time; a
// choice with free text, or a question without fields, takes one page.
func readNativeRelayForm(callback func(any) error, message string, properties map[string]any, required []string, group *FormChoiceText) (map[string]json.RawMessage, error) {
	if group != nil || len(properties) == 0 {
		return readNativeRelayFormPage(callback, message, properties, required, group)
	}
	keys := slices.Sorted(maps.Keys(properties))
	answer := map[string]json.RawMessage{}
	for page := range slices.Chunk(keys, relayFieldsPerPage) {
		fields, needed := map[string]any{}, []string{}
		for _, name := range page {
			fields[name] = properties[name]
			if slices.Contains(required, name) {
				needed = append(needed, name)
			}
		}
		values, err := readNativeRelayFormPage(callback, message, fields, needed, nil)
		if err != nil {
			return nil, err
		}
		maps.Copy(answer, values)
	}
	return answer, nil
}

func readNativeRelayFormPage(callback func(any) error, message string, properties map[string]any, required []string, group *FormChoiceText) (map[string]json.RawMessage, error) {
	form := Form{Message: confirmationExcerpt(strings.Join(strings.Fields(message), " "), 300), RequestedSchema: map[string]any{"type": "object", "properties": properties, "required": required}, ChoiceText: group}
	if err := callback(&form); err != nil {
		return nil, err
	}
	var answer map[string]json.RawMessage
	if err := StrictDecode(form.Content, &answer); err != nil {
		return nil, err
	}
	if answer == nil {
		return nil, fmt.Errorf("native response requires original form content")
	}
	for name := range answer {
		if bytes.Equal(bytes.TrimSpace(answer[name]), []byte("null")) {
			return nil, fmt.Errorf("native response contains a null form value")
		}
		if _, ok := properties[name]; !ok {
			return nil, fmt.Errorf("native response contains an undeclared field %q", name)
		}
	}
	for _, name := range required {
		if len(answer[name]) == 0 {
			return nil, fmt.Errorf("native response omits required field %q", name)
		}
	}
	return answer, nil
}

func nativeOrdinal(raw json.RawMessage, count int) (int, error) {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return 0, fmt.Errorf("select an original displayed option")
	}
	position, err := strconv.Atoi(text)
	if err != nil || position < 1 || position > count || strconv.Itoa(position) != text {
		return 0, fmt.Errorf("select an original displayed option")
	}
	return position, nil
}

func readNativeInteraction(record map[string]any, callback func(any) error) (nativeSelection, error) {
	switch record["method"] {
	case "session/request_permission", zcodePermissionMethod, "item/commandExecution/requestApproval", "item/fileChange/requestApproval", "item/permissions/requestApproval", "can_use_tool":
		options := listOf(record["options"])
		if len(options) == 0 {
			return nativeSelection{}, fmt.Errorf("native permission has no original options")
		}
		answer, err := readNativeRelayForm(callback, textOf(record["summary"]), map[string]any{"choice": nativeOrdinalProperty(options)}, []string{"choice"}, nil)
		if err != nil {
			return nativeSelection{}, err
		}
		position, err := nativeOrdinal(answer["choice"], len(options))
		return nativeSelection{Choice: position}, err
	case "item/tool/requestUserInput", zcodeUserInputMethod:
		selection := nativeSelection{}
		questions := listOf(record["questions"])
		if len(questions) == 0 {
			return selection, fmt.Errorf("native input has no original questions")
		}
		for _, question := range questions {
			options := listOf(getOf(question, "options"))
			freeText := getOf(question, "options") == nil || getOf(question, "isOther") == true
			if record["method"] == zcodeUserInputMethod {
				freeText = len(options) == 0
			}
			multi := getOf(question, "multiSelect") == true
			properties := map[string]any{}
			required := []string{}
			var group *FormChoiceText
			if len(options) > 0 && freeText {
				group = &FormChoiceText{Choice: "choice", Text: "text"}
			}
			if len(options) > 0 {
				if multi {
					for i, option := range options {
						name := "option_" + strconv.Itoa(i+1)
						properties[name] = map[string]any{"type": "boolean", "title": confirmationExcerpt(textOf(getOf(option, "label")), relayLabelLength)}
						if group != nil {
							group.OptionFields = append(group.OptionFields, name)
						}
					}
				} else {
					properties["choice"] = nativeOrdinalProperty(options)
					if !freeText {
						required = append(required, "choice")
					}
				}
			}
			if freeText {
				properties["text"] = map[string]any{"type": "string", "title": "Answer"}
				if len(options) == 0 {
					required = append(required, "text")
				}
			}
			answer, err := readNativeRelayForm(callback, textOf(getOf(question, "question")), properties, required, group)
			if err != nil {
				return nativeSelection{}, err
			}
			response := nativeQuestionResponse{}
			if raw, ok := answer["choice"]; ok {
				position, err := nativeOrdinal(raw, len(options))
				if err != nil {
					return nativeSelection{}, err
				}
				response.Choices = append(response.Choices, position)
			}
			if multi {
				for i := range options {
					if raw, ok := answer["option_"+strconv.Itoa(i+1)]; ok {
						var selected bool
						if err := json.Unmarshal(raw, &selected); err != nil {
							return nativeSelection{}, err
						}
						if selected {
							response.Choices = append(response.Choices, i+1)
						}
					}
				}
			}
			if raw, ok := answer["text"]; ok {
				if err := json.Unmarshal(raw, &response.Text); err != nil {
					return nativeSelection{}, err
				}
			}
			selection.Responses = append(selection.Responses, response)
		}
		return selection, nil
	case "mcpServer/elicitation/request":
		if record["mode"] == "url" {
			return nativeSelection{}, fmt.Errorf("native URL elicitation requires its original host interaction; the question remains pending")
		}
		if record["mode"] != nil && record["mode"] != "form" {
			return nativeSelection{}, fmt.Errorf("unsupported native elicitation mode")
		}
		selection := nativeSelection{}
		for i, option := range listOf(record["options"]) {
			if getOf(option, "decision") == "accept" || getOf(option, "value") == "accept" {
				selection.Choice = i + 1
				break
			}
		}
		if selection.Choice == 0 {
			return nativeSelection{}, fmt.Errorf("native form has no original acceptance option")
		}
		fields := nativeFormFields(record)
		if len(fields) == 0 {
			if _, err := readNativeRelayForm(callback, textOf(record["message"]), map[string]any{}, []string{}, nil); err != nil {
				return nativeSelection{}, err
			}
		}
		for _, name := range fields {
			property := objectOrEmpty(getOf(getOf(getOf(record, "requestedSchema"), "properties"), name))
			var displayed map[string]any
			choices := listOf(property["enum"])
			if len(choices) > 0 {
				options := []any{}
				for _, value := range choices {
					options = append(options, map[string]any{"label": value})
				}
				displayed = nativeOrdinalProperty(options)
			} else {
				switch property["type"] {
				case "string", "boolean", "integer", "number":
				default:
					return nativeSelection{}, fmt.Errorf("unsupported native form field type %v", property["type"])
				}
				displayed = map[string]any{"type": property["type"], "title": confirmationExcerpt(textOf(getOrOf(property, "title", name)), relayLabelLength)}
			}
			answer, err := readNativeRelayForm(callback, textOf(record["message"]), map[string]any{"value": displayed}, []string{"value"}, nil)
			if err != nil {
				return nativeSelection{}, err
			}
			if len(choices) > 0 {
				position, err := nativeOrdinal(answer["value"], len(choices))
				if err != nil {
					return nativeSelection{}, err
				}
				selection.Values = append(selection.Values, map[string]any{"choice": position})
			} else {
				text := string(answer["value"])
				if property["type"] == "string" {
					if err := json.Unmarshal(answer["value"], &text); err != nil {
						return nativeSelection{}, err
					}
				}
				value, err := nativeFormValue(property, text)
				if err != nil {
					return nativeSelection{}, err
				}
				selection.Values = append(selection.Values, value)
			}
		}
		return selection, nil
	default:
		return nativeSelection{}, fmt.Errorf("unsupported native question method %v; the original question remains pending", record["method"])
	}
}
