package workflow

import (
	"fmt"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
)

func (e *Engine) retireSupersededObservations(s *State, nextRevision uint64) (bool, error) {
	if s.abortRequested() || s.resetPending() || s.requirementChangePending() || !s.parentReviewReady() {
		return false, nil
	}
	ids := make([]string, 0, len(s.PendingActions()))
	for id := range s.PendingActions() {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	changed := false
	for _, id := range ids {
		pending := s.PendingActions()[id]
		attempt := s.ActiveAttempts()[pending.Task]
		if attempt.Work == nil || s.validationRole(pending.Task, e.cfg.Definition) != definition.HandlerValidationObservation || s.validationWorkOwed(*attempt.Work, e.cfg.Definition) {
			continue
		}
		_, staged := s.stagedResult(id)
		claimed, _ := e.dispatchClaimed(s, id)

		const reason = "observation responsibility was superseded"
		if !staged && !claimed {
			s.retireAction(id, "", reason)
			if err := s.terminalizeTask(pending.Task); err != nil {
				return changed, err
			}
			s.releaseAttempt(pending.Task, true)
			s.routingReleasedCapacity = true
			changed = true
		} else if _, obsolete := s.ObsoleteActions[id]; !obsolete {
			s.ObsoleteActions[id] = ObsoleteAction{ActionID: id, Task: pending.Task, AttemptID: attempt.ID, Reason: reason}
			changed = true
		}
	}
	return changed, nil
}

// prewaveScope identifies the actual requested design inputs and the explicit
// reopening responsibility. Reading or driving the same facts preserves it.
func (s *State) prewaveScope(mode qa.ReviewKind) string {
	set := s.Validation.Sets[mode]
	if set == nil {
		return ""
	}
	request, _ := s.designReopening(mode)
	manifest := set.Manifest
	manifest.Binding = qa.ManifestBinding{}
	return strings.TrimPrefix(digestOfCanonical(struct {
		Design   TaskKey
		Manifest qa.AcceptanceManifest
		Request  string
	}{set.DesignTask, manifest, request}), "sha256:")
}

func (s *State) designReopening(mode qa.ReviewKind) (string, uint64) {
	var request string
	var revision uint64
	for id, d := range s.Decisions {
		r := s.PendingAsks[id].Validation
		if r == nil || r.Mode != mode || d.Revision <= revision {
			continue
		}
		if qaArtifactReopenApproved(r, d.Choice) {
			request, revision = id, d.Revision
		}
	}
	return request, revision
}

func (s *State) reviewTask(mode qa.ReviewKind, generation uint64, version string, cd *definition.CompiledDefinition) TaskKey {
	set := s.Validation.Sets[mode]
	if source, carried := s.carriedReviewSource(mode); carried {
		generation = source.Generation
	}
	return pipelineTask(cd, definition.HandlerQAReview, fmt.Sprintf("%d:%s:%s:%s:%d", generation, mode, version, strings.TrimPrefix(digestOfCanonical(set.DesignTask), "sha256:"), len(set.ReviewHistory)+1))
}

// A carried design retains the source epoch of its unchanged review chain.
func (s *State) carriedReviewSource(mode qa.ReviewKind) (WorkBinding, bool) {
	set := s.Validation.Sets[mode]
	if set != nil && s.validationWorkCarryAuthorized("", set.DesignTask) {
		for _, binding := range s.DispatchBindings {
			if binding.Task == set.DesignTask && binding.RequirementRevision == s.Validation.RequirementRevision {
				return binding, true
			}
		}
	}
	return WorkBinding{}, false
}

func (s *State) prewaveCarryAuthorized(task TaskKey, cd *definition.CompiledDefinition) bool {
	if _, decided := s.requirementWorkReplacement(task); decided {
		return s.validationWorkCarryAuthorized("", task)
	}
	if s.validationRole(task, cd) != definition.HandlerQAReview {
		return false
	}
	mode := s.validationMode(task)
	source, carried := s.carriedReviewSource(mode)
	return carried && task == s.reviewTask(mode, source.Generation, s.Validation.Sets[mode].Version, cd)
}

// issuedPrewaveSources preserves the run/child identity of this validation
// owner and restores material revisions only for explicitly carried work.
func (s *State) issuedPrewaveSources(b WorkBinding, cd *definition.CompiledDefinition) (qa.SourceBinding, bool) {
	source := s.coverageBinding()
	if b.Generation != s.Validation.Generation {
		if !s.prewaveCarryAuthorized(b.Task, cd) {
			return qa.SourceBinding{}, false
		}
		receipt := s.intakeConfirmationForWork(b)
		if receipt == nil {
			return qa.SourceBinding{}, false
		}
		source.SolutionRevision = receipt.SolutionRevision
	}
	source.RequirementRevision = b.RequirementRevision
	return source, true
}

// validationWorkCurrent decides applicability, not transport completion. An
// inapplicable dispatch keeps its receipt/identity bookkeeping until observed.
func (s *State) validationWorkCurrent(b WorkBinding, cd *definition.CompiledDefinition) bool {
	current, _, _ := s.validationWorkApplicability(b, cd, nil)
	return current
}

// Reuse the original issue or observation when projecting an applicable dispatch.
func (s *State) validationWorkApplicability(b WorkBinding, cd *definition.CompiledDefinition, issued *ValidationInput) (bool, qa.SourceBinding, []acceptedCandidateReceipt) {
	var issuedSources qa.SourceBinding
	role := s.validationRole(b.Task, cd)
	if role == definition.HandlerDevelopmentPlan {
		return !s.FlowNodeEnabled("start-readiness") && s.FlowNodeEnabled("development") && s.SliceChild == nil && b.Task == pipelineTask(cd, role, s.developmentPlanPreparationScope()) && b.RequirementRevision == s.RequirementRevision() && b.Generation == s.requirementGeneration(), issuedSources, nil
	}
	if role == definition.HandlerValidationObservation {
		input := s.validationObservationInput()
		if issued != nil {
			issued.Observation = input
		}
		return input != nil && s.sourceValidationTask(b.Task) == observationTask(cd, input), issuedSources, nil
	}
	if role == definition.HandlerQAExecution {
		return s.validationTargetCurrent(b) != nil, issuedSources, nil
	}
	if role != definition.HandlerQADesign && role != definition.HandlerQAReview {
		return true, issuedSources, nil
	}
	if s.Validation == nil {
		return false, issuedSources, nil
	}
	if b.QACommandIssue != "" {
		repair, ok := s.qaCommandRepair(b.Task, cd)
		if !ok || repair.binding != b {
			return false, issuedSources, nil
		}
		if issued != nil {
			s.bindQACommandRepair(issued, repair)
		}
		return true, issuedSources, nil
	}
	issuedSources, current := s.issuedPrewaveSources(b, cd)
	if !current {
		return false, issuedSources, nil
	}
	mode := s.validationMode(b.Task)
	set := s.Validation.Sets[mode]
	source := s.sourceValidationTask(b.Task)
	if role == definition.HandlerQADesign {
		if set != nil && set.Status != validationDraft && set.Status != validationThawed {
			return false, issuedSources, nil
		}
		if set != nil && set.DesignTask == b.Task {
			return s.prewaveInputsCurrent(b), issuedSources, nil
		}
		expected := pipelineTask(cd, role, s.nextDesignScope(mode, cd))
		// Requirement carry retains the original generation in the signed task.
		parts := strings.SplitN(expected.Scope, ":", 2)
		if len(parts) == 2 {
			expected.Scope = fmt.Sprintf("%d:%s", b.Generation, parts[1])
		}
		return source == expected || s.requirementTaskOwnsPrewave(b), issuedSources, nil
	}
	if set == nil || set.Status != validationReview {
		return false, issuedSources, nil
	}
	if source != s.reviewTask(mode, b.Generation, b.CaseVersion, cd) && !s.requirementTaskOwnsPrewave(b) {
		return false, issuedSources, nil
	}
	if mode != qa.ReviewWhitebox {
		return true, issuedSources, nil
	}
	if !qa.NeedsCandidateComparison(b.Candidate, set.Candidate) {
		return qa.SameCandidateContent(nil, b.Candidate, set.Candidate), issuedSources, nil
	}
	receipts := s.acceptedCandidateReceipts()
	return qa.SameCandidateContent(candidateReviewEvidence(receipts), b.Candidate, set.Candidate), issuedSources, receipts
}

func (s *State) validationDispatchCurrent(action string, cd *definition.CompiledDefinition) bool {
	b, ok := s.DispatchBindings[action]
	return !ok || s.validationWorkCurrent(b, cd)
}

func (e *Engine) retireSupersededValidationResult(s *State, record WorkerResult) error {
	b := s.DispatchBindings[record.ActionID]
	s.retireAction(record.ActionID, "", "validation responsibility was superseded")
	s.releaseAttempt(b.Task, true)
	if err := s.terminalizeTask(b.Task); err != nil {
		return err
	}
	s.archiveObsoleteResult(record)
	s.routingReleasedCapacity = true
	return nil
}

// A requirement replacement retains the original duty in WorkDecisions, while
// its issuance revision binds which accepted design and reopening it observed.
func (s *State) requirementTaskOwnsPrewave(b WorkBinding) bool {
	if s.requirementRevisionForTask(b.Task) == "" {
		return false
	}
	return s.prewaveInputsCurrent(b)
}

func (s *State) prewaveInputsCurrent(b WorkBinding) bool {
	_, issued := s.issuedBinding(b.Task)
	if issued == 0 {
		return false
	}
	mode := s.validationMode(b.Task)
	set := s.Validation.Sets[mode]
	if set != nil {
		for action, result := range s.Results {
			if result.Validation != nil && result.Validation.Binding.Task == set.DesignTask && s.DispatchIssueRevisions[action] > issued {
				return false
			}
		}
	}
	if _, reopened := s.designReopening(mode); reopened > issued {
		return false
	}
	return true
}

// validationWorkOwed reads the existing development, target and repair owners.
// A carried target retains its original wave binding while the current wave
// may project that exact Task; candidate equality alone grants no authority.
func (s *State) validationWorkOwed(b WorkBinding, cd *definition.CompiledDefinition) bool {
	if s.Validation == nil || b.Generation != s.Validation.Generation && !s.prewaveCarryAuthorized(b.Task, cd) {
		return false
	}
	switch s.validationRole(b.Task, cd) {
	case definition.HandlerQADesign:
		if b.QACommandIssue != "" {
			return s.validationWorkCurrent(b, cd)
		}
	case definition.HandlerValidationObservation:
		return s.validationWorkCurrent(b, cd)
	case definition.HandlerRepairVerify:
		context, current := s.repairComparisonContext(b.Task, cd)
		return current && context.binding == b && s.repairComparisonResult(b.Task) == nil
	case definition.HandlerDevelopmentBatch:
		_, _, _, current := s.developmentBatch(b.Task, cd)
		return current && s.developmentResult(b.Task) == nil
	case definition.HandlerDevelopmentPlan:
		_, plan := s.preparedDevelopmentPlan()
		return s.validationWorkCurrent(b, cd) && plan == nil
	}
	if b.WaveID == "" {
		return true
	}
	if _, target := s.repairGateTarget(b.Task); target != nil {
		_, current := s.repairGateBinding(b.Task, s.repairWork())
		return current && executionPending(target.Status)
	}
	if s.validationRole(b.Task, cd) == definition.HandlerRepair {
		for _, work := range s.repairWork() {
			if work.task == b.Task && work.wave.ID == b.WaveID {
				return work.result == nil
			}
		}
		return false
	}
	target := s.validationTargetCurrent(b)
	return target != nil && executionPending(target.Status)
}

// A projected target retains its exact signed task and frozen duty. Reuse across
// requirement revisions or generations additionally needs confirmed carry.
func (s *State) validationTargetCurrent(b WorkBinding) *ValidationTarget {
	if s.Validation == nil {
		return nil
	}
	wave, current := s.validationWave(b.WaveID), s.currentValidationWave()
	if wave == nil {
		return nil
	}
	if wave != current || wave.Status != validationCollecting || b.Generation != s.Validation.Generation || b.RequirementRevision != s.Validation.RequirementRevision {
		unchanged := b.RequirementRevision == s.Validation.RequirementRevision && b.Generation == s.Validation.Generation
		if !unchanged && !s.validationWorkCarryAuthorized("", b.Task) || !s.sameValidationDuty(b, current) {
			return nil
		}
	}
	if wave != current {
		if current == nil || current.Status != validationCollecting {
			return nil
		}
		return current.Targets[b.Task.String()]
	}
	return wave.Targets[b.Task.String()]
}
