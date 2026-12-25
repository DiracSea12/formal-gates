package workflow

import (
	"slices"

	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/settings"
)

func (s *State) gateImpactPending() string {
	if w := s.currentValidationWave(); w != nil {
		for _, key := range sortedTargetKeys(w) {
			target := w.Targets[key]
			if target.GateImpact != nil && target.GateImpact.Decision == "" {
				return "submit GATE_IMPACT with INHERIT or RERUN and the independent impact reason for " + target.Gate
			}
		}
	}
	return ""
}

func (s *State) acceptGateImpact(subject string, o *ValidationObservation) error {
	w := s.currentValidationWave()
	if w == nil || w.ID != subject || w.Status != validationCollecting {
		return validationError("gate impact requires the current collecting wave")
	}
	for _, target := range w.Targets {
		if target.Gate != o.Gate || target.GateImpact == nil {
			continue
		}
		if target.GateImpact.Decision != "" {
			return validationError("gate impact is already fixed for this candidate")
		}
		source := s.validationWave(target.GateImpact.SourceWave)
		if source == nil {
			return validationError("gate impact source is unavailable")
		}
		for _, prior := range source.Targets {
			if prior.Gate != target.Gate || prior.Status != OutcomePass {
				continue
			}
			impact := target.GateImpact
			if o.Decision == ImpactInherit && !s.carryValidationTarget(target, prior, source, w) {
				return validationError("gate inheritance requires the same completed responsibility")
			}
			target.GateImpact = impact
			target.GateImpact.Decision, target.GateImpact.Reason = o.Decision, o.Reason
			s.routingReleasedCapacity = true
			return nil
		}
	}
	return validationError("gate has no pending impact judgment")
}

// GateInput identifies the native range for one gate without QA case content.
type GateInput struct {
	Batches        []plan.DevelopmentBatch `json:"batches,omitempty"`
	Gate           string                  `json:"gate"`
	BaseSnapshot   string                  `json:"baseSnapshot"`
	Candidate      qa.ValidationCandidate  `json:"candidate"`
	TestOwnedPaths []string                `json:"testOwnedPaths"`
	Slices         []SliceComparison       `json:"slices,omitempty"`
	checkBase      string
}

// A final review may consult checks from the exact base of a test-only
// assembly. The base is used while projecting sources, never as a verdict
// for the assembled candidate.
func (g *GateInput) applyView(final acceptedCandidateReceipt) {
	p, proof := final.parameters, final.evidence
	g.TestOwnedPaths = slices.Clone(proof.GateView.TestOwnedPaths)
	if !proof.TestOnly || !proof.ProductionViewEqual {
		return
	}
	for _, artifact := range p.QAArtifacts {
		if slices.ContainsFunc(artifact.Paths, func(path string) bool { return !slices.Contains(g.TestOwnedPaths, path) }) {
			return
		}
	}
	g.checkBase = p.Base
}

func (g *GateInput) includesCheckSource(source CandidateEvidence) bool {
	if source.Identity == g.Candidate.Identity {
		return source.Digest == g.Candidate.Digest
	}
	return g.checkBase != "" && source.Identity == g.checkBase
}

type SliceComparison struct {
	SliceID      string `json:"slice"`
	BaseSnapshot string `json:"baseSnapshot"`
	Snapshot     string `json:"snapshot"`
}

func (s *State) gateInput(binding WorkBinding, task TaskKey) *GateInput {
	if input := s.repairGateInput(binding); input != nil {
		return input
	}
	if input := s.developmentGateInput(binding); input != nil {
		return input
	}
	wave := s.validationWave(binding.WaveID)
	if wave == nil {
		return nil
	}
	target := wave.Targets[task.String()]
	if target == nil || target.Kind != validationTargetGate {
		return nil
	}
	if len(wave.IntegratedSlices) > 0 {
		_, batches := s.gateRequirementContext(binding)
		input := &GateInput{Batches: batches, Gate: target.Gate, BaseSnapshot: s.BaseSnapshot, Candidate: wave.Candidate}
		for _, slice := range wave.IntegratedSlices {
			child, _ := s.CreationChildByRun(s.SliceChildren[slice])
			input.Slices = append(input.Slices, SliceComparison{SliceID: slice, BaseSnapshot: s.NativeResources[child.ResourceID].Source, Snapshot: s.SliceReceipts[child.RunID].Receipt.Snapshot})
		}
		return input
	}
	final, ok := s.finalGateCandidate(wave, s.validationWorkCarryAuthorized("", task))
	if !ok {
		return nil
	}
	_, batches := s.gateRequirementContext(binding)
	input := &GateInput{Batches: batches, Gate: target.Gate, BaseSnapshot: s.BaseSnapshot, Candidate: wave.Candidate}
	input.applyView(final)
	if target.Gate == settings.MergeGateID && s.mergeMaster() {
		if s.ChildCreation == nil || s.ChildCreation.Source == "" {
			return nil
		}
		for _, sliceID := range s.Topology.Slices {
			childID := s.SliceChildren[sliceID]
			receipt := s.SliceReceipts[childID]
			view, found := final.evidence.ChildViews[childID]
			if !found || view.ReceiptDigest != receipt.Digest || view.BaseSnapshot != s.BaseSnapshot || receipt.Receipt.Snapshot == "" {
				return nil
			}
			input.Slices = append(input.Slices, SliceComparison{SliceID: sliceID, BaseSnapshot: s.ChildCreation.Source, Snapshot: receipt.Receipt.Snapshot})
		}
	}
	return input
}

// finalGateCandidate selects the wave's review-ready candidate. A carried gate
// keeps the candidate of its original issuance across a requirement revision.
func (s *State) finalGateCandidate(wave *ValidationWave, carried bool) (acceptedCandidateReceipt, bool) {
	var selected acceptedCandidateReceipt
	for _, candidate := range s.candidateReceipts(&wave.Candidate) {
		p := candidate.parameters
		effect := s.ReconciledEffects[candidate.intent.ActionID].Status
		if p.Stage != candidateStageReviewReady || candidate.evidence.GateView == nil || effect == "SUPERSEDED" || effect == "WITHDRAWN" ||
			!carried && !s.candidateContextCurrent(p) || p.ReviewBase != s.BaseSnapshot || !slices.Equal(p.SourceTasks, wave.SourceTasks) {
			continue
		}
		if candidate.intent.Revision > selected.intent.Revision {
			selected = candidate
		}
	}
	return selected, selected.intent.ActionID != ""
}
