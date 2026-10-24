package panel

import (
	"fmt"
	"slices"
	"strings"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/review"
)

// ReviewDocument is derived from the same original review projection as the CLI.
type ReviewDocument struct {
	RunID                 string                            `json:"runId"`
	Revision              uint64                            `json:"revision"`
	Review                facade.ReviewFace                 `json:"review"`
	Nodes                 []protocol.BusinessNode           `json:"nodes"`
	PendingRequirementAsk *facade.PendingRequirementAskFace `json:"pendingRequirementAsk,omitempty"`
}

func (b Backend) Reviews(runID string) (ReviewDocument, error) {
	run, err := openRun(b.Root, runID)
	if err != nil {
		return ReviewDocument{}, err
	}
	return ReviewDocument{RunID: run.RunID, Revision: run.Revision, Review: run.Review, Nodes: run.BusinessNodes, PendingRequirementAsk: run.PendingRequirementAsk}, nil
}

type keepRequirementRequest struct {
	RunID     string `json:"runId"`
	RequestID string `json:"requestId"`
	Revision  uint64 `json:"revision"`
}

func (b Backend) keepRequirement(input keepRequirementRequest) error {
	f, err := facade.Open(b.Root, input.RunID)
	if err != nil {
		return err
	}
	run, err := f.Show()
	if err != nil {
		return err
	}
	if run.Revision != input.Revision {
		return fmt.Errorf("流程已经变化，请重新查看当前需求确认")
	}
	for index, ask := range run.PendingAsks {
		if ask.Control != protocol.ControlRequestRequirementChange || ask.RequestID != input.RequestID {
			continue
		}
		candidate, err := f.PrepareControl(facade.ControlInput{Ask: index + 1, Choice: "abort"})
		if err != nil {
			return err
		}
		if candidate.Run.Revision != input.Revision || candidate.Event.Decide == nil || string(candidate.Event.Decide.Request) != input.RequestID {
			return fmt.Errorf("需求确认已经变化，请重新查看")
		}
		_, _, err = f.SubmitUserControl(candidate, func(any) error { return nil })
		return err
	}
	return fmt.Errorf("该需求确认已处理或不再等待决定，请刷新流程")
}

type reviewDispositionRequest struct {
	RunID             string `json:"runId"`
	Action            string `json:"action"`
	ResultDigest      string `json:"resultDigest"`
	FindingDigest     string `json:"findingDigest"`
	EffectiveRevision int    `json:"effectiveRevision"`
	Decision          string `json:"decision"`
	Reason            string `json:"reason"`
	RequestID         string `json:"requestId,omitempty"`
}

func (b Backend) disposeReview(input reviewDispositionRequest) error {
	if !slices.Contains([]string{"CONFIRM", "DISMISS", "DEFER"}, input.Decision) || strings.TrimSpace(input.Reason) == "" {
		return fmt.Errorf("选择采纳、驳回或搁置，并填写理由")
	}
	f, err := facade.Open(b.Root, input.RunID)
	if err != nil {
		return err
	}
	run, err := f.Show()
	if err != nil {
		return err
	}
	for _, action := range run.Review.Actions {
		if action.Action != input.Action {
			continue
		}
		if action.EffectiveRevision != input.EffectiveRevision {
			return fmt.Errorf("审查处置已变化，请重新阅读当前反馈")
		}
		for _, candidate := range action.Candidates {
			if candidate.ResultDigest != input.ResultDigest || candidate.Excluded {
				continue
			}
			for _, finding := range candidate.Findings {
				if finding.Digest != input.FindingDigest || finding.EffectiveDecision != "" {
					continue
				}
				for index, ask := range run.PendingAsks {
					if ask.Control != protocol.ControlReviewFindingDecision {
						continue
					}
					if input.RequestID != "" && input.RequestID != ask.RequestID {
						continue
					}
					if !slices.ContainsFunc(ask.Options, func(option protocol.AskOption) bool {
						return string(option.ID) == strings.ToLower(input.Decision)+":"+finding.ID
					}) {
						continue
					}
					control, err := f.PrepareControl(facade.ControlInput{Ask: index + 1, Choice: input.Decision, Reason: input.Reason})
					if err != nil {
						return err
					}
					if control.Run.Revision != run.Revision || control.Event.Decide == nil || string(control.Event.Decide.Request) != ask.RequestID {
						return fmt.Errorf("审查反馈已变化，请重新阅读当前反馈后确认")
					}
					_, _, err = f.SubmitUserControl(control, func(any) error { return nil })
					return err
				}
			}
		}
	}
	return fmt.Errorf("该意见已处理或不再属于当前待决定反馈，请刷新后查看")
}

// ReviewWindow scopes one presentation to a run; original Asks own its decisions.
type ReviewWindow struct {
	RunID string `json:"runId"`
}

type reviewPrompt struct {
	ReviewWindow
	RequestID         string         `json:"requestId"`
	Action            string         `json:"action"`
	ResultDigest      string         `json:"resultDigest"`
	FindingDigest     string         `json:"findingDigest"`
	EffectiveRevision int            `json:"effectiveRevision"`
	Message           string         `json:"message"`
	Status            string         `json:"status"`
	Finding           review.Finding `json:"finding"`
}

func (b Backend) ReviewPrompt(input ReviewWindow) (reviewPrompt, error) {
	run, err := openRun(b.Root, input.RunID)
	if err != nil {
		return reviewPrompt{}, err
	}
	for _, ask := range run.PendingAsks {
		if ask.Control != protocol.ControlReviewFindingDecision {
			continue
		}
		for _, action := range run.Review.Actions {
			for _, candidate := range action.Candidates {
				if candidate.Excluded {
					continue
				}
				for _, finding := range candidate.Findings {
					if finding.EffectiveDecision != "" || !slices.ContainsFunc(ask.Options, func(option protocol.AskOption) bool { return string(option.ID) == "confirm:"+finding.ID }) {
						continue
					}
					return reviewPrompt{ReviewWindow: input, RequestID: ask.RequestID, Action: action.Action, ResultDigest: candidate.ResultDigest, FindingDigest: finding.Digest, EffectiveRevision: action.EffectiveRevision, Message: candidate.Message, Status: candidate.RawStatus, Finding: finding.Evidence}, nil
				}
			}
		}
	}
	return reviewPrompt{}, fmt.Errorf("该审查意见已处理或不再等待决定，请重新查看当前反馈")
}

type continuationRequest struct {
	RunID  string `json:"runId"`
	Node   int    `json:"node"`
	Digest string `json:"digest,omitempty"`
	Reason string `json:"reason,omitempty"`
}

func (b Backend) continuation(input continuationRequest, apply bool) (*protocol.NodeContinuationPreview, error) {
	f, err := facade.Open(b.Root, input.RunID)
	if err != nil {
		return nil, err
	}
	candidate, err := f.PrepareControl(facade.ControlInput{Node: input.Node, Reason: input.Reason})
	if err != nil {
		return nil, err
	}
	preview := candidate.Continuation
	if preview == nil {
		return nil, fmt.Errorf("操作缺少当前影响预览")
	}
	if !apply {
		return preview, nil
	}
	if input.Digest != preview.Digest {
		return nil, fmt.Errorf("流程或影响范围已经变化，请重新查看并确认")
	}
	if strings.TrimSpace(input.Reason) == "" {
		return nil, fmt.Errorf("请填写本次回退或跳过的原因")
	}
	_, pending, err := f.SubmitUserControl(candidate, func(any) error { return nil })
	if err != nil {
		return nil, err
	}
	for index, ask := range pending.PendingAsks {
		if ask.Control != protocol.ControlContinueNode || ask.Continuation == nil || ask.Continuation.Digest != input.Digest {
			continue
		}
		decision, err := f.PrepareControl(facade.ControlInput{Ask: index + 1, Choice: "approve", Reason: input.Reason})
		if err != nil {
			return nil, err
		}
		_, _, err = f.SubmitUserControl(decision, func(any) error { return nil })
		return preview, err
	}
	return nil, fmt.Errorf("原操作不再等待确认，请刷新流程")
}
