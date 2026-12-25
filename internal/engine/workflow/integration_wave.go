package workflow

import (
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/settings"
)

// ValidationReuse maps an original child PASS to this wave's final candidate.
// The original result and child checkpoint remain unchanged.
type ValidationReuse struct {
	ChildReceiptDigest string `json:"childReceiptDigest"`
	SourceCandidate    string `json:"sourceCandidate"`
	SourceAction       string `json:"sourceAction"`
	ViewDigest         string `json:"viewDigest"`
}

func (s *State) addChildValidationTargets(w *ValidationWave, cd *definition.CompiledDefinition) {
	if !s.mergeMaster() || !s.FlowNodeEnabled("gate") {
		return
	}
	views := s.candidateChildViews()
	for _, sliceID := range s.Topology.Slices {
		receipt := s.SliceReceipts[s.SliceChildren[sliceID]]
		child := receipt.Receipt
		view := views[child.ChildRunID]
		for _, gate := range child.SelectedGates {
			if gate == settings.BlackboxQAID || gate == settings.WhiteboxQAID {
				continue
			}
			target := &ValidationTarget{SliceID: sliceID, Kind: "GATE", Gate: gate, Status: "PENDING"}
			target.Task = s.validationRequiredTask(pipelineTask(cd, definition.HandlerGate, w.ID+":slice:"+sliceID+":"+gate), w, cd)
			gateView := view.Gates[gate]
			if view.ReceiptDigest == receipt.Digest && view.BaseSnapshot == s.BaseSnapshot && gateView.SourceDigest != "" && gateView.SourceDigest == gateView.CandidateDigest && gateView.Equal {
				target.Status = "PASS"
				target.Reuse = &ValidationReuse{ChildReceiptDigest: receipt.Digest, SourceCandidate: gateView.SourceCandidate, SourceAction: gateView.SourceAction, ViewDigest: digestOfCanonical(gateView)}
			}
			if prior := s.currentValidationWave(); prior != nil && target.Status == "PENDING" {
				s.carryGateResult(target, prior, w, cd)
			}

			w.Targets[target.Task.String()] = target
		}
	}
}

func sameTarget(a, b *ValidationTarget) bool {
	return a.Kind == b.Kind && a.Mode == b.Mode && a.Gate == b.Gate && a.SliceID == b.SliceID && a.BatchID == b.BatchID
}
