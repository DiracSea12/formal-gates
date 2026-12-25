package workflow

import (
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/requirement"
)

func (e *Engine) acceptRequirementObservation(s *State, o *ValidationObservation) error {
	if o.Kind != "REQUIREMENT" {
		return validationError("semantic validation observations require their issued worker result")
	}
	if !pipelineEnabled(e.cfg.Definition) {
		return validationError("validation is not part of this definition/route")
	}
	if s.resetPending() {
		return validationError("requirement inventory awaits the complete reset confirmation")
	}
	if o.RequirementRevision != s.RequirementRevision() || s.IntakeConfirmationReceipt == nil {
		return validationError("requirement observation must bind the confirmed revision")
	}
	doc, err := requirement.ParseRequirementProjection(s.IntakeConfirmationReceipt.RequirementSource, []byte(o.Document))
	if err != nil {
		return validationReject(err)
	}
	if strings.TrimPrefix(o.RequirementRevision, "sha256:") != doc.ContentDigest {
		return validationError("document bytes differ from the confirmed requirement revision")
	}
	if s.Validation != nil && s.Validation.RequirementRevision == o.RequirementRevision && s.Validation.Generation == s.requirementGeneration() {
		return validationError("requirement inventory is already frozen")
	}
	if s.Validation == nil {
		s.Validation = &Validation{Sets: map[qa.ReviewKind]*CaseSet{}, Findings: map[string]*ValidationFinding{}, Problems: map[string]*ValidationProblem{}}
	}
	s.Validation.Document = doc
	if s.RequirementGuarantee != nil {
		s.RequirementGuarantee.ManifestDigest = digestOfCanonical(doc.Requirements)
	}
	s.Validation.RequirementRevision = o.RequirementRevision
	s.Validation.Generation = s.requirementGeneration()
	return s.validateConfirmedCoverage()
}

// sourceValidationTask follows the recorded work authorizations.
// Redo changes the execution identity while preserving the business duty.
func (s *State) sourceValidationTask(key TaskKey) TaskKey {
	entries := s.workAuthorizations()
	for i := len(entries) - 1; i >= 0; i-- {
		entry := entries[i]
		for j, choice := range entry.WorkDecisions {
			if choice.Disposition == RequirementWorkRedo && replacementWorkTask(entry, j) == key {
				return s.sourceValidationTask(choice.Work.Task)
			}
		}
	}
	return key
}
func (s *State) validationRequiredTask(key TaskKey, wave *ValidationWave, cd *definition.CompiledDefinition) TaskKey {
	if s.validationRole(key, cd) == definition.HandlerDevelopmentBatch {
		return key
	}
	for action, pending := range s.PendingActions() {
		if pending.Task.Step != key.Step || !s.validationDispatchCurrent(action, cd) || !s.sameValidationDuty(s.DispatchBindings[action], wave) {
			continue
		}
		if s.validationMode(pending.Task) == s.validationMode(key) && sameRequiredDuty(s.validationRole(key, cd), s.sourceValidationTask(pending.Task), key) {
			return pending.Task
		}
	}
	for task, attempt := range s.EndedAttempts() {
		if task.Step != key.Step || !s.endedWorkCurrent(attempt, cd) || attempt.Work != nil && !s.sameValidationDuty(*attempt.Work, wave) {
			continue
		}
		if s.validationMode(task) == s.validationMode(key) && sameRequiredDuty(s.validationRole(key, cd), s.sourceValidationTask(task), key) {
			return task
		}
	}
	for _, required := range s.requiredWorkTasks() {
		if required.Step != key.Step {
			continue
		}
		current := true
		for _, binding := range s.DispatchBindings {
			if binding.Task == required {
				current = s.validationWorkCurrent(binding, cd) && s.sameValidationDuty(binding, wave)
				break
			}
		}
		if !current {
			continue
		}
		source := s.sourceValidationTask(required)
		if s.validationMode(source) == s.validationMode(key) {
			role := s.validationRole(key, cd)
			if sameRequiredDuty(role, source, key) {
				return required
			}
		}
	}
	return key
}

// sameValidationDuty distinguishes a carried frozen target from a new scope
// on the same candidate. It does not grant requirement carry authority.
func (s *State) sameValidationDuty(binding WorkBinding, current *ValidationWave) bool {
	if binding.WaveID == "" || current == nil {
		return true
	}
	original := s.validationWave(binding.WaveID)
	if original == nil || original.Candidate != current.Candidate {
		return false
	}
	target := original.target(binding.Task.String())
	if target == nil {
		target = original.target(s.sourceValidationTask(binding.Task).String())
	}
	if target == nil || target.Kind != validationTargetQA {
		return target != nil
	}
	if original.Scope != current.Scope || !sameWaveCases(original, current, target.Mode) {
		return false
	}
	if original != current || current.Generation == s.Validation.Generation && current.RequirementRevision == s.Validation.RequirementRevision {
		return true
	}
	// While a new wave is being prepared, the case set owns current approval.
	set := s.Validation.Sets[target.Mode]
	return set != nil && set.Status == validationFrozen && (current.Versions[target.Mode] == set.Version ||
		current.Coverage.SameCases(qa.CoverageContract{Manifests: []qa.AcceptanceManifest{set.Manifest}}, target.Mode))
}
func sameRequiredDuty(role string, source, current TaskKey) bool {
	switch role {
	case definition.HandlerGate:
		_, sourceScope, _ := strings.Cut(source.Scope, ":")
		_, currentScope, _ := strings.Cut(current.Scope, ":")
		return sourceScope == currentScope
	case definition.HandlerMergeResolve:
		return source.Scope == current.Scope
	}
	return true
}

func (e *Engine) invalidateValidationWork(s *State, entry ConfirmedRevision, continuationKind string) {
	if s.Validation == nil {
		return
	}
	v := s.Validation
	changedPoints := entry.Impact.Points()
	for _, set := range v.Sets {
		if ids := set.casesOf(changedPoints); len(ids) != 0 {
			set.reopen(ids)
		}
	}
	invalidated := false
	validationOnly := continuationKind == "qa-execution" || continuationKind == "gate"
	candidateChanged := continuationKind != "configuration" && !validationOnly
	for _, choice := range entry.WorkDecisions {
		if choice.Disposition != RequirementWorkRedo {
			continue
		}
		key := s.sourceValidationTask(choice.Work.Task)
		role := s.validationRole(key, e.cfg.Definition)
		invalidated = invalidated || role != ""
		if validationOnly && role != definition.HandlerQAExecution && role != definition.HandlerGate {
			candidateChanged = true
		}
		switch role {
		case definition.HandlerDevelopmentBatch, definition.HandlerRepair:
			candidateChanged = true
		case definition.HandlerQADesign, definition.HandlerQAReview:
			candidateChanged = true
			// Work redone for its changed points reopens only their cases; the
			// user's own redo starts the whole set over, without the reviews it had.
			if set := v.Sets[s.validationMode(key)]; set != nil && !s.changedPointsConcern(choice.Work, changedPoints, e.cfg.Definition) {
				var affected []string
				for _, c := range set.Manifest.Cases {
					affected = append(affected, c.CaseID)
				}
				set.reopen(affected)
				set.ReviewHistory = nil
			}
		}
	}
	if !invalidated {
		return
	}
	if candidateChanged {
		v.Candidate = nil
	}
	if wave := s.currentValidationWave(); wave != nil && wave.Status != validationComplete {
		wave.Status = validationInvalidated
	}
}

// casesOf lists the cases that cover any of the points.
func (set *CaseSet) casesOf(points []string) []string {
	var ids []string
	for _, edge := range set.Manifest.Edges {
		if slices.Contains(points, edge.PointID) && !slices.Contains(ids, edge.CaseID) {
			ids = append(ids, edge.CaseID)
		}
	}
	return ids
}

// confirmedPoints gives recorded points the text the current requirement
// confirms for them. The text comes from the requirement, never from the design.
func (s *State) confirmedPoints(recorded []qa.AcceptancePoint) []qa.AcceptancePoint {
	points, _ := s.coveragePoints()
	var current []qa.AcceptancePoint
	for _, point := range recorded {
		if i := slices.IndexFunc(points, func(p qa.AcceptancePoint) bool { return p.PointID == point.PointID }); i >= 0 {
			current = append(current, points[i])
		}
	}
	return current
}

// carryCaseBindings projects confirmed scope onto the current case sets. A
// changed coverage relation reopens its cases; reworded points do not.
// Authored cases and historical reviews retain their original values.
func (s *State) carryCaseBindings() bool {
	if len(s.Validation.Sets) == 0 {
		return false
	}
	contract := s.coverageContract(nil)
	points, links := s.coveragePoints()
	currentPoints := make(map[string]qa.AcceptancePoint, len(points))
	for _, point := range points {
		currentPoints[point.PointID] = point
	}
	refresh := map[qa.ReviewKind]qa.ManifestBinding{}
	for mode, set := range s.Validation.Sets {
		binding := s.manifestBinding(mode, contract.RequiredSources.Binding)
		if set.Manifest.Binding != binding || slices.ContainsFunc(set.Manifest.Points, func(point qa.AcceptancePoint) bool {
			return point != currentPoints[point.PointID]
		}) {
			refresh[mode] = binding
		}
	}
	if len(refresh) == 0 {
		return false
	}
	covered := make(map[SourcePoint]bool, len(links))
	for _, link := range links {
		covered[link] = false
	}
	assigned := map[string]bool{}
	for _, manifest := range contract.Manifests {
		for _, point := range manifest.Points {
			assigned[point.PointID] = true
		}
		for _, edge := range manifest.Edges {
			link := SourcePoint{SourceID: edge.SourceID, PointID: edge.PointID}
			if _, confirmed := covered[link]; confirmed {
				covered[link] = true
			}
		}
	}
	for mode, binding := range refresh {
		set := s.Validation.Sets[mode]
		prior := set.Manifest
		manifest := prior
		manifest.Binding = binding
		manifest.Points = s.confirmedPoints(prior.Points)
		for _, point := range points {
			if !assigned[point.PointID] && !slices.Contains(manifest.Points, point) {
				manifest.Points = append(manifest.Points, point)
			}
		}
		selected := map[string]bool{}
		affectedCases := map[string]bool{}
		manifest.Edges = nil
		for _, edge := range prior.Edges {
			_, confirmed := covered[SourcePoint{SourceID: edge.SourceID, PointID: edge.PointID}]
			if !confirmed {
				affectedCases[edge.CaseID] = true
			}
			if confirmed {
				manifest.Edges = append(manifest.Edges, edge)
				selected[edge.SourceID] = true
			}
		}
		for _, link := range links {
			if (slices.Contains(prior.Sources, link.SourceID) || !covered[link]) &&
				slices.Contains(manifest.Points, currentPoints[link.PointID]) {
				selected[link.SourceID] = true
			}
		}
		manifest.Sources = slices.DeleteFunc(slices.Clone(prior.Sources), func(id string) bool { return !selected[id] })
		for _, source := range contract.RequiredSources.Sources {
			if selected[source.SourceID] && !slices.Contains(manifest.Sources, source.SourceID) {
				manifest.Sources = append(manifest.Sources, source.SourceID)
			}
		}
		coverageChanged := !prior.SameCases(manifest)
		set.Manifest = manifest
		if coverageChanged || s.validateManifest(mode, manifest) != nil {
			var affected []string
			for _, c := range manifest.Cases {
				if !coverageChanged || affectedCases[c.CaseID] {
					affected = append(affected, c.CaseID)
				}
			}
			set.reopen(affected)
		}
		set.Version = manifest.Version()
		if set.Review != nil {
			copy := *set.Review
			copy.Binding = manifest.Binding
			set.Review = &copy
		}
	}
	return true
}

// A retry preserves the confirmed logical work and its signed binding.
func (s *State) validationCarryAuthorized(action string) bool {
	binding := s.DispatchBindings[action]
	return s.validationWorkCarryAuthorized(action, binding.Task)
}
func (s *State) validationWorkCarryAuthorized(action string, task TaskKey) bool {
	entries := s.workAuthorizations()
	for i := len(entries) - 1; i >= 0; i-- {
		for _, choice := range entries[i].WorkDecisions {
			if action != "" && choice.Work.ActionID == action || task != (TaskKey{}) && choice.Work.Task == task {
				return choice.Disposition == RequirementWorkCarry
			}
		}
	}
	return false
}

// Cross-revision reuse follows the confirmed per-dispatch decisions. Candidate
// equality cannot discharge a replacement task explicitly authorized as REDO.
func (s *State) carryRequirementTarget(target *ValidationTarget, prior, current *ValidationWave) bool {
	assembly := s.RequirementAssemblyReceipt(prior, current)
	if prior.Candidate != current.Candidate && assembly == "" || slices.Contains(s.requiredWorkTasks(), target.Task) {
		return false
	}
	for _, previous := range prior.Targets {
		if !sameTarget(previous, target) || !validationTargetSettled(previous.Status) {
			continue
		}
		_, responsibility := s.targetResponsibility(prior, previous)
		binding := s.DispatchBindings[responsibility.ResultAction]
		if (assembly == "" || binding.RequirementRevision != current.RequirementRevision || binding.Generation != current.Generation) && !s.validationWorkCarryAuthorized(responsibility.ResultAction, responsibility.Task) {
			continue
		}
		if target.Kind == validationTargetQA && (prior.Scope != current.Scope && assembly == "" || !sameWaveCases(prior, current, target.Mode)) {
			return false
		}
		if assembly != "" {
			if previous.Status != OutcomePass {
				return false
			}
			carried := *previous
			if previous.Execution != nil {
				report := *previous.Execution
				report.Binding.Candidate, report.Binding.Scope = current.Candidate, current.Scope
				report.Records = slices.Clone(previous.Execution.Records)
				for i := range report.Records {
					row := &report.Records[i]
					if row.Result != qa.ExecutedPass {
						return false
					}
					if row.Provenance != qa.ProvenanceInherited {
						row.InheritedFromCandidate = prior.Candidate.Identity
					}
					row.Provenance, row.ReuseEvidence = qa.ProvenanceInherited, assembly
				}
				carried.Execution = &report
			}
			carried.RequiredCases, carried.ScopeReason = nil, assembly
			return s.carryValidationTarget(target, &carried, prior, current)
		}
		return s.carryValidationTarget(target, previous, prior, current)
	}
	return false
}

func (s *State) carryRequirementTargets(current *ValidationWave) bool {
	changed := false
	for _, target := range current.Targets {
		if !executionPending(target.Status) {
			continue
		}
		if target.GateImpact != nil && target.GateImpact.Decision == "" {
			continue
		}
		prior, previous := s.targetResponsibility(current, target)
		if prior == current || prior.Candidate != current.Candidate || !validationTargetSettled(previous.Status) {
			continue
		}
		if prior.Generation != current.Generation {
			changed = s.carryRequirementTarget(target, prior, current) || changed
		} else if target.Kind != validationTargetQA || prior.Scope == current.Scope && sameWaveCases(prior, current, target.Mode) {
			changed = s.carryValidationTarget(target, previous, prior, current) || changed
		}
	}
	return changed
}

// RequirementArtifactPath is the confirmed intake artifact, never a guessed
// documentation path or a production file selected by its name.
func (s *State) RequirementArtifactPath() string {
	if s.IntakeConfirmationReceipt == nil {
		return ""
	}
	source := filepath.Clean(s.IntakeConfirmationReceipt.RequirementSource)
	if filepath.IsAbs(source) {
		source, _ = filepath.Rel(s.NativeRoot, source)
	}
	for _, artifact := range s.IntakeConfirmationReceipt.Artifacts {
		if filepath.Clean(filepath.FromSlash(artifact.Path)) == source {
			return artifact.Path
		}
	}
	return ""
}

func (s *State) confirmedRequirementCarry() bool {
	if s.Validation == nil || len(s.RequirementRevisions) == 0 {
		return false
	}
	revision := s.RequirementRevisions[len(s.RequirementRevisions)-1]
	if revision.Source != RequirementSourceUserInitiated || revision.Revision != s.Validation.RequirementRevision || revision.RequestID == "" || len(revision.WorkDecisions) == 0 {
		return false
	}
	for _, choice := range revision.WorkDecisions {
		if choice.Disposition != RequirementWorkCarry {
			return false
		}
	}
	return true
}

// RequirementAssemblySource identifies only the first artifact assembly after
// this exact user confirmation. An already assembled or repaired candidate is
// owned by its own receipt and cannot borrow that authorization.
func (s *State) RequirementAssemblySource() string {
	if s.NativeRoot == "" || !s.confirmedRequirementCarry() || s.RequirementArtifactPath() == "" {
		return ""
	}
	prior := s.currentValidationWave()
	if prior == nil || prior.Status != validationComplete || prior.RouteDigest != s.validationRouteDigest(s.RouteConfirmed) || s.Validation.Candidate != nil && *s.Validation.Candidate != prior.Candidate {
		return ""
	}
	if s.validateFinalCoverage() != nil {
		return ""
	}
	current := &ValidationWave{Coverage: s.coverageContract(s.Validation.Candidate), Versions: map[qa.ReviewKind]string{}}
	for _, mode := range s.validationKinds() {
		if !s.caseSetReady(mode) {
			return ""
		}
		current.Versions[mode] = s.Validation.Sets[mode].Version
		if !sameWaveCases(prior, current, mode) {
			return ""
		}
	}
	for _, accepted := range s.acceptedCandidateReceipts() {
		params, proof := accepted.parameters, accepted.evidence
		if params.Stage != candidateStageReviewReady {
			continue
		}
		if proof.Identity == prior.Candidate.Identity && proof.Digest == prior.Candidate.Digest && params.RequirementRevision != s.Validation.RequirementRevision {
			return prior.Candidate.Identity
		}
	}
	return ""
}

// RequirementAssemblyReceipt derives the exact source-to-candidate mapping from
// the existing candidate receipt and the user's current per-work decisions.
func (s *State) RequirementAssemblyReceipt(prior, current *ValidationWave) string {
	if prior == nil || current == nil || prior.Candidate == current.Candidate || !s.confirmedRequirementCarry() || prior.RouteDigest != current.RouteDigest || !sameTaskSet(prior.SourceTasks, current.SourceTasks) {
		return ""
	}
	path := s.RequirementArtifactPath()
	if path == "" {
		return ""
	}
	for _, mode := range s.validationKinds() {
		if !sameWaveCases(prior, current, mode) {
			return ""
		}
	}
	for _, accepted := range s.acceptedCandidateReceipts() {
		params, proof := accepted.parameters, accepted.evidence
		if params.Stage != candidateStageReviewReady || params.Base != prior.Candidate.Identity || params.RequirementRevision != current.RequirementRevision || params.Generation != current.Generation || !params.Finalize {
			continue
		}
		if proof.Identity != current.Candidate.Identity || proof.Digest != current.Candidate.Digest {
			continue
		}
		documentOnly := !slices.ContainsFunc(proof.Changes, func(change vcs.Change) bool { return change.Path != path })
		if len(proof.Changes) != 0 && documentOnly {
			return accepted.intent.ActionID
		}
	}
	return ""
}
