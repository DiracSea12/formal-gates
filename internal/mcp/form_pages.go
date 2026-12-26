package mcp

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"formal-gates/internal/jsondoc"
)

// FormChecklist groups boolean fields the user decides together. A host that
// shows one field per page offers the shortcuts first and opens the fields one
// by one only when the user asks for that or writes text.
type FormChecklist struct {
	Overview           string // Heads the shortcut page and names every field.
	Message            string // Heads the page of each field.
	Fields             []string
	Checked, Unchecked string
	Shortcuts          []FormShortcut
	// Choice and Option limit the list to one answer of a choice field.
	Choice, Option string
}

// FormShortcut settles every field of its checklist: the named fields are
// checked and the others are not.
type FormShortcut struct {
	Label   string
	Checked []string
}

const (
	pageChoice = "choice"
	pageText   = "text"
)

// formPages asks the fields of one form as consecutive questions. Each page
// holds the choices of one question and accepts text the user writes instead.
type formPages struct {
	form    *Form
	show    func(*Form) error
	answers map[string]any
	replies []json.RawMessage
}

// askPages collects the whole form before any answer counts. Cancelling a page
// cancels the form; RawContent keeps the reply of every page.
func (f *Form) askPages(show func(*Form) error) error {
	pages := formPages{form: f, show: show, answers: map[string]any{}}
	err := pages.askForm()
	if len(pages.replies) != 0 {
		raw, encodeErr := json.Marshal(pages.replies)
		err = errors.Join(err, encodeErr)
		f.RawContent = raw
	}
	content, encodeErr := json.Marshal(pages.answers)
	err = errors.Join(err, encodeErr)
	if err == nil {
		f.Content = content
	} else if len(pages.answers) != 0 {
		f.UnacceptedContent = content
	}
	return err
}

func (p *formPages) askForm() error {
	f := p.form
	message := f.Message
	if title, _ := f.RequestedSchema["title"].(string); title != "" {
		message = title + "\n\n" + message
	}
	if f.IsConfirmation() {
		choice, err := p.choose(message, "请选择", []string{"接受", "拒绝"}, "reason", true)
		if err == nil && choice == 1 {
			f.Action, f.HostAction = "decline", "decline"
			return FormActionError("decline")
		}
		return err
	}
	properties := jsondoc.Object(f.RequestedSchema["properties"])
	required := jsondoc.Strings(f.RequestedSchema["required"], "")
	for _, name := range slices.Sorted(maps.Keys(properties)) {
		list := f.checklistOf(name)
		var err error
		switch {
		case p.answers[name] != nil:
		case list != nil:
			if list.Choice == "" || p.answers[list.Choice] == list.Option {
				err = p.askChecklist(list)
			}
		case f.writtenBesideChoice(name) && !slices.Contains(required, name):
		default:
			err = p.askField(message, name, slices.Contains(required, name))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (f *Form) checklistOf(name string) *FormChecklist {
	for i := range f.Checklists {
		if slices.Contains(f.Checklists[i].Fields, name) {
			return &f.Checklists[i]
		}
	}
	return nil
}

// noteOf names the field that keeps text written on the page of a choice.
func (f *Form) noteOf(name string) string {
	for _, group := range f.Questions {
		if slices.Contains(group.choiceFields(), name) {
			return group.Text
		}
	}
	return f.Note
}

// writtenBesideChoice reports a note that has no page of its own, because the
// page of its choice accepts it.
func (f *Form) writtenBesideChoice(name string) bool {
	return name == f.Note || slices.ContainsFunc(f.Questions, func(group FormChoiceText) bool {
		return group.Text == name && len(group.OptionFields) == 0
	})
}

func (p *formPages) askChecklist(list *FormChecklist) error {
	labels := make([]string, 0, len(list.Shortcuts)+1)
	for _, shortcut := range list.Shortcuts {
		labels = append(labels, shortcut.Label)
	}
	separately := "逐项选择或写说明"
	if len(list.Fields) == 1 {
		separately = "选择并写说明"
	}
	choice, text, err := p.page(list.Overview, "请选择处理方式", append(labels, separately))
	if err != nil {
		return err
	}
	p.keepNote(p.form.Note, text)
	if choice >= 0 && choice < len(list.Shortcuts) {
		for _, name := range list.Fields {
			p.answers[name] = slices.Contains(list.Shortcuts[choice].Checked, name)
		}
		return nil
	}
	for _, name := range list.Fields {
		choice, err := p.choose(list.Message, p.form.fieldTitle(name), []string{list.Checked, list.Unchecked}, p.form.Note, true)
		if err != nil {
			return err
		}
		p.answers[name] = choice == 0
	}
	if p.form.Note == "" || p.answers[p.form.Note] != nil {
		return nil
	}
	return p.askField(list.Message, p.form.Note, false)
}

func (f *Form) fieldTitle(name string) string {
	return jsondoc.Text(jsondoc.GetOr(jsondoc.Object(f.RequestedSchema["properties"])[name], "title", name))
}

func (p *formPages) askField(message, name string, required bool) error {
	properties, note := jsondoc.Object(p.form.RequestedSchema["properties"]), p.form.noteOf(name)
	property := jsondoc.Object(properties[name])
	details := append([]string{message}, fieldDetails(property)...)
	if len(FormOptions(property)) != 0 {
		// The page of a choice also takes its note.
		details = append(details, fieldDetails(jsondoc.Object(properties[note]))...)
	}
	message = strings.Join(details, "\n\n")
	title := p.form.fieldTitle(name)
	var labels []string
	var values []any
	for _, option := range FormOptions(property) {
		labels, values = append(labels, jsondoc.Text(jsondoc.Get(option, "label"))), append(values, jsondoc.Get(option, "value"))
	}
	if property["type"] == "boolean" {
		labels, values, required = []string{"是", "否"}, []any{true, false}, true
	}
	if len(values) == 0 {
		return p.write(message, title, name, property, required)
	}
	if !required {
		labels = append(labels, "不填写")
	}
	choice, err := p.choose(message, title, labels, note, required)
	if err == nil && choice >= 0 && choice < len(values) {
		p.answers[name] = values[choice]
	}
	return err
}

// write asks for a field the user fills in with text.
func (p *formPages) write(message, title, name string, property map[string]any, required bool) error {
	label, notice := "不填写", ""
	if required {
		label = "在输入框中填写"
	}
	for {
		_, text, err := p.page(notice+message, title, []string{label})
		if err != nil {
			return err
		}
		switch {
		case text != "":
			value, invalid := FormValue(property, text)
			if invalid == nil {
				p.answers[name] = value
				return nil
			}
			notice = "这一题需要填写数字。刚才输入的是：" + text + "\n\n"
		case !required:
			return nil
		default:
			notice = "这一题需要输入回答。\n\n"
		}
	}
}

// choose repeats a question until the user picks an option. Text goes to the
// note and never stands for a choice; an optional choice may be left to it.
func (p *formPages) choose(message, title string, labels []string, note string, required bool) (int, error) {
	notice := ""
	for {
		choice, text, err := p.page(notice+message, title, labels)
		if err != nil {
			return choice, err
		}
		p.keepNote(note, text)
		switch {
		case choice >= 0 || !required && (text == "" || note != ""):
			return choice, nil
		case text == "":
			notice = "请选择一项。\n\n"
		case note == "":
			notice = "这一题没有说明栏，请选择一项。刚才输入的是：" + text + "\n\n"
		default:
			notice = "说明已记下，还需要选择一项。\n\n"
		}
	}
}

func (p *formPages) keepNote(name, text string) {
	if name == "" || text == "" {
		return
	}
	if earlier, ok := p.answers[name].(string); ok {
		text = earlier + "\n" + text
	}
	p.answers[name] = text
}

// page shows one question and returns the position of the chosen label, -1
// without one, and the text the user wrote.
func (p *formPages) page(message, title string, labels []string) (choice int, text string, err error) {
	page := Form{
		page: true, Message: message, waitContext: p.form.waitContext,
		Questions: []FormChoiceText{{Choice: pageChoice, Text: pageText}},
		RequestedSchema: map[string]any{"type": "object", "required": []string{}, "properties": map[string]any{
			pageChoice: map[string]any{"type": "string", "title": title, "enum": labels},
			pageText:   map[string]any{"type": "string"},
		}},
	}
	err = p.show(&page)
	p.form.RequestID, p.form.Action, p.form.HostAction = page.RequestID, page.Action, page.HostAction
	if len(page.RawContent) != 0 {
		p.replies = append(p.replies, page.RawContent)
	}
	var unusable *FormReplyRequired
	if err != nil && !errors.As(err, &unusable) {
		return -1, "", err
	}
	var answer struct{ Choice, Text string }
	_ = json.Unmarshal(page.Content, &answer)
	if strings.TrimSpace(answer.Text) == "" {
		answer.Text = ""
	}
	return slices.Index(labels, answer.Choice), answer.Text, nil
}

// pageSchema leaves the choice as the only field: the host returns the chosen
// value, or the text the user wrote, in its place.
func (f *Form) pageSchema() map[string]any {
	choice := jsondoc.Object(f.RequestedSchema["properties"])[pageChoice]
	return map[string]any{"type": "object", "properties": map[string]any{pageChoice: choice}, "required": []string{pageChoice}}
}

func (f *Form) decodePage() error {
	var reply struct{ Choice string }
	if err := json.Unmarshal(f.RawContent, &reply); err != nil {
		return f.Reject(err.Error())
	}
	field := pageText
	if slices.Contains(jsondoc.Object(jsondoc.Object(f.RequestedSchema["properties"])[pageChoice])["enum"].([]string), reply.Choice) {
		field = pageChoice
	}
	var err error
	f.Content, err = json.Marshal(map[string]string{field: reply.Choice})
	return err
}

// singleQuestion reports a form the grouped transport shows as one question
// that takes a choice and text together.
func (f *Form) singleQuestion() bool {
	if f.IsConfirmation() {
		return true
	}
	schema, err := f.questionsSchema()
	return err == nil && f.hasChoiceText() && len(jsondoc.Object(schema["properties"])) == 1
}
