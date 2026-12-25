package workflow

import (
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/settings"
)

func (s *State) developmentGates() []string {
	if !s.FlowNodeEnabled("gate") {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(s.SelectedGates), func(gate string) bool {
		return !settings.IsOrdinaryGateID(gate)
	})
}

// A batch gate is an ordinary validation duty against an immutable editing
// source. Each target names its contribution; parallel writers share a source.
func developmentGateWave(w *ValidationWave) bool {
	if w == nil || len(w.CheckpointTasks) == 0 || len(w.Targets) == 0 {
		return false
	}
	for _, target := range w.Targets {
		if target.BatchID == "" {
			return false
		}
	}
	return true
}

// developmentGatesComplete reports that every selected gate passed the batch. A
// requirement change keeps the passes its confirmed work decisions carry.
func (s *State) developmentGatesComplete(task TaskKey) bool {
	gates := s.developmentGates()
	batch, known := s.plannedBatchSource(task)
	if len(gates) == 0 || known && batch.Spike {
		return true
	}
	if s.Validation == nil {
		return false
	}
	for i := len(s.Validation.Waves) - 1; i >= 0; i-- {
		w := &s.Validation.Waves[i]
		if w.RouteDigest != s.validationRouteDigest(s.RouteConfirmed) || !slices.Contains(w.SourceTasks, task) {
			continue
		}
		passed := true
		for _, gate := range gates {
			found := false
			for _, target := range w.Targets {
				if target.Gate != gate || !s.gateDutyCurrent(w, target) {
					continue
				}
				if target.BatchID == batch.ID && developmentGateTargetPassed(s, w, target) || target.BatchID == "" && !developmentGateWave(w) && w.Status == "COMPLETE" && s.validationEvidenceComplete(w) {
					found = true
				}
			}
			passed = passed && found
		}
		if passed {
			return true
		}
	}
	return false
}

// gateDutyCurrent reports a gate target that answers for the confirmed
// requirement: its wave was issued for it, or the work decisions carry the gate.
func (s *State) gateDutyCurrent(w *ValidationWave, target *ValidationTarget) bool {
	if w.Generation == s.Validation.Generation && w.RequirementRevision == s.Validation.RequirementRevision {
		return true
	}
	_, original := s.targetResponsibility(w, target)
	return s.validationWorkCarryAuthorized(original.ResultAction, original.Task)
}

// validationTargetPassed is the effective pass of a target: its own result
// passed or was disposed, or its failed gate no longer owes repair.
func (s *State) validationTargetPassed(w *ValidationWave, target *ValidationTarget) bool {
	return slices.Contains([]string{OutcomePass, validationDisposed, validationAuthorizedSkip}, target.Status) || s.repairGateDismissed(w, target)
}

// developmentGateTargetPassed is the effective pass of a gate target. A user's
// disposition settles the target as it stands; a pass its own result earned
// also needs that final result and nothing left on it to judge or repair.
func developmentGateTargetPassed(s *State, wave *ValidationWave, target *ValidationTarget) bool {
	if !s.validationTargetPassed(wave, target) {
		return false
	}
	if target.Status == validationDisposed || target.Status == validationAuthorizedSkip {
		return true
	}
	result := s.Results[target.ResultAction]
	if result.Validation == nil || result.Validation.Checkpoint {
		return false
	}
	for _, finding := range s.Validation.Findings {
		if owner := s.validationFindingTarget(wave, finding); owner != nil && owner.Task == target.Task && len(finding.History) == 0 {
			return false
		}
	}
	for _, obligation := range s.validationObligationDetails(wave) {
		if obligation.target.Task == target.Task {
			return false
		}
	}
	return true
}

// advanceDevelopmentGates has the gates judge every delivered batch they have not
// passed, on the content all delivered batches stand at.
func (e *Engine) advanceDevelopmentGates(s *State) bool {
	if len(s.developmentGates()) == 0 || s.Validation == nil {
		return false
	}
	if current := s.currentValidationWave(); current != nil && current.Status != "COMPLETE" && current.Status != "INVALIDATED" {
		return false
	}
	tasks := s.planTasks(e.cfg.Definition)
	if !s.mergeMaster() && len(tasks) < 2 {
		return false
	}
	delivered := s.deliveredCandidate()
	var pending []TaskKey
	unfinished, sourceUnfinished := false, false
	for _, task := range tasks {
		result := s.developmentEditResult(task)
		if result == nil {
			unfinished = true
			continue
		}
		proof, passed := s.developmentChecksPassed(*result)
		if !passed {
			unfinished = true
			sourceUnfinished = sourceUnfinished || proof.Identity == delivered.Identity
			continue
		}
		if !s.developmentGatesComplete(task) {
			pending = append(pending, task)
		}
	}
	if len(pending) == 0 || sourceUnfinished {
		return false
	}
	if !s.mergeMaster() && len(pending) == 1 && !unfinished {
		return false
	}
	sources := slices.Clone(pending)
	for _, wave := range s.acceptedWaves() {
		for _, task := range wave.SourceTasks {
			if task.Step == definition.DevelopmentRepairStep && !slices.Contains(sources, task) {
				sources = append(sources, task)
			}
		}
	}
	return e.freezeValidationWaveAt(s, qa.ScopeFull, "", sources, delivered, pending)
}

func (s *State) developmentGateBinding(w *ValidationWave, target *ValidationTarget) (WorkBinding, bool) {
	for _, task := range w.SourceTasks {
		result := s.developmentResultRecord(task)
		if result == nil || result.Validation.Binding.BatchID != target.BatchID {
			continue
		}
		binding := result.Validation.Binding
		binding.Task, binding.WaveID, binding.Candidate = target.Task, w.ID, w.Candidate.Identity
		binding.RequirementRevision, binding.Generation, binding.RouteScope = w.RequirementRevision, w.Generation, w.RouteDigest
		binding.WorkspaceID = ""
		return binding, true
	}
	return WorkBinding{}, false
}

func (s *State) developmentGateInput(binding WorkBinding) *GateInput {
	w := s.validationWave(binding.WaveID)
	if w == nil {
		return nil
	}
	target := w.Targets[binding.Task.String()]
	if target == nil || target.BatchID == "" {
		return nil
	}
	// The receipt that froze the candidate stays the gate's source when a
	// requirement revision redoes the batch.
	var source acceptedCandidateReceipt
	for _, receipt := range s.candidateReceipts(&w.Candidate, candidateStageCheckSource, candidateStageReviewReady) {
		if receipt.intent.Revision > source.intent.Revision {
			source = receipt
		}
	}
	if source.intent.ActionID == "" {
		return nil
	}
	_, batches := s.gateRequirementContext(binding)
	var owned []string
	if view := source.evidence.GateView; view != nil {
		owned = slices.Clone(view.TestOwnedPaths)
	}
	return &GateInput{Batches: batches, Gate: target.Gate, BaseSnapshot: s.BaseSnapshot, Candidate: w.Candidate, TestOwnedPaths: owned}
}

func (s *State) developmentGateRepair() *ValidationWave {
	wave := s.currentValidationWave()
	if developmentGateWave(wave) && wave.Status == "REPAIRED" {
		return wave
	}
	return nil
}

// developmentGateScope names a batch gate by its business duty, which a redone
// batch keeps.
func (s *State) developmentGateScope(wave string, task TaskKey, gate string) string {
	task = s.sourceValidationTask(task)
	return wave + ":" + strings.TrimPrefix(digestOfCanonical(task), "sha256:") + ":" + gate
}
