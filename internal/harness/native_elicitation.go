package harness

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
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
	parts := []string{jsondoc.Text(record["message"])}
	for _, key := range []string{"title", "description"} {
		if value, _ := jsondoc.Get(record["requestedSchema"], key).(string); value != "" {
			parts = append(parts, value)
		}
	}
	return strings.Join(parts, "\n\n")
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
	schema := jsondoc.Object(record["requestedSchema"])
	properties := jsondoc.Object(schema["properties"])
	logicalRequired := jsondoc.Strings(schema["required"], "")
	message := nativeElicitationMessage(record)
	displayed := map[string]any{}
	required := []string{}
	arrayFields := map[string][]string{}
	for _, name := range names {
		property := jsondoc.Object(properties[name])
		options := mcp.FormOptions(property)
		if property["type"] == "array" {
			if len(options) == 0 {
				return nativeSelection{}, fmt.Errorf("native array form requires original enum options")
			}
			title := jsondoc.Text(jsondoc.GetOr(property, "title", name))
			if description, _ := property["description"].(string); description != "" {
				message += "\n\n" + title + "\n" + description
			}
			for i, option := range options {
				key := name + "_option_" + strconv.Itoa(i+1)
				for _, exists := properties[key]; exists; _, exists = properties[key] {
					key += "_"
				}
				field := map[string]any{"type": "boolean", "title": title + " — " + jsondoc.Text(jsondoc.Get(option, "label"))}
				if description, ok := jsondoc.Get(option, "description").(string); ok {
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
		field["title"] = jsondoc.GetOr(property, "title", name)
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
			selection.Values[i], err = nativeElicitationScalarSelection(jsondoc.Object(properties[name]), raw)
		}
		if err != nil {
			return nativeSelection{}, err
		}
	}
	return selection, nil
}

func nativeElicitationScalarSelection(property map[string]any, raw json.RawMessage) (any, error) {
	if choices := mcp.FormOptions(property); len(choices) != 0 {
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
	return mcp.FormValue(property, text)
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
	options := mcp.FormOptions(property)
	if len(options) == 0 {
		return selection, nil
	}
	positions := []any{jsondoc.Get(selection, "choice")}
	multiple := property["type"] == "array"
	if multiple {
		var ok bool
		positions, ok = jsondoc.Get(selection, "choices").([]any)
		if !ok {
			return nil, fmt.Errorf("form enum selects displayed numeric choices")
		}
	}
	if len(jsondoc.Object(selection)) != 1 {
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
		if !jsondoc.ValuesEqual(raw, position) || position < 1 || position > len(options) || seen[position] {
			return nil, fmt.Errorf("form enum selects a displayed numeric choice")
		}
		seen[position] = true
		values = append(values, jsondoc.Get(options[position-1], "value"))
	}
	if multiple {
		for _, constraint := range []string{"minItems", "maxItems"} {
			if bound, present := property[constraint]; present && bound != nil {
				limit, _ := strconv.ParseFloat(jsondoc.Text(bound), 64)
				if constraint == "minItems" && float64(len(values)) < limit || constraint == "maxItems" && float64(len(values)) > limit {
					return nil, fmt.Errorf("native form selection violates %s", constraint)
				}
			}
		}
		return values, nil
	}
	return values[0], nil
}
