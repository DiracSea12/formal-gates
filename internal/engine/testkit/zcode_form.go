package testkit

import (
	"math"
	"slices"
	"strconv"
	"strings"
)

// ZCodeFormPage is one page of the form ZCode shows for an MCP elicitation.
type ZCodeFormPage struct {
	Header, Question string
	Options          []ZCodeFormOption
}

type ZCodeFormOption struct{ Value, Label string }

func (page ZCodeFormPage) Labels() []string {
	labels := make([]string, len(page.Options))
	for i, option := range page.Options {
		labels[i] = option.Label
	}
	return labels
}

const zcodeFreeText = "__zcode_free_text__"

// AnswerZCodeForm answers an elicitation as ZCode 0.18.4 does (functions
// readMcpElicitationFields, mcpElicitationQuestions and
// mcpElicitationContentFromAnswers of its zcode.cjs). reply returns the label it
// clicks or the text it types, and an action other than accept to leave the
// form. ZCode keeps an unanswered page out of the content.
func AnswerZCodeForm(params map[string]any, reply func(ZCodeFormPage) (answer, action string)) map[string]any {
	schema, _ := params["requestedSchema"].(map[string]any)
	properties, _ := schema["properties"].(map[string]any)
	names := make([]string, 0, len(properties))
	for name := range properties {
		names = append(names, name)
	}
	slices.Sort(names)
	content := map[string]any{}
	for _, name := range names {
		field, _ := properties[name].(map[string]any)
		kind := zcodeFieldType(field)
		if kind == "" {
			continue
		}
		page := zcodePage(params["message"].(string), name, kind, field)
		answer, action := reply(page)
		if action != "" && action != "accept" {
			return map[string]any{"action": action}
		}
		if clicked := slices.Index(page.Labels(), answer); clicked >= 0 {
			answer = page.Options[clicked].Value
		}
		if answer == "" || answer == zcodeFreeText {
			continue
		}
		switch kind {
		case "boolean":
			content[name] = answer == "true" || strings.EqualFold(answer, "yes")
		case "number", "integer":
			if number, err := strconv.ParseFloat(answer, 64); err == nil {
				if kind == "integer" {
					number = math.Trunc(number)
				}
				content[name] = number
			}
		default:
			content[name] = answer
		}
	}
	return map[string]any{"action": "accept", "content": content}
}

func zcodeFieldType(field map[string]any) string {
	if _, ok := field["enum"].([]any); ok {
		return "enum"
	}
	switch kind, _ := field["type"].(string); kind {
	case "number", "integer", "boolean", "string":
		return kind
	}
	return ""
}

func zcodePage(message, name, kind string, field map[string]any) ZCodeFormPage {
	title, titled := field["title"].(string)
	if !titled {
		title = name
	}
	question, described := field["description"].(string)
	if !described {
		question = message + "\n\n" + title
	}
	page := ZCodeFormPage{Header: title, Question: question}
	if kind == "boolean" {
		page.Options = []ZCodeFormOption{{"true", "Yes"}, {"false", "No"}}
		return page
	}
	names, _ := field["enumNames"].([]any)
	values, _ := field["enum"].([]any)
	for i, raw := range values {
		value, _ := raw.(string)
		option := ZCodeFormOption{Value: value, Label: value}
		if i < len(names) {
			option.Label, _ = names[i].(string)
		}
		page.Options = append(page.Options, option)
	}
	if len(page.Options) == 0 {
		page.Options = []ZCodeFormOption{{zcodeFreeText, "Type your answer"}}
	}
	return page
}
