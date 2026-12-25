package workflow

import (
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/settings"
)

func (s *State) integrationMapDigest() string {
	if s.ChildCreation == nil || !s.SegmentedWorkspaces() {
		return digestOfCanonical(s.SliceChildren)
	}
	children := map[string]string{}
	for _, child := range s.ChildCreation.Children {
		children[child.SliceID] = child.RunID
	}
	return digestOfCanonical(children)
}

// integratedSlices are the slices whose delivery in force is on the main line.
func (s *State) integratedSlices() []string {
	return s.currentDeliveries(s.mainlineTip().evidence.Identity)
}

// integrationPrefix is the content that the next main line step builds on.
func (s *State) integrationPrefix() qa.ValidationCandidate {
	if tip := s.mainlineTip(); tip.intent.ActionID != "" {
		return qa.ValidationCandidate{Identity: tip.evidence.Identity, Digest: tip.evidence.Digest}
	}
	prefix := qa.ValidationCandidate{Identity: s.ChildCreation.Source, Digest: s.ChildCreation.Digest}
	base := s.mergeResource(s.ChildCreation.Source, false)
	if resource, exists := s.NativeResources[base.ID]; exists {
		prefix.Identity = s.ResourceStartIdentity(resource)
	}
	return prefix
}

func (s *State) workspaceDependenciesMerged(dependencies []string) bool {
	merged := s.integratedSlices()
	return !slices.ContainsFunc(dependencies, func(dependency string) bool { return !slices.Contains(merged, dependency) })
}

func (s *State) workspaceStartCandidate(slice string) (qa.ValidationCandidate, bool) {
	dependencies := s.workspaceDependencies()[slice]
	if !s.workspaceDependenciesMerged(dependencies) {
		return qa.ValidationCandidate{}, false
	}
	if len(dependencies) == 0 {
		return qa.ValidationCandidate{Identity: s.ChildCreation.Source, Digest: s.ChildCreation.Digest}, true
	}
	var accepted qa.ValidationCandidate
	if s.Validation != nil {
		for _, wave := range s.Validation.Waves {
			if len(wave.IntegratedSlices) == 0 || wave.Status != "COMPLETE" || wave.RequirementRevision != s.Validation.RequirementRevision || wave.Generation != s.Validation.Generation || s.integrationGateEnabled() && wave.RouteDigest != s.validationRouteDigest(s.RouteConfirmed) || !s.validationEvidenceComplete(&wave) || !s.waveDeliveriesCurrent(&wave) {
				continue
			}
			if !slices.ContainsFunc(dependencies, func(dependency string) bool { return !slices.Contains(wave.IntegratedSlices, dependency) }) {
				accepted = wave.Candidate
			}
		}
	}
	if accepted.Identity == "" && !s.integrationGateEnabled() {
		if wave := s.currentValidationWave(); wave != nil && len(wave.IntegratedSlices) > 0 && s.repairDutyCurrent(wave) {
			return qa.ValidationCandidate{}, false
		}
		return s.integrationPrefix(), true
	}
	return accepted, accepted.Identity != ""
}

func (s *State) integrationGateEnabled() bool {
	return s.FlowNodeEnabled("gate") && slices.Contains(s.SelectedGates, settings.MergeGateID)
}

func (e *Engine) freezeIntegrationCheckpoint(s *State, integrated []string, candidate qa.ValidationCandidate, sources ...TaskKey) {
	identity := struct {
		Previous, Requirement, Route string
		Generation                   uint64
		Slices                       []string
		Candidate                    qa.ValidationCandidate
	}{Requirement: s.Validation.RequirementRevision, Route: s.validationRouteDigest(s.RouteConfirmed), Generation: s.Validation.Generation, Slices: integrated, Candidate: candidate}
	if prior := s.currentValidationWave(); prior != nil {
		identity.Previous = prior.ID
	}
	wave := ValidationWave{ID: strings.TrimPrefix(digestOfCanonical(identity), "sha256:"), IntegratedSlices: slices.Clone(integrated), SourceTasks: slices.Clone(sources), Candidate: candidate, RequirementRevision: s.Validation.RequirementRevision, Generation: s.Validation.Generation, RouteDigest: s.validationRouteDigest(s.RouteConfirmed), Status: "COLLECTING", Scope: qa.ScopeFull, Targets: map[string]*ValidationTarget{}, Versions: map[qa.ReviewKind]string{}, LimitHistory: []review.LimitInterval{s.roundLimitInterval("repair")}}
	wave.Coverage = s.coverageContract(&candidate)
	if s.integrationGateEnabled() {
		task := s.validationRequiredTask(pipelineTask(e.cfg.Definition, definition.HandlerGate, wave.ID+":"+settings.MergeGateID), &wave, e.cfg.Definition)
		wave.Targets[task.String()] = &ValidationTarget{Task: task, Kind: "GATE", Gate: settings.MergeGateID, Status: "PENDING"}
		if prior := s.currentValidationWave(); prior != nil && len(prior.IntegratedSlices) > 0 && slices.Equal(prior.IntegratedSlices, integrated) {
			s.carryGateResult(wave.Targets[task.String()], prior, &wave, e.cfg.Definition)
		}
	}
	wave.ExpectedDigest = validationExpectedDigest(&wave)
	s.Validation.Waves = append(s.Validation.Waves, wave)
}

func (e *Engine) advanceIntegrationCheckpoint(s *State) bool {
	if !s.mergeMaster() || s.ChildCreation == nil || !s.SegmentedWorkspaces() {
		return false
	}
	if wave := s.currentValidationWave(); wave != nil && len(wave.IntegratedSlices) > 0 && wave.Status == validationRepaired && s.waveDeliveriesCurrent(wave) {
		members := s.repairMembers(wave)
		if len(members) == 0 || !s.repairCompleted(wave, e.cfg.Definition) {
			return false
		}
		var tasks []TaskKey
		for _, member := range members {
			tasks = append(tasks, member.task)
		}
		e.freezeIntegrationCheckpoint(s, wave.IntegratedSlices, s.integrationPrefix(), tasks...)
		return true
	}
	if s.mainlineHeld() || !s.integrationGateEnabled() {
		return false
	}
	needed := false
	for _, child := range s.ChildCreation.Children {
		slice := child.SliceID
		dependencies := s.workspaceDependencies()[slice]
		if len(dependencies) == 0 || s.SliceChildren[slice] == child.RunID {
			continue
		}
		_, ready := s.workspaceStartCandidate(slice)
		needed = needed || s.workspaceDependenciesMerged(dependencies) && !ready
	}
	if !needed {
		return false
	}
	e.freezeIntegrationCheckpoint(s, s.integratedSlices(), s.integrationPrefix())
	return true
}
