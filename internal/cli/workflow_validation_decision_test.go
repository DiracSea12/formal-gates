package cli

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
)

func TestValidationExplanationFollowsTheSelectedObligations(t *testing.T) {
	request := &workflow.ValidationRequest{
		Kind: "REPAIR", Obligations: []string{"internal-a", "internal-b"},
		Remedies: []string{"REPAIR", "RETRY_QA", "WAIVE", "REQUEST_REQUIREMENT_CHANGE", "ABORT"},
	}
	ask := app.PendingAskFace{RequestID: "repair", Control: workflow.ControlValidation, Validation: request,
		Options: []workflow.AskOption{{ID: "approve", Label: "追加一次返修"}, {ID: "waive", Label: "豁免所选检查"}, {ID: "decline", Label: "保留当前阻塞"}}}
	run := app.Run{PendingAsks: []app.PendingAskFace{ask}, Validation: &workflow.Validation{Findings: map[string]*workflow.ValidationFinding{
		"internal-a": {Raw: &review.Finding{ActualError: "登录结果未核对"}},
		"internal-b": {Raw: &review.Finding{ActualError: "退出后记录仍存在", Message: "internal-evidence"}},
	}}}
	candidate := app.ControlCandidate{Run: run}
	if text := workflowControlPresentation(candidate, false).text(); strings.Contains(text, "重试所选质量检查") {
		t.Errorf("the remedy catalog overrode the original options: %s", text)
	}
	candidate.Event = workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{
		Request: "repair", Choice: "waive", Validation: &workflow.ValidationDecision{Obligations: []string{"internal-b"}},
	}}
	if text := workflowControlPresentation(candidate, false).text(); !strings.Contains(text, "检查项 2") || !strings.Contains(text, "退出后记录仍存在") || strings.Contains(text, "检查项 1") ||
		strings.Contains(text, "登录结果未核对") || strings.Contains(text, "internal-") || strings.Contains(text, "追加一次返修") {
		t.Errorf("waiver did not follow the bound selection: %s", text)
	}
}

func TestValidationDismissalShowsSelectedOperationAndScope(t *testing.T) {
	request := &workflow.ValidationRequest{
		Kind: "VALIDATION_DETAIL_DISPOSITION", Obligations: []string{"a", "b"},
		Remedies: []string{"REQUEST_REQUIREMENT_CHANGE", "DISMISS"},
	}
	original := workflow.PendingAsk{Validation: request, Options: []workflow.AskOption{{ID: "approve", Label: request.ApprovalLabel()}}}
	options := original.DecisionOptions()
	ask := app.PendingAskFace{RequestID: "disposition", Control: workflow.ControlValidation, Validation: request,
		Options: options, Targets: new(workflow.State).ValidationTargets(request, options)}
	candidate := app.ControlCandidate{Run: app.Run{PendingAsks: []app.PendingAskFace{ask}},
		Event: workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: "disposition"}}}
	offer := workflowControlPresentation(candidate, false)
	if text := offer.text(); !strings.Contains(text, "不选") || !strings.Contains(text, "整组") {
		t.Error("the offer must explain dismissal without a selection", text)
	}
	_, fields, err := workflowDecisionForm([]workflowPendingDecision{{preview: candidate, presentation: offer, options: ask.Options}})
	if err != nil || len(fields) != 4 {
		t.Error("expected one checkbox per problem", fields, err)
	} else {
		if _, err := workflowFormValidation(ask, fields[0], "DISMISS", nil); err != nil {
			t.Error("whole-group dismissal rejected", err)
		}
		selected, err := workflowFormValidation(ask, fields[0], "DISMISS", map[string]json.RawMessage{fields[2]: json.RawMessage("true")})
		if err != nil || selected == nil || !slices.Equal(selected.Obligations, []string{"b"}) {
			t.Error("lost the selected problem", selected, err)
		}
	}
	candidate.Event.Decide.Choice = "approve"
	candidate.Event.Decide.Validation = &workflow.ValidationDecision{Remedy: "DISMISS", Obligations: []string{"b"}}
	label := ask.Options[1].Label
	item := workflowControlPresentation(candidate, false)
	body := item.text()
	card, err := item.card()
	if err != nil || !strings.Contains(body, "本次操作："+label) || !strings.HasPrefix(card, label+"\n") ||
		!strings.Contains(body, "检查项 2") || strings.Contains(body, "检查项 1") {
		t.Fatal("missing selected dismissal or incorrect scope", body, card, err)
	}
}

func TestValidationFormBindsOnlyTheSelectedQA(t *testing.T) {
	black := workflow.TaskKey{Node: "validation", Step: "qa.execution", Scope: "black"}
	white := workflow.TaskKey{Node: "validation", Step: "qa.execution", Scope: "white"}
	wave := workflow.ValidationWave{ID: "current", Targets: map[string]*workflow.ValidationTarget{
		black.String(): {Mode: qa.ReviewBlackbox, Task: black, Kind: "QA"},
		white.String(): {Mode: qa.ReviewWhitebox, Task: white, Kind: "QA"},
	}}
	ask := app.PendingAskFace{RequestID: "repair", Control: workflow.ControlValidation,
		Validation: &workflow.ValidationRequest{Kind: "REPAIR", Binding: workflow.WorkBinding{WaveID: wave.ID}, Obligations: []string{"gate"}},
		Options:    []workflow.AskOption{{ID: "approve", Label: "返修"}, {ID: "retry_qa", Label: "重试所选 QA"}, {ID: "waive", Label: "豁免检查"}},
		Targets:    map[workflow.AskOptionID][]string{"waive": {"gate"}, "retry_qa": {black.String(), white.String()}},
	}
	run := app.Run{PendingAsks: []app.PendingAskFace{ask}, Validation: &workflow.Validation{Waves: []workflow.ValidationWave{wave}},
		DutyNames: map[workflow.TaskKey]string{black: "黑盒用例执行", white: "白盒用例执行"}}
	preview := app.ControlCandidate{Run: run, Event: workflow.Event{Decide: &workflow.DecidePayload{Request: "repair"}}}
	form, fields, err := workflowDecisionForm([]workflowPendingDecision{{preview: preview, presentation: workflowControlPresentation(preview, false), options: ask.Options}})
	if err != nil || len(fields) != 4 || fields[0] != "choice" || fields[3] != "reason" {
		t.Fatal("only the two retry targets require checkboxes", fields, err)
	}
	properties := form.RequestedSchema["properties"].(map[string]any)
	for i, label := range []string{"黑盒用例执行", "白盒用例执行"} {
		field := properties[fields[i+1]].(map[string]any)
		if field["type"] != "boolean" || field["default"] != false || !strings.Contains(field["title"].(string), label) {
			t.Fatal("missing original retry target", field)
		}
	}
	values := map[string]json.RawMessage{fields[1]: json.RawMessage("false"), fields[2]: json.RawMessage("true")}
	selected, err := workflowFormValidation(ask, fields[0], "retry_qa", values)
	if err != nil || !slices.Equal(selected.Obligations, []string{white.String()}) || len(values) != 0 {
		t.Fatal("lost the second QA selection", selected, err)
	}
	if _, err := workflowFormValidation(ask, fields[0], "retry_qa", nil); err == nil {
		t.Fatal("accepted an unspecified QA subset")
	}
	preview.Event.Decide.Choice = "retry_qa"
	preview.Event.Decide.Validation = &workflow.ValidationDecision{Obligations: []string{white.String()}}
	body := workflowControlPresentation(preview, false).text()
	if !strings.Contains(body, "检查项 2：白盒用例执行") || strings.Contains(body, "黑盒用例执行") {
		t.Fatal("preview changed the retry selection", body)
	}
}

func TestValidationCaseSetWaiverCardNamesTheEffect(t *testing.T) {
	ask := app.PendingAskFace{RequestID: "design", Control: workflow.ControlValidation,
		Validation: &workflow.ValidationRequest{Kind: "DISPOSE", Mode: qa.ReviewBlackbox, Binding: workflow.WorkBinding{Candidate: "internal-candidate"}}}
	ask.Options = []workflow.AskOption{{ID: "approve", Label: ask.Validation.ApprovalLabel()}, {ID: "decline", Label: "保留当前阻塞"}}
	candidate := app.ControlCandidate{Run: app.Run{PendingAsks: []app.PendingAskFace{ask}},
		Event: workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: "design", Choice: "approve", Validation: &workflow.ValidationDecision{}}}}
	item := workflowControlPresentation(candidate, false)
	card, err := item.card()
	if err != nil || !strings.HasPrefix(card, "豁免本用例集\n") || !strings.Contains(card, "只对当前版本有效，原审查判定保留。") || !strings.HasPrefix(item.text(), "黑盒用例还没有通过审查。\n") {
		t.Fatal("the case-set waiver is not identified", card, item.text(), err)
	}
}

func TestValidationFailureUsesItsBoundManifest(t *testing.T) {
	run := app.Run{
		DispatchBindings: map[string]workflow.WorkBinding{"result": {CaseVersion: "original"}},
		Validation: &workflow.Validation{
			Findings: map[string]*workflow.ValidationFinding{"failure": {
				ExecutionFailure: &workflow.ExecutionFailure{ResultAction: "result", Cases: []string{"invalid-input"}},
			}},
			Sets: map[qa.ReviewKind]*workflow.CaseSet{qa.ReviewBlackbox: {
				Version:  "original",
				Manifest: qa.AcceptanceManifest{Cases: []qa.AcceptanceCase{{CaseID: "valid-input"}, {CaseID: "invalid-input"}}},
			}},
		},
	}
	if text := workflowValidationObligationText(run, "failure", 3); !strings.Contains(text, "第 2 条用例") || strings.Contains(text, "invalid-input") {
		t.Fatal("failure did not use the matching manifest", text)
	}
	run.Validation.Sets[qa.ReviewBlackbox].Version = "other"
	if text := workflowValidationObligationText(run, "failure", 3); strings.Contains(text, "第 2 条用例") || !strings.Contains(text, "invalid-input") {
		t.Fatal("a different manifest replaced the original case reference", text)
	}
}

func TestValidationQuestionStatesOnlyTheSelectedEffect(t *testing.T) {
	target := workflow.TaskKey{Node: "validation", Step: "qa.execution", Scope: "private-task"}
	request := &workflow.ValidationRequest{
		Kind: "REPAIR", Target: "wave-id", Binding: workflow.WorkBinding{WaveID: "wave-id"},
		Obligations: []string{target.String()}, Remedies: []string{"REPAIR", "WAIVE", "REQUEST_REQUIREMENT_CHANGE", "ABORT"},
	}
	ask := app.PendingAskFace{RequestID: "blocked", Control: workflow.ControlValidation, Validation: request, Options: []workflow.AskOption{
		{ID: "waive", Label: "豁免所选检查"}, {ID: "requirement", Label: "修订需求"},
		{ID: "abort", Label: "终止流程"}, {ID: "decline", Label: "保留当前阻塞"},
	}}
	other := workflow.TaskKey{Node: "validation", Step: "qa.execution", Scope: "other"}
	candidate := app.ControlCandidate{Run: app.Run{PendingAsks: []app.PendingAskFace{ask}, DutyNames: map[workflow.TaskKey]string{target: "黑盒用例执行", other: "白盒用例执行"}}}
	if text := workflowControlPresentation(candidate, false).text(); strings.Contains(text, "再执行这项工作一次") || strings.Contains(text, target.String()) ||
		!strings.Contains(text, "黑盒用例执行") || strings.Contains(text, "白盒") {
		t.Errorf("unavailable action in the pending question: %s", text)
	}
	for _, option := range ask.Options {
		t.Run(string(option.ID), func(t *testing.T) {
			decision := &workflow.DecidePayload{Request: "blocked", Choice: option.ID}
			if option.ID != "decline" {
				decision.Validation = &workflow.ValidationDecision{}
			}
			if option.ID == "waive" {
				decision.Validation.Obligations = []string{target.String()}
			}
			candidate.Event = workflow.Event{Kind: workflow.KindDecide, Decide: decision}
			item := workflowControlPresentation(candidate, false)
			card, err := item.card()
			if err != nil {
				t.Fatal(err)
			}
			form, err := workflowControlForm(candidate)
			if err != nil {
				t.Fatal(err)
			}
			hint := form.RequestedSchema["properties"].(map[string]any)["reason"].(map[string]any)["description"].(string)
			if strings.Contains(hint, "在这里写要改什么") != (option.ID == "requirement") {
				t.Errorf("the note explains another choice: %s", hint)
			}
			body := item.text()
			for _, text := range []string{body, card} {
				if !strings.Contains(text, option.Label) || strings.Contains(text, "再执行这项工作一次") || strings.Contains(text, target.String()) {
					t.Errorf("missing or incorrect selected operation: %s", text)
				}
				for _, other := range ask.Options {
					effect, _, _ := strings.Cut(workflowOptionEffect(ask, other.ID), "。")
					if strings.Contains(text, effect) != (other.ID == option.ID) {
						t.Errorf("explanation does not state the effect of only the selected action: %s", text)
					}
				}
			}
			if !strings.Contains(body, workflowOptionEffect(ask, option.ID)) {
				t.Errorf("the conversation omitted part of the selected effect: %s", body)
			}
			if option.ID == "waive" && (!strings.Contains(body, "检查项 1：黑盒用例执行") || !strings.Contains(body, "不记为通过")) {
				t.Errorf("missing scope or effect of the waiver: %s", body)
			}
		})
	}
}

func TestValidationQuestionIdentifiesTheBoundGate(t *testing.T) {
	key := workflow.TaskKey{Node: "validation", Step: "gate", Scope: "internal-scope"}
	request := &workflow.ValidationRequest{Kind: "DISPOSE", Target: key.String(), Binding: workflow.WorkBinding{WaveID: "current", Task: key}, Obligations: []string{key.String()}}
	ask := app.PendingAskFace{RequestID: "retry", Control: workflow.ControlValidation, Validation: request, Options: []workflow.AskOption{
		{ID: "approve", Label: request.ApprovalLabel()}, {ID: "decline", Label: "保留当前阻塞"},
	}}
	run := app.Run{PendingAsks: []app.PendingAskFace{ask}, DutyNames: map[workflow.TaskKey]string{key: "质量门：compatibility"}}
	preview := app.ControlCandidate{Run: run, Event: workflow.Event{Decide: &workflow.DecidePayload{Request: "retry"}}}
	if text := workflowControlPresentation(preview, false).text(); !strings.HasPrefix(text, "「质量门：compatibility」") || strings.Contains(text, "internal-scope") {
		t.Fatal("the gate was not identified before elicitation", text)
	}
}

func TestValidationQuestionListsEveryTarget(t *testing.T) {
	black := workflow.TaskKey{Node: "validation", Step: "qa.execution", Scope: "private-a"}
	white := workflow.TaskKey{Node: "validation", Step: "qa.execution", Scope: "private-b"}
	request := &workflow.ValidationRequest{Kind: "QA_RETRY", Binding: workflow.WorkBinding{WaveID: "current"}, Target: "current", Obligations: []string{black.String(), white.String()}}
	ask := app.PendingAskFace{RequestID: "retry", Control: workflow.ControlValidation, Validation: request, Options: []workflow.AskOption{
		{ID: "approve", Label: request.ApprovalLabel()}, {ID: "decline", Label: "保留当前阻塞"},
	}}
	run := app.Run{RunID: "current", Next: workflow.NextResult{Kind: workflow.KindAsk}, PendingAsks: []app.PendingAskFace{ask},
		DutyNames: map[workflow.TaskKey]string{black: "黑盒用例执行", white: "白盒用例执行"}}
	responses, _ := workflowQuestionResponses(run, "另一个执行暂时失联。")
	for name, input := range responses {
		t.Run(name, func(t *testing.T) {
			text := input
			if !strings.Contains(text, "保留当前阻塞") || !strings.Contains(text, "\n影响：本次检查：检查项 1：黑盒用例执行、检查项 2：白盒用例执行。") || strings.Contains(text, "「黑盒") || strings.Contains(text, "private-") {
				t.Fatal("the question did not list every target or singled one out", text)
			}
		})
	}
}
