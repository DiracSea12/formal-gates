package workflow

// ReleasedBy identifies the parent that published this exact slice run.
func (s *State) ReleasedBy(parent *State) bool {
	return s != nil && s.SliceChild != nil && parent != nil && parent.RunID == s.SliceChild.MasterRunID &&
		parent.SliceChildren[s.SliceChild.SliceID] == s.RunID
}

func (s *State) ControllerParent() string {
	if s.OwnerSession == "" && s.OwnerTranscript == "" && s.SliceChild != nil {
		return s.SliceChild.MasterRunID
	}
	return ""
}

// ControllerState is the original source of a run's host session and transcript.
func (s *State) ControllerState(parent *State) *State {
	if s.ControllerParent() == "" {
		return s
	}
	if s.ReleasedBy(parent) && parent.RunProvider == s.RunProvider {
		return parent
	}
	return nil
}

// RequirementImpact retains the operator's complete changed and transitive
// inventory. The same package binds each work disposition.
type RequirementImpact struct {
	ChangedItems      []string `json:"changedItems"`
	TransitiveImpacts []string `json:"transitiveImpacts"`
	CarryReasons      []string `json:"carryReasons"`
	// ChangedPoints are the requirement points whose meaning the revision
	// changes. Redone work, reopened cases and what the user is shown all
	// follow from them.
	ChangedPoints []string `json:"changedPoints,omitempty"`
	// RewordedPoints are the requirement points whose text the revision changes,
	// whether or not their meaning does.
	RewordedPoints []string `json:"rewordedPoints,omitempty"`
}

// Points lists the changed points. A decision without an impact changes none.
func (impact *RequirementImpact) Points() []string {
	if impact == nil {
		return nil
	}
	return impact.ChangedPoints
}

// ChildRequirementDecision binds a child's exact work and material inventory to
// the parent's confirmation. Evidence digests identify original bytes, not a
// rewritten copy of those bytes under the new revision.
type ChildRequirementDecision struct {
	EnteredMainline      bool                      `json:"enteredMainline,omitempty"`
	ChildRunID           string                    `json:"childRunId"`
	SliceID              string                    `json:"sliceId"`
	RequirementRevision  string                    `json:"requirementRevision"`
	WorkDecisions        []RequirementWorkDecision `json:"workDecisions"`
	ReceiptDigest        string                    `json:"receiptDigest,omitempty"`
	ReceiptDisposition   string                    `json:"receiptDisposition,omitempty"`
	CandidateDigest      string                    `json:"candidateDigest,omitempty"`
	CandidateDisposition string                    `json:"candidateDisposition,omitempty"`
	RouteDigest          string                    `json:"routeDigest"`
	RouteDisposition     string                    `json:"routeDisposition"`
	Reason               string                    `json:"reason"`
}

// ParentRequirementAuthority references the existing master request and accepted
// confirmation. The local child revision always belongs to its own store.
type ParentRequirementAuthority struct {
	RequestID      string             `json:"requestId"`
	RequestDigest  string             `json:"requestDigest"`
	DecisionDigest string             `json:"decisionDigest,omitempty"`
	Pending        bool               `json:"pending"`
	Confirmation   *ConfirmedRevision `json:"confirmation,omitempty"`
}

// ChildRequirementMaterial derives the disposition of this child's plan and
// results from the decided work: redoing any of it replaces all of them.
func (s *State) ChildRequirementMaterial(work []RequirementWorkDecision) ChildRequirementDecision {
	disposition, reason := RequirementWorkCarry, "程序推导：本分片没有需要重做的工作，沿用"
	for _, choice := range work {
		if choice.Disposition == RequirementWorkRedo {
			disposition, reason = RequirementWorkRedo, choice.Reason
			break
		}
	}
	d := ChildRequirementDecision{ChildRunID: s.RunID, SliceID: s.SliceChild.SliceID, RequirementRevision: s.RequirementRevision(), WorkDecisions: work, RouteDigest: s.validationRouteDigest(s.RouteConfirmed), RouteDisposition: disposition, Reason: reason}
	if s.SliceReceipt != nil {
		d.ReceiptDigest, d.ReceiptDisposition = s.SliceReceipt.Digest, disposition
	}
	if s.Validation != nil && s.Validation.Candidate != nil {
		d.CandidateDigest, d.CandidateDisposition = s.Validation.Candidate.Digest, disposition
	}
	return d
}

func (s *State) childRequirementDecision(childID string) (*ConfirmedRevision, *ChildRequirementDecision) {
	for i := len(s.RequirementRevisions) - 1; i >= 0; i-- {
		entry := &s.RequirementRevisions[i]
		for j := range entry.Children {
			if entry.Children[j].ChildRunID == childID {
				return entry, &entry.Children[j]
			}
		}
	}
	return nil, nil
}

// SyncParentRequirement is used under the application's parent→child write window by
// normal submission and Drive recovery. It applies the same requirement handler
// as local confirmations, without inventing a second child user decision.
func (e *Evaluation) SyncParentRequirement(parent *State) error {
	revision, s := e.before.Revision, e.before.State
	if s.SliceChild == nil || s.Phase == PhaseTerminal {
		return nil
	}
	child, found := parent.CreationChildByRun(s.RunID)
	if !found {
		return e.CancelReplacedChild(parent)
	}
	if !s.ReleasedBy(parent) && s.Phase != PhasePreparing {
		return validationError("child has no current parent membership")
	}
	if !parent.preparedChild(child, s) {
		return validationError("child creation origin differs from its master")
	}
	if _, aborted := parent.AbortDecision(); aborted {
		return e.CancelChild(parent)
	}
	changed := false
	pending := false
	for id, ask := range parent.PendingAsks {
		if ask.Control != ControlRequestRequirementChange || !parent.PendingAskCurrent(ask, nil) {
			continue
		}
		authority := &ParentRequirementAuthority{RequestID: id, RequestDigest: parent.requestDigest(id), Pending: true}
		if digestOfCanonical(s.SliceChild.ParentChange) != digestOfCanonical(authority) {
			s.SliceChild.ParentChange = authority
			changed = true
		}
		pending = true
		break
	}
	if !pending {
		entry, choice := parent.childRequirementDecision(s.RunID)
		if entry != nil && entry.Revision == parent.RequirementRevision() && (s.SliceChild.ParentChange == nil || s.SliceChild.ParentChange.RequestID != entry.RequestID || s.SliceChild.ParentChange.Pending || requirementMaterialsChanged(s.CurrentIntakeConfirmation(), entry.Intake)) {
			decision := parent.Decisions[entry.RequestID]
			authority := &ParentRequirementAuthority{RequestID: entry.RequestID, RequestDigest: parent.requestDigest(entry.RequestID), DecisionDigest: parent.Events[decision.EventID].Digest, Confirmation: entry}
			if s.RequirementRevision() != entry.Revision || requirementMaterialsChanged(s.CurrentIntakeConfirmation(), entry.Intake) || choice.Redoes() {
				confirmed := parent.PendingAsks[entry.RequestID].Package
				if confirmed == nil {
					return validationError("parent confirmation has no accepted requirement package")
				}
				ask := PendingAsk{Control: ControlRequestRequirementChange, BaseRevision: s.RequirementRevision(), BaseGeneration: s.requirementGeneration(), Package: &RequirementDecisionPackage{Intake: confirmed.Intake, Coverage: confirmed.Coverage, CandidateRevision: confirmed.CandidateRevision, DeltaDigest: confirmed.DeltaDigest, ImpactDigest: confirmed.ImpactDigest, Impact: confirmed.Impact, Source: confirmed.Source, Classification: confirmed.Classification, FindingDigests: confirmed.FindingDigests, WorkDecisions: choice.WorkDecisions, RedoRoute: choice.RouteDisposition == RequirementWorkRedo}}
				payload := ask.Package.Decision(s.RequirementRevision(), choice.Reason)
				s.SliceChild.ParentChange = authority
				document := ""
				if parent.validationRequirementCurrent() {
					document = parent.Validation.Document.Content
				}
				if err := e.admitRequirementDecision(s, ask, entry.RequestID, &DecidePayload{Choice: requirementProceedOption, Requirement: &payload}, revision+1, document); err != nil {
					return err
				}
				if choice.ReceiptDisposition == RequirementWorkRedo {
					if err := s.reopenSliceCheckpoint(); err != nil {
						return err
					}
				}
				if choice.CandidateDisposition == RequirementWorkRedo && s.Validation != nil {
					s.Validation.Candidate = nil
				}
			}
			s.SliceChild.ParentChange = authority
			changed = true
		} else if s.SliceChild.ParentChange != nil && s.SliceChild.ParentChange.Pending {
			s.SliceChild.ParentChange = nil
			changed = true
		}
	}
	if !pending && !s.resetPending() && s.Phase != PhaseSliceReady && parent.validationRequirementCurrent() && parent.RequirementRevision() == s.RequirementRevision() && s.Validation != nil && !s.validationRequirementCurrent() {
		observation := &OperatorObservationPayload{Subject: s.RequirementRevision(), Validation: &ValidationObservation{Kind: "REQUIREMENT", RequirementRevision: s.RequirementRevision(), Document: parent.Validation.Document.Content}}
		if err := e.acceptRequirementObservation(s, observation.Validation); err != nil {
			return err
		}
		changed = true
	}
	reviewPending := !parent.PreDevelopmentReviewsSatisfied()
	if reviewPending != s.SliceChild.ParentReviewPending {
		s.SliceChild.ParentReviewPending = reviewPending
		changed = true
	}
	if changed {
		_, err := e.commit(s, revision)
		return err
	}
	return nil
}

func (s *State) childReceiptCarried(r SliceReceipt) bool {
	entry, choice := s.childRequirementDecision(r.Receipt.ChildRunID)
	return entry != nil && entry.Revision == s.RequirementRevision() && choice.ReceiptDigest == r.Digest && choice.ReceiptDisposition == RequirementWorkCarry
}
func (s *State) parentReviewReady() bool {
	return s.SliceChild == nil || !s.SliceChild.ParentReviewPending
}
