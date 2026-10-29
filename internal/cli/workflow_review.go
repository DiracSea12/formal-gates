package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/review"
)

type workflowReviewFeedbackRequired struct {
	feedback string
	sources  []map[string]string
}

func (*workflowReviewFeedbackRequired) reason() string {
	return "REVIEW_FEEDBACK_REQUIRED: 尚有当前审查问题未呈现在当前聊天；请先说明本次问题和具体改法，再继续处理意见"
}

func (required *workflowReviewFeedbackRequired) Error() string {
	return required.reason() + "\n" + required.feedback
}

func requireWorkflowReviewFeedback(streams IO, run facade.Run) error {
	_, reports := workflowReviewDecisionText(run)
	if !slices.ContainsFunc(reports, func(report workflowReviewReport) bool { return report.NeedsPresentation }) {
		return nil
	}
	feedback := workflowReviewFeedback(run.Review)
	if feedback == "" {
		return nil
	}
	if streams.nativeForm == nil && streams.nativeConfirmation == nil && !workflowCodeModeConfirmation(streams) {
		original, _ := workflowReviewDecisionText(run)
		parts := []string{original}
		for _, text := range parts {
			if text == "" {
				continue
			}
			if streams.reviewOutput != nil {
				if err := streams.reviewOutput(text); err != nil {
					return err
				}
			} else if err := writeWorkflowReviewText(streams.Stderr, text); err != nil {
				return err
			}
		}
		return nil
	}
	var sources []map[string]string
	for _, report := range reports {
		if report.NeedsPresentation {
			sources = append(sources, report.Source)
		}
	}
	body, _ := json.Marshal(sources)
	if workflowPresentationContinues(streams, sources, "review:"+string(body)) {
		return nil
	}
	return &workflowReviewFeedbackRequired{feedback: feedback, sources: sources}
}

func workflowReviewOutput(streams IO) IO {
	if streams.reviewOutput == nil && streams.nativeSource == nil && streams.nativeForm == nil && streams.nativeConfirmation == nil {
		printed := map[string]bool{}
		var mutex sync.Mutex
		streams.reviewOutput = func(text string) error {
			mutex.Lock()
			defer mutex.Unlock()
			if printed[text] {
				return nil
			}
			if err := writeWorkflowReviewText(streams.Stderr, text); err != nil {
				return err
			}
			printed[text] = true
			return nil
		}
	}
	return streams
}

// NeedsPresentation marks the reports the user reads in chat before the next
// interaction. A result still awaiting independent verification (admission
// PENDING) is not presented yet: its admission outcome, either the candidate
// the user disposes of or the rejection, is presented once instead. Its text
// remains in the readable projection.
type workflowReviewReport struct {
	Text              string
	Source            map[string]string
	NeedsPresentation bool
}

func workflowReviewDecisionText(run facade.Run) (string, []workflowReviewReport) {
	var reports []workflowReviewReport
	appendFinding := func(action, dispatch, revision, resultDigest, findingDigest string, report, number int, finding review.Finding, severity string, present bool) {
		text := fmt.Sprintf("%s · 报告 %d · 意见 %d [%s]：%s", workflowReviewActionTitle(action), report, number, severity, finding.Message)
		if finding.ActualError != "" {
			text += "\n问题：" + finding.ActualError
		}
		if finding.DeferralImpact != "" {
			text += "\n影响：" + finding.DeferralImpact
		}
		reports = append(reports, workflowReviewReport{Text: text, NeedsPresentation: present, Source: map[string]string{"runId": run.RunID, "action": action, "dispatchId": dispatch, "revision": revision, "resultDigest": resultDigest, "findingDigest": findingDigest, "finding": fmt.Sprint(number)}})
	}
	lastAction := -1
	for index, action := range run.Review.Actions {
		if len(action.Candidates) != 0 || len(action.Unadmitted) != 0 {
			lastAction = index
		}
	}
	for actionIndex, action := range run.Review.Actions {
		for index, candidate := range action.Candidates {
			if candidate.Excluded {
				continue
			}
			if len(candidate.Findings) == 0 && index == len(action.Candidates)-1 && actionIndex == lastAction {
				text := fmt.Sprintf("%s：%s，没有待处理意见。", workflowReviewActionTitle(action.Action), candidate.RawStatus)
				if candidate.RawStatus != "PASS" {
					text = fmt.Sprintf("%s：原报告状态为 %s，未提供具体意见；原阻塞状态保留。", workflowReviewActionTitle(action.Action), candidate.RawStatus)
				}
				reports = append(reports, workflowReviewReport{Text: text, NeedsPresentation: candidate.RawStatus != "PASS", Source: map[string]string{"runId": run.RunID, "action": action.Action, "dispatchId": candidate.DispatchID, "revision": candidate.RequirementRevision, "resultDigest": candidate.ResultDigest, "finding": "0"}})
			}
			for number, finding := range candidate.Findings {
				if finding.EffectiveDecision == "" {
					appendFinding(action.Action, candidate.DispatchID, candidate.RequirementRevision, candidate.ResultDigest, finding.Digest, index+1, number+1, finding.Evidence, finding.Severity, true)
				}
			}
		}
		for _, source := range action.Unadmitted {
			rejected := source.Admission != "PENDING"
			for number, finding := range source.Findings {
				appendFinding(action.Action, source.DispatchID, source.RequirementRevision, source.ResultDigest, finding.Digest, len(action.Candidates)+1, number+1, finding, finding.Severity, rejected)
			}
			if len(source.Findings) == 0 {
				text := fmt.Sprintf("%s：原结果尚未接纳（原状态 %s），未提供具体意见。", workflowReviewActionTitle(action.Action), source.Status)
				if source.Reason != "" {
					text += "\n问题：" + source.Reason
				}
				reports = append(reports, workflowReviewReport{Text: text, NeedsPresentation: rejected, Source: map[string]string{"runId": run.RunID, "action": action.Action, "dispatchId": source.DispatchID, "revision": source.RequirementRevision, "resultDigest": source.ResultDigest, "admission": source.Admission, "finding": "0"}})
			}
		}
	}
	parts := make([]string, 0, len(reports))
	for _, report := range reports {
		parts = append(parts, report.Text)
	}
	return strings.Join(parts, "\n\n"), reports
}

func workflowReviewFeedbackSources(run facade.Run) []map[string]string {
	_, reports := workflowReviewDecisionText(run)
	var sources []map[string]string
	for _, report := range reports {
		sources = append(sources, report.Source)
	}
	return sources
}

func workflowReviewActionTitle(action string) string {
	switch action {
	case "product-review":
		return "产品审"
	case "start-readiness":
		return "技术审"
	}
	return action
}

func workflowReviewFeedback(face facade.ReviewFace) string {
	text, _ := workflowReviewDecisionText(facade.Run{Review: face})
	return text
}

func writeWorkflowReviewFeedback(out io.Writer, face facade.ReviewFace) error {
	text := workflowReviewFeedback(face)
	if text == "" {
		return nil
	}
	return writeWorkflowReviewText(out, text)
}

func writeWorkflowReviewText(out io.Writer, text string) error {
	if out == nil {
		return &workflowReviewFeedbackRequired{feedback: text}
	}
	n, err := io.WriteString(out, text+"\n")
	if err == nil && n != len(text)+1 {
		err = io.ErrShortWrite
	}
	return err
}

// workflowToolResponse preserves the original program result and exposes the
// current problem and correction as standard conversation text.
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
			if text, ok := current["feedback"].(string); ok && text != "" {
				// The foreground boundary owns this response, including child work.
				feedback = append(feedback, text)
				return
			}
			if _, consumption := current["boundary"].(string); consumption {
				collect(current["children"])
				return
			}
			if text, ok := current["reviewFeedback"].(string); ok && text != "" {
				feedback = append(feedback, text)
			}
			keys := []string{}
			for key := range current {
				if key != "reviewFeedback" && key != "feedback" {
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
		if current, ok := view.(map[string]any); ok {
			if _, consumption := current["boundary"].(string); consumption {
				feedback = append(feedback, workflowConsumptionText(current))
			}
		}
		if len(feedback) == 0 {
			return value
		}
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
		if err := requireWorkflowReviewFeedback(streams, run); err != nil {
			return err
		}
	}
	return nil
}
