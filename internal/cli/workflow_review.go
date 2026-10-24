package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/review"
)

// workflowReviewFeedback renders original reports independently of transport
// choices and current finding dispositions. It never substitutes verification
// or a current aggregate status for the reviewer's original evidence.
func workflowReviewFeedback(face facade.ReviewFace) string {
	var out strings.Builder
	field := func(label, text string) {
		if text != "" {
			fmt.Fprintf(&out, "%s：\n%s\n", label, text)
		}
	}
	finding := func(number int, original review.Finding) {
		fmt.Fprintf(&out, "\n意见 %d [%s]：%s\n", number, original.Severity, original.Message)
		field("原定级理由", original.SeverityRationale)
		field("原分类", original.Category)
		field("需求依据", original.Requirement)
		field("正常路径", original.NormalPath)
		field("实际问题", original.ActualError)
		field("延期影响", original.DeferralImpact)
		field("证据位置", strings.Join(original.Locations, "\n"))
		for _, item := range []struct{ label, text string }{{"审查者范围核验", original.Verification.Scope}, {"审查者定级核验", original.Verification.Severity}, {"审查者因果核验", original.Verification.Causality}, {"审查者复现核验", original.Verification.Reproduction}, {"审查者分类核验", original.Verification.Classification}} {
			field(item.label, item.text)
		}
	}
	for _, action := range face.Actions {
		title := map[string]string{"product-review": "产品审", "start-readiness": "技术审"}[action.Action]
		if title == "" {
			title = action.Action
		}
		for index, candidate := range action.Candidates {
			fmt.Fprintf(&out, "\n%s · 报告 %d · 原结论 %s\n", title, index+1, candidate.RawStatus)
			field("需求版本", candidate.RequirementRevision)
			field("原结论正文", candidate.Message)
			if candidate.Excluded {
				out.WriteString("本报告已被排除；原结论及意见仍完整保留。\n")
			}
			if len(candidate.Findings) == 0 {
				out.WriteString("本报告没有审查意见。\n")
			}
			for i, item := range candidate.Findings {
				finding(i+1, item.Evidence)
				decision := map[string]string{"CONFIRM": "已采纳，等待确认修订", "DISMISS": "已驳回", "DEFER": "已搁置，未声称修复", "RESEVERITIZE": "用户调整等级", "INVALIDATE_FINDING": "用户判定无效"}[item.EffectiveDecision]
				if decision == "" {
					decision = "等待用户决定"
				}
				field("用户处置", decision)
				field("用户处置理由", item.DecisionReason)
				if item.Revised {
					out.WriteString("已确认对应的需求或方案修订。\n")
				}
				if item.Severity != item.Evidence.Severity {
					field("用户决定后的有效等级", item.Severity)
				}
			}
			field("独立核验说明（不替代原反馈）", candidate.OperatorVerification.Evidence)
		}
		for _, source := range action.Unadmitted {
			fmt.Fprintf(&out, "\n%s · 原结论 %s · %s\n", title, source.Status, source.Admission)
			field("需求版本", source.RequirementRevision)
			field("原结论正文", source.Message)
			if len(source.Findings) == 0 {
				out.WriteString("本报告没有审查意见。\n")
			}
			for i, item := range source.Findings {
				finding(i+1, item)
			}
			field("接纳说明", source.Reason)
		}
	}
	return strings.TrimSpace(out.String())
}

func writeWorkflowReviewFeedback(out io.Writer, face facade.ReviewFace) error {
	text := workflowReviewFeedback(face)
	if text == "" {
		return nil
	}
	_, err := fmt.Fprintln(out, text)
	return err
}

// workflowToolResponse preserves the program result while exposing its complete
// business feedback as standard text content to the current MCP conversation.
type workflowToolResponse struct {
	json.RawMessage
	feedback string
}

func (r workflowToolResponse) String() string { return r.feedback }

func workflowToolPresentation(value any) any {
	view := value
	if raw, ok := value.(json.RawMessage); ok {
		if json.Unmarshal(raw, &view) != nil {
			return value
		}
	}
	feedback := []string{}
	var collect func(any)
	collect = func(value any) {
		switch current := value.(type) {
		case map[string]any:
			if text, ok := current["reviewFeedback"].(string); ok && text != "" {
				feedback = append(feedback, text)
			}
			keys := []string{}
			for key := range current {
				if key != "reviewFeedback" {
					keys = append(keys, key)
				}
			}
			sort.Strings(keys)
			for _, key := range keys {
				collect(current[key])
			}
		case []any:
			for _, item := range current {
				collect(item)
			}
		case []map[string]any:
			for _, item := range current {
				collect(item)
			}
		}
	}
	collect(view)
	if len(feedback) == 0 {
		return value
	}
	body, err := json.Marshal(value)
	if err != nil {
		return value
	}
	return workflowToolResponse{RawMessage: body, feedback: strings.Join(feedback, "\n\n")}
}

func writeTerminalReviewFeedback(streams IO, runs []facade.Run) error {
	terminal, ok := streams.Stderr.(*os.File)
	if !ok || !userTerminal(terminal) {
		return nil
	}
	for _, run := range runs {
		if err := writeWorkflowReviewFeedback(terminal, run.Review); err != nil {
			return err
		}
	}
	return nil
}
