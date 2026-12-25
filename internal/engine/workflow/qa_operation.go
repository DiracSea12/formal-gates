package workflow

import (
	"encoding/json"
	"fmt"
	"iter"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
)

// QACheckParameters selects one operation from the frozen reviewed case. The
// execution binding and full recipe travel with the original host intent.
type QACheckParameters struct {
	OutputArtifacts    []string            `json:"outputArtifacts,omitempty"`
	Preparation        *qa.SharedStep      `json:"preparation,omitempty"`
	PreparationOrdinal int                 `json:"preparationOrdinal,omitempty"`
	Recipe             []qa.Operation      `json:"recipe,omitempty"`
	Execution          qa.ExecutionBinding `json:"execution"`
	CaseID             string              `json:"caseId"`
	Ordinal            int                 `json:"ordinal"`
	Source             string              `json:"source"`
	Operation          qa.Operation        `json:"operation"`
	Directory          string              `json:"directory"`
	WorkspaceRoot      string              `json:"workspaceRoot"`
	GoTestRef          string              `json:"goTestRef,omitempty"`
}

// ExecutionFact projects the original receipts for a comparison or a defective
// case recipe. The native receipts remain authoritative.
type ExecutionFact struct {
	CaseID     string                   `json:"caseId"`
	Operations []ExecutionOperationFact `json:"operations"`
}
type ExecutionOperationFact struct {
	ActionID   string          `json:"actionId"`
	Parameters CheckParameters `json:"parameters"`
	Evidence   CheckEvidence   `json:"evidence"`
}

// QACommandIssue binds an unexecuted case to the original invocation receipt.
type QACommandIssue struct {
	CaseID   string `json:"caseId"`
	ActionID string `json:"actionId"`
	Reason   string `json:"reason"`
}

func (fact ExecutionOperationFact) IsCaseRecipe() bool {
	p := fact.Parameters.QA
	return p != nil && p.Source == "case:"+p.CaseID && len(p.Recipe) != 0 && p.GoTestRef == ""
}

// Comparable reports whether these receipts support an oracle comparison.
func (f ExecutionFact) Comparable() bool {
	return len(f.Operations) != 0 && !slices.ContainsFunc(f.Operations, func(operation ExecutionOperationFact) bool {
		return !qaOperationExecuted(operation)
	})
}

// AllowsResult requires every preparation to have succeeded and every Go test
// to have passed before an oracle can report PASS.
func (f ExecutionFact) AllowsResult(result qa.ExecutionStatus) bool {
	if result != qa.ExecutedPass {
		return true
	}
	for _, operation := range f.Operations {
		goTestNotPassed := operation.Parameters.QA.GoTestRef != "" && operation.Evidence.GoResult != "pass"
		if operation.endsCase() || goTestNotPassed {
			return false
		}
	}
	return true
}

func (s *State) qaCommandIssueParameters(binding WorkBinding, action string) (CheckParameters, bool) {
	intent, ok := s.HostIntent(action)
	if !ok || intent.Adapter == nil || intent.Adapter.Operation != "op.check" {
		return CheckParameters{}, false
	}
	p, err := checkParameters(intent)
	return p, err == nil && p.Binding == binding && (ExecutionOperationFact{Parameters: p}).IsCaseRecipe()
}

func (f ExecutionFact) Render() (procedure, observation string, err error) {
	procedures, observations := []string{}, []string{}
	for _, operation := range f.Operations {
		p := operation.Parameters.QA
		raw, err := json.Marshal(struct {
			Source     string       `json:"source"`
			Ordinal    int          `json:"ordinal"`
			Operation  qa.Operation `json:"operation"`
			GoTestRef  string       `json:"goTestRef,omitempty"`
			Invocation string       `json:"invocation"`
			Directory  string       `json:"directory"`
		}{p.Source, p.Ordinal, p.Operation, p.GoTestRef, operation.Evidence.Invocation, operation.Evidence.WorkingDirectory})
		if err != nil {
			return "", "", err
		}
		procedures = append(procedures, string(raw))
		e := operation.Evidence
		raw, err = json.Marshal(struct {
			ActionID string `json:"actionId"`
			CheckEvidence
		}{operation.ActionID, e})
		if err != nil {
			return "", "", err
		}
		observations = append(observations, string(raw))
	}
	return strings.Join(procedures, "\n"), strings.Join(observations, "\n"), nil
}

func ExecutionIdentities(facts []ExecutionFact) (tool, environment string) {
	tools, environments := []string{}, []string{}
	for _, fact := range facts {
		if !fact.Comparable() {
			continue
		}
		for _, operation := range fact.Operations {
			tools = append(tools, operation.Evidence.Tool)
			environments = append(environments, operation.Evidence.Environment)
		}
	}
	slices.Sort(tools)
	tools = slices.Compact(tools)
	slices.Sort(environments)
	environments = slices.Compact(environments)
	return strings.Join(tools, "\n"), strings.Join(environments, "\n")
}

func (s *State) qaCheckBinding(target *ValidationTarget, cd *definition.CompiledDefinition) WorkBinding {
	if attempt, ok := s.CurrentAttempt(target.Task); ok && attempt.Work != nil {
		return *attempt.Work
	}
	return s.validationBinding(target.Task, cd)
}

func (s *State) qaCheckPlans(target *ValidationTarget, cd *definition.CompiledDefinition) ([]CheckParameters, error) {
	_, plans, err := s.qaOperations(s.qaCheckBinding(target, cd))
	return plans, err
}

func (s *State) qaOperations(binding WorkBinding) (ValidationInput, []CheckParameters, error) {
	wave, current := s.validationWave(binding.WaveID), s.currentValidationWave()
	if wave == nil || current == nil || current.Status != validationCollecting || s.validationTargetCurrent(binding) == nil || !s.validationRequirementCurrent() || current.RouteDigest != s.validationRouteDigest(s.RouteConfirmed) {
		return ValidationInput{}, nil, validationError("QA execution needs the current frozen collecting wave")
	}
	target := wave.Targets[binding.Task.String()]
	if target == nil || target.Kind != "QA" {
		return ValidationInput{}, nil, validationError("QA execution has no original frozen target")
	}
	if binding.Candidate != wave.Candidate.Identity || binding.Generation != wave.Generation || binding.RequirementRevision != wave.RequirementRevision {
		return ValidationInput{}, nil, validationError("QA execution differs from the content its wave froze")
	}
	workspace := s.NativeResources[binding.WorkspaceID]
	if workspace.Status != "READY" || !s.resourceUsable(workspace.ID) || workspace.Source != wave.Candidate.Identity {
		return ValidationInput{}, nil, validationError("QA execution has no registered candidate workspace")
	}
	return s.frozenQAPlans(wave, target, binding)
}

// projectedInputs are facts that one projection derived once and hands to the
// qualification of every pending effect.
type projectedInputs struct {
	validationTasks map[definition.StepID][]RequiredTask
	qaPlans         map[WorkBinding][]CheckParameters
}

// qaChecks returns the authorized plan of a binding, from the projection when
// the caller qualifies more than one effect.
func (s *State) qaChecks(binding WorkBinding, projected *projectedInputs) ([]CheckParameters, error) {
	if projected != nil {
		if checks, derived := projected.qaPlans[binding]; derived {
			return checks, nil
		}
	}
	_, checks, err := s.qaOperations(binding)
	if err == nil && projected != nil {
		projected.qaPlans[binding] = checks
	}
	return checks, err
}

// The approved scope and accepted recipes survive retirement of the workspace.
// Only qaOperations authorizes plans for live execution.
func (s *State) frozenQAPlans(wave *ValidationWave, target *ValidationTarget, binding WorkBinding) (ValidationInput, []CheckParameters, error) {
	c, whitelist, err := s.executionContract(target.Mode, wave)
	if err != nil {
		return ValidationInput{}, nil, err
	}
	expected := whitelist.CaseIDs()
	required := requiredExecutionCases(wave, target, expected)
	if len(required) == 0 {
		return ValidationInput{}, nil, validationError("QA execution has no approved required cases")
	}
	workspace := s.NativeResources[binding.WorkspaceID]
	execution := qa.ExecutionBinding{RequiredSourcesDigest: whitelist.RequiredSourcesDigest, ManifestDigest: whitelist.ManifestDigest, MapDigest: whitelist.MapDigest, WhitelistDigest: whitelist.Digest, Candidate: wave.Candidate, Scope: wave.Scope, ExpectedCaseIDs: expected}
	recipes := s.qaCommandRecipes(binding)
	retry := s.caseQARetry(wave, target.Mode)
	var plans []CheckParameters
	for _, id := range execution.ExpectedCaseIDs {
		if !slices.Contains(required, id) || retry != nil && !slices.Contains(retry.AffectedCases, id) {
			continue
		}
		manifest := c.Manifests[0]
		index := slices.IndexFunc(manifest.Cases, func(item qa.AcceptanceCase) bool { return item.CaseID == id })
		if index < 0 {
			return ValidationInput{}, nil, validationError("approved QA case is missing: " + id)
		}
		item := manifest.Cases[index]
		operations, err := caseOperationPlans(manifest, item, func(source string) []qa.Operation {
			return s.qaCommandRecipe(binding, recipes, id, source)
		})
		if err != nil {
			return ValidationInput{}, nil, err
		}
		for ordinal, op := range operations {
			op.Execution, op.CaseID, op.Ordinal, op.WorkspaceRoot = execution, id, ordinal, workspace.Path
			plans = append(plans, CheckParameters{QA: &op, Binding: binding, SourceIdentity: wave.Candidate.Identity, SourceDigest: wave.Candidate.Digest, WorkspaceID: workspace.ID})
		}
	}
	input := ValidationInput{Binding: binding, Contract: &c, Whitelist: &whitelist, Execution: &execution, RequiredCases: slices.Clone(required)}
	if target.Execution != nil {
		input.Completed = target.Execution.Records
	}
	return input, plans, nil
}

func (s *State) executionCheckReceipt(p CheckParameters) (ExecutionOperationFact, bool) {
	return s.checkReceiptBefore(p, 0)
}

func (s *State) checkReceiptBefore(p CheckParameters, claimRevision uint64) (ExecutionOperationFact, bool) {
	parametersDigest := digestOfCanonical(p)
	for _, receipt := range s.HostActionReceipts {
		if !executedCheck(receipt) {
			continue
		}
		intent, ok := s.currentCheckIntent(receipt.ActionID)
		if !ok || intent.Correlation != "check:"+parametersDigest {
			continue
		}
		// A receipt still held by a requirement change settles after the claim.
		if claimRevision != 0 && (slices.Contains(s.HeldHostSettles, receipt.ActionID) || s.ReconciledEffects[receipt.ActionID].Revision >= claimRevision) {
			continue
		}
		if p.Repair != nil && !s.nativeActionAllowed(intent) {
			continue
		}
		if fact, ok := s.settledCheckFact(intent, p, receipt); ok {
			return fact, true
		}
	}
	return ExecutionOperationFact{}, false
}

func (s *State) settledCheckFact(intent HostActionIntent, p CheckParameters, receipt HostActionReceipt) (ExecutionOperationFact, bool) {
	evidence, err := s.validateNativeCheckReceipt(intent, p, receipt)
	if err != nil {
		return ExecutionOperationFact{}, false
	}
	if evidence.PreparationSourceAction != "" {
		intent, _ = s.HostIntent(evidence.PreparationSourceAction)
		p, _ = checkParameters(intent)
	}
	return ExecutionOperationFact{ActionID: intent.ActionID, Parameters: p, Evidence: evidence}, true
}

func executedCheck(receipt HostActionReceipt) bool {
	return receipt.AdapterOperation == "op.check" && receipt.Status == HostActionStatusExecuted
}

// Frozen execution and repair plans keep each case's operations together.
func qaCasePlans(plans []CheckParameters) iter.Seq2[string, []CheckParameters] {
	return func(yield func(string, []CheckParameters) bool) {
		for len(plans) > 0 {
			id := plans[0].QA.CaseID
			end := 1
			for end < len(plans) && plans[end].QA.CaseID == id {
				end++
			}
			if !yield(id, plans[:end]) {
				return
			}
			plans = plans[end:]
		}
	}
}

func (s *State) qaComparisons(input *ValidationInput, plans []CheckParameters, claimRevision uint64) bool {
	for _, edge := range input.Whitelist.Entries {
		complete := slices.ContainsFunc(input.Completed, func(record qa.ExecutionRecord) bool { return record.Matches(edge) })
		if !complete && !slices.Contains(input.PendingCases, edge.CaseID) {
			input.PendingCases = append(input.PendingCases, edge.CaseID)
		}
	}
	slices.Sort(input.PendingCases)
	issues := s.pendingQACommandIssues(input.Binding)
cases:
	for caseID, casePlans := range qaCasePlans(plans) {
		if _, pending := issues[caseID]; pending {
			continue
		}
		fact := ExecutionFact{CaseID: caseID}
		for _, p := range casePlans {
			operation, settled := s.checkReceiptBefore(p, claimRevision)
			if !settled {
				continue cases
			}
			fact.Operations = append(fact.Operations, operation)
			if operation.endsCase() {
				break
			}
		}
		input.ExecutionFacts = append(input.ExecutionFacts, fact)
	}
	return len(input.ExecutionCaseIDs()) != 0
}

// readyQAChecks lists the next unissued operation of every case.
func (s *State) readyQAChecks(task TaskKey, cd *definition.CompiledDefinition) (ready []CheckParameters) {
	if s.requirementChangePending() {
		return nil
	}
	wave := s.currentValidationWave()
	if wave == nil {
		return nil
	}
	target := wave.Targets[task.String()]
	if target == nil || !executionPending(target.Status) {
		return nil
	}
	input, plans, err := s.qaOperations(s.qaCheckBinding(target, cd))
	if err != nil {
		return nil
	}
	for id, operations := range qaCasePlans(plans) {
		if slices.ContainsFunc(input.Completed, func(row qa.ExecutionRecord) bool { return row.CaseID == id }) {
			continue
		}
		for _, p := range operations {
			if fact, done := s.executionCheckReceipt(p); done {
				if fact.endsCase() {
					break
				}
				continue
			}
			if !qa.NeedsRecipe(p.QA.Operation, p.QA.GoTestRef) && s.latestNativeIntent("check:"+digestOfCanonical(p)).ActionID == "" {
				ready = append(ready, p)
			}
			break
		}
	}
	return ready
}

func (s *State) qaCheckInputsCurrent(p CheckParameters, projected *projectedInputs) bool {
	plans, err := s.qaChecks(p.Binding, projected)
	return err == nil && containsCheck(plans, p)
}

// containsCheck reports whether a plan holds exactly these parameters. A plan
// holds one check for each approved command and for each operation of a case.
func containsCheck(plans []CheckParameters, p CheckParameters) bool {
	index := slices.IndexFunc(plans, func(planned CheckParameters) bool {
		if planned.QA == nil || p.QA == nil {
			return planned.QA == p.QA && planned.Check == p.Check
		}
		return planned.QA.CaseID == p.QA.CaseID && planned.QA.Ordinal == p.QA.Ordinal
	})
	return index >= 0 && digestOfCanonical(plans[index]) == digestOfCanonical(p)
}

func (e *Engine) advanceQAOperations(s *State, revision uint64) (bool, error) {
	wave := s.currentValidationWave()
	if wave == nil {
		return false, nil
	}
	var ready []CheckParameters
	for _, key := range sortedTargetKeys(wave) {
		ready = append(ready, s.readyQAChecks(wave.Targets[key].Task, e.cfg.Definition)...)
	}
	return e.issueChecks(s, revision, ready)
}

func (s *State) qaComparisonReady(target *ValidationTarget, cd *definition.CompiledDefinition) bool {
	return s.qaExecutionInput(target, cd).qaExecutionReady()
}

// qaOperationExecuted reports whether the operation ran and gave a result.
func qaOperationExecuted(fact ExecutionOperationFact) bool {
	if fact.Evidence.Error != "" {
		return false
	}
	if fact.Parameters.QA.GoTestRef == "" {
		return true
	}
	return fact.Evidence.GoResult == "pass" || fact.Evidence.GoResult == "fail"
}

// endsCase reports whether no later operation of the case can follow.
func (fact ExecutionOperationFact) endsCase() bool {
	if !qaOperationExecuted(fact) {
		return true
	}
	isPreparation := fact.Parameters.QA.Preparation != nil
	return isPreparation && fact.Evidence.ExitCode != 0
}

// returnUnrunnableCases sends the cases that could not run, or that a judgment
// returned, back to their designer once the other work of the wave has ended.
func (e *Engine) returnUnrunnableCases(s *State) bool {
	wave := s.currentValidationWave()
	if wave == nil || wave.Status != validationCollecting {
		return false
	}
	returns := caseReturns{}
	for _, target := range wave.Targets {
		if places, ruling := s.returnedOpenCalls(target.Task, e.cfg.Definition); len(places) != 0 {
			for _, place := range places {
				returns.add(target.Mode, place, caseReturn{
					reason: "执行者没能写出这一处的命令：" + ruling.Finding + "\n主代理核对后退回：" + ruling.Reason, run: "没有执行",
				})
			}
			continue
		}
		if target.Kind == validationTargetQA && executionPending(target.Status) {
			failed, ended := s.unrunnableCases(target, e.cfg.Definition)
			if ended {
				for _, fact := range failed {
					returns.add(target.Mode, fact.Parameters.QA.Source, caseReturn{
						reason: "执行时跑不起来：" + fact.executionProblem(),
						run:    fact.failure(),
					})
				}
				continue
			}
		}
		if executionPending(target.Status) {
			return false
		}
	}
	if len(returns) == 0 {
		return false
	}
	s.returnCases(returns, 0)
	e.invalidateValidation(s, wave, "a case could not run")
	return true
}

// unrunnableCases lists the operations that return the cases of a target and
// whether every case has ended or only an execution worker could continue it.
func (s *State) unrunnableCases(target *ValidationTarget, cd *definition.CompiledDefinition) (failed []ExecutionOperationFact, ended bool) {
	plans, err := s.qaCheckPlans(target, cd)
	if err != nil {
		return nil, false
	}
	failed = s.unrunnableOperations(plans, 0)
	if len(failed) == 0 {
		return nil, false
	}
	// Once the failure is known, only a worker that claimed its input before it
	// still has one.
	workerContinues := s.qaComparisonReady(target, cd)
	for _, operations := range qaCasePlans(plans) {
		if s.qaCaseExecutionEnded(operations) {
			continue
		}
		if workerContinues || !s.qaCaseAwaitsInvocation(operations, plans) {
			return failed, false
		}
	}
	return failed, true
}

// unrunnableOperations lists the operations of approved cases that could not
// run. While there is one, the cases await their return to the designer and no
// worker is issued for them. An invocation supplied at execution is corrected
// there instead.
func (s *State) unrunnableOperations(plans []CheckParameters, claimRevision uint64) []ExecutionOperationFact {
	var failed []ExecutionOperationFact
	for _, plan := range plans {
		fact, done := s.checkReceiptBefore(plan, claimRevision)
		if done && !qaOperationExecuted(fact) && !fact.IsCaseRecipe() {
			failed = append(failed, fact)
		}
	}
	return failed
}

// qaCaseAwaitsInvocation reports whether an unfinished case cannot continue
// before an execution worker supplies an invocation, its own or that of an
// earlier case holding the same preparation.
func (s *State) qaCaseAwaitsInvocation(operations, plans []CheckParameters) bool {
	for _, p := range operations {
		if _, done := s.executionCheckReceipt(p); !done {
			return qa.NeedsRecipe(p.QA.Operation, p.QA.GoTestRef) || !s.qaOperationReady(p, plans)
		}
	}
	return false
}

// caseReturn tells a designer why a place of its cases failed in the execution
// and what ran. The ruling is the main agent's; the program returns without one.
type caseReturn struct {
	reason string
	run    string
	ruling string
}

// caseReturns holds what the execution returns, by kind of case and place.
type caseReturns map[qa.ReviewKind]map[string]caseReturn

// add keeps every judgment that returns the same place. Without a judgment, all
// cases of the place met the same failed operation, so one is enough.
func (r caseReturns) add(mode qa.ReviewKind, place string, value caseReturn) {
	if r[mode] == nil {
		r[mode] = map[string]caseReturn{}
	}
	prior, known := r[mode][place]
	if known && value.ruling != "" {
		value.reason = prior.reason + "\n" + value.reason
		value.run = prior.run + "\n" + value.run
		value.ruling = prior.ruling + "\n" + value.ruling
	}
	r[mode][place] = value
}

// returnCases records what the execution returns as the latest judgment of the
// case sets, so the design is revised and reviewed as after any rejection.
func (s *State) returnCases(returns caseReturns, revision uint64) {
	for mode, places := range returns {
		set := s.Validation.Sets[mode]
		review := s.carriedCaseReview(mode)
		var rulings []qa.CaseRuling
		for _, group := range qa.ReviewGroups() {
			rows := *review.Decisions(group)
			for i, row := range rows {
				returned, ok := places[qa.ReviewPlace(group, row.ID)]
				if !ok {
					continue
				}
				rows[i] = qa.ReviewDecision{ID: row.ID, Status: qa.StatusFail, Reason: returned.reason, Trial: returned.run}
				if returned.ruling != "" {
					rulings = append(rulings, qa.CaseRuling{Group: group, ID: row.ID, Decision: FindingReturned, Reason: returned.ruling, Revision: revision})
				}
			}
		}
		review.SetStatus = review.Verdict()
		set.ReviewHistory = append(set.ReviewHistory, qa.CaseReviewEvidence{
			Executed:  true,
			Candidate: set.Candidate,
			Manifest:  set.Manifest,
			Review:    *review,
			Rulings:   rulings,
		})
		set.reopen(nil)
	}
}

// caseRuns lists the operations a case ran for an execution, in order.
func (s *State) caseRuns(binding WorkBinding, caseID string) []ExecutionOperationFact {
	wave := s.validationWave(binding.WaveID)
	_, plans, _ := s.frozenQAPlans(wave, wave.target(binding.Task.String()), binding)
	var runs []ExecutionOperationFact
	for _, plan := range plans {
		if plan.QA.CaseID != caseID {
			continue
		}
		if fact, done := s.executionCheckReceipt(plan); done {
			runs = append(runs, fact)
		}
	}
	return runs
}

func (fact ExecutionOperationFact) executionProblem() string {
	if fact.Evidence.Error != "" {
		return fact.Evidence.Error
	}
	return fmt.Sprintf("没有得到 %s 的通过或失败结果", fact.Parameters.QA.GoTestRef)
}

// failure states what the operation ran and where its complete output is.
func (fact ExecutionOperationFact) failure() string {
	text := fact.run()
	if fact.Evidence.Error != "" {
		text += "\n" + fact.Evidence.Error
	}
	return text + "\n完整输出：" + fact.Evidence.Directory
}

// run states what the operation executed and returned.
func (fact ExecutionOperationFact) run() string {
	e := fact.Evidence
	return fmt.Sprintf("命令：%s\n退出码：%d\nstdout：%s\nstderr：%s", e.Invocation, e.ExitCode, qa.TrialOutput(e.StdoutText), qa.TrialOutput(e.StderrText))
}

func caseOperationPlans(manifest qa.AcceptanceManifest, item qa.AcceptanceCase, recipe func(string) []qa.Operation) ([]QACheckParameters, error) {
	plans, err := qa.CaseOperationPlans(manifest, item)
	if err != nil {
		return nil, validationReject(err)
	}
	var operations []QACheckParameters
	for _, plan := range plans {
		for _, operation := range plan.RecipeOperations(recipe) {
			operations = append(operations, QACheckParameters{
				OutputArtifacts: operation.OutputArtifacts, Preparation: operation.Preparation,
				PreparationOrdinal: operation.PreparationOrdinal, Recipe: operation.Recipe,
				Source: operation.Source, Operation: operation.Operation,
				Directory: operation.Directory, GoTestRef: operation.GoTestRef,
			})
		}
	}
	return operations, nil
}

// QACaseOperations binds missing invocation values to an approved case or its
// shared preparation. An omitted source retains the case invocation duty.
type QACaseOperations struct {
	CaseID     string         `json:"caseId"`
	Source     string         `json:"source,omitempty"`
	Operations []qa.Operation `json:"operations"`
}

func (c QACaseOperations) source() string {
	if c.Source != "" {
		return c.Source
	}
	return "case:" + c.CaseID
}

func (s *State) qaCommandRecipes(binding WorkBinding) map[string][]qa.Operation {
	_, recipes := s.qaCommandHistory(binding)
	s.applyQACommandRepairs(binding, recipes)
	return recipes
}

func (s *State) applyQACommandRepairs(binding WorkBinding, recipes map[string][]qa.Operation) {
	latest := map[string]uint64{}
	for _, result := range s.Results {
		v := result.Validation
		if v == nil || v.Binding.QACommandIssue == "" || v.Binding.WaveID != binding.WaveID || result.FailureClass != "" {
			continue
		}
		original, ok := s.qaCommandIssueParameters(binding, v.Binding.QACommandIssue)
		if !ok {
			continue
		}
		source, revision := original.QA.Source, s.DispatchIssueRevisions[result.ActionID]
		if revision >= latest[source] {
			recipes[source], latest[source] = v.QACommands[0].Operations, revision
		}
	}
}

func (s *State) qaCommandRecipe(binding WorkBinding, recipes map[string][]qa.Operation, caseID, source string) []qa.Operation {
	if recipe := recipes[source]; len(recipe) > 0 {
		return recipe
	}
	wave := s.validationWave(binding.WaveID)
	target := wave.target(binding.Task.String())
	if target == nil {
		return nil
	}
	for retry := s.caseQARetry(wave, target.Mode); retry != nil; retry = s.caseQARetry(wave, target.Mode) {
		wave = s.validationWave(retry.Binding.WaveID)
		if wave == nil {
			return nil
		}
		if prior := s.caseQARetry(wave, target.Mode); prior != nil && source == "case:"+caseID && !slices.Contains(prior.AffectedCases, caseID) {
			continue
		}
		if recipe := s.qaApprovedRecipe(wave, target.Mode, caseID, source); len(recipe) > 0 {
			return recipe
		}
	}
	return nil
}

func (s *State) qaCheckIntents() []HostActionIntent {
	intents := []HostActionIntent{}
	for _, intent := range s.PendingHostActions {
		if intent.Adapter != nil && intent.Adapter.Operation == "op.check" {
			intents = append(intents, intent)
		}
	}
	for _, effect := range s.ReconciledEffects {
		if effect.Intent != nil && effect.Intent.Adapter != nil && effect.Intent.Adapter.Operation == "op.check" {
			intents = append(intents, *effect.Intent)
		}
	}
	slices.SortFunc(intents, func(a, b HostActionIntent) int { return strings.Compare(a.ActionID, b.ActionID) })
	return intents
}

func missingQACommands(plans []CheckParameters) []CheckParameters {
	missing := []CheckParameters{}
	for _, p := range plans {
		if qa.NeedsRecipe(p.QA.Operation, p.QA.GoTestRef) && !slices.ContainsFunc(missing, func(prior CheckParameters) bool { return prior.QA.Source == p.QA.Source }) {
			missing = append(missing, p)
		}
	}
	return missing
}

func (s *State) qaExecutionInput(target *ValidationTarget, cd *definition.CompiledDefinition) ValidationInput {
	if target == nil {
		return ValidationInput{}
	}
	input, plans, err := s.qaOperations(s.qaCheckBinding(target, cd))
	if err != nil {
		return ValidationInput{}
	}
	attempt, _ := s.CurrentAttempt(target.Task)
	input.SourceResult, input.Interruption = s.validationAttemptProgress(attempt, input.Binding, definition.HandlerQAExecution)
	// A claimed submission keeps its issued cases and tool identities until
	// progress is accepted or the execution retires. New receipts belong to the next input.
	var claimRevision uint64
	if execution, ok := attempt.CurrentExecution(); ok && !attempt.Ended && execution.RetiredReason == "" && execution.SourceResult == input.SourceResult {
		claimRevision = execution.ClaimRevision
	}
	if len(s.unrunnableOperations(plans, claimRevision)) != 0 || s.qaComparisons(&input, plans, claimRevision) {
		return input
	}
	missing := missingQACommands(plans)
	// Retry one complete invocation until the worker records new progress.
	interruption := input.Interruption
	if len(missing) > 1 && interruption != nil && interruption.Class == definition.FailureAgentRecoverable && interruption.BlockingFact == "" {
		missing = missing[:1]
	}
	for _, p := range missing {
		input.CommandCases = append(input.CommandCases, p.QA.CaseID)
		input.CommandSources = append(input.CommandSources, p.QA.Source)
	}
	return input
}

func (e *Engine) validateQACommands(s *State, result ValidationResult) error {
	wave := s.validationWave(result.Binding.WaveID)
	if wave == nil {
		return validationError("QA command has no frozen wave")
	}
	target := wave.Targets[result.Binding.Task.String()]
	if target == nil {
		return validationError("QA command has no original target")
	}
	issued := s.qaExecutionInput(target, e.cfg.Definition)
	if len(issued.CommandCases) == 0 || len(result.QACommands) == 0 {
		return validationError("QA commands require at least one issued missing invocation")
	}
	if issued.Binding != result.Binding {
		return validationError("QA command binding differs from its original issued work")
	}
	var operations []qa.Operation
	next := 0
	for _, command := range result.QACommands {
		index := slices.Index(issued.CommandSources[next:], command.source())
		if index < 0 || issued.CommandCases[next+index] != command.CaseID || len(command.Operations) == 0 {
			return validationError("QA command differs from its issued operation order")
		}
		next += index + 1
		operations = append(operations, command.Operations...)
	}
	return e.validateQACommandExecutables(operations)
}

func (e *Engine) validateQACommandExecutables(operations []qa.Operation) error {
	if err := e.checkExecutables(operations); err != nil {
		return validationReject(err)
	}
	return nil
}

func (s *State) qaCheckExecutionReady(intent HostActionIntent, cd *definition.CompiledDefinition, projected *projectedInputs) bool {
	p, err := checkParameters(intent)
	if err != nil || p.QA == nil {
		return true
	}
	var plans []CheckParameters
	if p.Repair != nil {
		context, found := s.repairComparisonContext(p.Binding.Task, cd)
		if !found {
			return false
		}
		plans, err = s.repairComparisonPlans(context, cd)
	} else {
		plans, err = s.qaChecks(p.Binding, projected)
	}
	return err == nil && s.qaOperationReady(p, plans)
}

// qaOperationReady reports whether the operations that p follows have ended.
// Earlier cases own intersecting preparations until their receipts end execution.
func (s *State) qaOperationReady(p CheckParameters, plans []CheckParameters) bool {
	for _, op := range plans {
		if op.QA == nil || op.QA.CaseID != p.QA.CaseID || op.QA.Ordinal > p.QA.Ordinal {
			continue
		}
		if op.QA.Ordinal < p.QA.Ordinal {
			fact, done := s.executionCheckReceipt(op)
			if !done || fact.endsCase() {
				return false
			}
		}
		if op.QA.Preparation == nil {
			continue
		}
		for id, prior := range qaCasePlans(plans) {
			if id == p.QA.CaseID {
				break
			}
			if slices.ContainsFunc(prior, func(other CheckParameters) bool { return qaPreparationsShareResources(op, other) }) && !s.qaCaseExecutionEnded(prior) {
				return false
			}
		}
	}
	return true
}

func (s *State) qaCaseExecutionEnded(plans []CheckParameters) bool {
	complete := true
	for _, plan := range plans {
		fact, done := s.executionCheckReceipt(plan)
		if done && fact.endsCase() {
			return true
		}
		complete = complete && done
	}
	return complete
}

func qaPreparationsShareResources(p, prior CheckParameters) bool {
	if p.WorkspaceID != prior.WorkspaceID || p.QA.Preparation == nil || prior.QA.Preparation == nil {
		return false
	}
	if commonQAPreparation(p, prior) {
		return true
	}
	if p.QA.Preparation.Independent || prior.QA.Preparation.Independent {
		return false
	}
	for _, artifact := range p.QA.Preparation.Artifacts {
		path := filepath.FromSlash(artifact)
		for _, previous := range prior.QA.Preparation.Artifacts {
			other := filepath.FromSlash(previous)
			child, childErr := filepath.Rel(path, other)
			parent, parentErr := filepath.Rel(other, path)
			if (childErr == nil && filepath.IsLocal(child)) || (parentErr == nil && filepath.IsLocal(parent)) {
				return true
			}
		}
	}
	return false
}

func commonQAPreparation(p, prior CheckParameters) bool {
	if p.QA == nil || prior.QA == nil || p.QA.Preparation == nil || prior.QA.Preparation == nil || p.QA.Preparation.Independent || prior.QA.Preparation.Independent {
		return false
	}
	step, old := *p.QA.Preparation, *prior.QA.Preparation
	step.ID, old.ID = "", ""
	return prior.SourceIdentity == p.SourceIdentity && prior.SourceDigest == p.SourceDigest && prior.WorkspaceID == p.WorkspaceID && prior.QA.Directory == p.QA.Directory && digestOfCanonical(old) == digestOfCanonical(step)
}

// CommonPreparationIntents selects original native jobs by their approved
// content and registered source. Actual byte/environment equality is observed
// by the native adapter before reuse.
func (s *State) CommonPreparationIntents(p CheckParameters) []HostActionIntent {
	if p.QA == nil || p.QA.Preparation == nil || p.QA.Preparation.Independent {
		return nil
	}
	intents := []HostActionIntent{}
	for _, intent := range s.qaCheckIntents() {
		if _, obsolete := s.ObsoleteActions[intent.ActionID]; obsolete {
			continue
		}
		prior, err := checkParameters(intent)
		if err != nil || !commonQAPreparation(p, prior) {
			continue
		}
		if prior.QA.PreparationOrdinal == p.QA.PreparationOrdinal {
			intents = append(intents, intent)
		}
	}
	return intents
}

// An execution-bound recipe supplies invocation values for the same approved
// manifest. The repair still signs fresh checks against its current source.
func (s *State) qaApprovedRecipe(wave *ValidationWave, mode qa.ReviewKind, caseID, source string) []qa.Operation {
	_, approved, err := s.executionContract(mode, wave)
	if err != nil {
		return nil
	}
	for _, intent := range s.qaCheckIntents() {
		p, err := checkParameters(intent)
		if err != nil || p.QA == nil || p.Repair != nil || len(p.QA.Recipe) == 0 || p.QA.Source != source || (p.QA.CaseID != caseID && p.QA.Preparation == nil) || p.Binding.WaveID != wave.ID || p.Binding.Generation != wave.Generation || p.SourceIdentity != wave.Candidate.Identity || p.SourceDigest != wave.Candidate.Digest {
			continue
		}
		binding := p.QA.Execution
		if binding.RequiredSourcesDigest != approved.RequiredSourcesDigest || binding.ManifestDigest != approved.ManifestDigest || binding.MapDigest != approved.MapDigest || binding.WhitelistDigest != approved.Digest || binding.Candidate != wave.Candidate {
			continue
		}
		receipt, found := s.HostActionReceipts[intent.ActionID]
		if !found || receipt.Status != HostActionStatusExecuted {
			continue
		}
		evidence, err := s.validateNativeCheckReceipt(intent, p, receipt)
		if err != nil || evidence.Error != "" {
			continue
		}
		if p.QA.Preparation == nil && s.defectiveQARecipe(p.Binding, p.QA.CaseID, p.QA.Recipe) {
			continue
		}
		return p.QA.Recipe
	}
	return nil
}

func executionPending(status string) bool {
	return status == validationPending || status == OutcomeRuntimeError
}
