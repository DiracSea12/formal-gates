package app

import (
	"fmt"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
)

type DecisionGroup struct {
	Channel DecisionChannel
	Offers  []PreparedControlDecision
	// Revision is the prepared answer to the pending requirement revision.
	Revision *ControlCandidate
	// proposals are the saved answers that need the user's own window.
	proposals []ControlCandidate
	actions   map[string]string
	digest    string
}

// The whole group is the user's question. Its membership and effects can
// change independently of delivery of the original answer.
func (f *Application) PendingDecisions(run Run, channel DecisionChannel, actions map[string]string) (*DecisionGroup, error) {
	unlock, err := f.acquireControlReadWindow()
	if err != nil {
		return nil, err
	}
	defer unlock()
	return f.pendingDecisions(run, channel, actions)
}

func (f *Application) pendingDecisions(run Run, channel DecisionChannel, actions map[string]string) (*DecisionGroup, error) {
	offers, err := f.prepareControlDecisionGroup(run, nil, channel)
	if err != nil {
		return nil, err
	}
	group := &DecisionGroup{Channel: channel, Offers: offers, actions: actions}
	group.Revision, err = f.pendingRevision(run)
	if err != nil {
		return nil, err
	}
	if channel != DecisionConversation {
		group.proposals, err = f.PendingReviewInvalidations(run)
		if err != nil {
			return nil, err
		}
		if group.Revision != nil {
			group.proposals = append(group.proposals, *group.Revision)
		}
	}
	var effects []string
	for _, offer := range group.Offers {
		effects = append(effects, offer.Preview.DecisionEffectDigest())
	}
	if len(effects) != 0 {
		group.digest = definition.Digest([]byte(strings.Join(effects, "\n")))
	}
	return group, nil
}

// proposalDigest identifies the saved answer the user is asked to confirm.
func (candidate ControlCandidate) proposalDigest() string {
	if input := candidate.Input.ReviewVerification; input != nil {
		return definition.Digest([]byte(input.Digest + "\n" + input.InvalidReason))
	}
	request := candidate.Event.Request
	return definition.Digest([]byte(string(request.Request) + "\n" + request.Package.DeltaDigest + "\n" + request.Package.ImpactDigest))
}

func (group *DecisionGroup) InvalidationActions() map[string]string {
	actions := make(map[string]string, len(group.proposals))
	for _, candidate := range group.proposals {
		if input := candidate.Input.ReviewVerification; input != nil {
			actions[input.Digest] = group.actions[candidate.proposalDigest()]
		}
	}
	return actions
}

// RevisionDeclined reports that the user turned down the prepared revision.
func (group *DecisionGroup) RevisionDeclined() bool {
	return group.Revision != nil && group.actions[group.Revision.proposalDigest()] == "decline"
}

// reopenable reports a proposal whose window the user closed. A declined
// invalidation returns to its verification; a declined revision stays available.
func (group *DecisionGroup) reopenable(candidate *ControlCandidate) bool {
	action := group.actions[candidate.proposalDigest()]
	return action == "cancel" || action == "decline" && candidate.Event.Request != nil
}

func (group *DecisionGroup) Closed() bool {
	return group.actions[group.digest] != ""
}

// An explicit reopen takes precedence over a newly pending proposal.
func (group *DecisionGroup) Next(run Run, reopen string) (proposal *ControlCandidate, digest string, reopened bool) {
	if group.Closed() && run.ReopenItem(group.digest).Item == reopen {
		return nil, group.digest, true
	}
	for i := range group.proposals {
		candidate := &group.proposals[i]
		key := candidate.proposalDigest()
		switch {
		case group.reopenable(candidate):
			if run.ReopenItem(key).Item == reopen {
				return candidate, key, true
			}
		case proposal == nil && group.actions[key] == "":
			proposal, digest = candidate, key
		}
	}
	if proposal != nil {
		return proposal, digest, false
	}
	return nil, group.digest, false
}

// OpensForm reports that the next drive asks the user in a window.
func (group *DecisionGroup) OpensForm(run Run) bool {
	if group.Channel == DecisionConversation {
		return false
	}
	proposal, _, _ := group.Next(run, "")
	return proposal != nil || !group.Closed() && len(group.Offers) != 0
}

func (group *DecisionGroup) Offered(request workflow.RequestID) bool {
	if group.Closed() || group.Channel == DecisionConversation {
		return false
	}
	return slices.ContainsFunc(group.Offers, func(offer PreparedControlDecision) bool {
		return offer.Preview.Event.Decide.Request == request
	})
}

// RevisionWork is the decision on the prepared revision, answered in conversation.
func (group *DecisionGroup) RevisionWork(run Run) WorkItem {
	return run.ReopenItem(group.Revision.proposalDigest())
}

// DismissedQuestion identifies a developer question the user closed.
type DismissedQuestion struct {
	Material    string
	ReopenCount int
}

func (group *DecisionGroup) ReopenWork(run Run, dismissed []DismissedQuestion) []WorkItem {
	var choices []WorkItem
	for _, question := range dismissed {
		item := run.ReopenItem(definition.Digest(fmt.Appendf(nil, "%s\n%d", question.Material, question.ReopenCount)))
		item.Material = question.Material
		choices = append(choices, item)
	}
	for i := range group.proposals {
		candidate := &group.proposals[i]
		key := candidate.proposalDigest()
		if group.reopenable(candidate) {
			item := run.ReopenItem(key)
			item.Decision, item.Action = candidate, group.actions[key]
			choices = append(choices, item)
		}
	}
	if group.Closed() {
		item := run.ReopenItem(group.digest)
		item.Action = group.actions[group.digest]
		choices = append(choices, item)
	}
	return choices
}

func (f *Application) PrepareReopen(item string, channel DecisionChannel, actions map[string]string, dismissed []DismissedQuestion) (WorkItem, error) {
	unlock, err := f.acquireControlReadWindow()
	if err != nil {
		return WorkItem{}, err
	}
	defer unlock()
	run, err := f.projectOrSummary(nil)
	if err != nil {
		return WorkItem{}, err
	}
	group, err := f.pendingDecisions(run, channel, actions)
	if err != nil {
		return WorkItem{}, err
	}
	for _, choice := range group.ReopenWork(run, dismissed) {
		if choice.Item == item {
			return choice, nil
		}
	}
	return WorkItem{}, &workflow.RejectedError{Code: workflow.CodeStaleFreshness, Detail: item}
}
