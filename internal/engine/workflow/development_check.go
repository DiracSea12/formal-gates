package workflow

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
)

// CheckParameters selects an approved development check or frozen QA operation.
// Its binding and registered workspace identify the immutable input.
type CheckParameters struct {
	// AtStart marks a command run on the content the run started from.
	AtStart        bool                             `json:"atStart,omitempty"`
	Repair         *RepairCheckParameters           `json:"repair,omitempty"`
	QA             *QACheckParameters               `json:"qa,omitempty"`
	SourceActionID string                           `json:"sourceActionId"`
	Binding        WorkBinding                      `json:"binding"`
	Check          developmentplan.DevelopmentCheck `json:"check"`
	SourceIdentity string                           `json:"sourceIdentity"`
	SourceDigest   string                           `json:"sourceDigest"`
	WorkspaceID    string                           `json:"workspaceId"`
}

type RepairCheckParameters struct {
	Task          TaskKey  `json:"task"`
	SourceActions []string `json:"sourceActions"`
}

type CheckStreamProof struct {
	SHA256 string `json:"sha256"`
	Size   int    `json:"size"`
}

type CheckEvidence struct {
	PreparationInput        string            `json:"preparationInput,omitempty"`
	PreparationArtifacts    map[string]string `json:"preparationArtifacts,omitempty"`
	PreparationSourceAction string            `json:"preparationSourceAction,omitempty"`
	ParametersDigest        string            `json:"parametersDigest"`
	SourceActionID          string            `json:"sourceActionId"`
	SourceIdentity          string            `json:"sourceIdentity"`
	SourceDigest            string            `json:"sourceDigest"`
	WorkspaceID             string            `json:"workspaceId"`
	RequestDigest           string            `json:"requestDigest"`
	Directory               string            `json:"directory"`
	ExitCode                int               `json:"exitCode"`
	Error                   string            `json:"error"`
	Stdout                  CheckStreamProof  `json:"stdout"`
	Stderr                  CheckStreamProof  `json:"stderr"`
	StdoutText              string            `json:"stdoutText,omitempty"`
	StderrText              string            `json:"stderrText,omitempty"`
	Tool                    string            `json:"tool,omitempty"`
	Environment             string            `json:"environment,omitempty"`
	Invocation              string            `json:"invocation,omitempty"`
	WorkingDirectory        string            `json:"workingDirectory,omitempty"`
	GoTestName              string            `json:"goTestName,omitempty"`
	GoResult                string            `json:"goResult,omitempty"`
}

// Succeeded reports whether the command completed successfully.
func (e CheckEvidence) Succeeded() bool {
	return e.Error == "" && e.ExitCode == 0
}

func checkParameters(intent HostActionIntent) (CheckParameters, error) {
	return adapterParams[CheckParameters](intent, "op.check")
}

func (s *State) editResultCurrent(r WorkerResult) bool {
	if r.Validation == nil || r.Validation.Development == nil || r.Outcome != OutcomePass || r.Validation.Binding.VerificationSource != "" {
		return false
	}
	if _, obsolete := s.ObsoleteActions[r.ActionID]; obsolete {
		return false
	}
	b, ok := s.DispatchBindings[r.ActionID]
	if !ok || b != r.Validation.Binding {
		return false
	}
	current, _ := s.requirementWorkReplacement(b.Task)
	return current == b.Task && (s.Validation != nil && b.Generation == s.Validation.Generation && b.RequirementRevision == s.Validation.RequirementRevision || s.validationWorkCarryAuthorized(r.ActionID, b.Task))
}

// Successful calls retain their original values and evidence across continuations.
func (e *Engine) validateDevelopmentCalls(s *State, action string, batch developmentplan.DevelopmentBatch, commands []string) error {
	var previous []string
	approved := s.approvedDevelopmentChecks()
	if prior := s.Results[action].Validation; prior != nil {
		if prior.Development != nil {
			previous = prior.Development.Commands
		}
		if prior.GranularityReview != nil {
			for _, original := range prior.GranularityReview.Batches {
				approved = append(approved, original.Checks...)
			}
		}
	}
	ordinal := 0
	for _, check := range batch.Checks {
		command := check.Command
		same := slices.ContainsFunc(approved, func(original developmentplan.DevelopmentCheck) bool { return original.Command == command })
		if command == "" {
			if ordinal < len(previous) && ordinal >= len(commands) {
				return validationError("continued development retains its prepared verification calls")
			}
			same = ordinal < len(previous) && ordinal < len(commands) && previous[ordinal] == commands[ordinal]
			if ordinal < len(previous) {
				if fact, done := s.checkReceipt(action, check.ID, nil); done && fact.Evidence.Succeeded() && !same {
					return validationError("continued development retains passed verification calls")
				}
			}
			if ordinal < len(commands) {
				command = commands[ordinal]
			}
			ordinal++
		}
		if command != "" && !same {
			argv, err := qa.CommandInvocation(command)
			if err == nil {
				err = e.checkExecutable(argv[0])
			}
			if err != nil {
				return validationError("development check " + check.ID + ": " + err.Error())
			}
		}
	}
	if len(commands) > ordinal {
		return validationError("development cannot add calls outside its confirmed verification goals")
	}
	if e.requiredFact.Kind == ExecutableFact {
		return errFactRequired
	}
	return nil
}

func (e *Engine) validatePlanCalls(s *State, action string, plan *developmentplan.GranularityReview) error {
	for _, batch := range plan.Batches {
		if err := e.validateDevelopmentCalls(s, action, batch, nil); err != nil {
			return err
		}
	}
	return nil
}

func (s *State) editBatch(r WorkerResult) (developmentplan.DevelopmentBatch, bool) {
	b := r.Validation.Binding
	if p := r.Validation.GranularityReview; p != nil && len(p.Batches) == 1 {
		return p.Batches[0], true
	}
	if plan := s.acceptedPlanProposal(b.PlanRequest); plan != nil {
		for _, batch := range plan.Batches {
			if batch.ID == b.BatchID {
				return batch, true
			}
		}
	}
	if proposal, ok := s.Results[b.PlanRequest]; ok && proposal.Validation != nil && proposal.Validation.GranularityReview != nil {
		for _, batch := range proposal.Validation.GranularityReview.Batches {
			if batch.ID == b.BatchID {
				return batch, true
			}
		}
	}
	return developmentplan.DevelopmentBatch{}, false
}

func (s *State) editSourceProof(action string) (CandidateEvidence, bool) {
	r, exists := s.Results[action]
	if !exists || r.Validation == nil {
		return CandidateEvidence{}, false
	}
	for _, receipt := range s.HostActionReceipts {
		if receipt.Status != HostActionStatusExecuted || receipt.AdapterOperation != "op.candidate" {
			continue
		}
		intent, ok := s.HostIntent(receipt.ActionID)
		if !ok || intent.Adapter == nil {
			continue
		}
		if adapterParam[string](intent, "stage") != candidateStageCheckSource || adapterParam[string](intent, "sourceResults", action) != r.Digest {
			continue
		}
		p, err := candidateParameters(intent)
		if err != nil || !slices.Contains(p.SourceTasks, r.Validation.Binding.Task) {
			continue
		}
		_, proof, err := validateCandidateReceipt(s.NativeVCS(), intent, receipt)
		if err == nil {
			return proof, true
		}
	}
	return CandidateEvidence{}, false
}

func (s *State) editSourceCurrent(p CandidateParameters) bool {
	if p.Stage != "CHECK_SOURCE" || !s.candidateContextCurrent(p) || !s.resourceUsable(p.WorkspaceID) {
		return false
	}
	var paths []string
	for _, task := range p.SourceTasks {
		r := s.developmentEditResult(task)
		if r == nil || !s.editResultCurrent(*r) || r.Validation.Binding.WorkspaceID != p.WorkspaceID {
			return false
		}
		if p.SourceResults[r.ActionID] != r.Digest {
			return false
		}
		paths = append(paths, r.Validation.Development.Paths...)
	}
	return len(p.SourceTasks) > 0 && slices.Equal(s.candidateSourcePaths(paths), p.Paths)
}

// A shared editing frontier freezes only after every writer has settled.
// Each completed edit keeps its own checks against that immutable source.
func (s *State) nextEditSource(cd *definition.CompiledDefinition) (CandidateParameters, bool) {
	ids := make([]string, 0, len(s.Results))
	for id := range s.Results {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		r := s.Results[id]
		if !s.editResultCurrent(r) {
			continue
		}
		if len(s.editChecks(r)) == 0 {
			continue
		}
		if _, frozen := s.editSourceProof(id); frozen {
			continue
		}
		workspace := s.NativeResources[r.Validation.Binding.WorkspaceID]
		if workspace.Status != "READY" || !s.resourceUsable(workspace.ID) || !s.editWorkspaceQuiescent(workspace.ID, cd) {
			continue
		}
		p := CandidateParameters{Stage: "CHECK_SOURCE", Base: workspace.Identity, WorkspaceID: workspace.ID, RequirementRevision: s.Validation.RequirementRevision, Generation: s.Validation.Generation, RouteScope: s.validationRouteDigest(s.RouteConfirmed), SourceResults: map[string]string{}}
		for _, sourceID := range ids {
			source := s.Results[sourceID]
			if !s.editResultCurrent(source) || source.Validation.Binding.WorkspaceID != workspace.ID {
				continue
			}
			if _, frozen := s.editSourceProof(sourceID); frozen {
				continue
			}
			p.SourceTasks = append(p.SourceTasks, source.Validation.Binding.Task)
			p.SourceResults[sourceID] = source.Digest
			p.Paths = append(p.Paths, source.Validation.Development.Paths...)
		}
		p.Paths = s.candidateSourcePaths(p.Paths)
		slices.SortFunc(p.SourceTasks, func(a, b TaskKey) int { return strings.Compare(a.String(), b.String()) })
		return p, true
	}
	return CandidateParameters{}, false
}

func (s *State) editWorkspaceQuiescent(workspace string, cd *definition.CompiledDefinition) bool {
	for action := range s.PendingActions() {
		if s.DispatchBindings[action].WorkspaceID == workspace {
			if result, ok := s.Results[action]; !ok || !s.editResultCurrent(result) || s.developmentUnfinished(result) {
				return false
			}
		}
	}
	for _, attempt := range s.EndedAttempts() {
		if attempt.AwaitingResult && attempt.Work != nil && attempt.Work.WorkspaceID == workspace {
			return false
		}
	}
	view := PlanningState{RequiredTasks: map[definition.StepID][]RequiredTask{}}
	s.projectDevelopmentTasks(&view, cd)
	for _, tasks := range view.RequiredTasks {
		for _, required := range tasks {
			if required.BlockedBy == "" && s.taskResource(required.Task, cd).ID == workspace && s.developmentEditResult(required.Task) == nil && s.TaskStatusOf(required.Task) != TaskTerminal {
				return false
			}
		}
	}
	return true
}

func (s *State) checkResource(scope string, source CandidateEvidence) NativeResource {
	r := s.resource("check", source.Identity, scope)
	if existing, ok := s.NativeResources[r.ID]; ok {
		return existing
	}
	return r
}

// editCheckResource is the copy in which the checks of an edit run one after
// another. Work that a judgment sent back gets a new one.
func (s *State) editCheckResource(r WorkerResult, source CandidateEvidence) NativeResource {
	scope := r.ActionID
	if returned := s.lastSentBack(r); returned != 0 {
		scope += fmt.Sprintf(":%d", returned)
	}
	return s.checkResource(scope, source)
}

func validateCheckReceipt(intent HostActionIntent, p CheckParameters, e CheckEvidence) error {
	if p.QA != nil {
		operation, goName := p.QA.Operation, ""
		if p.QA.GoTestRef != "" {
			resolved, err := qa.GoTestOperation(p.QA.GoTestRef)
			if err != nil {
				return err
			}
			operation, goName = resolved.Operation, resolved.GoTestName
		}
		argv, err := operation.Invocation()
		if err != nil {
			return err
		}
		invocation, err := json.Marshal(argv)
		if err != nil {
			return err
		}
		if e.Invocation != string(invocation) || e.WorkingDirectory != filepath.Join(p.QA.WorkspaceRoot, p.QA.Directory) || e.GoTestName != goName || (goName != "" && e.GoResult != qa.GoTestExecutionResult([]byte(e.StdoutText), goName)) {
			return validationError("QA receipt invocation or exact Go events differ from approved inputs")
		}
		if e.Error == "" && (e.Tool == "" || e.Environment == "") || !checkTextProof(e.StdoutText, e.Stdout) || !checkTextProof(e.StderrText, e.Stderr) {
			return validationError("QA receipt lacks authentic tool, environment and stream facts")
		}
	}
	if e.ParametersDigest != intent.PayloadDigest || e.SourceActionID != p.SourceActionID || e.SourceIdentity != p.SourceIdentity || e.SourceDigest != p.SourceDigest || e.WorkspaceID != p.WorkspaceID || e.RequestDigest == "" || e.Directory == "" || e.Stdout.SHA256 == "" || e.Stderr.SHA256 == "" {
		return validationError("check receipt lacks its exact source, request and stream evidence")
	}
	return nil
}

// developmentCheckIntent separates the checks of an edit from the operations
// of QA cases and the complete checks of a final candidate.
func developmentCheckIntent(intent HostActionIntent) bool {
	return adapterParam[string](intent, "sourceActionId") != ""
}

// checkReceipt finds the run that answers an approved check of an edit. A run in
// the copy that the edit uses now comes before an earlier run of the same edit,
// and that before a pass that another edit has on the same content.
func (s *State) checkReceipt(action, check string, source *CandidateEvidence, approvedChecks ...developmentplan.DevelopmentCheck) (ExecutionOperationFact, bool) {
	if source == nil {
		if proof, frozen := s.editSourceProof(action); frozen {
			source = &proof
		}
	}
	result := s.Results[action]
	if approvedChecks == nil {
		approvedChecks = s.editChecks(result)
	}
	index := slices.IndexFunc(approvedChecks, func(current developmentplan.DevelopmentCheck) bool { return current.ID == check })
	if index < 0 {
		return ExecutionOperationFact{}, false
	}
	approved := approvedChecks[index]
	// An issued execution owns its verdict even when another responsibility
	// already passed the same command against this source.
	for id := range s.PendingHostActions {
		intent, current := s.currentCheckIntent(id)
		if !current || !developmentCheckIntent(intent) || adapterParam[string](intent, "sourceActionId") != action {
			continue
		}
		p, err := checkParameters(intent)
		if err != nil || p.Check != approved || !s.checkInputsCurrent(intent, nil, nil) {
			continue
		}
		receipt, observed := s.HostActionReceipts[intent.ActionID]
		if !observed || receipt.Status != HostActionStatusExecuted {
			return ExecutionOperationFact{}, false
		}
		if _, err := s.validateNativeCheckReceipt(intent, p, receipt); err != nil {
			return ExecutionOperationFact{}, false
		}
	}
	returned := s.lastSentBack(result)
	copyInUse := ""
	if source != nil {
		copyInUse = s.editCheckResource(result, *source).ID
	}
	rank := func(fact ExecutionOperationFact) int {
		switch {
		case fact.Parameters.SourceActionID != action:
			return 0
		case fact.Parameters.WorkspaceID != copyInUse:
			return 1
		}
		return 2
	}
	var found *ExecutionOperationFact
	for _, receipt := range s.HostActionReceipts {
		if !executedCheck(receipt) {
			continue
		}
		intent, ok := s.currentCheckIntent(receipt.ActionID)
		if !ok || !developmentCheckIntent(intent) {
			continue
		}
		if source != nil && (adapterParam[string](intent, "sourceIdentity") != source.Identity || adapterParam[string](intent, "sourceDigest") != source.Digest) {
			continue
		}
		p, err := checkParameters(intent)
		if err != nil {
			continue
		}
		own := p.SourceActionID == action && p.Check == approved
		if !own && (source == nil || !sameProjectCheck(p.Check, approved) || !s.editRunCurrent(p, *source)) {
			continue
		}
		fact, ok := s.settledCheckFact(intent, p, receipt)
		if !ok {
			continue
		}
		if !fact.Evidence.Succeeded() && (!own || intent.Revision < returned) {
			continue
		}
		if found == nil || cmp.Or(cmp.Compare(rank(fact), rank(*found)), strings.Compare(found.ActionID, fact.ActionID)) > 0 {
			found = &fact
		}
	}
	if found == nil {
		return ExecutionOperationFact{}, false
	}
	return *found, true
}

// sameProjectCheck reports the same complete build or test command. Its pass
// holds for the content, whichever unit ran it; a local check belongs to its unit.
func sameProjectCheck(a, b developmentplan.DevelopmentCheck) bool {
	return completeCheck(a) && a.Purpose == b.Purpose && a.Command == b.Command
}

// completeCheck reports a check that also runs on the final candidate.
func completeCheck(check developmentplan.DevelopmentCheck) bool {
	return check.Purpose == developmentplan.CheckFullBuild || check.Purpose == developmentplan.CheckFullTests
}

// editRunCurrent reports a check that a current edit still owes on this source.
func (s *State) editRunCurrent(p CheckParameters, source CandidateEvidence) bool {
	original, exists := s.Results[p.SourceActionID]
	if !exists || !s.editResultCurrent(original) || original.Validation.Binding != p.Binding || !slices.Contains(s.editChecks(original), p.Check) {
		return false
	}
	proof, frozen := s.editSourceProof(p.SourceActionID)
	return frozen && proof.Identity == source.Identity && proof.Digest == source.Digest
}

// developmentChecksPassed verifies every check receipt against the result's
// frozen source and returns that source, which is the zero value when the
// result has none.
func (s *State) developmentChecksPassed(r WorkerResult) (CandidateEvidence, bool) {
	source, frozen := s.editSourceProof(r.ActionID)
	return source, frozen && s.checksPassedAt(r, source)
}

// checksPassedAt verifies every check receipt of a result against its
// already proved frozen source.
func (s *State) checksPassedAt(r WorkerResult, source CandidateEvidence) bool {
	if r.Validation == nil || r.Validation.Status != "PASS" {
		return false
	}
	checks := s.editChecks(r)
	if len(checks) == 0 {
		return false
	}
	for _, check := range checks {
		if fact, done := s.checkReceipt(r.ActionID, check.ID, &source, checks...); !done || !s.checkSettled(fact) {
			return false
		}
	}
	return true
}

// failedCheck is the failed check that still holds up a returned edit.
func (s *State) failedCheck(r WorkerResult) (ExecutionOperationFact, bool) {
	source, frozen := s.editSourceProof(r.ActionID)
	if !frozen {
		return ExecutionOperationFact{}, false
	}
	checks := s.editChecks(r)
	for _, check := range checks {
		if fact, done := s.checkReceipt(r.ActionID, check.ID, &source, checks...); done && !s.checkSettled(fact) {
			return fact, true
		}
	}
	return ExecutionOperationFact{}, false
}

// developmentUnfinished reports a returned edit that still owes work: its
// developer says so, or an approved check of it failed.
func (s *State) developmentUnfinished(r WorkerResult) bool {
	if r.Validation == nil || r.Validation.Development == nil {
		return false
	}
	_, failed := s.failedCheck(r)
	return failed || r.Validation.Status == validationContinue
}

// developmentOpen reports an edit that still owes work under its original
// dispatch, so the developer holding it can return more.
func (s *State) developmentOpen(action string, cd *definition.CompiledDefinition) bool {
	result, ok := s.Results[action]
	pending, live := s.PendingActions()[action]
	if !ok || !live || !s.editResultCurrent(result) {
		return false
	}
	role := s.validationRole(pending.Task, cd)
	edits := role == definition.HandlerDevelopmentBatch || role == definition.HandlerRepair
	return edits && s.developmentUnfinished(result)
}

// developmentContinuation reports unfinished work that goes back to its
// developer under the original dispatch: once by itself, then only when the main
// agent sends it back.
func (s *State) developmentContinuation(action string, cd *definition.CompiledDefinition) bool {
	return s.developmentOpen(action, cd) && !s.awaitsRuling(s.Results[action])
}

// readyChecks lists the checks that the responsibility of p can start now. An
// edit and a repair verification run one check at a time, because a failure
// ends the rest; the cases of a QA execution run independently.
func (s *State) readyChecks(p CheckParameters, cd *definition.CompiledDefinition) []CheckParameters {
	if p.QA != nil && p.Repair == nil {
		return s.readyQAChecks(p.Binding.Task, cd)
	}
	if p.AtStart {
		_, next, _ := s.nextStartCheck()
		if next == nil {
			return nil
		}
		return []CheckParameters{*next}
	}
	if p.SourceActionID == "" && p.Repair == nil {
		_, _, plans := s.projectCheckPlans()
		return plans
	}
	next, ready := s.nextCheckParameters(p.SourceActionID)
	if p.Repair != nil {
		next, ready = s.nextRepairCheckParameters(p.Repair.Task, cd)
	}
	if !ready {
		return nil
	}
	return []CheckParameters{next}
}

// issueChecks signs all ready checks into this commit.
func (e *Engine) issueChecks(s *State, revision uint64, ready []CheckParameters) (bool, error) {
	for _, p := range ready {
		intent, err := e.prepareAdapterIntent(s, revision, "op.check", p, "")
		if err != nil {
			return false, err
		}
		s.PendingHostActions[intent.ActionID] = intent
	}
	return len(ready) != 0, nil
}

func (s *State) nextCheckParameters(action string) (CheckParameters, bool) {
	source, frozen := s.editSourceProof(action)
	r, ok := s.Results[action]
	if !ok || !frozen || !s.editResultCurrent(r) {
		return CheckParameters{}, false
	}
	next, owed := s.nextEditCheck(r, source)
	workspace := s.NativeResources[next.WorkspaceID]
	return next, owed && workspace.Status == resourceReady && s.resourceUsable(workspace.ID)
}

// nextEditCheck names the next check of a returned edit from its frozen source.
// Later checks use what earlier ones left in their copy, so while any check is
// owed, all of them run in that copy in order.
func (s *State) nextEditCheck(r WorkerResult, source CandidateEvidence) (CheckParameters, bool) {
	if r.Validation.Status != OutcomePass {
		return CheckParameters{}, false
	}
	workspace := s.editCheckResource(r, source)
	var next *developmentplan.DevelopmentCheck
	owed := false
	checks := s.editChecks(r)
	for _, check := range checks {
		fact, done := s.checkReceipt(r.ActionID, check.ID, &source, checks...)
		if done && !s.checkSettled(fact) {
			return CheckParameters{}, false
		}
		owed = owed || !done
		if next == nil && (!done || fact.Parameters.WorkspaceID != workspace.ID) {
			next = &check
		}
	}
	if !owed {
		return CheckParameters{}, false
	}
	return CheckParameters{SourceActionID: r.ActionID, Binding: r.Validation.Binding, Check: *next, SourceIdentity: source.Identity, SourceDigest: source.Digest, WorkspaceID: workspace.ID}, true
}

// checkInputsCurrent reports whether the plan that its responsibility approves
// now still holds the check. Only such a check is signed or started; one outside
// the plan has been replaced.
func (s *State) checkInputsCurrent(intent HostActionIntent, cd *definition.CompiledDefinition, projected *projectedInputs) bool {
	p, err := checkParameters(intent)
	if err != nil {
		return false
	}
	if p.Repair != nil {
		return s.repairCheckInputsCurrent(p, cd)
	}
	if p.QA != nil {
		return s.qaCheckInputsCurrent(p, projected)
	}
	if p.AtStart {
		return s.startCheckOwed(p)
	}
	if p.SourceActionID == "" {
		_, _, plans := s.projectCheckPlans()
		return containsCheck(plans, p)
	}
	r, ok := s.Results[p.SourceActionID]
	if !ok || !s.editResultCurrent(r) || p.Binding != r.Validation.Binding {
		return false
	}
	checks := s.editChecks(r)
	if len(checks) == 0 {
		return false
	}
	source, ok := s.editSourceProof(p.SourceActionID)
	if !ok || source.Identity != p.SourceIdentity || source.Digest != p.SourceDigest || s.editCheckResource(r, source).ID != p.WorkspaceID {
		return false
	}
	for _, check := range checks {
		if check.ID == p.Check.ID {
			return check == p.Check
		}
	}
	return false
}

func (e *Engine) advanceDevelopmentChecks(s *State, revision uint64) (bool, error) {
	ids := make([]string, 0, len(s.Results))
	for id := range s.Results {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var ready []CheckParameters
	for _, action := range ids {
		r := s.Results[action]
		if !s.editResultCurrent(r) {
			continue
		}
		if len(s.editChecks(r)) == 0 {
			continue
		}
		source, frozen := s.editSourceProof(action)
		if !frozen {
			continue
		}
		role := s.validationRole(r.Validation.Binding.Task, e.cfg.Definition)
		passed := (role == definition.HandlerDevelopmentBatch || role == definition.HandlerRepair) && s.checksPassedAt(r, source)
		if passed {
			if _, outstanding := s.PendingActions()[action]; !outstanding {
				continue
			}
			if len(ready) != 0 {
				break // Settling an edit takes the next commit.
			}
			task := r.Validation.Binding.Task
			if err := s.terminalizeTask(task); err != nil {
				return false, err
			}
			s.releaseAttempt(task, true)
			return true, nil
		}
		next, owed := s.nextEditCheck(r, source)
		if !owed {
			continue
		}
		if workspace := s.editCheckResource(r, source); workspace.Status != resourceReady {
			if len(ready) != 0 {
				break // Preparing a workspace takes the next commit.
			}
			return e.ensureWorkspace(s, workspace, revision)
		}
		if s.latestNativeIntent("check:"+digestOfCanonical(next)).ActionID == "" {
			ready = append(ready, next)
		}
	}
	return e.issueChecks(s, revision, ready)
}

// developmentCheckFailure reports a failed check of an edit that no developer
// and no judgment is due to take up.
func (s *State) developmentCheckFailure() *Fact {
	for action, r := range s.Results {
		if _, live := s.PendingActions()[action]; live || !s.editResultCurrent(r) {
			continue
		}
		if fact, failed := s.failedCheck(r); failed {
			return &Fact{Source: SourceReceipt, Key: fact.ActionID, Value: "approved development check failed: " + strings.TrimSpace(fact.Evidence.Error)}
		}
	}
	return nil
}

func checkTextProof(text string, proof CheckStreamProof) bool {
	sum := sha256.Sum256([]byte(text))
	return proof.Size == len(text) && proof.SHA256 == hex.EncodeToString(sum[:])
}

func (s *State) editChecks(r WorkerResult) []developmentplan.DevelopmentCheck {
	var checks []developmentplan.DevelopmentCheck
	if batch, ok := s.editBatch(r); ok {
		commands := []string(nil)
		if r.Validation.Development != nil {
			commands = r.Validation.Development.Commands
		}
		checks, _ = developmentplan.BindDevelopmentChecks(batch, commands)
	}
	if r.Validation.Binding.Task.Step == definition.DevelopmentRepairStep {
		for _, check := range s.repairChecks(s.validationWave(r.Validation.Binding.WaveID)) {
			if check.Purpose != developmentplan.CheckEdit && !slices.ContainsFunc(checks, func(existing developmentplan.DevelopmentCheck) bool {
				return existing.Purpose == check.Purpose && existing.Command == check.Command
			}) {
				checks = append(checks, check)
			}
		}
	}
	return checks
}

// Reused preparation retains the original execution values. The new receipt
// names that original action; it never rewrites its request or stream identity.
func (s *State) validateNativeCheckReceipt(intent HostActionIntent, p CheckParameters, receipt HostActionReceipt) (CheckEvidence, error) {
	var evidence CheckEvidence
	if err := decodeAdapterValues(receipt, &evidence); err != nil {
		return evidence, err
	}
	if evidence.PreparationSourceAction == "" {
		return evidence, validateCheckReceipt(intent, p, evidence)
	}
	original, ok := s.HostIntent(evidence.PreparationSourceAction)
	if !ok || original.ActionID == intent.ActionID {
		return evidence, validationError("shared preparation has no distinct original execution")
	}
	recorded, ok := s.HostActionReceipts[original.ActionID]
	if !ok || recorded.Status != HostActionStatusExecuted {
		return evidence, validationError("shared preparation original action has no execution receipt")
	}
	var actual CheckEvidence
	if err := decodeAdapterValues(recorded, &actual); err != nil {
		return evidence, err
	}
	if actual.PreparationSourceAction != "" || actual.PreparationInput == "" || actual.Error != "" {
		return evidence, validationError("shared preparation source is not an original complete execution")
	}
	prior, err := checkParameters(original)
	if err != nil {
		return evidence, err
	}
	if err := validateCheckReceipt(original, prior, actual); err != nil {
		return evidence, err
	}
	if p.QA == nil || prior.QA == nil || p.QA.Preparation == nil || prior.QA.Preparation == nil || p.QA.Preparation.Independent || prior.QA.Preparation.Independent {
		return evidence, validationError("only approved common preparation can reuse an execution")
	}
	if !commonQAPreparation(p, prior) || p.QA.PreparationOrdinal != prior.QA.PreparationOrdinal || digestOfCanonical(p.QA.Operation) != digestOfCanonical(prior.QA.Operation) {
		return evidence, validationError("shared preparation original inputs differ")
	}
	shared := evidence
	shared.PreparationSourceAction = ""
	if digestOfCanonical(shared) != digestOfCanonical(actual) {
		return evidence, validationError("shared preparation altered original execution or stream facts")
	}
	if _, obsolete := s.ObsoleteActions[original.ActionID]; obsolete {
		return evidence, validationError("shared preparation original action is obsolete")
	}
	return evidence, nil
}

func (s *State) currentCheckIntent(action string) (HostActionIntent, bool) {
	intent, exists := s.HostIntent(action)
	if !exists || intent.Adapter == nil || intent.Adapter.Operation != "op.check" {
		return HostActionIntent{}, false
	}
	_, obsolete := s.ObsoleteActions[action]
	effect := s.ReconciledEffects[action]
	return intent, !obsolete && effect.Status != "SUPERSEDED" && effect.Status != "WITHDRAWN"
}
