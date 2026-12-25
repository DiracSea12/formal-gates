package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

const (
	WorkVerify   = "VERIFY"
	WorkJudge    = "JUDGE"
	WorkDecision = "DECISION"
)

// A WorkItem names the current original, independent of unrelated progress.
type WorkItem struct {
	Item         string
	Kind         string
	Review       *workflow.WorkerResult
	Adjudication *workflow.AdjudicationInput
	Decision     *ControlCandidate
	// Material is the closed developer question to open again.
	Material string
	// Action is the response that left a question to be opened again.
	Action string
}

func (run Run) workItem(kind, digest string) WorkItem {
	return WorkItem{Item: run.RunID + "/" + kind + "/" + digest, Kind: kind}
}

func WorkIdentity(item string) (string, string, error) {
	run, rest, _ := strings.Cut(item, "/")
	kind, digest, _ := strings.Cut(rest, "/")
	if run == "" || kind == "" || digest == "" {
		return "", "", fmt.Errorf("invalid work item %q", item)
	}
	return run, kind, nil
}

func (run Run) ReopenItem(digest string) WorkItem {
	return run.workItem(WorkDecision, digest)
}

func (run Run) WorkItems() []WorkItem {
	var work []WorkItem
	for i := range run.ReviewVerifications {
		result := &run.ReviewVerifications[i]
		item := run.workItem(WorkVerify, result.Digest)
		item.Review = result
		work = append(work, item)
	}
	if run.Adjudication != nil {
		item := run.workItem(WorkJudge, run.Adjudication.Digest)
		item.Adjudication = run.Adjudication
		work = append(work, item)
	}
	if len(run.Review.UntoldRulings) != 0 {
		work = append(work, run.rulingShow())
	}
	for i := range run.PendingAsks {
		ask := &run.PendingAsks[i]
		preview := &ControlCandidate{
			Run:   run,
			Input: ControlInput{Ask: i + 1},
			Event: workflow.Event{Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID)}},
		}
		item := run.workItem(WorkDecision, preview.DecisionEffectDigest())
		if ask.Control == workflow.ControlRequestRequirementChange && ask.Package == nil {
			item = run.workItem(WorkRevise, run.revisionDigest())
		}
		item.Decision = preview
		work = append(work, item)
	}
	return work
}

// PrepareWorkAnswer prepares the main agent's answer that verifies a review,
// judges what waits for judgment or carries out a revision.
func (f *Application) PrepareWorkAnswer(item string, answer []byte) (ControlCandidate, error) {
	unlock, err := f.acquireControlReadWindow()
	if err != nil {
		return ControlCandidate{}, err
	}
	defer unlock()
	run, err := f.projectOrSummary(nil)
	if err != nil {
		return ControlCandidate{}, err
	}
	items := run.WorkItems()
	current := slices.IndexFunc(items, func(work WorkItem) bool { return work.Item == item })
	if current < 0 {
		return ControlCandidate{}, &workflow.RejectedError{Code: workflow.CodeStaleFreshness, Detail: item}
	}
	work := items[current]
	var submitted map[string]any
	if err := json.Unmarshal(answer, &submitted); err != nil {
		return ControlCandidate{}, err
	}
	var input ControlInput
	switch work.Kind {
	case WorkVerify:
		if err := worker.CheckVerification(len(work.Review.Review.Findings), submitted); err != nil {
			return ControlCandidate{}, err
		}
		input.ReviewVerification = &ReviewVerificationInput{}
		if err := json.Unmarshal(answer, input.ReviewVerification); err != nil {
			return ControlCandidate{}, err
		}
		input.ReviewVerification.Digest = work.Review.Digest
	case WorkJudge:
		if err := worker.CheckJudgments(work.Adjudication, submitted); err != nil {
			return ControlCandidate{}, err
		}
		input.Adjudication = &AdjudicationControl{}
		if err := json.Unmarshal(answer, input.Adjudication); err != nil {
			return ControlCandidate{}, err
		}
	case WorkRevise:
		blocking, plan := run.revisionsOwed()
		if err := worker.CheckRevision(blocking, plan, submitted); err != nil {
			return ControlCandidate{}, err
		}
		var revision struct{ Findings []RevisionStatement }
		if err := json.Unmarshal(answer, &revision); err != nil {
			return ControlCandidate{}, err
		}
		input.Ask, input.Request = work.Decision.Input.Ask, workflow.ControlRequestRequirementChange
		input.Requirement = &RequirementChangeInput{Revisions: revision.Findings}
	}
	return f.prepareControl(input, run)
}

// PrepareWorkReply prepares the user's answer to a work item. targets number
// the ones chosen from the list the selected option shows.
func (f *Application) PrepareWorkReply(item string, input ControlInput, targets []int) (ControlCandidate, error) {
	unlock, err := f.acquireControlReadWindow()
	if err != nil {
		return ControlCandidate{}, err
	}
	defer unlock()
	run, err := f.projectOrSummary(nil)
	if err != nil {
		return ControlCandidate{}, err
	}
	for _, work := range run.WorkItems() {
		if work.Item != item {
			continue
		}
		input.Ask = work.Decision.Input.Ask
		if len(targets) > 0 {
			input.Validation = &ValidationControlInput{TargetPositions: targets}
		}
		return f.prepareControlDecisions(run, []ControlInput{input})
	}
	revision, err := f.pendingRevision(run)
	if err != nil {
		return ControlCandidate{}, err
	}
	if revision != nil && item == run.ReopenItem(revision.proposalDigest()).Item {
		if input.Choice != RevisionProceed {
			return ControlCandidate{}, fmt.Errorf("choice %q is not offered for the prepared revision", input.Choice)
		}
		answer := revision.Input
		answer.Reason = input.Reason
		return f.prepareControl(answer, run)
	}
	return ControlCandidate{}, &workflow.RejectedError{Code: workflow.CodeStaleFreshness, Detail: item}
}

func (f *Application) ConversationOptions(run Run, ask PendingAskFace) ([]workflow.AskOption, error) {
	snapshot, err := f.engine.Load()
	if err != nil {
		return nil, err
	}
	var options []workflow.AskOption
	for _, option := range ask.Options {
		decision := &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Choice: option.ID}
		if ask.Continuation != nil {
			decision.Continuation = &workflow.NodeContinuationDecision{Work: ask.Continuation.Work}
		}
		if ask.Control == workflow.ControlRequestRequirementChange && option.ID == "proceed" {
			if !hasBoundRequirementDecision(run, ask) {
				continue
			}
			payload := run.PendingRequirementAsk.Package.Decision(ask.BaseRevision, "")
			decision.Requirement = &payload
		}
		if ask.Validation != nil && option.ID != "decline" {
			ask.Validation.BindChoice(decision)
		}
		err := f.validateConversationControl(snapshot.State, workflow.Event{Decide: decision})
		var required *UserWindowRequired
		if errors.As(err, &required) {
			continue
		}
		if err != nil {
			return nil, err
		}
		options = append(options, option)
	}
	return options, nil
}

func (f *Application) PendingReviewInvalidations(run Run) ([]ControlCandidate, error) {
	if len(run.ReviewVerifications) == 0 {
		return nil, nil
	}
	return f.originalControlCandidates(run, func(candidate ControlCandidate) bool {
		observation := candidate.Event.Observation
		return observation != nil && observation.Review != nil && observation.Review.InvalidReason != "" &&
			slices.ContainsFunc(run.ReviewVerifications, func(result workflow.WorkerResult) bool {
				return result.Digest == observation.Review.ResultDigest
			})
	}, false)
}
