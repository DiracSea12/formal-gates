package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/jsondoc"
)

var standardFormHost = map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}

func hostForm(t *testing.T, client string, capabilities map[string]any, form *Form, respond func(string, map[string]any) map[string]any) (formErr error) {
	t.Helper()
	testkit.HostForms(t, client, capabilities, func(in io.Reader, out io.Writer) {
		ServeToolsWithContext(context.Background(), in, out, io.Discard, nil, func(_ context.Context, _ string, _ json.RawMessage, confirm func(any) error, _ json.RawMessage) (any, error) {
			formErr = confirm(form)
			return nil, formErr
		}, nil, nil)
	}, respond)
	return formErr
}

type zcodeStep struct {
	question string // text the page must show
	labels   []string
	answer   string
	action   string
}

// zcodeForm answers form in ZCode page by page. It fails on a page the steps do
// not expect and on a step that got no page.
func zcodeForm(t *testing.T, form *Form, steps ...zcodeStep) error {
	t.Helper()
	pages := 0
	err := hostForm(t, "zcode", standardFormHost, form, func(_ string, params map[string]any) map[string]any {
		return testkit.AnswerZCodeForm(params, func(page testkit.ZCodeFormPage) (string, string) {
			if pages == len(steps) {
				t.Errorf("unexpected page %+v", page)
				return "", "cancel"
			}
			step := steps[pages]
			pages++
			if !strings.Contains(page.Question, step.question) || !slices.Equal(page.Labels(), step.labels) {
				t.Errorf("page %d shows %+v, want %q with %q", pages, page, step.question, step.labels)
			}
			return step.answer, step.action
		})
	})
	if pages != len(steps) {
		t.Errorf("%d of %d pages were shown", pages, len(steps))
	}
	return err
}

func assertFormValues(t *testing.T, content json.RawMessage, want string) {
	t.Helper()
	var actual, expected any
	if json.Unmarshal(content, &actual) != nil || json.Unmarshal([]byte(want), &expected) != nil || !reflect.DeepEqual(actual, expected) {
		t.Errorf("form values are %s, want %s", content, want)
	}
}

func TestPagedFormNeverReadsWrittenTextAsAChoice(t *testing.T) {
	form := Form{Message: "需要确认两件事", RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{
		"a_public": map[string]any{"type": "boolean", "title": "是否公开"},
		"b_count":  map[string]any{"type": "integer", "title": "保留几份"},
		"c_place":  map[string]any{"type": "string", "title": "放在哪里", "enum": []string{"local", "cloud"}, "enumNames": []string{"本机", "云端"}},
		"d_reason": map[string]any{"type": "string", "title": "用途"},
		"e_other":  map[string]any{"type": "string", "title": "其他要求"},
	}, "required": []string{"a_public", "b_count", "d_reason"}}}
	place := []string{"本机", "云端", "不填写"}
	err := zcodeForm(t, &form,
		zcodeStep{"需要确认两件事\n\n是否公开", []string{"是", "否"}, "先公开给组内", ""},
		zcodeStep{"先公开给组内", []string{"是", "否"}, "是", ""},
		zcodeStep{"保留几份", []string{"在输入框中填写"}, "两三份", ""},
		zcodeStep{"两三份", []string{"在输入框中填写"}, "3", ""},
		zcodeStep{"放在哪里", place, "看情况", ""},
		zcodeStep{"看情况", place, "云端", ""},
		zcodeStep{"用途", []string{"在输入框中填写"}, "在输入框中填写", ""},
		zcodeStep{"这一题需要输入回答", []string{"在输入框中填写"}, "归档", ""},
		zcodeStep{"其他要求", []string{"不填写"}, "不填写", ""},
	)
	if err != nil {
		t.Fatal(err)
	}
	assertFormValues(t, form.Content, `{"a_public":true,"b_count":3,"c_place":"cloud","d_reason":"归档"}`)
	if form.Action != "accept" || !strings.Contains(string(form.RawContent), "先公开给组内") {
		t.Fatal("the original replies were not kept", form.Action, string(form.RawContent))
	}
}

func TestPagedChoiceTakesItsNoteOnTheSamePage(t *testing.T) {
	labels := []string{"返修", "终止流程"}
	decision := func() *Form {
		return &Form{Message: "处理验证失败", Questions: []FormChoiceText{{Choice: "choice", Text: "reason"}}, RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{
			"choice": map[string]any{"type": "string", "title": "本次操作", "enum": []string{"approve", "abort"}, "enumNames": labels},
			"reason": ConfirmationNoteField(),
		}, "required": []string{"choice"}}}
	}
	form := decision()
	if err := zcodeForm(t, form, zcodeStep{"处理验证失败\n\n可留空。只供参考，不改变所选结果。\n\n本次操作", labels, "返修", ""}); err != nil {
		t.Fatal(err)
	}
	assertFormValues(t, form.Content, `{"choice":"approve"}`)

	form = decision()
	if err := zcodeForm(t, form, zcodeStep{"本次操作", labels, "先别动接口", ""}, zcodeStep{"说明已记下", labels, "返修", ""}); err != nil {
		t.Fatal(err)
	}
	assertFormValues(t, form.Content, `{"choice":"approve","reason":"先别动接口"}`)

	form = decision()
	err := zcodeForm(t, form, zcodeStep{"本次操作", labels, "先别动接口", ""}, zcodeStep{"说明已记下", labels, "", "cancel"})
	var action FormActionError
	if !errors.As(err, &action) || action != "cancel" || form.Action != "cancel" || form.HostAction != "cancel" || form.Content != nil {
		t.Fatal("a cancelled page did not cancel the form", err, form)
	}
	assertFormValues(t, form.UnacceptedContent, `{"reason":"先别动接口"}`)
}

func TestPagedConfirmationNeedsAnExplicitAnswer(t *testing.T) {
	labels := []string{"接受", "拒绝"}
	const message = "跳过后续节点\n\n跳过文档检查，直接封板。"
	form := ConfirmationForm(message)
	if err := zcodeForm(t, &form, zcodeStep{message, labels, "接受", ""}); err != nil || form.Action != "accept" {
		t.Fatal(form.Action, err)
	}
	assertFormValues(t, form.Content, `{}`)

	form = ConfirmationForm(message)
	err := zcodeForm(t, &form, zcodeStep{message, labels, "还不能跳", ""}, zcodeStep{"说明已记下", labels, "拒绝", ""})
	var action FormActionError
	if !errors.As(err, &action) || action != "decline" || form.Action != "decline" || form.HostAction != "decline" {
		t.Fatal("a refusal was not returned as the user's own", err, form)
	}
	assertFormValues(t, form.UnacceptedContent, `{"reason":"还不能跳"}`)
}

func TestPagedChecklistFollowsTheChosenOption(t *testing.T) {
	const reason = "reason"
	targets := func(option string) []string { return []string{"choice-" + option + "-1", "choice-" + option + "-2"} }
	properties := map[string]any{
		"choice": map[string]any{"type": "string", "title": "本次操作", "enum": []string{"retry", "waive"}, "enumNames": []string{"重试", "豁免"}},
		reason:   ConfirmationNoteField(),
	}
	form := Form{Message: "处理验证失败", Note: reason}
	for _, option := range []string{"retry", "waive"} {
		for i, name := range targets(option) {
			properties[name] = map[string]any{"type": "boolean", "title": option + []string{"：黑盒", "：白盒"}[i], "default": false}
		}
		form.Checklists = append(form.Checklists, FormChecklist{Overview: "检查项 " + option, Message: option, Fields: targets(option), Checked: "纳入", Unchecked: "不纳入",
			Shortcuts: []FormShortcut{{Label: "全部纳入", Checked: targets(option)}}, Choice: "choice", Option: option})
	}
	form.RequestedSchema = map[string]any{"type": "object", "properties": properties, "required": []string{"choice"}}
	quick := []string{"全部纳入", "逐项选择或写说明"}

	all := form
	if err := zcodeForm(t, &all, zcodeStep{"本次操作", []string{"重试", "豁免"}, "豁免", ""}, zcodeStep{"检查项 waive", quick, "全部纳入", ""}); err != nil {
		t.Fatal(err)
	}
	assertFormValues(t, all.Content, `{"choice":"waive","choice-waive-1":true,"choice-waive-2":true}`)

	some := form
	item := []string{"纳入", "不纳入"}
	if err := zcodeForm(t, &some, zcodeStep{"本次操作", []string{"重试", "豁免"}, "重试", ""}, zcodeStep{"检查项 retry", quick, quick[1], ""},
		zcodeStep{"retry：黑盒", item, "不纳入", ""}, zcodeStep{"retry：白盒", item, "纳入", ""}, zcodeStep{"说明（选填）", []string{"不填写"}, "不填写", ""}); err != nil {
		t.Fatal(err)
	}
	assertFormValues(t, some.Content, `{"choice":"retry","choice-retry-1":false,"choice-retry-2":true}`)
}

// A host with the grouped transport returns a choice and its text together.
func TestPagedFormTakesAChoiceAndTextTogether(t *testing.T) {
	extended := map[string]any{"elicitation": map[string]any{"form": map[string]any{}}, "extensions": map[string]any{"openai/elicitation": map[string]any{"form": map[string]any{}}}}
	form := Form{Message: "处置审查意见", Note: "note", RequestedSchema: map[string]any{"type": "object", "required": []string{}, "properties": map[string]any{
		"adopt-1": map[string]any{"type": "boolean", "title": "第1项", "default": true}, "adopt-2": map[string]any{"type": "boolean", "title": "第2项", "default": true}, "note": ConfirmationNoteField(),
	}}, Checklists: []FormChecklist{{Overview: "两项意见", Fields: []string{"adopt-1", "adopt-2"}, Checked: "采纳", Unchecked: "不采纳",
		Shortcuts: []FormShortcut{{Label: "采纳第 1、2 项", Checked: []string{"adopt-1", "adopt-2"}}, {Label: "都不采纳"}}}}}
	requests := 0
	err := hostForm(t, "formal-gates-dsh", extended, &form, func(method string, params map[string]any) map[string]any {
		requests++
		field := jsondoc.Object(jsondoc.Get(jsondoc.Get(params["requestedSchema"], "properties"), pageChoice))
		suggestions := jsondoc.List(jsondoc.Get(field["items"], "x-openai-suggestions"))
		if method != "openai/elicitation/create" || len(suggestions) != 3 || jsondoc.Get(suggestions[1], "title") != "都不采纳" {
			t.Fatal("the page is not one grouped question", method, params)
		}
		return map[string]any{"action": "accept", "content": map[string]any{pageChoice: []any{jsondoc.Get(suggestions[1], "const"), "下一轮再说"}}}
	})
	if err != nil || requests != 1 {
		t.Fatal(requests, err)
	}
	assertFormValues(t, form.Content, `{"adopt-1":false,"adopt-2":false,"note":"下一轮再说"}`)
}

func TestHostShowingAllFieldsGetsTheWholeForm(t *testing.T) {
	form := Form{Message: "处置审查意见", Note: "note", Checklists: []FormChecklist{{Fields: []string{"adopt-1"}}}, RequestedSchema: map[string]any{"type": "object", "required": []string{}, "properties": map[string]any{
		"adopt-1": map[string]any{"type": "boolean", "title": "第1项", "default": true}, "note": ConfirmationNoteField(),
	}}}
	requests := 0
	err := hostForm(t, "claude-code", standardFormHost, &form, func(_ string, params map[string]any) map[string]any {
		requests++
		var sent any
		if json.Unmarshal(mustEncode(t, form.RequestedSchema), &sent) != nil || !reflect.DeepEqual(params["requestedSchema"], sent) || params["message"] != form.Message {
			t.Error("the form changed for a host that shows all fields", params)
		}
		return map[string]any{"action": "accept", "content": map[string]any{"note": "照办"}}
	})
	if err != nil || requests != 1 || string(form.Content) != `{"note":"照办"}` {
		t.Fatal(requests, err, string(form.Content))
	}
}

func mustEncode(t *testing.T, value any) json.RawMessage {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return body
}
