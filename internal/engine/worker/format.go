package worker

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

// RejectionLimit bounds the text that returns a submission to its worker, so
// that every host shows it whole.
const RejectionLimit = 8000

// entryPath names a submitted list item by its 1-based place and, when it
// selects an issued one, by the number published for it.
func entryPath(field string, index, original int) string {
	place := fmt.Sprintf("%s 第 %d 项", field, index+1)
	if original > 0 {
		place += fmt.Sprintf("（原编号 %d）", original)
	}
	return place
}

func numberList(numbers []int) string {
	return strings.Trim(strings.ReplaceAll(fmt.Sprint(numbers), " ", "、"), "[]")
}

func submittedEntry(field string, index int, item any) string {
	object, _ := item.(map[string]any)
	for _, selection := range []string{"entry", "case", "step", "reuse"} {
		if original, ok := object[selection].(float64); ok {
			return entryPath(field, index, int(original))
		}
	}
	return entryPath(field, index, 0)
}

// rejection reports all defects of one submission together. The formats that
// the worker needs for its correction stay whole; defects beyond the limit are counted.
func rejection(defects []string, formats ...string) error {
	if len(defects) == 0 {
		return nil
	}
	tail := ""
	if len(formats) > 0 {
		tail = "\n填写要求：\n" + strings.Join(formats, "\n")
	}
	const reserved = 100
	text, shown := "有以下问题，请一次改完后重新提交：", 0
	for _, defect := range defects {
		line := "\n" + defect
		if shown > 0 && utf8.RuneCountInString(text+line+tail) > RejectionLimit-reserved {
			break
		}
		text += line
		shown++
	}
	if rest := len(defects) - shown; rest > 0 {
		text += fmt.Sprintf("\n另有 %d 处同类问题没有列出。", rest)
	}
	return errors.New(text + tail)
}

// formatCheck compares a submission with the format published to its worker.
type formatCheck struct {
	defects []string
	formats []string
}

// CheckFormat reports every place where a submitted object differs from its
// published format. required and optional name the fields that apply this time.
func CheckFormat(format, submitted map[string]any, required, optional []string) error {
	properties, usable := format["properties"].(fields), fields{}
	for _, name := range slices.Concat(required, optional) {
		usable[name] = properties[name]
	}
	current := object(required, usable)
	current["description"] = format["description"]
	check := &formatCheck{}
	check.object("", "", current, submitted)
	return rejection(check.defects, check.formats...)
}

func (c *formatCheck) add(path, defect, note string) {
	c.defects = append(c.defects, path+"："+defect)
	c.note(note)
}

func (c *formatCheck) note(text string) {
	if !slices.Contains(c.formats, text) {
		c.formats = append(c.formats, text)
	}
}

// value checks one submitted value. path names it for the worker and place
// names its position in the format, which all items of a list share.
func (c *formatCheck) value(path, place string, format map[string]any, value any) {
	add := func(defect string) { c.add(path, defect, place+"："+describeFormat(format)) }
	accepted := matchingFormat(format, value)
	if accepted == nil {
		add("类型不对。")
		return
	}
	switch value := value.(type) {
	case string:
		if values, ok := accepted["enum"].([]string); ok && !slices.Contains(values, value) {
			add(fmt.Sprintf("不能填 %q。", value))
		}
		if accepted["minLength"] != nil && strings.TrimSpace(value) == "" {
			add("不能为空。")
		}
	case float64:
		if value < float64(accepted["minimum"].(int)) {
			add(fmt.Sprintf("不能填 %v。", value))
		}
	case []any:
		if entries, ok := accepted["prefixItems"].([]any); ok {
			if len(value) != len(entries) {
				add(fmt.Sprintf("须有 %d 项，收到 %d 项。", len(entries), len(value)))
				return
			}
			for index, item := range value {
				entry := entryPath(path, index, 0)
				c.value(entry, entry, entries[index].(map[string]any), item)
			}
			return
		}
		if accepted["minItems"] != nil && len(value) == 0 {
			add("不能为空。")
		}
		for index, item := range value {
			c.value(submittedEntry(path, index, item), place+" 每项", accepted["items"].(map[string]any), item)
		}
	case map[string]any:
		c.object(path, place, accepted, value)
	}
}

func (c *formatCheck) object(path, place string, format, submitted map[string]any) {
	properties := format["properties"].(fields)
	defects := len(c.defects)
	at, noteAt := "", ""
	if path != "" {
		at, noteAt = path+".", place+"."
	}
	missing := func(names []string) []string {
		return slices.DeleteFunc(slices.Clone(names), func(name string) bool {
			value, present := submitted[name]
			return value != nil || present && matchingFormat(properties[name].(map[string]any), nil) != nil
		})
	}
	required, _ := format["required"].([]string)
	required = missing(required)
	// A worker that began one of the field sets still owes the rest of it.
	begun := 0
	var rest []string
	for _, set := range fieldSets(format) {
		absent := missing(set)
		if len(absent) == 0 {
			begun, rest = len(set), nil
			break
		}
		if filled := len(set) - len(absent); filled > begun {
			begun, rest = filled, absent
		}
	}
	if begun == 0 && len(fieldSets(format)) > 0 {
		c.add(path, "缺少内容，要求里“至少填一组”的字段都没有填。", place+"："+describeFormat(format))
	}
	usable := strings.TrimSpace("可用字段 "+place) + "：" + strings.Join(sortedKeys(properties), "、")
	for _, name := range append(required, rest...) {
		c.note(usable)
		c.add(at+name, "缺少。", noteAt+name+"："+describeFormat(properties[name].(map[string]any)))
	}
	for _, name := range sortedKeys(submitted) {
		property, known := properties[name].(map[string]any)
		if known && submitted[name] != nil {
			c.value(at+name, noteAt+name, property, submitted[name])
		} else if !known && !Blank(submitted[name]) {
			c.add(at+name, "这里没有这个字段，请删除。", usable)
		}
	}
	if note, ok := format["description"].(string); ok && len(c.defects) > defects {
		c.note(note)
	}
}

// Blank reports a value that says nothing, whatever field carries it.
func Blank(value any) bool {
	switch value := value.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(value) == ""
	case []any:
		return len(value) == 0
	case map[string]any:
		return len(value) == 0
	}
	return false
}

// matchingFormat selects the alternative that takes this kind of value.
func matchingFormat(format map[string]any, value any) map[string]any {
	if format["type"] == nil {
		for _, alternative := range format["anyOf"].([]any) {
			if accepted := matchingFormat(alternative.(map[string]any), value); accepted != nil {
				return accepted
			}
		}
		return nil
	}
	matches := false
	switch value := value.(type) {
	case nil:
		matches = format["type"] == "null"
	case string:
		matches = format["type"] == "string"
	case bool:
		matches = format["type"] == "boolean"
	case float64:
		matches = format["type"] == "integer" && value == float64(int64(value))
	case []any:
		matches = format["type"] == "array"
	case map[string]any:
		matches = format["type"] == "object"
	}
	if !matches {
		return nil
	}
	return format
}

// fieldSets lists the field combinations of which an object needs any one.
func fieldSets(format map[string]any) [][]string {
	alternatives, _ := format["anyOf"].([]any)
	sets := [][]string{}
	for _, set := range alternatives {
		sets = append(sets, set.(map[string]any)["required"].([]string))
	}
	return sets
}

// describeEntries states the format of each place of a list, once when they share it.
func describeEntries(entries []any) string {
	descriptions := []string{}
	for _, entry := range entries {
		descriptions = append(descriptions, describeFormat(entry.(map[string]any)))
	}
	text := fmt.Sprintf("数组，按顺序共 %d 项，", len(entries))
	if len(slices.Compact(slices.Clone(descriptions))) == 1 {
		return text + "每项为" + descriptions[0]
	}
	for index := range descriptions {
		descriptions[index] = fmt.Sprintf("第 %d 项为%s", index+1, descriptions[index])
	}
	return text + strings.Join(descriptions, "；")
}

// describeFormat states a format in words, down to its innermost fields.
func describeFormat(format map[string]any) string {
	text := ""
	switch format["type"] {
	case nil:
		choices := []string{}
		for _, alternative := range format["anyOf"].([]any) {
			choices = append(choices, describeFormat(alternative.(map[string]any)))
		}
		text = strings.Join(choices, "，或")
	case "null":
		text = "填 null"
	case "boolean":
		text = "true 或 false"
	case "string":
		text = "文字"
		if values, ok := format["enum"].([]string); ok {
			text = "从 " + strings.Join(slices.DeleteFunc(slices.Clone(values), func(value string) bool { return value == "" }), "、") + " 中选一个"
		}
		if limit, ok := format["maxLength"].(int); ok {
			text += fmt.Sprintf("，最多 %d 字", limit)
		}
	case "integer":
		text = fmt.Sprintf("不小于 %v 的整数", format["minimum"])
	case "array":
		if entries, ok := format["prefixItems"].([]any); ok {
			text = describeEntries(entries)
			break
		}
		text = "数组，"
		if format["minItems"] != nil {
			text += "至少 1 项，"
		}
		text += "每项为" + describeFormat(format["items"].(map[string]any))
	case "object":
		properties := format["properties"].(fields)
		required, _ := format["required"].([]string)
		parts := []string{}
		for _, name := range sortedKeys(properties) {
			mark := ""
			if slices.Contains(required, name) {
				mark = "（必填）"
			}
			parts = append(parts, name+mark+"："+describeFormat(properties[name].(map[string]any)))
		}
		text = "对象 {" + strings.Join(parts, "；") + "}"
		choices := []string{}
		for _, set := range fieldSets(format) {
			choices = append(choices, strings.Join(set, "、"))
		}
		if len(choices) > 0 {
			text += "，至少填一组：" + strings.Join(choices, "；或 ")
		}
	}
	if description, ok := format["description"].(string); ok {
		text += "（" + strings.TrimSuffix(description, "。") + "）"
	}
	return text
}
