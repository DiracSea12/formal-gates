package cli

import (
	"fmt"
	"slices"
	"strings"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/harness"
)

const acceptedReviewWithoutComment = "Accepted without an additional comment."

// Original finding Asks own disposition, freshness and recovery. The current
// host supplies semantic form content independently of its permission mode.
func presentWorkflowReviewConfirmations(streams IO, f *facade.Facade, root string) error {
	runs, err := f.ControlRuns()
	if err != nil {
		return err
	}
	for _, run := range runs {
		current, err := facade.Open(root, run.RunID)
		if err != nil {
			return err
		}
		if _, err := confirmWorkflowReviewFindings(streams, current, run); err != nil {
			return err
		}
	}
	return nil
}

func confirmWorkflowReviewFindings(streams IO, f *facade.Facade, run facade.Run) (bool, error) {
	index, finding, err := pendingReviewFinding(run)
	if err != nil || index < 0 {
		return false, err
	}
	if streams.nativeForm == nil {
		if _, err := terminalControlInput(streams); err == nil {
			return confirmTerminalReviewFindings(streams, f, run)
		}
		if err := writeWorkflowReviewFeedback(streams.Stderr, run.Review); err != nil {
			return false, err
		}
		return false, fmt.Errorf("USER_CONTROL_REQUIRED: the current host's native review form is unavailable; the original review decision remains pending\n%s", workflowReviewFeedback(run.Review))
	}
	changed := false
	for index >= 0 {
		ask := run.PendingAsks[index]
		message := "Review finding [" + finding.Severity + "]\n" + strings.Join(strings.Fields(finding.Evidence.Message), " ")
		if text := []rune(message); len(text) > 140 {
			message = string(text[:137]) + "..."
		}
		form := harness.Form{
			Message: message + "\nConfirm the review shown in the conversation. You may add a comment below.",
			RequestedSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"choice": map[string]any{"type": "string", "title": "Disposition", "description": "CONFIRM: adopt and await the revised materials; DISMISS: reject; DEFER: retain the concern for later", "enum": []string{"CONFIRM", "DISMISS", "DEFER"}},
					"reason": map[string]any{"type": "string", "title": "Comment (optional when accepting)", "description": "Add changes or context; rejecting or deferring requires a reason."},
				},
				"required": []string{"choice"},
			},
		}
		if err := streams.nativeForm(&form); err != nil {
			return changed, fmt.Errorf("USER_CONTROL_REQUIRED: original review decision remains pending: %w\n%s", err, workflowReviewFeedback(run.Review))
		}
		var answer struct {
			Choice string `json:"choice"`
			Reason string `json:"reason"`
		}
		if err := harness.StrictDecode(form.Content, &answer); err != nil {
			return changed, fmt.Errorf("invalid native review response: %w", err)
		}
		answer.Reason = strings.TrimSpace(answer.Reason)
		if !slices.Contains([]string{"CONFIRM", "DISMISS", "DEFER"}, answer.Choice) {
			return changed, fmt.Errorf("native review response requires an offered disposition")
		}
		if answer.Reason == "" {
			if answer.Choice != "CONFIRM" {
				return changed, fmt.Errorf("rejecting or deferring a finding requires a reason")
			}
			answer.Reason = acceptedReviewWithoutComment
		}
		current, err := f.Show()
		if err != nil {
			return changed, err
		}
		if current.Revision != run.Revision {
			return changed, fmt.Errorf("review feedback changed while awaiting the current host; read the current report before deciding")
		}
		candidate, err := f.PrepareControl(facade.ControlInput{Ask: index + 1, Choice: answer.Choice, Reason: answer.Reason})
		if err != nil {
			return changed, err
		}
		if candidate.Run.Revision != run.Revision || candidate.Event.Decide == nil || string(candidate.Event.Decide.Request) != ask.RequestID {
			return changed, fmt.Errorf("native review response no longer belongs to the original finding Ask")
		}
		_, run, err = f.SubmitUserControl(candidate, func(any) error { return nil })
		if err != nil {
			return changed, err
		}
		changed = true
		index, finding, err = pendingReviewFinding(run)
		if err != nil {
			return changed, err
		}
	}
	return changed, nil
}

func pendingReviewFinding(run facade.Run) (int, facade.ReviewFindingFace, error) {
	for index, ask := range run.PendingAsks {
		if ask.Control != protocol.ControlReviewFindingDecision {
			continue
		}
		for _, action := range run.Review.Actions {
			for _, candidate := range action.Candidates {
				if candidate.Excluded {
					continue
				}
				for _, finding := range candidate.Findings {
					if finding.EffectiveDecision == "" && slices.ContainsFunc(ask.Options, func(option protocol.AskOption) bool { return string(option.ID) == "confirm:"+finding.ID }) {
						return index, finding, nil
					}
				}
			}
		}
		return -1, facade.ReviewFindingFace{}, fmt.Errorf("pending review Ask has no original admitted finding")
	}
	return -1, facade.ReviewFindingFace{}, nil
}
