package workflow

import (
	"fmt"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
)

// A comparison is a projection of its source receipts and original edit
// results. Native command receipts own execution; Results own judgments.
type repairComparison struct {
	binding         WorkBinding
	resource        NativeResource
	source          CandidateEvidence
	originals       []WorkerResult
	wave            *ValidationWave
	paths, affected []string
}

func (s *State) repairComparisonResult(task TaskKey) *WorkerResult {
	for id, r := range s.Results {
		if _, obsolete := s.ObsoleteActions[id]; !obsolete && r.Outcome == OutcomePass && r.Validation != nil && r.Validation.Binding.Task == task && r.Validation.Status == OutcomePass && r.Validation.Development != nil {
			result := r
			return &result
		}
	}
	return nil
}

func (s *State) repairComparisonContexts(cd *definition.CompiledDefinition) []repairComparison {
	return s.repairComparisonContextsForWork(cd, s.repairWork())
}

func (s *State) repairComparisonContextsForWork(cd *definition.CompiledDefinition, repairs []repairWork) []repairComparison {
	var contexts []repairComparison
	if s.Validation == nil || !s.FlowNodeEnabled("repair") {
		return contexts
	}
	for _, work := range repairs {
		r := work.result
		if r == nil || !s.editResultCurrent(*r) || !r.Validation.Binding.PureP2 || len(r.Validation.Development.AffectedCases) == 0 {
			continue
		}
		proof, ready := s.editSourceProof(r.ActionID)
		if ready {
			contexts = append(contexts, s.newRepairComparison(work.wave, []WorkerResult{*r}, proof, r.ActionID, nil, cd))
		}
	}
	for i := range s.Validation.Waves {
		work := s.repairVerificationWork(&s.Validation.Waves[i], cd)
		if work == nil {
			continue
		}
		members := s.repairMembers(work.wave)
		source, proof, ready := s.repairFinalSource(*work)
		if !ready {
			continue
		}
		var originals []WorkerResult
		for _, member := range members {
			if r := s.developmentResultRecord(member.task); r != nil {
				originals = append(originals, *r)
			}
		}
		contexts = append(contexts, s.newRepairComparison(work.wave, originals, proof, source.ActionID, work, cd))
	}

	for action, binding := range s.DispatchBindings {
		if binding.VerificationSource == "" || s.validationRole(binding.Task, cd) != definition.HandlerRepairVerify || !s.validationWorkCarryAuthorized(action, binding.Task) || slices.ContainsFunc(contexts, func(c repairComparison) bool { return c.binding.Task == binding.Task }) {
			continue
		}
		wave := s.validationWave(binding.WaveID)
		if wave == nil || wave.Repair == nil {
			continue
		}
		for receiptAction, receipt := range s.HostActionReceipts {
			if receipt.AdapterOperation != "op.check" || receipt.Status != HostActionStatusExecuted {
				continue
			}
			if effect := s.ReconciledEffects[receiptAction]; effect.Status == "SUPERSEDED" || effect.Status == "WITHDRAWN" {
				continue
			}
			intent, exists := s.HostIntent(receiptAction)
			if !exists || intent.Adapter == nil || intent.Adapter.Operation != "op.check" {
				continue
			}
			p, err := checkParameters(intent)
			if err != nil || p.Repair == nil || p.Repair.Task != binding.Task || p.Binding != binding || p.SourceIdentity != binding.Candidate {
				continue
			}
			resource := s.NativeResources[binding.WorkspaceID]
			if resource.ID != p.WorkspaceID || resource.Source != p.SourceIdentity {
				continue
			}
			c := repairComparison{binding: binding, resource: resource, source: CandidateEvidence{Identity: p.SourceIdentity, Digest: p.SourceDigest}, wave: wave}
			valid := len(p.Repair.SourceActions) > 0
			for _, id := range p.Repair.SourceActions {
				r, ok := s.frozenRepairEdit(id, wave.ID)
				if !ok {
					valid = false
					break
				}
				c.originals = append(c.originals, r)
			}
			if !valid {
				continue
			}
			c.collectOriginalInputs()
			contexts = append(contexts, c)
			break
		}
	}

	return contexts
}

func (s *State) newRepairComparison(w *ValidationWave, originals []WorkerResult, source CandidateEvidence, sourceAction string, verification *repairWork, cd *definition.CompiledDefinition) repairComparison {
	context := repairComparison{originals: originals, source: source, wave: w}
	var actions []string
	for _, r := range originals {
		actions = append(actions, r.ActionID)
	}
	slices.Sort(actions)
	context.collectOriginalInputs()
	scope := strings.TrimPrefix(digestOfCanonical(struct {
		Actions       []string
		Source, Cases string
		Final         bool
	}{actions, source.Digest, digestOfCanonical(context.affected), verification != nil}), "sha256:")
	task := s.replacementFold(pipelineTask(cd, definition.HandlerRepairVerify, scope))
	if verification != nil {
		task = verification.task
	}
	context.resource = s.resource("repair-verification", source.Identity, task.String())
	if registered, ok := s.NativeResources[context.resource.ID]; ok {
		context.resource = registered
	}
	context.binding = WorkBinding{Task: task, WaveID: w.ID, RequirementRevision: s.Validation.RequirementRevision, Generation: s.Validation.Generation, RouteScope: s.validationRouteDigest(s.RouteConfirmed), WorkspaceID: context.resource.ID, Candidate: source.Identity, PureP2: true, VerificationSource: sourceAction}
	for action, binding := range s.DispatchBindings {
		if binding.Task == task && s.validationWorkCarryAuthorized(action, task) && binding.Candidate == source.Identity {
			context.binding = binding
			context.resource = s.NativeResources[binding.WorkspaceID]
			break
		}
	}
	return context
}

func (s *State) repairComparisonContext(task TaskKey, cd *definition.CompiledDefinition) (repairComparison, bool) {
	for _, context := range s.repairComparisonContexts(cd) {
		if context.binding.Task == task {
			return context, true
		}
	}
	return repairComparison{}, false
}

func (s *State) repairComparisonInput(context repairComparison) *RepairInput {
	return &RepairInput{OriginTask: context.wave.Repair.Task, FinalCandidate: &qa.ValidationCandidate{Identity: context.source.Identity, Digest: context.source.Digest}, MemberResults: slices.Clone(context.originals), VerificationPaths: slices.Clone(context.paths), VerificationCases: slices.Clone(context.affected), Obligation: ValidationRepair{Task: context.binding.Task, Problems: slices.Clone(context.wave.Repair.Problems), PureP2: true}}
}

func (s *State) repairComparisonPlans(context repairComparison, cd *definition.CompiledDefinition) ([]CheckParameters, error) {
	if context.resource.Status != resourceReady {
		return nil, nil
	}
	var plans []CheckParameters
	for _, id := range context.affected {
		var manifest qa.AcceptanceManifest
		var qaCase qa.AcceptanceCase
		found := false
		for _, m := range context.wave.Coverage.Manifests {
			for _, item := range m.Cases {
				if item.CaseID == id {
					if found {
						return nil, validationError("repair case ID is ambiguous: " + id)
					}
					manifest, qaCase, found = m, item, true
				}
			}
		}
		if !found {
			return nil, validationError("repair case is outside the frozen approved set: " + id)
		}
		operations, err := caseOperationPlans(manifest, qaCase, func(source string) []qa.Operation {
			return s.qaApprovedRecipe(context.wave, manifest.Binding.ReviewKind, id, source)
		})
		if err != nil {
			return nil, err
		}
		for ordinal, operation := range operations {
			operation.Execution.ExpectedCaseIDs = context.affected
			operation.CaseID, operation.Ordinal, operation.WorkspaceRoot = id, ordinal, context.resource.Path
			plans = append(plans, CheckParameters{Repair: repairCheckSources(context), QA: &operation, Binding: context.binding, SourceIdentity: context.source.Identity, SourceDigest: context.source.Digest, WorkspaceID: context.resource.ID})
		}
	}
	return plans, nil
}

func (s *State) repairComparisonFacts(context repairComparison, cd *definition.CompiledDefinition) ([]ExecutionFact, bool) {
	plans, err := s.repairComparisonPlans(context, cd)
	if err != nil {
		return nil, false
	}
	facts := map[string]*ExecutionFact{}
	for _, plan := range plans {
		actual, done := s.executionCheckReceipt(plan)
		if !done || checkFailed(plan, actual) {
			return nil, false
		}
		if facts[plan.QA.CaseID] == nil {
			facts[plan.QA.CaseID] = &ExecutionFact{CaseID: plan.QA.CaseID}
		}
		facts[plan.QA.CaseID].Operations = append(facts[plan.QA.CaseID].Operations, actual)
	}
	var result []ExecutionFact
	for _, id := range context.affected {
		if fact := facts[id]; fact != nil {
			result = append(result, *fact)
		}
	}
	return result, true
}

func (s *State) repairComparisonReady(context repairComparison, cd *definition.CompiledDefinition) bool {
	facts, complete := s.repairComparisonFacts(context, cd)
	return context.resource.Status == resourceReady && complete && len(facts) == len(context.affected)
}

func (e *Engine) advanceRepairComparisons(s *State, revision uint64) (bool, error) {
	var ready []CheckParameters
	for _, context := range s.repairComparisonContexts(e.cfg.Definition) {
		if s.repairComparisonResult(context.binding.Task) != nil {
			continue
		}
		if context.resource.Status != resourceReady {
			// Preparing a workspace takes the next commit.
			if len(ready) != 0 {
				break
			}
			return e.ensureWorkspace(s, context.resource, revision, context.binding.Task)
		}
		if plan, next := s.nextRepairCheckParameters(context.binding.Task, e.cfg.Definition); next && s.latestNativeIntent("check:"+digestOfCanonical(plan)).ActionID == "" {
			ready = append(ready, plan)
		}
	}
	return e.issueChecks(s, revision, ready)
}

func (s *State) projectRepairComparisons(view *PlanningState, cd *definition.CompiledDefinition) {
	for _, context := range s.repairComparisonContexts(cd) {
		if len(context.affected) == 0 || s.repairComparisonResult(context.binding.Task) != nil {
			continue
		}
		reason := WaitDependencies
		if s.repairComparisonReady(context, cd) {
			reason = ""
		}
		view.RequiredTasks[context.binding.Task.Step] = append(view.RequiredTasks[context.binding.Task.Step], RequiredTask{Task: context.binding.Task, BlockedBy: reason})
	}
}

func (s *State) acceptRepairComparison(record WorkerResult, cd *definition.CompiledDefinition) error {
	context, ok := s.repairComparisonContext(record.Validation.Binding.Task, cd)
	facts, complete := s.repairComparisonFacts(context, cd)
	if !ok || context.resource.Status != resourceReady || !complete || len(facts) != len(context.affected) || record.Validation.Binding != context.binding {
		return validationError("repair comparison has no complete native verification responsibility")
	}
	d := record.Validation.Development
	if d == nil || !slices.Equal(d.Paths, context.paths) || !slices.Equal(d.AffectedCases, context.affected) || len(d.CaseRuns) != len(context.affected) {
		return validationError("repair comparison must contain the program-derived paths and affected-case union")
	}
	for _, row := range d.CaseRuns {
		index := slices.IndexFunc(facts, func(f ExecutionFact) bool { return f.CaseID == row.CaseID })
		if index < 0 {
			return validationError("comparison case has no native execution")
		}
		procedure, observation, err := facts[index].Render()
		if err != nil {
			return err
		}
		if row.Procedure != procedure || row.Observation != observation {
			return validationError("repair case facts differ from native receipts")
		}
		if !facts[index].AllowsResult(row.Result) {
			return validationError("repair case has a failed preparation or Go test")
		}
	}
	if record.Validation.Status == OutcomePass {
		if err := ValidateRepairEvidence(context.wave.Coverage.Manifests, *d, true); err != nil {
			return err
		}
	} else if record.Validation.Status != OutcomeFail {
		return validationError("repair comparison requires PASS or FAIL")
	}
	return nil
}

func (s *State) repairCheckInputsCurrent(plan CheckParameters, cd *definition.CompiledDefinition) bool {
	if plan.Repair == nil {
		return false
	}
	context, ok := s.repairComparisonContext(plan.Repair.Task, cd)
	if !ok {
		return false
	}
	plans, err := s.repairComparisonPlans(context, cd)
	return err == nil && containsCheck(plans, plan)
}

func (s *State) repairVerificationFailure(cd *definition.CompiledDefinition) *Fact {
	for _, context := range s.repairComparisonContexts(cd) {
		for action, result := range s.Results {
			if _, obsolete := s.ObsoleteActions[action]; !obsolete && result.Outcome == OutcomePass && result.Validation != nil && result.Validation.Binding == context.binding && result.Validation.Status == OutcomeFail {
				return &Fact{Source: SourceReceipt, Key: action, Value: "repair native execution does not match the approved affected-case oracle"}
			}
		}
		plans, err := s.repairComparisonPlans(context, cd)
		if err != nil {
			return &Fact{Source: SourceReceipt, Key: context.binding.Task.String(), Value: err.Error()}
		}
		for _, plan := range plans {
			if fact, done := s.executionCheckReceipt(plan); done && (checkFailed(plan, fact)) {
				return &Fact{Source: SourceReceipt, Key: fact.ActionID, Value: fmt.Sprintf("repair full verification failed (exit %d): %s", fact.Evidence.ExitCode, fact.Evidence.Error)}
			}
		}
	}
	return nil
}

func (s *State) nextRepairCheckParameters(task TaskKey, cd *definition.CompiledDefinition) (CheckParameters, bool) {
	context, ok := s.repairComparisonContext(task, cd)
	if !ok {
		return CheckParameters{}, false
	}
	plans, err := s.repairComparisonPlans(context, cd)
	if err != nil {
		return CheckParameters{}, false
	}
	for _, plan := range plans {
		if fact, done := s.executionCheckReceipt(plan); done {
			if checkFailed(plan, fact) {
				return CheckParameters{}, false
			}
			continue
		}
		return plan, true
	}
	return CheckParameters{}, false
}

func (s *State) repairSourceComparisonPassed(work repairWork) bool {
	original := s.developmentEditResult(work.task)
	if original == nil || !original.Validation.Binding.PureP2 {
		return original != nil
	}
	if len(original.Validation.Development.AffectedCases) == 0 {
		_, passed := s.developmentChecksPassed(*original)
		return s.editResultCurrent(*original) && passed
	}
	for id, result := range s.Results {
		if _, obsolete := s.ObsoleteActions[id]; obsolete {
			continue
		}
		if result.Validation != nil && result.Validation.Binding.VerificationSource == original.ActionID && result.Validation.Status == OutcomePass && result.Outcome == OutcomePass {
			return true
		}
	}
	return false
}

func repairCheckSources(context repairComparison) *RepairCheckParameters {
	p := &RepairCheckParameters{Task: context.binding.Task}
	for _, r := range context.originals {
		p.SourceActions = append(p.SourceActions, r.ActionID)
	}
	return p
}

func (s *State) frozenRepairEdit(action, wave string) (WorkerResult, bool) {
	candidates := []WorkerResult{}
	if r, ok := s.Results[action]; ok {
		candidates = append(candidates, r)
	}
	candidates = append(candidates, s.ObsoleteResults[action]...)
	binding, issued := s.DispatchBindings[action]
	if !issued || binding.WaveID != wave {
		return WorkerResult{}, false
	}
	for _, r := range candidates {
		if r.ActionID != action || r.Outcome != OutcomePass || r.Validation == nil || r.Validation.Status != OutcomePass || r.Validation.Development == nil || r.Validation.Binding != binding {
			continue
		}
		for _, accepted := range s.acceptedCandidateReceipts() {
			intent, p := accepted.intent, accepted.parameters
			receipt := s.HostActionReceipts[intent.ActionID]
			if receipt.Status != HostActionStatusExecuted || p.Stage != candidateStageCheckSource || p.WorkspaceID != binding.WorkspaceID || !slices.Contains(p.SourceTasks, binding.Task) {
				continue
			}
			if _, _, err := validateCandidateReceipt(s.NativeVCS(), intent, receipt); err != nil {
				continue
			}
			if !slices.ContainsFunc(r.Validation.Development.Paths, func(path string) bool { return !slices.Contains(p.Paths, path) }) {
				return r, true
			}
		}
	}
	return WorkerResult{}, false
}

func checkFailed(plan CheckParameters, fact ExecutionOperationFact) bool {
	if fact.Evidence.Error != "" {
		return true
	}
	if plan.QA == nil {
		return fact.Evidence.ExitCode != 0
	}
	return fact.endsCase()
}

func (c *repairComparison) collectOriginalInputs() {
	for _, original := range c.originals {
		c.paths = append(c.paths, original.Validation.Development.Paths...)
		c.affected = append(c.affected, original.Validation.Development.AffectedCases...)
	}
	slices.Sort(c.paths)
	c.paths = slices.Compact(c.paths)
	slices.Sort(c.affected)
	c.affected = slices.Compact(c.affected)
}
