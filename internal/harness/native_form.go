package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
)

// FormChoiceText groups existing fields into one native question. The original
// properties remain the logical schema and the caller owns business validation.
// OptionFields explicitly lists the original boolean options of a multiple choice.
type FormChoiceText struct {
	Choice, Text string
	OptionFields []string
}

// FormReplyRequired preserves input that needs another user decision.
type FormReplyRequired struct{ Problem string }

func (e *FormReplyRequired) Error() string { return e.Problem }

func (f *Form) choiceTextFields() (map[string]any, map[string]any, []string, error) {
	properties, ok := f.RequestedSchema["properties"].(map[string]any)
	if !ok || f.ChoiceText.Choice == f.ChoiceText.Text {
		return nil, nil, nil, fmt.Errorf("native question requires distinct original choice and text fields")
	}
	choice, _ := properties[f.ChoiceText.Choice].(map[string]any)
	text, _ := properties[f.ChoiceText.Text].(map[string]any)
	if len(f.ChoiceText.OptionFields) > 0 {
		labels := []string{}
		for _, name := range f.ChoiceText.OptionFields {
			option, _ := properties[name].(map[string]any)
			if name == f.ChoiceText.Text || option["type"] != "boolean" {
				return nil, nil, nil, fmt.Errorf("native question requires original boolean option fields")
			}
			title, _ := option["title"].(string)
			labels = append(labels, title)
		}
		choice = map[string]any{"type": "array", "title": "Choice", "enum": f.ChoiceText.OptionFields, "enumNames": labels}
	}
	options, _ := choice["enum"].([]string)
	if (choice["type"] != "string" && choice["type"] != "array") || text["type"] != "string" || len(options) == 0 {
		return nil, nil, nil, fmt.Errorf("native question requires original choices and text")
	}
	return properties, choice, options, nil
}

// Suggestion identities belong to the transport; ordinary option values and
// free text remain distinct. RawContent retains the original wire response.
func choiceTextOption(index int) string { return "\x00formal-gates-option:" + strconv.Itoa(index+1) }

func (f *Form) choiceTextSchema() (map[string]any, error) {
	properties, choice, options, err := f.choiceTextFields()
	if err != nil {
		return nil, err
	}
	suggestions := make([]map[string]any, len(options))
	labels, _ := choice["enumNames"].([]string)
	for i, option := range options {
		label := option
		if i < len(labels) {
			label = labels[i]
		}
		suggestions[i] = map[string]any{"const": choiceTextOption(i), "title": label}
	}
	fields := maps.Clone(properties)
	for _, name := range f.ChoiceText.OptionFields {
		delete(fields, name)
	}
	text := properties[f.ChoiceText.Text].(map[string]any)
	maximum := 1
	if len(f.ChoiceText.OptionFields) > 0 {
		maximum = len(options)
	}
	required, _ := f.RequestedSchema["required"].([]string)
	minimum := 0
	if len(f.ChoiceText.OptionFields) == 0 && slices.Contains(required, f.ChoiceText.Choice) {
		minimum = 1
	}
	field := map[string]any{"type": "array", "minItems": minimum, "maxItems": maximum + 1, "items": map[string]any{"type": "string", "x-openai-suggestions": suggestions}}
	if title, ok := choice["title"].(string); ok {
		field["title"] = title
	}
	if description, ok := text["description"].(string); ok {
		field["description"] = description
	}
	fields[f.ChoiceText.Choice] = field
	delete(fields, f.ChoiceText.Text)
	schema := maps.Clone(f.RequestedSchema)
	schema["properties"] = fields
	schema["required"] = slices.DeleteFunc(slices.Clone(required), func(name string) bool {
		return name == f.ChoiceText.Text || slices.Contains(f.ChoiceText.OptionFields, name)
	})
	return schema, nil
}

func (f *Form) decodeChoiceText() error {
	properties, _, options, err := f.choiceTextFields()
	if err != nil {
		return err
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal(f.RawContent, &values); err != nil {
		return err
	}
	reject := func(problem string) error { return &FormReplyRequired{Problem: problem} }
	for name := range values {
		if name == f.ChoiceText.Choice {
			continue
		}
		if _, offered := properties[name]; !offered || name == f.ChoiceText.Text || slices.Contains(f.ChoiceText.OptionFields, name) {
			return reject(fmt.Sprintf("本次响应含原生问题未提供的字段 %q，决定未提交", name))
		}
	}
	var entries []*string
	if err := json.Unmarshal(values[f.ChoiceText.Choice], &entries); err != nil || entries == nil {
		return reject("本次输入未提交：请回答本次原生问题，可在同页补充文字")
	}
	selected := make([]bool, len(options))
	comments := []string{}
	count := 0
	duplicate := false
	for _, entry := range entries {
		if entry == nil {
			return reject("本次输入未提交：补充文字和选择必须是文字值")
		}
		index := -1
		for i := range options {
			if *entry == choiceTextOption(i) {
				index = i
				break
			}
		}
		if index < 0 {
			comments = append(comments, *entry)
		} else {
			if selected[index] {
				duplicate = true
			}
			selected[index] = true
			count++
		}
	}
	// Logical fields are retained for the caller; RawContent is the entire wire answer.
	delete(values, f.ChoiceText.Choice)
	multiple := len(f.ChoiceText.OptionFields) > 0
	for i, picked := range selected {
		if !picked {
			continue
		}
		if multiple {
			values[options[i]] = json.RawMessage("true")
		} else if count == 1 {
			values[f.ChoiceText.Choice], _ = json.Marshal(options[i])
		}
	}
	if len(comments) == 1 {
		values[f.ChoiceText.Text], _ = json.Marshal(comments[0])
	}
	f.Content, err = json.Marshal(values)
	if err != nil {
		return err
	}
	required, _ := f.RequestedSchema["required"].([]string)
	if duplicate || !multiple && count > 1 || len(comments) > 1 || !multiple && slices.Contains(required, f.ChoiceText.Choice) && count == 0 {
		return reject("本次输入尚未采纳：请按本次问题选择原选项；补充文字与原回复已保留")
	}
	return nil
}

// Reject keeps business validation separate from native input adaptation.
func (f *Form) Reject(problem string) error {
	if len(f.RawContent) != 0 {
		return &FormReplyRequired{Problem: problem}
	}
	return errors.New(problem)
}
