package workflow

import (
	"fmt"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/requirement"
)

const (
	RequirementWorkRedo  = "REDO"
	RequirementWorkCarry = "CARRY"
)

// RequirementWork identifies an issued or queued worker obligation and any
// result available when its work disposition is requested.
// IssuedRevision is zero only for authorized work awaiting initial issuance.
// RequirementRevision is the original issuance revision; carry never rewrites it.
type RequirementWork struct {
	ActionID            string  `json:"actionId"`
	Task                TaskKey `json:"task"`
	IssuedRevision      uint64  `json:"issuedRevision"`
	RequirementRevision string  `json:"requirementRevision"`
	ResultDigest        string  `json:"resultDigest,omitempty"`
}

// RequirementWorkDecision is the recorded disposition of exactly one dispatch.
// An empty result digest authorizes its in-flight result by dispatch identity.
// Its owning confirmation or configuration application binds the work to content.
type RequirementWorkDecision struct {
	Work        RequirementWork `json:"work"`
	Disposition string          `json:"disposition"`
	Reason      string          `json:"reason"`
}

// RequirementWork derives the redo/carry inventory from this state and its run definition.
func (s *State) RequirementWork(cd *definition.CompiledDefinition) []RequirementWork {
	if d, ok := s.resetDecision(); ok && d.Reset.Applied && !d.Reset.Confirmed {
		// Reset has already retired its old QA, gate and repair duties. The
		// accepted preview retains each original development dispatch, including
		// queued or stopped work whose PASS has not been accepted.
		var work []RequirementWork
		for _, item := range s.PendingAsks[d.RequestID].Reset.Work {
			if s.validationRole(item.Task, cd) == definition.HandlerDevelopmentBatch {
				work = append(work, item)
			}
		}
		return work
	}
	tasks := map[string]TaskKey{}
	for _, attempt := range s.Attempts {
		tasks[attempt.ActionID] = attempt.Task
	}

	ended := map[string]Attempt{}
	for _, attempt := range s.EndedAttempts() {
		if s.endedWorkCurrent(attempt, cd) {
			tasks[attempt.ActionID] = attempt.Task
			ended[attempt.ActionID] = attempt
		}
	}
	ids := make([]string, 0, len(tasks))
	for id := range tasks {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	work := make([]RequirementWork, 0, len(ids))
	for _, id := range ids {
		task := tasks[id]
		if _, obsolete := s.ObsoleteActions[id]; obsolete {
			if _, owed := ended[id]; !owed {
				continue
			}
		}
		series := reviewSeriesOf(cd, task.Step)
		if series == review.ProductReview || series == review.StartReadiness {
			continue
		}
		issued := s.DispatchIssueRevisions[id]
		revision := s.requirementRevisionAt(issued)
		if binding, known := s.DispatchBindings[id]; known {
			revision = binding.RequirementRevision
		}
		item := RequirementWork{ActionID: id, Task: task, IssuedRevision: issued, RequirementRevision: revision}
		if result, ok := s.Results[id]; ok {
			item.ResultDigest = result.Digest
		} else if result, ok := s.RejectedResults[id]; ok {
			item.ResultDigest = result.Payload.Digest
		} else if result, ok := s.stagedResult(id); ok {
			item.ResultDigest = result.Digest
		} else {
			eventIDs := make([]string, 0)
			for eventID, result := range s.QuarantinedResults {
				if result.ActionID == id {
					eventIDs = append(eventIDs, eventID)
				}
			}
			slices.Sort(eventIDs)
			if len(eventIDs) > 0 {
				item.ResultDigest = s.QuarantinedResults[eventIDs[0]].Digest
			}
		}
		work = append(work, item)
	}
	queued := s.requiredWorkTasks()
	for _, member := range s.repairWork() {
		if member.result == nil && !slices.Contains(queued, member.task) {
			queued = append(queued, member.task)
		}
	}
	if s.Validation != nil {
		for _, wave := range s.Validation.Waves {
			if wave.Repair != nil {
				for _, target := range wave.Repair.Targets {
					if target.Status == "PENDING" && !slices.Contains(queued, target.Task) {
						queued = append(queued, target.Task)
					}
				}
			}
		}
	}
	for _, key := range s.planTasks(cd) {
		if !slices.Contains(queued, key) && s.developmentResult(key) == nil {
			queued = append(queued, key)
		}
	}
	for _, key := range queued {
		if s.TaskStatusOf(key) != TaskQueued && s.TaskStatusOf(key) != "" {
			continue
		}
		actionID := "act:" + key.String()
		if _, known := tasks[actionID]; known || slices.ContainsFunc(work, func(w RequirementWork) bool { return w.Task == key }) {
			continue
		}
		revision := s.requirementRevisionForTask(key)
		if revision == "" {
			_, _, revision = s.confirmedDevelopmentPlan()
			if member := s.repairMember(key); member != nil {
				revision = member.wave.RequirementRevision
			}
		}
		work = append(work, RequirementWork{ActionID: actionID, Task: key, RequirementRevision: revision})
	}
	slices.SortFunc(work, func(a, b RequirementWork) int { return strings.Compare(a.ActionID, b.ActionID) })
	return work
}

// DerivedRequirementWork is the program's disposition of each current work for
// a revision that changes the meaning of the given requirement points: work
// responsible for one of them is redone, all other work carries.
func (s *State) DerivedRequirementWork(work []RequirementWork, changedPoints []string, cd *definition.CompiledDefinition) []RequirementWorkDecision {
	decisions := make([]RequirementWorkDecision, len(work))
	for i, item := range work {
		decisions[i] = RequirementWorkDecision{Work: item, Disposition: RequirementWorkCarry, Reason: "程序推导：本工作不负责含义变更的需求点，或结果已接纳，沿用"}
		if s.changedPointsConcern(item, changedPoints, cd) {
			decisions[i].Disposition, decisions[i].Reason = RequirementWorkRedo, "程序推导：本工作负责的需求点含义已变更，重做"
		}
	}
	return decisions
}

// changedPointsConcern reports whether the work was assigned any of the points
// and its conclusion on them would no longer hold. Development owes them until
// the change is implemented. An accepted QA or gate conclusion belongs to the
// version it examined; accepted cases reopen with the points they cover.
func (s *State) changedPointsConcern(item RequirementWork, points []string, cd *definition.CompiledDefinition) bool {
	assigned := func(ids []string) bool {
		return slices.ContainsFunc(ids, func(id string) bool { return slices.Contains(points, id) })
	}
	if batch, planned := s.plannedBatchSource(item.Task); planned {
		return assigned(batch.RequirementPoints)
	}
	result := s.Results[item.ActionID]
	if item.IssuedRevision == 0 || resultPassed(result) && (result.Validation == nil || !result.Validation.Checkpoint) {
		return false
	}
	owner := s.requirementOwner()
	switch s.validationRole(item.Task, cd) {
	case definition.HandlerQADesign, definition.HandlerQAReview, definition.HandlerQAExecution:
	case definition.HandlerGate:
		binding := s.DispatchBindings[item.ActionID]
		wave := s.validationWave(binding.WaveID)
		var batches []developmentplan.DevelopmentBatch
		owner, batches = s.gateResponsibility(binding, wave, wave.target(binding.Task.String()))
		if len(batches) != 0 {
			return slices.ContainsFunc(batches, func(batch developmentplan.DevelopmentBatch) bool { return assigned(batch.RequirementPoints) })
		}
	default:
		return false
	}
	// Work for the whole requirement also answers for the points it gains.
	return len(points) != 0 && owner == "" || assigned(requirement.PointIDs(s.responsibilityPoints(owner)))
}

// RequirementWorkCompleted reports completion of the original business work,
// including the checks that belong to a development result.
func (state *State) RequirementWorkCompleted(work RequirementWork, cd *definition.CompiledDefinition) bool {
	if state.TaskStatusOf(work.Task) != TaskTerminal {
		return false
	}
	result, accepted := state.Results[work.ActionID]
	if !accepted || result.Outcome != OutcomePass {
		return false
	}
	if cd != nil && state.validationRole(work.Task, cd) == definition.HandlerDevelopmentBatch {
		return state.developmentResultRecord(work.Task) != nil
	}
	if result.Validation == nil {
		return true
	}
	if result.Validation.Status == "PASS" && !result.Validation.Checkpoint {
		return true
	}
	if result.Validation.Status == "FAIL" && state.Validation != nil {
		for _, wave := range state.Validation.Waves {
			if target := wave.Targets[work.Task.String()]; target != nil && target.ResultAction == work.ActionID && target.Status == "FAIL" {
				return true
			}
		}
	}
	return false
}

func validateWorkDecisionShape(decisions []RequirementWorkDecision) error {
	seen := map[string]bool{}
	for _, choice := range decisions {
		work := choice.Work
		if work.ActionID == "" || !work.Task.Valid() || work.RequirementRevision == "" || strings.TrimSpace(choice.Reason) == "" {
			return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "each work decision requires its dispatch, task, requirement revision and reason"}
		}
		if choice.Disposition != RequirementWorkRedo && choice.Disposition != RequirementWorkCarry {
			return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "work disposition must be REDO or CARRY"}
		}
		if seen[work.ActionID] {
			return &RejectedError{Code: CodeEventSchemaInvalid, Detail: "a work dispatch may be decided only once"}
		}
		seen[work.ActionID] = true
	}
	return nil
}

func (e *Engine) validateRequirementWork(state *State, decisions []RequirementWorkDecision, requesting bool) error {
	current := state.RequirementWork(e.cfg.Definition)
	reject := func(detail string) error {
		return &RejectedError{Code: CodeRequirementDecisionRejected, Detail: detail}
	}
	if len(current) != len(decisions) {
		return reject("the requirement change must explicitly decide every current downstream dispatch")
	}
	byID := make(map[string]RequirementWork, len(current))
	for _, item := range current {
		byID[item.ActionID] = item
	}
	for _, choice := range decisions {
		want, ok := byID[choice.Work.ActionID]
		if !ok {
			return reject(fmt.Sprintf("work dispatch %q is not current", choice.Work.ActionID))
		}
		got := choice.Work
		if !requesting && got.ResultDigest == "" {
			want.ResultDigest = ""
		}
		if got != want {
			return reject(fmt.Sprintf("work dispatch %q does not match its issuance or result evidence", got.ActionID))
		}
		delete(byID, got.ActionID)
	}
	return nil
}

func sameRequirementPackage(a, b RequirementDecisionPackage) bool {
	sameIntake := a.Intake == nil && b.Intake == nil || a.Intake != nil && b.Intake != nil && a.Intake.Digest == b.Intake.Digest && sameIntakeConfirmation(*a.Intake, *b.Intake)
	return sameIntake && digestOfCanonical(a.Coverage) == digestOfCanonical(b.Coverage) && a.CandidateRevision == b.CandidateRevision && a.DeltaDigest == b.DeltaDigest && a.ImpactDigest == b.ImpactDigest &&
		a.Source == b.Source && a.Classification == b.Classification && a.RedoProductReview == b.RedoProductReview &&
		a.RedoStartReadiness == b.RedoStartReadiness && a.RedoTopology == b.RedoTopology && a.RedoRoute == b.RedoRoute &&
		slices.Equal(a.FindingDigests, b.FindingDigests) && a.ResetRequestID == b.ResetRequestID && digestOfCanonical(a.PlanChanged) == digestOfCanonical(b.PlanChanged) && digestOfCanonical(a.Children) == digestOfCanonical(b.Children) && digestOfCanonical(a.Impact) == digestOfCanonical(b.Impact) && slices.Equal(a.WorkDecisions, b.WorkDecisions)
}

// archiveDispatchResults keeps every available result on the same obsolete
// evidence path before the dispatch is removed from the acceptance indexes.
func (s *State) archiveDispatchResults(actionID string) {
	if result, ok := s.Results[actionID]; ok {
		s.archiveObsoleteResult(result)
		delete(s.Results, actionID)
	}
	s.discardStagedResults(actionID)
	for eventID, result := range s.QuarantinedResults {
		if result.ActionID == actionID {
			s.archiveObsoleteResult(result)
			delete(s.QuarantinedResults, eventID)
		}
	}
}

// replacementWorkTask derives an execution identity from its authorization.
// Package order is part of Ask identity and remains unchanged in the ledger.
func replacementWorkTask(entry ConfirmedRevision, index int) TaskKey {
	old := entry.WorkDecisions[index].Work.Task
	return TaskKey{Node: old.Node, Step: old.Step, Scope: fmt.Sprintf("requirement:%d:%d", entry.StateRevision, index)}
}

func (s *State) requirementRevisionForTask(key TaskKey) string {
	for _, entry := range s.workAuthorizations() {
		for i, choice := range entry.WorkDecisions {
			if choice.Disposition == RequirementWorkRedo && replacementWorkTask(entry, i) == key {
				return entry.Revision
			}
		}
	}
	return ""
}

// requiredWorkTasks derives obligations from recorded work authorizations. Runtime
// TERMINAL alone never discharges work: the accepted result must be PASS.
func (s *State) requiredWorkTasks() []TaskKey {
	required := map[TaskKey]bool{}
	for _, entry := range s.workAuthorizations() {
		if !s.requirementWorkRevisionCurrent(entry.StateRevision) {
			continue
		}
		for i, choice := range entry.WorkDecisions {
			if choice.Disposition != RequirementWorkRedo {
				continue
			}
			delete(required, choice.Work.Task)
			required[replacementWorkTask(entry, i)] = true
		}
	}
	for id, result := range s.Results {
		if !resultPassed(result) {
			continue
		}
		if _, obsolete := s.ObsoleteActions[id]; obsolete {
			continue
		}
		if attempt, ok := s.AttemptForAction(id); ok {
			delete(required, attempt.Task)
		}
	}
	keys := make([]TaskKey, 0, len(required))
	for key := range required {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b TaskKey) int { return strings.Compare(a.String(), b.String()) })
	return keys
}

func (e *Engine) applyWorkAuthorization(state *State, entry ConfirmedRevision, continuationKind string) error {
	choices, requestID := entry.WorkDecisions, entry.RequestID
	e.invalidateValidationWork(state, entry, continuationKind)
	for i, choice := range choices {
		if choice.Disposition == RequirementWorkCarry {
			continue
		}
		key := replacementWorkTask(entry, i)
		if err := state.supersedeWork(choice.Work.ActionID, choice.Work.Task, "act:"+key.String(), "superseded by confirmed work decision "+requestID); err != nil {
			return err
		}
		state.setTaskStatus(key, TaskQueued)
	}
	return nil
}

// supersedeWork retires one issued work item in favor of its replacement. A
// live execution stays obsolete until its stop is observed.
func (s *State) supersedeWork(actionID string, task TaskKey, replacedBy, reason string) error {
	s.archiveDispatchResults(actionID)
	if pending, attempt, live := s.workerActionTarget(actionID); live {
		s.recordObsoleteAction(pending, attempt, replacedBy, reason)
		return nil
	}
	if _, retired := s.retireAction(actionID, replacedBy, reason); !retired {
		s.recordObsoleteAction(PendingAction{ActionID: actionID, Task: task}, s.EndedAttempts()[task], replacedBy, reason)
	}
	s.releaseAttempt(task, true)
	return s.terminalizeTask(task)
}

func (s *State) workReplaced(task TaskKey) bool {
	current, _ := s.requirementWorkReplacement(task)
	return current != task
}

func (s *State) requirementWorkReplacement(task TaskKey) (TaskKey, bool) {
	authorized := false
	for _, entry := range s.workAuthorizations() {
		for i, choice := range entry.WorkDecisions {
			if choice.Work.Task != task {
				continue
			}
			authorized = true
			if choice.Disposition == RequirementWorkRedo {
				task = replacementWorkTask(entry, i)
			}
		}
	}
	return task, authorized
}
