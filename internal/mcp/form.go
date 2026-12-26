package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/mattn/go-runewidth"

	"formal-gates/internal/jsondoc"
)

// Form collects input on the original requesting MCP connection. Content exposes
// logical fields; RawContent retains the wire response before normalization.
// The caller validates business fields before applying any operation.
type Form struct {
	Message         string
	RequestedSchema map[string]any
	Questions       []FormChoiceText
	Checklists      []FormChecklist `json:"-"`
	Note            string          `json:"-"` // The field that keeps text a page's own question has no field for.
	page            bool            // One question of a form asked page by page.
	RequestMaterial string          `json:"-"` // Original worker request directory for display receipts.
	ReopenCount     int             `json:"-"` // Each explicit reopen requires a fresh display.
	OnAnswerQueued  func() error    `json:"-"` // The relay invokes this only for this form's queued business answer.
	RequestID       string
	RawContent      json.RawMessage
	Content         json.RawMessage
	Action          string
	// HostAction retains the original MCP action even when validation rejects it.
	HostAction        string
	UnacceptedContent json.RawMessage
	waitContext       context.Context // Ends this form's native wait and withdraws it.
}

// ConfirmationNoteField defines the optional note shared by workflow forms and
// terminal questions.
func ConfirmationNoteField() map[string]any {
	return map[string]any{"type": "string", "title": "说明（选填）", "description": "可留空。只供参考，不改变所选结果。"}
}

// ConfirmationForm collects one decision with an independent optional note.
func ConfirmationForm(message string) Form {
	return Form{Message: strings.TrimSpace(message), RequestedSchema: map[string]any{
		"type": "object", "x-formal-gates-confirmation": true,
		"properties": map[string]any{"reason": ConfirmationNoteField()},
		"required":   []string{},
	}}
}

func (form *Form) IsConfirmation() bool {
	return form.RequestedSchema["x-formal-gates-confirmation"] == true
}

// FormChoiceText groups existing fields into one native question. The original
// properties remain the logical schema and the caller owns business validation.
// OptionFields explicitly lists the original boolean options of a multiple choice.
type FormChoiceText struct {
	Choice, Text string
	OptionFields []string
}

func (group FormChoiceText) choiceFields() []string {
	if len(group.OptionFields) != 0 {
		return group.OptionFields
	}
	return []string{group.Choice}
}

// transportText names the note after every choice of its question, because
// hosts show standard form fields in name order.
func (group FormChoiceText) transportText() string {
	return slices.Max(group.choiceFields()) + "-" + group.Text
}

func (group FormChoiceText) projectChoiceText(fields map[string]any, field any) {
	for _, name := range group.OptionFields {
		delete(fields, name)
	}
	delete(fields, group.Text)
	fields[group.Choice] = field
}

func (f *Form) hasChoiceText() bool { return len(f.Questions) != 0 }

// fieldDetails is what a field and its options explain beyond their labels.
func fieldDetails(property map[string]any) []string {
	var details []string
	if description, _ := property["description"].(string); description != "" {
		details = append(details, description)
	}
	for _, option := range FormOptions(property) {
		if description, _ := jsondoc.Get(option, "description").(string); description != "" {
			details = append(details, jsondoc.Text(jsondoc.Get(option, "label"))+"\n"+description)
		}
	}
	return details
}

// StandardSchema is the form as a standard MCP elicitation schema.
func (f *Form) StandardSchema() (map[string]any, error) {
	if f.page {
		return f.pageSchema(), nil
	}
	schema := maps.Clone(f.RequestedSchema)
	delete(schema, "title")
	properties, _ := schema["properties"].(map[string]any)
	fields := maps.Clone(properties)
	// Standard enum options carry labels only; their detail belongs to the field.
	for name, raw := range fields {
		property, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("native form field %q must be an object", name)
		}
		if len(jsondoc.List(property["oneOf"])) == 0 {
			continue
		}
		field := maps.Clone(property)
		delete(field, "oneOf")
		values, labels := []any{}, []any{}
		for _, option := range FormOptions(property) {
			values = append(values, jsondoc.Get(option, "value"))
			labels = append(labels, jsondoc.Get(option, "label"))
		}
		field["enum"], field["enumNames"] = values, labels
		if details := fieldDetails(property); len(details) > 0 {
			field["description"] = strings.Join(details, "\n\n")
		}
		fields[name] = field
	}
	required := append([]string{}, jsondoc.Strings(schema["required"], "")...)
	for _, group := range f.Questions {
		if _, _, _, err := f.choiceTextFields(group); err != nil {
			return nil, err
		}
		name := group.transportText()
		if _, exists := fields[name]; exists {
			return nil, fmt.Errorf("native question transport field %q already exists", name)
		}
		fields[name] = fields[group.Text]
		delete(fields, group.Text)
		for i, field := range required {
			if field == group.Text {
				required[i] = name
			}
		}
	}
	schema["properties"], schema["required"] = fields, required
	return schema, nil
}

func (f *Form) decodeStandard() error {
	if f.page {
		return f.decodePage()
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal(f.RawContent, &values); err != nil || values == nil {
		return fmt.Errorf("native form acceptance requires structured content")
	}
	for _, group := range f.Questions {
		if _, exists := values[group.Text]; exists {
			return &FormReplyRequired{Problem: "本次响应的说明字段不属于原生表单，决定未提交"}
		}
		name := group.transportText()
		if value, exists := values[name]; exists {
			values[group.Text] = value
			delete(values, name)
		}
	}
	var err error
	f.Content, err = json.Marshal(values)
	if err != nil {
		return err
	}
	if f.IsConfirmation() && f.HostAction == "accept" {
		var note struct{ Reason *string }
		if err := jsondoc.StrictDecode(f.Content, &note); err != nil {
			return err
		}
		if _, exists := values["reason"]; exists && note.Reason == nil {
			return f.Reject("选填说明必须是文字")
		}
	}
	return nil
}

// formTitleColumns is the width of a title or option label a host form shows
// whole.
const formTitleColumns = 48

// FormLabelFits reports whether a host form shows the title or label whole.
func FormLabelFits(text string) bool { return runewidth.StringWidth(text) <= formTitleColumns }

// FormLabel cuts a title or label to the width a host form shows whole.
func FormLabel(text string) string { return runewidth.Truncate(text, formTitleColumns, "…") }

// CheckTitles asks the worker that wrote the form to name every field for the
// user and to shorten what a host form would cut off.
func (f *Form) CheckTitles() error {
	for name, property := range jsondoc.Object(f.RequestedSchema["properties"]) {
		title, _ := jsondoc.Get(property, "title").(string)
		texts := []string{title}
		for _, option := range FormOptions(jsondoc.Object(property)) {
			texts = append(texts, jsondoc.Text(jsondoc.Get(option, "label")))
		}
		for _, text := range texts {
			if strings.TrimSpace(title) == "" || strings.ContainsAny(text, "\r\n") || !FormLabelFits(text) {
				return fmt.Errorf("worker input field %q requires a title written for the user, with single-line titles and option labels within %d columns; put the details in message or description", name, formTitleColumns)
			}
		}
	}
	return nil
}

// OpenShort opens the form with its titles, option labels and fields alone.
// The caller has shown the question and every description in the main
// conversation; the reply returns to the original form.
func (f *Form) OpenShort(message string, open func(any) error) error {
	shown := *f
	shown.Message, shown.RequestedSchema = message, withoutDescriptions(f.RequestedSchema)
	if title, _ := shown.RequestedSchema["title"].(string); title == "" {
		shown.RequestedSchema["title"] = "执行者提问"
	}
	properties := maps.Clone(jsondoc.Object(shown.RequestedSchema["properties"]))
	for name, property := range properties {
		properties[name] = withoutDescriptions(jsondoc.Object(property))
	}
	shown.RequestedSchema["properties"] = properties
	err := open(&shown)
	shown.Message, shown.RequestedSchema = f.Message, f.RequestedSchema
	*f = shown
	return err
}

func withoutDescriptions(field map[string]any) map[string]any {
	short := maps.Clone(field)
	delete(short, "description")
	for _, key := range []string{"oneOf", "anyOf"} {
		if options, ok := short[key].([]any); ok {
			labels := make([]any, len(options))
			for i, option := range options {
				labels[i] = withoutDescriptions(jsondoc.Object(option))
			}
			short[key] = labels
		}
	}
	return short
}

func (f *Form) questionsSchema() (map[string]any, error) {
	schema := maps.Clone(f.RequestedSchema)
	fields := maps.Clone(jsondoc.Object(schema["properties"]))
	required := append([]string{}, jsondoc.Strings(schema["required"], "")...)
	schema["properties"] = fields
	projected := Form{RequestedSchema: schema}
	for _, group := range f.Questions {
		field, err := projected.choiceTextProperty(group, required)
		if err != nil {
			return nil, err
		}
		group.projectChoiceText(fields, field)
		required = slices.DeleteFunc(required, func(name string) bool {
			return name == group.Text || slices.Contains(group.OptionFields, name)
		})
	}
	schema["required"] = required
	return schema, nil
}

func (f *Form) decodeQuestions() error {
	var values map[string]json.RawMessage
	if err := json.Unmarshal(f.RawContent, &values); err != nil {
		return err
	}
	if values == nil {
		return fmt.Errorf("native form acceptance requires structured content")
	}
	properties := maps.Clone(jsondoc.Object(f.RequestedSchema["properties"]))
	for _, group := range f.Questions {
		group.projectChoiceText(properties, nil)
	}
	for name := range values {
		if _, offered := properties[name]; !offered {
			return &FormReplyRequired{Problem: fmt.Sprintf("本次响应含原生问题未提供的字段 %q，决定未提交", name)}
		}
	}
	var decisionErr error
	for _, group := range f.Questions {
		if decisionErr = f.decodeChoiceText(group, values); decisionErr != nil {
			break
		}
	}
	var err error
	f.Content, err = json.Marshal(values)
	if decisionErr != nil {
		return decisionErr
	}
	return err
}

// FormUnanswered reports a form that ended without the user's answer. Reason
// quotes the failure behind it, empty when the host gave none.
type FormUnanswered struct{ Reason string }

func (e *FormUnanswered) Error() string {
	const problem = "宿主没有返回用户的选择"
	if e.Reason == "" {
		return problem
	}
	return problem + "（原文：" + e.Reason + "）"
}

// FormReplyRequired preserves input that needs another user decision.
type FormReplyRequired struct{ Problem string }

func (e *FormReplyRequired) Error() string { return e.Problem }

// FormActionError carries a received user action, distinct from a failed wait
// that may retain an unaccepted reply in Form as evidence.
type FormActionError string

func (action FormActionError) Error() string {
	return fmt.Sprintf("native confirmation %s; operation was not executed", string(action))
}

func (f *Form) choiceTextFields(group FormChoiceText) (map[string]any, map[string]any, []any, error) {
	properties, ok := f.RequestedSchema["properties"].(map[string]any)
	if !ok || group.Choice == group.Text {
		return nil, nil, nil, fmt.Errorf("native question requires distinct original choice and text fields")
	}
	choice, _ := properties[group.Choice].(map[string]any)
	text, _ := properties[group.Text].(map[string]any)
	if len(group.OptionFields) > 0 {
		options := []any{}
		for _, name := range group.OptionFields {
			option, _ := properties[name].(map[string]any)
			if name == group.Text || option["type"] != "boolean" {
				return nil, nil, nil, fmt.Errorf("native question requires original boolean option fields")
			}
			entry := map[string]any{"const": name, "title": option["title"]}
			if description, ok := option["description"].(string); ok {
				entry["description"] = description
			}
			options = append(options, entry)
		}
		choice = map[string]any{"type": "array", "title": "请选择", "items": map[string]any{"anyOf": options}}
	}
	options := FormOptions(choice)
	if (choice["type"] != "string" && choice["type"] != "array") || len(options) == 0 {
		return nil, nil, nil, f.questionFieldError(group, "choice", group.Choice, "choice")
	}
	if text["type"] != "string" {
		return nil, nil, nil, f.questionFieldError(group, "text", group.Text, "note")
	}
	for _, option := range options {
		if _, ok := jsondoc.Get(option, "value").(string); !ok {
			return nil, nil, nil, fmt.Errorf("native question requires original string choices")
		}
	}
	return properties, choice, options, nil
}

// questionFieldError names the rejected value and the fields the form offers.
func (f *Form) questionFieldError(group FormChoiceText, key, value, kind string) error {
	var choices, notes []string
	properties := jsondoc.Object(f.RequestedSchema["properties"])
	for _, name := range slices.Sorted(maps.Keys(properties)) {
		property := jsondoc.Object(properties[name])
		switch {
		case len(FormOptions(property)) != 0:
			choices = append(choices, name)
		case property["type"] == "string":
			notes = append(notes, name)
		}
	}
	position := slices.IndexFunc(f.Questions, func(item FormChoiceText) bool { return item.Choice == group.Choice && item.Text == group.Text }) + 1
	problem := fmt.Sprintf("questions item %d: %s %q does not name a %s field in requestedSchema.properties", position, key, value, kind)
	if len(notes) == 0 {
		return fmt.Errorf("%s; this form has no note fields, so omit questions", problem)
	}
	return fmt.Errorf("%s; use field names: choice is one of %q, text is one of %q; leave out choices without a note field", problem, choices, notes)
}

// Suggestion identities belong to the transport; ordinary option values and
// free text remain distinct. RawContent retains the original wire response.
func choiceTextOption(index int) string { return "\x00formal-gates-option:" + strconv.Itoa(index+1) }

func (f *Form) choiceTextProperty(group FormChoiceText, required []string) (map[string]any, error) {
	properties, choice, options, err := f.choiceTextFields(group)
	if err != nil {
		return nil, err
	}
	suggestions := make([]map[string]any, len(options))
	for i, option := range options {
		suggestions[i] = map[string]any{"const": choiceTextOption(i), "title": jsondoc.Get(option, "label")}
		if description, ok := jsondoc.Get(option, "description").(string); ok {
			suggestions[i]["description"] = description
		}
	}
	text := properties[group.Text].(map[string]any)
	maximum := 1
	if len(group.OptionFields) > 0 {
		maximum = len(options)
	}
	minimum := 0
	if len(group.OptionFields) == 0 && slices.Contains(required, group.Choice) {
		minimum = 1
	}
	field := map[string]any{"type": "array", "minItems": minimum, "maxItems": maximum + 1, "items": map[string]any{"type": "string", "x-openai-suggestions": suggestions}}
	if title, ok := choice["title"].(string); ok {
		field["title"] = title
	}
	descriptions := []string{}
	if len(group.OptionFields) == 0 {
		descriptions = append(descriptions, "选项最多选一个。")
	}
	for _, property := range []map[string]any{choice, text} {
		if description, ok := property["description"].(string); ok {
			descriptions = append(descriptions, description)
		}
	}
	if len(descriptions) > 0 {
		field["description"] = strings.Join(descriptions, "\n\n")
	}
	return field, nil
}

func (f *Form) decodeChoiceText(group FormChoiceText, values map[string]json.RawMessage) error {
	_, _, options, err := f.choiceTextFields(group)
	if err != nil {
		return err
	}
	reject := func(problem string) error { return &FormReplyRequired{Problem: problem} }
	required := jsondoc.Strings(f.RequestedSchema["required"], "")
	raw, supplied := values[group.Choice]
	if !supplied && !slices.Contains(required, group.Choice) && !slices.Contains(required, group.Text) {
		return nil
	}
	var entries []*string
	if err := json.Unmarshal(raw, &entries); err != nil || entries == nil {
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
	delete(values, group.Choice)
	multiple := len(group.OptionFields) > 0
	for i, picked := range selected {
		if !picked {
			continue
		}
		if multiple {
			values[jsondoc.Get(options[i], "value").(string)] = json.RawMessage("true")
		} else if count == 1 {
			values[group.Choice], _ = json.Marshal(jsondoc.Get(options[i], "value"))
		}
	}
	if len(comments) == 1 {
		values[group.Text], _ = json.Marshal(comments[0])
	}
	if duplicate || !multiple && count > 1 || len(comments) > 1 || !multiple && slices.Contains(required, group.Choice) && count == 0 {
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

// FormOptions preserves enum values and titled const values in one codec.
// Arrays use their original items.enum or items.anyOf options.
func FormOptions(property map[string]any) []any {
	key := "oneOf"
	if property["type"] == "array" {
		property, key = jsondoc.Object(property["items"]), "anyOf"
	}
	options := []any{}
	for _, entry := range jsondoc.List(property[key]) {
		options = append(options, map[string]any{"value": jsondoc.Get(entry, "const"), "label": jsondoc.GetOr(entry, "title", jsondoc.Get(entry, "const")), "description": jsondoc.Get(entry, "description")})
	}
	if len(options) != 0 {
		return options
	}
	labels := jsondoc.Strings(property["enumNames"], "")
	values := jsondoc.List(property["enum"])
	if values == nil {
		for _, value := range jsondoc.Strings(property["enum"], "") {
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

// FormValue reads the text entered for a field as its declared type.
func FormValue(property map[string]any, value string) (any, error) {
	switch property["type"] {
	case "string":
		return value, nil
	case "boolean":
		value = strings.TrimSpace(value)
		if value != "true" && value != "false" {
			return nil, fmt.Errorf("a boolean form value is true or false")
		}
		return value == "true", nil
	case "integer", "number":
		value = strings.TrimSpace(value)
		var number json.Number
		if err := json.Unmarshal([]byte(value), &number); err != nil || number.String() != value || property["type"] == "integer" && strings.ContainsAny(value, ".eE") {
			return nil, fmt.Errorf("supply a %s form value", property["type"])
		}
		return number, nil
	default:
		return nil, fmt.Errorf("form field has unsupported type %q", property["type"])
	}
}
