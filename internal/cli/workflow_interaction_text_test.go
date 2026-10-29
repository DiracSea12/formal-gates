package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/harness"
	uv "github.com/charmbracelet/ultraviolet"
)

func TestWorkflowForegroundFeedbackOwnsReadableResponse(t *testing.T) {
	run := originalReviewFeedbackFixture()
	for _, foreground := range []string{"当前只需决定是否采用这版材料。", workflowReviewFeedback(run.Review)} {
		value := map[string]any{"boundary": "HOST_FEEDBACK", "feedback": foreground, "run": workflowRunView(run), "children": []any{map[string]any{"run": workflowRunView(run)}}}
		before := mustJSON(t, value)
		for _, input := range []any{value, json.RawMessage(before)} {
			got, ok := workflowToolPresentation(input).(workflowToolResponse)
			if !ok || got.String() != foreground || !bytes.Equal(got.RawMessage, before) {
				t.Fatal("foreground or original structured payload changed", got.String())
			}
		}
	}
	value := map[string]any{"boundary": "ASK", "run": map[string]any{"runId": run.RunID, "reviewFeedback": workflowReviewFeedback(run.Review), "questions": []map[string]any{{"control": protocol.ControlAbort, "options": []map[string]any{{"choice": "abort", "label": "Abort the run"}, {"choice": "decline", "label": "Keep the run"}}}}}}
	got := workflowToolPresentation(value).(workflowToolResponse)
	if strings.Contains(got.String(), "Original concern") || !strings.Contains(got.String(), "待决定：终止流程") || !strings.Contains(got.String(), "Abort the run") || !strings.Contains(got.String(), "Keep the run") || !bytes.Equal(got.RawMessage, mustJSON(t, value)) {
		t.Fatal("next boundary repeated background review or lost actual choices", got.String())
	}
}

// Keyboard event replay exercises the actual editor and field loop. It does
// not stand in for terminal admission or a person's input authorization.
func interactionKeyboard(text string, output *bytes.Buffer) *workflowTerminal {
	return &workflowTerminal{ctx: context.Background(), output: output, pending: []uv.Event{uv.PasteEvent{Content: text}}}
}

func TestTerminalReviewRequiresReasonOrExplicitCancellation(t *testing.T) {
	if !userTerminal(os.Stdout) {
		t.Skip("keyboard editor requires a console; run the compiled test binary in a terminal")
	}
	for _, item := range []struct{ input, choice, reason string }{
		{"1\n\n", "CONFIRM", facade.AcceptedReviewWithoutComment},
		{"2\n\n补填的明确理由\n", "DISMISS", "补填的明确理由"},
		{"3\n\n0\n", "", ""},
	} {
		var out bytes.Buffer
		choice, reason, err := readTerminalReviewDisposition(IO{Stderr: &out}, interactionKeyboard(item.input, &out))
		if err != nil || choice != item.choice || reason != item.reason {
			t.Fatal("terminal fabricated or discarded a semantic choice", choice, reason, err)
		}
		if item.input[0] != '1' && !strings.Contains(out.String(), "本次处置尚未提交") {
			t.Fatal("missing reason was silently treated as cancellation", out.String())
		}
	}
}

func TestWorkflowControlLabelsRetainCustomMeaningAndEnums(t *testing.T) {
	options := []protocol.AskOption{{ID: "approve", Label: "Approve a specifically named business exception"}, {ID: "decline", Label: "Keep the obligation blocked"}}
	for _, control := range []protocol.ControlKind{protocol.ControlSelectRoute, protocol.ControlValidation, protocol.ControlRecovery} {
		ask := facade.PendingAskFace{RequestID: "original", Control: control, Options: options}
		run := facade.Run{PendingAsks: []facade.PendingAskFace{ask}}
		candidate := facade.ControlCandidate{Run: run, Event: protocol.Event{Decide: &protocol.DecidePayload{Request: "original", Choice: "approve"}}}
		if got := workflowControlConfirmationForm(candidate).Message; got != options[0].Label || !strings.Contains(workflowControlDecisionText(candidate), "本次操作："+options[0].Label) {
			t.Fatal("custom label translated from its ID", got)
		}
		cancelled := errors.New("user cancelled the original choice")
		calls := 0
		_, err := readWorkflowControlChoice(IO{nativeForm: func(value any) error {
			calls++
			form := value.(*harness.Form)
			choice := form.RequestedSchema["properties"].(map[string]any)["choice"].(map[string]any)
			if !reflect.DeepEqual(choice["enum"], []string{"approve", "decline"}) || !reflect.DeepEqual(choice["enumNames"], []string{options[0].Label, options[1].Label}) || form.Message != workflowControlTitle(control) {
				t.Fatal("form changed the original labels, choices or Chinese question", form)
			}
			return cancelled
		}}, run, ask)
		if !errors.Is(err, cancelled) || calls != 1 {
			t.Fatal("original choice cancellation was lost", calls, err)
		}
	}
	form := workflowChoiceProperty("当前操作", []protocol.AskOption{{ID: "approve", Label: "批准本次操作"}, {ID: "decline", Label: "保留待办"}})
	if !reflect.DeepEqual(form["enum"], []string{"approve", "decline"}) || form["default"] != nil || !reflect.DeepEqual(form["enumNames"], []string{"批准本次操作", "保留待办"}) {
		t.Fatal("display label changed actual semantic choices", form)
	}
}

func TestReviewPresentationPreservesProblemMarkdownWithoutOriginalReportDump(t *testing.T) {
	run := originalReviewFeedbackFixture()
	run.Review.Actions[1].Unadmitted[0].Findings[0].Message += "\n\n```text\n实际问题代码示例\n```"
	body, _ := workflowReviewDecisionText(run)
	if !strings.Contains(body, "```text\n实际问题代码示例\n```") || strings.Contains(body, "Original product conclusion") {
		t.Fatal("current problem markdown was changed or settled report was dumped", body)
	}
}

func TestNativeControlRejectsMissingRequiredReason(t *testing.T) {
	for _, reason := range []string{"", "  "} {
		form := harness.Form{RequestedSchema: map[string]any{"properties": map[string]any{
			"choice": workflowChoiceProperty("本次操作", []protocol.AskOption{{ID: "approve", Label: "授权本次处理"}}),
			"reason": map[string]any{"type": "string", "title": "决定理由"},
			"remedy": map[string]any{"type": "string", "title": "后续措施"},
		}}}
		calls := 0
		err := readWorkflowNativeControlForm(func(value any) error {
			calls++
			page := value.(*harness.Form)
			if _, ok := page.RequestedSchema["properties"].(map[string]any)["remedy"]; !ok {
				t.Fatal("decision fields were split across forms")
			}
			page.Content, _ = json.Marshal(map[string]string{"choice": "approve", "reason": reason, "remedy": "retry"})
			return nil
		}, &form, []string{"choice", "reason", "remedy"})
		if err == nil || calls != 1 {
			t.Fatal("missing reason did not reject the original response", calls, string(form.Content), err)
		}
	}
}
