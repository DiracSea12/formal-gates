package workflow

import (
	"slices"

	"formal-gates/internal/engine/qa"
)

// Validation invalidation does not itself retire the unique repair duty.
// Route continuity or explicit requirement carry may retain its signed Attempt;
// THAW, replacement and disposition retire that Attempt through their owners.
func (s *State) validationRepairPending(w *ValidationWave) bool {
	if w == nil || w.Repair == nil {
		return false
	}
	if w.Status != validationRepair && w.Status != validationInvalidated {
		return false
	}
	members := s.repairMembers(w)
	if len(members) == 1 && members[0].task == w.Repair.Task && s.repairTaskFinished(w.Repair.Task) && s.developmentEditResult(w.Repair.Task) == nil {
		return false
	}
	if w.Status == validationRepair {
		return true
	}
	_, issued := s.repairIssue(w.Repair.Task)
	for id, decision := range s.Decisions {
		request := s.PendingAsks[id].Validation
		if qaArtifactReopenApproved(request, decision.Choice) && decision.Revision > issued && decision.Revision > s.requirementGeneration() {
			return false
		}
	}
	if s.Validation.Candidate != nil && *s.Validation.Candidate == w.Candidate && w.RouteDigest != s.validationRouteDigest(s.RouteConfirmed) {
		return true
	}
	for _, member := range members {
		if s.repairTaskFinished(member.task) && s.developmentEditResult(member.task) == nil {
			return false
		}
		if !s.validationWorkCarryAuthorized("", member.task) && s.requirementRevisionForTask(member.task) != s.Validation.RequirementRevision {
			return false
		}
	}
	return true
}

// Completed source work remains usable; invalidated validation can continue
// only under the original duty's explicit carry/replacement authority.
func (s *State) repairDutyCurrent(w *ValidationWave) bool {
	return w != nil && w.Repair != nil && !s.abortRequested() && (w.Status == validationRepaired || s.validationRepairPending(w))
}

// rebindValidationRoute replaces the validation obligation a changed confirmed
// route invalidates and reports whether it changed the run.
func (e *Engine) rebindValidationRoute(s *State) bool {
	if !s.validationExecutionReady() {
		return false
	}
	changed := s.carryCaseBindings()
	w := s.currentValidationWave()
	if w == nil || w.RouteDigest == s.validationRouteDigest(s.RouteConfirmed) || w.Status == validationRepaired {
		return changed
	}
	if w.Status != validationComplete {
		w.Status = validationInvalidated
		changed = true
	}
	if s.validationRepairPending(w) {
		return changed
	}
	changed = e.retireValidationWave(s, w.ID, "confirmed route changed the validation obligation") || changed
	if len(w.IntegratedSlices) > 0 {
		e.freezeIntegrationCheckpoint(s, w.IntegratedSlices, w.Candidate, w.SourceTasks...)
		return true
	}
	if developmentGateWave(w) {
		if len(s.developmentGates()) == 0 || slices.ContainsFunc(w.SourceTasks, s.workReplaced) {
			changed = changed || s.Validation.Candidate != nil
			s.Validation.Candidate = nil
			return changed
		}
		e.freezeValidationWaveAt(s, w.Scope, "", w.SourceTasks, w.Candidate, w.CheckpointTasks)
		return true
	}
	if s.Validation.Candidate == nil {
		return changed
	}
	if s.validateFinalCoverage() != nil {
		s.Validation.Candidate = nil
		return true
	}
	return e.freezeValidationWave(s, w.Scope, "", w.SourceTasks) || changed
}

// ResultAction preserves the immutable result's finding ownership when a
// settled target is projected into another wave on the same candidate.
func (s *State) validationFindingTarget(w *ValidationWave, finding *ValidationFinding) *ValidationTarget {
	if w == nil {
		return nil
	}
	if finding.WaveID == w.ID {
		return w.target(finding.Target)
	}
	for _, target := range w.Targets {
		if failure := finding.ExecutionFailure; failure != nil && failure.ResultAction == target.ResultAction {
			return target
		}
		binding, known := s.DispatchBindings[target.ResultAction]
		if known && binding.WaveID == finding.WaveID && binding.Task.String() == finding.Target {
			return target
		}
	}
	return nil
}

func (s *State) carryRouteTarget(target *ValidationTarget, prior, current *ValidationWave) {
	for _, previous := range prior.Targets {
		if !sameTarget(previous, target) || !slices.Contains([]string{OutcomePass, OutcomeFail, validationDisposed, validationAuthorizedSkip}, previous.Status) {
			continue
		}
		s.carryValidationTarget(target, previous, prior, current)
		return
	}
}

// manifestAtRoute projects only route context; case content and every other
// binding remain available for exact version verification.
func manifestAtRoute(manifest qa.AcceptanceManifest, route string) qa.AcceptanceManifest {
	if route != "" {
		manifest.Binding.RouteScope = route
	}
	return manifest
}

// The current target is a projection; original result and wave bindings remain
// untouched in their evidence records.
func (s *State) carryValidationTarget(target, previous *ValidationTarget, prior, current *ValidationWave) bool {
	if !s.sameGateResponsibility(prior, previous, current, target) {
		return false
	}
	var whitelist qa.ApprovedWhitelist
	if previous.Execution != nil {
		var err error
		_, whitelist, err = s.executionContract(target.Mode, current)
		if err != nil {
			return false
		}
	}
	return current.carryTarget(target, *previous, whitelist)
}

func (current *ValidationWave) carryTarget(target *ValidationTarget, carried ValidationTarget, whitelist qa.ApprovedWhitelist) bool {
	if carried.GateImpact != nil {
		impact := *carried.GateImpact
		carried.GateImpact = &impact
	}
	carried.Task = target.Task
	if carried.Execution != nil {
		report := *carried.Execution
		if report.Binding.Scope != current.Scope {
			return false
		}
		report.Binding.RequiredSourcesDigest = whitelist.RequiredSourcesDigest
		report.Binding.ManifestDigest = whitelist.ManifestDigest
		report.Binding.MapDigest = whitelist.MapDigest
		report.Binding.WhitelistDigest = whitelist.Digest
		if err := whitelist.ReconcileResults(current.Coverage.Candidate, report); err != nil {
			return false
		}
		carried.Execution = &report
	}
	*target = carried
	return true
}

// targetResponsibility locates the frozen duty behind a current projection or
// repair-derived verdict. Identity lookup grants no result or scope reuse.
func (s *State) targetResponsibility(wave *ValidationWave, target *ValidationTarget) (*ValidationWave, *ValidationTarget) {
	if target.GateImpact != nil && (target.GateImpact.Decision == "" || target.GateImpact.Decision == "INHERIT") {
		if source := s.validationWave(target.GateImpact.SourceWave); source != nil {
			for _, original := range source.Targets {
				if sameTarget(original, target) {
					return s.targetResponsibility(source, original)
				}
			}
		}
	}
	binding, known := s.DispatchBindings[target.ResultAction]
	if !known {
		if original := s.validationWaveForTask(target.Task); original != nil && original.ID != wave.ID {
			return s.targetResponsibility(original, original.target(target.Task.String()))
		}
		return wave, target
	}
	if original := s.validationWave(binding.WaveID); original != nil {
		if prior := original.target(binding.Task.String()); prior != nil {
			return original, prior
		}
		if original.Repair != nil {
			source := s.sourceValidationTask(binding.Task)
			for _, member := range s.repairExecutions(original) {
				if s.sourceValidationTask(member.task) != source {
					continue
				}
				for _, prior := range original.Targets {
					if sameTarget(prior, target) && prior.ResultAction != target.ResultAction {
						return s.targetResponsibility(original, prior)
					}
				}
				break
			}
		}
	}
	return wave, target
}
