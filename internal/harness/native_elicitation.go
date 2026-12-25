package harness

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	proofcodec "formal-gates/internal/harness/proof"
)

func nativeElicitationProjection(map[string]any) nativeInteractionProjection {
	return nativeInteractionProjection{form: true}
}

// ACP and MCP form elicitations return the same original action/content body.
func nativeElicitationReply(params map[string]any, choice nativeAnswerChoice) (map[string]any, error) {
	action := choice.OptionID
	if choice.Cancel {
		action = "cancel"
	}
	if action != "accept" && action != "decline" && action != "cancel" {
		return nil, &blockedError{message: "NATIVE_INTERACTION: elicitation action was not offered"}
	}
	result := map[string]any{"action": action}
	if action == "accept" {
		if params["mode"] != "url" && choice.Answers == nil {
			return nil, &blockedError{message: "NATIVE_INPUT: elicitation needs structured content"}
		}
		result["content"] = choice.Answers
	}
	return map[string]any{"result": result}, nil
}

func nativeElicitationMessage(record map[string]any) string {
	parts := []string{textOf(record["message"])}
	for _, key := range []string{"title", "description"} {
		if value, _ := getOf(record["requestedSchema"], key).(string); value != "" {
			parts = append(parts, value)
		}
	}
	return strings.Join(parts, "\n\n")
}

// FormOptions preserves enum values and titled const values in one codec.
// Arrays use their original items.enum or items.anyOf options.
func FormOptions(property map[string]any) []any {
	key := "oneOf"
	if property["type"] == "array" {
		property, key = objectOrEmpty(property["items"]), "anyOf"
	}
	options := []any{}
	for _, entry := range listOf(property[key]) {
		options = append(options, map[string]any{"value": getOf(entry, "const"), "label": getOrOf(entry, "title", getOf(entry, "const")), "description": getOf(entry, "description")})
	}
	if len(options) != 0 {
		return options
	}
	labels := nativeStringValues(property["enumNames"], "")
	values := listOf(property["enum"])
	if values == nil {
		for _, value := range nativeStringValues(property["enum"], "") {
			values = append(values, value)
		}
	}
	for i, value := range values {
		label := value
		if i < len(labels) {
			label = labels[i]
		}
		options = append(options, map[string]any{"value": value, "label": label})
	}
	return options
}

func readNativeElicitationForm(record map[string]any, projection nativeInteractionProjection, callback func(any) error) (nativeSelection, error) {
	switch record["mode"] {
	case nil, "form":
	case "url":
		return nativeSelection{}, fmt.Errorf("native URL elicitation requires its original host interaction; the question remains pending")
	default:
		return nativeSelection{}, fmt.Errorf("unsupported native elicitation mode")
	}
	selection, err := nativeFormActionSelection(record, projection, "accept")
	if err != nil {
		return nativeSelection{}, err
	}
	names := nativeFormFields(record)
	schema := objectOrEmpty(record["requestedSchema"])
	properties := objectOrEmpty(schema["properties"])
	logicalRequired := nativeStringValues(schema["required"], "")
	message := nativeElicitationMessage(record)
	displayed := map[string]any{}
	required := []string{}
	arrayFields := map[string][]string{}
	for _, name := range names {
		property := objectOrEmpty(properties[name])
		options := FormOptions(property)
		if property["type"] == "array" {
			if len(options) == 0 {
				return nativeSelection{}, fmt.Errorf("native array form requires original enum options")
			}
			title := textOf(getOrOf(property, "title", name))
			if description, _ := property["description"].(string); description != "" {
				message += "\n\n" + title + "\n" + description
			}
			for i, option := range options {
				key := name + "_option_" + strconv.Itoa(i+1)
				for _, exists := properties[key]; exists; _, exists = properties[key] {
					key += "_"
				}
				field := map[string]any{"type": "boolean", "title": title + " — " + textOf(getOf(option, "label"))}
				if description, ok := getOf(option, "description").(string); ok {
					field["description"] = description
				}
				displayed[key] = field
				arrayFields[name] = append(arrayFields[name], key)
			}
			continue
		}
		var field map[string]any
		if len(options) != 0 {
			field = nativeOrdinalProperty(options)
		} else {
			switch property["type"] {
			case "string", "boolean", "integer", "number":
			default:
				return nativeSelection{}, fmt.Errorf("unsupported native form field type %v", property["type"])
			}
			field = maps.Clone(property)
		}
		field["title"] = getOrOf(property, "title", name)
		if description, ok := property["description"].(string); ok {
			field["description"] = description
		}
		displayed[name] = field
		if slices.Contains(logicalRequired, name) {
			required = append(required, name)
		}
	}
	answer, err := readNativeRelayForm(callback, message, displayed, required)
	if err != nil {
		return nativeSelection{}, err
	}
	selection.Values = make([]any, len(names))
	for i, name := range names {
		if keys := arrayFields[name]; len(keys) != 0 {
			selection.Values[i], err = nativeElicitationArraySelection(keys, answer, slices.Contains(logicalRequired, name))
		} else if raw, present := answer[name]; present {
			selection.Values[i], err = nativeElicitationScalarSelection(objectOrEmpty(properties[name]), raw)
		}
		if err != nil {
			return nativeSelection{}, err
		}
	}
	return selection, nil
}

func nativeElicitationScalarSelection(property map[string]any, raw json.RawMessage) (any, error) {
	if choices := FormOptions(property); len(choices) != 0 {
		position, err := nativeOrdinal(raw, len(choices))
		if err != nil {
			return nil, err
		}
		return map[string]any{"choice": position}, nil
	}
	text := string(raw)
	if property["type"] == "string" {
		if err := json.Unmarshal(raw, &text); err != nil {
			return nil, err
		}
	}
	return nativeFormValue(property, text)
}

func nativeElicitationArraySelection(keys []string, answer map[string]json.RawMessage, required bool) (any, error) {
	choices := []any{}
	present := false
	for i, key := range keys {
		if raw, offered := answer[key]; offered {
			present = true
			var selected bool
			if err := json.Unmarshal(raw, &selected); err != nil {
				return nil, err
			}
			if selected {
				choices = append(choices, i+1)
			}
		}
	}
	if !required && !present {
		return nil, nil
	}
	return map[string]any{"choices": choices}, nil
}

func nativeFormSelectedValue(property map[string]any, selection any) (any, error) {
	options := FormOptions(property)
	if len(options) == 0 {
		return selection, nil
	}
	positions := []any{getOf(selection, "choice")}
	multiple := property["type"] == "array"
	if multiple {
		var ok bool
		positions, ok = getOf(selection, "choices").([]any)
		if !ok {
			return nil, fmt.Errorf("form enum selects displayed numeric choices")
		}
	}
	if len(objectOrEmpty(selection)) != 1 {
		return nil, fmt.Errorf("form enum selects a displayed numeric choice")
	}
	values := []any{}
	seen := map[int]bool{}
	for _, raw := range positions {
		position := intOf(raw)
		switch number := raw.(type) {
		case int:
			position = number
		case float64:
			position = int(number)
		}
		if !proofcodec.ValuesEqual(raw, position) || position < 1 || position > len(options) || seen[position] {
			return nil, fmt.Errorf("form enum selects a displayed numeric choice")
		}
		seen[position] = true
		values = append(values, getOf(options[position-1], "value"))
	}
	if multiple {
		for _, constraint := range []string{"minItems", "maxItems"} {
			if bound, present := property[constraint]; present && bound != nil {
				limit, _ := strconv.ParseFloat(textOf(bound), 64)
				if constraint == "minItems" && float64(len(values)) < limit || constraint == "maxItems" && float64(len(values)) > limit {
					return nil, fmt.Errorf("native form selection violates %s", constraint)
				}
			}
		}
		return values, nil
	}
	return values[0], nil
}
