package workflow

import (
	"fmt"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
)

func (s *State) qaCommandHistory(binding WorkBinding) ([]QACommandIssue, map[string][]qa.Operation) {
	var issues []QACommandIssue
	recipes := map[string][]qa.Operation{}
	for action, results := range s.RecoverableResults {
		if s.DispatchBindings[action] != binding {
			continue
		}
		for _, result := range results {
			v := result.Validation
			if v == nil || v.Binding != binding || !v.Checkpoint || result.FailureClass != "" {
				continue
			}
			issues = append(issues, v.QACommandIssues...)
			for _, command := range v.QACommands {
				recipes[command.source()] = command.Operations
			}
		}
	}
	return issues, recipes
}

func (s *State) pendingQACommandIssues(binding WorkBinding) map[string]QACommandIssue {
	issues, recipes := s.qaCommandHistory(binding)
	if len(issues) == 0 {
		return nil
	}
	s.applyQACommandRepairs(binding, recipes)
	pending := map[string]QACommandIssue{}
	for _, issue := range issues {
		p, ok := s.qaCommandIssueParameters(binding, issue.ActionID)
		if ok && digestOfCanonical(s.qaCommandRecipe(binding, recipes, p.QA.CaseID, p.QA.Source)) == digestOfCanonical(p.QA.Recipe) {
			pending[issue.CaseID] = issue
		}
	}
	return pending
}

func (s *State) defectiveQARecipe(binding WorkBinding, caseID string, operations []qa.Operation) bool {
	digest := digestOfCanonical(operations)
	issues, _ := s.qaCommandHistory(binding)
	return slices.ContainsFunc(issues, func(issue QACommandIssue) bool {
		if issue.CaseID != caseID {
			return false
		}
		original, ok := s.qaCommandIssueParameters(binding, issue.ActionID)
		return ok && digestOfCanonical(original.QA.Recipe) == digest
	})
}

func qaCommandRepairScope(binding WorkBinding, mode qa.ReviewKind, issue QACommandIssue) string {
	return fmt.Sprintf("%d:%s:recipe:%s", binding.Generation, mode, issue.ActionID)
}

func (s *State) qaCommandRepairTasks(target *ValidationTarget, cd *definition.CompiledDefinition) []TaskKey {
	if attempt, _ := s.CurrentAttempt(target.Task); target.Kind != validationTargetQA || !executionPending(target.Status) || s.stoppedWork(attempt) != nil {
		return nil
	}
	binding := s.qaCheckBinding(target, cd)
	var tasks []TaskKey
	for _, issue := range s.pendingQACommandIssues(binding) {
		tasks = append(tasks, pipelineTask(cd, definition.HandlerQADesign, qaCommandRepairScope(binding, target.Mode, issue)))
	}
	return tasks
}

type qaCommandRepair struct {
	binding WorkBinding
	issue   QACommandIssue
	fact    ExecutionOperationFact
}

func (s *State) qaCommandRepair(key TaskKey, cd *definition.CompiledDefinition) (qaCommandRepair, bool) {
	source := s.sourceValidationTask(key)
	_, action, scoped := strings.Cut(source.Scope, ":recipe:")
	intent, known := s.HostIntent(action)
	if !scoped || !known {
		return qaCommandRepair{}, false
	}
	p, err := checkParameters(intent)
	if err != nil || !(ExecutionOperationFact{Parameters: p}).IsCaseRecipe() {
		return qaCommandRepair{}, false
	}
	target := s.validationTargetCurrent(p.Binding)
	attempt, _ := s.CurrentAttempt(p.Binding.Task)
	if target == nil || !executionPending(target.Status) || s.stoppedWork(attempt) != nil || !s.resourceUsable(p.Binding.WorkspaceID) || p.Binding != s.qaCheckBinding(target, cd) {
		return qaCommandRepair{}, false
	}
	issue := s.pendingQACommandIssues(p.Binding)[p.QA.CaseID]
	if issue.ActionID != action || source != pipelineTask(cd, definition.HandlerQADesign, qaCommandRepairScope(p.Binding, target.Mode, issue)) {
		return qaCommandRepair{}, false
	}
	fact, ok := s.executionCheckReceipt(p)
	if !ok || fact.ActionID != issue.ActionID {
		return qaCommandRepair{}, false
	}
	binding := p.Binding
	binding.Task, binding.QACommandIssue = key, action
	binding.WorkspaceID = ""
	if workspace := s.taskResource(key, cd); workspace.Status == resourceReady {
		binding.WorkspaceID = workspace.ID
	}
	return qaCommandRepair{binding: binding, issue: issue, fact: fact}, true
}

func (s *State) waitForQACommandRepair(attempt Attempt, issues []QACommandIssue) {
	history, _ := s.qaCommandHistory(*attempt.Work)
	if slices.ContainsFunc(issues, func(issue QACommandIssue) bool {
		return slices.ContainsFunc(history, func(prior QACommandIssue) bool {
			return prior.CaseID == issue.CaseID && prior.ActionID != issue.ActionID
		})
	}) {
		attempt.consume()
	}
	reason := "QA invocation awaits its design correction"
	for _, issue := range issues {
		reason += "\n" + issue.CaseID + ": " + issue.Reason
	}
	s.retireAction(attempt.ActionID, "", reason)
	s.storeAttempt(attempt, true)
	s.setTaskStatus(attempt.Task, TaskQueued)
	s.routingReleasedCapacity = true
}

func validateQACommandIssues(target *ValidationTarget, result ValidationResult, facts []ExecutionFact) error {
	if len(result.QACommandIssues) == 0 {
		return nil
	}
	if !result.Checkpoint || (result.Status != "" && result.Status != OutcomeFail) {
		return validationError("QA command errors belong to a completed comparison checkpoint")
	}
	seen := map[string]bool{}
	for _, issue := range result.QACommandIssues {
		if issue.Reason == "" || seen[issue.CaseID] || target.Execution != nil && slices.Contains(target.Execution.Binding.ActualCaseIDs, issue.CaseID) || slices.Contains(result.Execution.Binding.ActualCaseIDs, issue.CaseID) {
			return validationError("QA command error must identify one uncompleted case and its cause")
		}
		seen[issue.CaseID] = true
		if !slices.ContainsFunc(facts, func(fact ExecutionFact) bool {
			return fact.CaseID == issue.CaseID && slices.ContainsFunc(fact.Operations, func(op ExecutionOperationFact) bool {
				return op.ActionID == issue.ActionID && op.IsCaseRecipe()
			})
		}) {
			return validationError("QA command error does not bind an original runtime invocation receipt")
		}
	}
	return nil
}

func (e *Engine) validateQACommandRepair(s *State, result ValidationResult) error {
	repair, ok := s.qaCommandRepair(result.Binding.Task, e.cfg.Definition)
	if !ok || repair.binding != result.Binding || len(result.QACommands) != 1 {
		return validationError("QA design must replace only the issued invocation")
	}
	command := result.QACommands[0]
	fact := repair.fact.Parameters
	if command.CaseID != repair.issue.CaseID || command.source() != fact.QA.Source || len(command.Operations) == 0 {
		return validationError("QA design replacement differs from the issued case")
	}
	if s.defectiveQARecipe(fact.Binding, repair.issue.CaseID, command.Operations) {
		return validationError("QA design replacement must change the defective invocation")
	}
	return e.validateQACommandExecutables(command.Operations)
}
