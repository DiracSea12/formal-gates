package workflow

import (
	"cmp"
	"maps"
	"slices"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
)

func nativeOperation(operation definition.OperationID) bool {
	return operation == "op.candidate" || operation == "op.workspace" || operation == "op.cleanup" || operation == "op.check"
}

func candidateParameters(intent HostActionIntent) (CandidateParameters, error) {
	return adapterParams[CandidateParameters](intent, "op.candidate")
}

// Candidate correlation identifies the semantic effect. Context that cannot
// change this stage's output cannot reset its finite execution allowance.
func candidateCorrelation(p CandidateParameters) string {
	key := CandidateParameters{Stage: p.Stage}
	switch p.Stage {
	case candidateStagePromotion:
		if p.Promotion != nil {
			key.Promotion = &PromotionParameters{TargetRoot: p.Promotion.TargetRoot, TargetBase: p.Promotion.TargetBase, SourceDigest: p.Promotion.SourceDigest}
		}
	case candidateStageMergeStart, candidateStageMergeFinish:
		key.Integration, key.Base = p.Integration, p.Base
	case candidateStageDevelopment:
		key.RepairTask = p.RepairTask
		key.SourceTasks, key.Paths, key.Base = p.SourceTasks, p.Paths, p.Base
	case candidateStageAuthoring:
		key.Base, key.Paths, key.QAArtifacts = p.Base, p.Paths, p.QAArtifacts
		key.TestFiles, key.ReviewCases = p.TestFiles, p.ReviewCases
	case candidateStageQAArtifact:
		key.TestFiles = p.TestFiles
		key.Base, key.Paths = p.Base, p.Paths
		key.DesignTasks = map[qa.ReviewKind]TaskKey{qa.ReviewWhitebox: p.DesignTasks[qa.ReviewWhitebox]}
	case candidateStageReviewReady:
		key.TestFiles = p.TestFiles
		key.ReviewBase, key.ChildReceipts = p.ReviewBase, p.ChildReceipts
		key.Base, key.Paths, key.DesignTasks, key.QAArtifacts, key.Finalize = p.Base, p.Paths, p.DesignTasks, p.QAArtifacts, p.Finalize
	default:
		key = p
	}
	if len(key.Paths) == 0 {
		key.Paths = nil
	}
	return "candidate:" + digestOfCanonical(key)
}

func (s *State) latestNativeIntent(correlation string) HostActionIntent {
	var latest HostActionIntent
	for _, intent := range s.PendingHostActions {
		if intent.Correlation == correlation && intent.Revision > latest.Revision {
			latest = intent
		}
	}
	return latest
}

// nativeExecutionAllowed combines qualification with the original finite
// allowance. Observing completion does not consume another execution slot.
func (s *State) nativeExecutionAllowed(intent HostActionIntent, cd *definition.CompiledDefinition) bool {
	if !s.nativeActionCurrent(intent, cd, nil) || intent.Adapter != nil && intent.Adapter.Operation == "op.check" && !s.qaCheckExecutionReady(intent, cd, nil) || !s.nativeWriterCurrent(intent) {
		return false
	}
	route, used, max := s.candidateFailureRoute(intent)
	return used < max && (route.Class == "" || route.Action == RecoveryRetryEffect)
}

func (s *State) NativeActionWritable(intent HostActionIntent, cd *definition.CompiledDefinition) bool {
	return len(s.HostActionFailures[intent.ActionID]) == 0 && s.nativeExecutionAllowed(intent, cd)
}

func (s *State) admitNativeSigning(intent HostActionIntent) error {
	route, used, max := s.candidateFailureRoute(intent)
	if used >= max || route.Class != "" && route.Action != RecoveryRetryEffect {
		return validationError("native responsibility has no remaining execution allowance")
	}
	for _, old := range s.PendingHostActions {
		if old.Correlation != intent.Correlation {
			continue
		}
		if s.nativeWriterUnknown(old) {
			return validationError("native responsibility is UNKNOWN and requires observation")
		}
		if len(s.HostActionFailures[old.ActionID]) == 0 {
			return validationError("native responsibility already has an unresolved writer")
		}
	}
	return nil
}

func (s *State) candidateFailures(correlation string) []HostActionReceipt {
	var failures []HostActionReceipt
	for _, records := range s.HostActionFailures {
		for _, receipt := range records {
			if nativeOperation(receipt.AdapterOperation) && receipt.Correlation == correlation {
				failures = append(failures, receipt)
			}
		}
	}
	slices.SortStableFunc(failures, func(a, b HostActionReceipt) int {
		left, _ := s.HostIntent(a.ActionID)
		right, _ := s.HostIntent(b.ActionID)
		return cmp.Compare(left.Revision, right.Revision)
	})
	return failures
}

func (s *State) candidateRetryGrantTarget(correlation string) string {
	for request, d := range s.Decisions {
		ask := s.PendingAsks[request].Validation
		if ask == nil || ask.Kind != validationRequestRetry || d.Choice != "approve" {
			continue
		}
		for _, receipt := range s.HostActionFailures[ask.Target] {
			if nativeOperation(receipt.AdapterOperation) && receipt.Correlation == correlation {
				return ask.Target
			}
		}
	}
	return ""
}

func (s *State) candidateFailureRoute(intent HostActionIntent) (FailureRoute, int, int) {
	failures := s.candidateFailures(intent.Correlation)
	max := definition.NativeOperationMaxAttempts
	grant := s.candidateRetryGrantTarget(intent.Correlation)
	for i, failure := range failures {
		if failure.ActionID == grant {
			max = i + 2
			break
		}
	}
	if len(failures) == 0 {
		return FailureRoute{}, 0, max
	}
	route := RouteFailure(failures[len(failures)-1].FailureClass)
	if route.Class == definition.FailureUserActionRequired && grant != "" && len(failures) < max {
		route.Action = RecoveryRetryEffect
	}
	return route, len(failures), max
}

func (s *State) candidateInputsCurrent(intent HostActionIntent, cd *definition.CompiledDefinition, projected *projectedInputs) bool {
	if intent.Adapter != nil && intent.Adapter.Operation == "op.check" {
		return s.checkInputsCurrent(intent, cd, projected)
	}
	if intent.Adapter != nil && intent.Adapter.Operation == "op.workspace" {
		p, err := adapterParams[WorkspaceParameters](intent, "op.workspace")
		if err != nil {
			return false
		}
		var validationTasks map[definition.StepID][]RequiredTask
		if projected != nil {
			validationTasks = projected.validationTasks
		}
		return s.workspaceParametersCurrent(p, cd, validationTasks)
	}
	if intent.Adapter != nil && intent.Adapter.Operation == "op.cleanup" {
		return !s.ResourcesCleaned() && s.CleanupEligible(cd)
	}
	p, err := candidateParameters(intent)
	if err != nil || s.Validation == nil {
		return false
	}
	if p.Stage == candidateStagePromotion {
		if p.Promotion == nil || !s.FinalValidationComplete(cd) {
			return false
		}
		latest, ok := s.PromotionIntent()
		return (!ok || latest.ActionID == intent.ActionID) && p.Promotion.Source == s.currentValidationWave().Candidate.Identity && p.Promotion.SourceDigest == s.currentValidationWave().Candidate.Digest
	}
	current, ready, err := s.currentCandidateParameters(cd)
	return err == nil && ready && s.candidateContextCurrent(p) && candidateCorrelation(p) == candidateCorrelation(current) && p.WorkspaceID == current.WorkspaceID
}

// DevelopmentSnapshot is the assembled content of the run: the newest assembly,
// until a batch or repair is ordered again or delivered after it. The own source
// of a repair without further members is that repair's assembly. An unfinished
// batch already changes the content; an unfinished repair keeps its start.
// Tests a whitebox design writes are frozen on top of this content.
func (s *State) DevelopmentSnapshot() string {
	if s.Validation == nil {
		return ""
	}
	assemblies := s.candidateHistory(candidateStageDevelopment)
	if len(assemblies) == 0 {
		return ""
	}
	assembly := assemblies[0]
	if repair := assembly.parameters.RepairTask; repair != nil {
		binding, _ := s.repairIssue(*repair)
		if wave := s.validationWave(binding.WaveID); wave == nil || len(s.repairMembers(wave)) != 1 {
			return ""
		}
	}
	for _, entry := range s.workAuthorizations() {
		for _, choice := range entry.WorkDecisions {
			_, batch := s.plannedBatchSource(choice.Work.Task)
			development := batch || choice.Work.Task.Step == definition.DevelopmentRepairStep
			if development && choice.Disposition == RequirementWorkRedo && entry.StateRevision > assembly.intent.Revision {
				return ""
			}
		}
	}
	for action, result := range s.Results {
		if s.DispatchIssueRevisions[action] <= assembly.intent.Revision || !s.editResultCurrent(result) {
			continue
		}
		b := result.Validation.Binding
		if batch := b.BatchID != "" && b.WaveID == ""; batch || b.WaveID != "" && resultPassed(result) {
			return ""
		}
	}
	if s.mergeMaster() && len(s.currentDeliveries(assembly.evidence.Identity)) != len(s.Topology.Slices) {
		return ""
	}
	return assembly.evidence.Identity
}

// nativeEffectApplicable projects an observed effect through its original
// inputs. The next planner stage and its execution allowance own new writes.
func (s *State) nativeEffectApplicable(intent HostActionIntent, cd *definition.CompiledDefinition) bool {
	if intent.Adapter == nil {
		return false
	}
	if effect := s.ReconciledEffects[intent.ActionID]; effect.Status == "SUPERSEDED" || effect.Status == "WITHDRAWN" {
		return false
	}
	switch intent.Adapter.Operation {
	case "op.check":
		return s.checkInputsCurrent(intent, cd, nil)
	case "op.workspace":
		p, err := adapterParams[WorkspaceParameters](intent, "op.workspace")
		if err != nil || !s.resourceUsable(p.Resource.ID) {
			return false
		}
		r := s.NativeResources[p.Resource.ID]
		return r.Owner == p.Resource.Owner && r.Path == p.Resource.Path && r.Ref == p.Resource.Ref && r.Source == p.Resource.Source
	case "op.cleanup":
		return s.cleanupStarted(false)
	case "op.candidate":
		p, err := candidateParameters(intent)
		if err != nil {
			return false
		}
		if p.Stage == candidateStagePromotion {
			return s.promotionAuthorized(p)
		}
		return s.candidateEffectApplicable(p, cd)
	}
	return false
}

// candidateSourcePaths combines the worker's manifest with the formal input
// materialized by the engine before native source freezing.
func (s *State) candidateSourcePaths(paths []string) []string {
	paths = slices.Clone(paths)
	if path := s.RequirementArtifactPath(); path != "" {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

func (s *State) candidateEffectApplicable(p CandidateParameters, cd *definition.CompiledDefinition) bool {
	v := s.Validation
	if p.Stage == candidateStageCheckSource {
		return s.editSourceCurrent(p)
	}
	if s.abortRequested() || !s.candidateContextCurrent(p) || p.WorkspaceID != "" && !s.resourceUsable(p.WorkspaceID) {
		return false
	}
	if p.Integration != nil {
		if p.Integration.RepairTask != nil {
			return s.repairIntegrationCurrent(p)
		}
		child := s.SliceReceipts[p.Integration.ChildRunID]
		return s.mergeMaster() && p.Integration.ChildReceiptDigest == child.Digest && s.currentSplit(p.Integration) && p.Integration.Incoming == child.Receipt.Snapshot && p.Integration.IncomingTree == child.Receipt.Tree
	}
	if p.Stage == candidateStageDevelopment && p.RepairTask != nil {
		work := s.repairMember(*p.RepairTask)
		return work != nil && work.result != nil && sameTaskSet(p.SourceTasks, []TaskKey{work.task}) && slices.Equal(p.Paths, s.candidateSourcePaths(work.result.Validation.Development.Paths)) && p.WorkspaceID == work.result.Validation.Binding.WorkspaceID
	}
	if p.Stage == candidateStageDevelopment {
		sources, paths, base, complete := s.developmentSources(cd)
		if base == "" && !s.mergeMaster() {
			base = cmp.Or(s.NativeResources[p.WorkspaceID].Identity, s.NativeResources[p.WorkspaceID].Source)
		}
		return complete && sameTaskSet(p.SourceTasks, sources) && slices.Equal(p.Paths, paths) && p.Base == base
	}
	if p.Stage == candidateStageReviewReady && (s.RequirementAssemblySource() != "" || s.developmentGateRepair() != nil) {
		current, ready, err := s.currentCandidateParameters(cd)
		return ready && err == nil && digestOfCanonical(current) == digestOfCanonical(p)
	}
	switch p.Stage {
	case candidateStageAuthoring:
		return p.Base == s.candidateResource(p, cd).Source
	case candidateStageQAArtifact:
		set := v.Sets[qa.ReviewWhitebox]
		return p.Base == s.candidateResource(p, cd).Source && set != nil && set.Status == validationReview && s.candidateManifestCurrent(p)
	case candidateStageReviewReady:
		if p.Base != s.DevelopmentSnapshot() || !p.Finalize || p.ReviewBase != s.BaseSnapshot || !maps.Equal(p.ChildReceipts, s.mergedDeliveries(p.Base)) {
			return false
		}
		sources, paths, _, complete := s.developmentSources(cd)
		if !complete || !sameTaskSet(p.SourceTasks, sources) {
			return false
		}
		paths = slices.Clone(paths)
		for _, mode := range s.validationKinds() {
			if !s.caseSetReady(mode) || mode == qa.ReviewWhitebox && !s.candidateManifestCurrent(p) {
				return false
			}
			set := v.Sets[mode]
			if len(set.Paths) > 0 {
				artifact := p.QAArtifacts[mode]
				if artifact.Identity != set.Candidate || !slices.Equal(artifact.Paths, set.Paths) {
					return false
				}
				for _, path := range set.Paths {
					if !slices.Contains(paths, path) {
						paths = append(paths, path)
					}
				}
			}
		}
		return slices.Equal(p.Paths, s.candidateSourcePaths(paths)) && s.validateFinalCoverage() == nil
	}
	return false
}

// candidateManifestCurrent verifies the whitebox cases, whose test files belong
// to the candidate, against the signed version. Carried context comes from
// retained manifests; a missing witness stays audit-only.
func (s *State) candidateManifestCurrent(p CandidateParameters) bool {
	const mode = qa.ReviewWhitebox
	set := s.Validation.Sets[mode]
	if set == nil || set.DesignTask != p.DesignTasks[mode] {
		return false
	}
	if !slices.Equal(p.TestFiles, set.Manifest.TestFiles()) {
		return false
	}
	if p.Generation == s.Validation.Generation {
		return manifestAtRoute(set.Manifest, p.RouteScope).Version() == p.CaseVersions[mode]
	}
	matches := func(original qa.AcceptanceManifest) bool {
		if original.Binding.ReviewKind != mode {
			return false
		}
		original = manifestAtRoute(original, p.RouteScope)
		original.Binding.RequirementRevision = p.RequirementRevision
		return original.Version() == p.CaseVersions[mode] && set.Manifest.SameCases(original)
	}
	for action, record := range s.Results {
		if record.Validation != nil && record.Validation.Binding == s.DispatchBindings[action] && record.Validation.Binding.Task == p.DesignTasks[mode] && record.Validation.Manifest != nil && matches(*record.Validation.Manifest) {
			return true
		}
	}
	for _, prior := range set.ReviewHistory {
		if matches(prior.Manifest) {
			return true
		}
	}
	for _, wave := range s.Validation.Waves {
		if wave.Generation != p.Generation || wave.RequirementRevision != p.RequirementRevision {
			continue
		}
		for _, manifest := range wave.Coverage.Manifests {
			if matches(manifest) {
				return true
			}
		}
	}
	return false
}

// candidateContextCurrent retains only explicitly carried source duties.
// Output equality alone cannot authorize work from another requirement occurrence.
func (s *State) candidateContextCurrent(p CandidateParameters) bool {
	if s.Validation == nil {
		return false
	}
	if p.Generation == s.Validation.Generation {
		return p.RequirementRevision == s.Validation.RequirementRevision
	}
	if p.Integration != nil {
		return s.integrationCarryAuthorized(p)
	}
	if len(p.SourceTasks) == 0 {
		return false
	}
	for _, task := range p.SourceTasks {
		if !s.validationWorkCarryAuthorized("", task) {
			return false
		}
	}
	for _, task := range p.DesignTasks {
		if !s.validationWorkCarryAuthorized("", task) {
			return false
		}
	}
	return true
}

func (e *Engine) advanceCandidateFailures(s *State, nextRevision uint64) (bool, error) {
	changed := false
	ids := make([]string, 0, len(s.PendingHostActions))
	for action := range s.PendingHostActions {
		ids = append(ids, action)
	}
	slices.Sort(ids)
	for _, action := range ids {
		intent := s.PendingHostActions[action]
		if intent.Adapter == nil || !nativeOperation(intent.Adapter.Operation) {
			continue
		}
		route, used, max := s.candidateFailureRoute(intent)
		if route.Class == "" {
			continue
		}
		if receipt, ok := s.HostActionReceipts[action]; ok && (receipt.Status == HostActionStatusUnknown || receipt.Status == HostActionStatusExecuted) {
			continue
		}
		if s.latestNativeIntent(intent.Correlation).ActionID != action || !s.nativeActionCurrent(intent, e.cfg.Definition, nil) {
			continue
		}
		if route.Action == RecoveryAsk || route.Action == RecoveryRetryEffect && used >= max {
			changed = s.ensureValidationAsk(ValidationRequest{Kind: validationRequestRetry, Target: action}, nextRevision) || changed
		} else if route.Action == RecoveryRetryEffect && len(s.HostActionFailures[action]) != 0 {
			params := any(intent.Adapter.Params)
			if intent.Adapter.Operation == "op.candidate" {
				p, err := candidateParameters(intent)
				if err != nil {
					return changed, err
				}
				if p.Promotion == nil {
					current, ready, err := s.currentCandidateParameters(e.cfg.Definition)
					if err != nil || !ready {
						return changed, err
					}
					params = current
				} else {
					p.Promotion.SupersedesActionID = intent.ActionID
					params = p
				}
			}
			next, err := e.prepareAdapterIntent(s, nextRevision, intent.Adapter.Operation, params, "")
			if err != nil {
				return changed, err
			}
			s.PendingHostActions[next.ActionID] = next
			return true, nil
		}
	}
	return changed, nil
}

// ExecutableHostActions exposes operations still qualified for a native call.
// Accepted stops and unresolved failures retain their pending responsibility.
func (s *State) ExecutableHostActions(cd *definition.CompiledDefinition) map[string]HostActionIntent {
	result := map[string]HostActionIntent{}
	projected := &projectedInputs{qaPlans: map[WorkBinding][]CheckParameters{}}
	for id, intent := range s.PendingHostActions {
		if intent.NativeCommand != nil {
			continue
		}
		if intent.Terminate != nil && !s.stopDispatchable(intent) {
			continue
		}
		if intent.Adapter != nil && nativeOperation(intent.Adapter.Operation) {
			if intent.Adapter.Operation == "op.check" && !s.qaCheckExecutionReady(intent, cd, projected) {
				continue
			}
			if params, err := candidateParameters(intent); err == nil && params.Promotion != nil {
				latest, _ := s.PromotionIntent()
				if latest.ActionID != id {
					continue
				}
			}
			if !s.nativeWriterCurrent(intent) || len(s.HostActionFailures[intent.ActionID]) > 0 {
				continue
			}
		}
		result[id] = intent
	}
	return result
}

func (s *State) executableHostActionNext(cd *definition.CompiledDefinition) (NextResult, bool) {
	actions := s.ExecutableHostActions(cd)
	if len(actions) == 0 {
		return NextResult{}, false
	}
	var steps []definition.StepID
	for _, intent := range actions {
		if intent.Step != "" {
			steps = append(steps, intent.Step)
		}
	}
	slices.Sort(steps)
	return NextResult{Kind: KindHostAction, HostAction: &HostActionPayload{Steps: slices.Compact(steps)}}, true
}

func (s *State) candidateFailureFact(cd *definition.CompiledDefinition) *Fact {
	if failure := s.repairVerificationFailure(cd); failure != nil {
		return failure
	}
	if failure := s.developmentCheckFailure(); failure != nil {
		return failure
	}
	ids := make([]string, 0, len(s.PendingHostActions))
	for id := range s.PendingHostActions {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		intent := s.PendingHostActions[id]
		if intent.Adapter == nil || !nativeOperation(intent.Adapter.Operation) || s.latestNativeIntent(intent.Correlation).ActionID != id {
			continue
		}
		unknown := s.HostActionReceipts[id].Status == HostActionStatusUnknown
		failures := s.candidateFailures(intent.Correlation)
		if !unknown && len(failures) == 0 || !s.nativeActionCurrent(intent, cd, nil) {
			continue
		}
		if unknown {
			return &Fact{Source: SourceReceipt, Key: id, Value: "native effect is UNKNOWN; observe and submit its typed completion evidence"}
		}
		return &Fact{Source: SourceReceipt, Key: id, Value: failures[len(failures)-1].Reason}
	}
	return nil
}

// currentCandidateParameters is the single source of candidate effect inputs
// for controller planning and explicit adapter execution.
func (s *State) currentCandidateParameters(cd *definition.CompiledDefinition) (CandidateParameters, bool, error) {
	v := s.Validation
	if !s.validationExecutionReady() || s.abortRequested() {
		return CandidateParameters{}, false, nil
	}
	if p, ready := s.nextEditSource(cd); ready {
		return p, true, nil
	}
	if integration, ready := s.nextIntegrationParameters(cd); ready {
		if integration.Stage == candidateStageMergeFinish {
			input := s.conflictInput(integration.Integration.StartAction)
			if len(input.Evidence.Conflicts) > 0 && s.integrationResolution(input.StartAction) == nil {
				return CandidateParameters{}, false, nil
			}
		}
		return integration, true, nil
	}
	if p, ready := s.repairCandidateParameters(cd); ready && p.Integration == nil {
		return p, true, nil
	}
	sources, paths, base, complete := s.developmentSources(cd)
	if !complete {
		return CandidateParameters{}, false, nil
	}
	params := CandidateParameters{RouteScope: s.validationRouteDigest(s.RouteConfirmed), RequirementRevision: v.RequirementRevision, Generation: v.Generation, Paths: paths, SourceTasks: sources}
	snapshot := s.DevelopmentSnapshot()
	switch {
	case s.RequirementAssemblySource() != "":
		params.Stage, params.Base, params.ReviewBase, params.Finalize = candidateStageReviewReady, s.RequirementAssemblySource(), s.BaseSnapshot, true
		params.Paths = nil
	case snapshot == "":
		params.Stage = candidateStageDevelopment
		params.Base = base
	case s.nextRepairWork() != nil:
		return CandidateParameters{}, false, nil
	case s.developmentGateRepair() != nil:
		if v.Candidate != nil {
			return CandidateParameters{}, false, nil
		}
		params.Stage, params.Base, params.ReviewBase, params.Finalize = candidateStageReviewReady, snapshot, s.BaseSnapshot, true
	case slices.Contains(s.validationKinds(), qa.ReviewWhitebox) && !s.whiteboxAuthoringEstablished(cd) && (v.Sets[qa.ReviewWhitebox] == nil || v.Sets[qa.ReviewWhitebox].Status == validationDraft || v.Sets[qa.ReviewWhitebox].Status == validationThawed):
		params.Stage = candidateStageAuthoring
		params.Paths = nil
		if set := v.Sets[qa.ReviewWhitebox]; set != nil {
			resource := s.qaDesignResource(qa.ReviewWhitebox)
			if len(set.Paths) > 0 {
				if resource.Identity == "" {
					return CandidateParameters{}, false, validationError("QA authoring lacks its original native artifact")
				}
				params.Paths = slices.Clone(set.Paths)
				params.QAArtifacts = map[qa.ReviewKind]CandidateArtifact{qa.ReviewWhitebox: {Identity: resource.Identity, Paths: slices.Clone(set.Paths)}}
			}
		}
	default:
		set := v.Sets[qa.ReviewWhitebox]

		if set != nil && set.Status == validationReview && set.Candidate == "" {
			params.Stage = candidateStageQAArtifact
			params.Paths = slices.Clone(set.Paths)
		} else {
			if v.Candidate != nil {
				return CandidateParameters{}, false, nil
			}
			for _, mode := range s.validationKinds() {
				if !s.caseSetReady(mode) {
					return CandidateParameters{}, false, nil
				}
			}
			if err := s.validateFinalCoverage(); err != nil {
				return CandidateParameters{}, false, nil
			}
			params.Stage, params.Base, params.ReviewBase, params.Finalize = candidateStageReviewReady, snapshot, s.BaseSnapshot, true
		}
	}
	// The final candidate records each slice delivery that it compares with. A
	// slice delivered again needs a new comparison even for equal content.
	if params.Stage == candidateStageReviewReady {
		params.ChildReceipts = s.mergedDeliveries(snapshot)
	}
	if params.Stage == candidateStageReviewReady && s.developmentGateRepair() == nil {
		params.QAArtifacts = map[qa.ReviewKind]CandidateArtifact{}
		for mode, set := range v.Sets {
			if len(set.Paths) == 0 {
				continue
			}
			if set.Candidate == "" {
				return CandidateParameters{}, false, validationError("approved QA artifact has no immutable candidate")
			}
			params.QAArtifacts[mode] = CandidateArtifact{Identity: set.Candidate, Paths: slices.Clone(set.Paths)}
			params.Paths = append(params.Paths, set.Paths...)
		}
		slices.Sort(params.Paths)
		params.Paths = slices.Compact(params.Paths)
	}
	if (params.Stage == candidateStageAuthoring || params.Stage == candidateStageQAArtifact || params.Stage == candidateStageReviewReady) && s.developmentGateRepair() == nil {
		if set := v.Sets[qa.ReviewWhitebox]; set != nil {
			params.TestFiles = set.Manifest.TestFiles()
			params.ReviewCases = map[string]string{}
			for _, c := range set.Manifest.Cases {
				params.ReviewCases[c.CaseID] = c.TestRef
			}
			params.CaseVersions = map[qa.ReviewKind]string{qa.ReviewWhitebox: set.Version}
			params.DesignTasks = map[qa.ReviewKind]TaskKey{qa.ReviewWhitebox: set.DesignTask}
		}
	}
	// A stage that freezes in an existing workspace takes its base from it.
	switch {
	case params.Stage == candidateStageAuthoring || params.Stage == candidateStageQAArtifact:
		params.Base = s.candidateResource(params, cd).Source
	case params.Stage == candidateStageDevelopment && !s.mergeMaster() && s.FlowNodeEnabled("development"):
		workspace := s.candidateResource(params, cd)
		params.Base = cmp.Or(workspace.Identity, workspace.Source)
	}
	if params.Stage == candidateStageReviewReady && s.developmentGateRepair() == nil {
		params.Paths = s.candidateSourcePaths(params.Paths)
	}
	params.WorkspaceID = s.candidateResource(params, cd).ID
	return params, true, nil
}

// NativeActionCurrent exposes the shared native input qualification to the application.
func (s *State) NativeActionCurrent(intent HostActionIntent, cd *definition.CompiledDefinition) bool {
	return s.nativeActionCurrent(intent, cd, nil)
}

func (s *State) nativeActionCurrent(intent HostActionIntent, cd *definition.CompiledDefinition, projected *projectedInputs) bool {
	return s.nativeActionAllowed(intent) && s.candidateInputsCurrent(intent, cd, projected)
}

func (s *State) nativeActionAllowed(intent HostActionIntent) bool {
	if s.NodeContinuationWithdraws(intent) {
		return false
	}
	if !s.parentReviewReady() && (intent.Adapter == nil || intent.Adapter.Operation != "op.cleanup") {
		return false
	}
	if s.requirementChangePending() && !(s.resetPending() && intent.Adapter != nil && intent.Adapter.Operation == "op.cleanup") {
		return false
	}
	if s.abortRequested() && (intent.Adapter == nil || intent.Adapter.Operation != "op.cleanup") {
		return false
	}
	return true
}

func (s *State) nativeWriterUnknown(intent HostActionIntent) bool {
	receipt, exists := s.HostActionReceipts[intent.ActionID]
	return exists && receipt.Status == HostActionStatusUnknown
}

func (s *State) nativeWriterCurrent(intent HostActionIntent) bool {
	return s.latestNativeIntent(intent.Correlation).ActionID == intent.ActionID && !s.nativeWriterUnknown(intent)
}
