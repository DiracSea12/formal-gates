package workflow

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
)

// WorkRuling is the main agent's judgment of work that did not get finished. It
// holds for the development Result or for the Stop it judged. Run is the failed
// check of a judged result; without one the developer had work left.
type WorkRuling struct {
	ActionID string `json:"actionId"`
	Result   string `json:"result,omitempty"`
	Stop     string `json:"stop,omitempty"`
	Run      string `json:"run,omitempty"`
	// Unit, Check and Finding are what the judgment was given.
	Unit     string `json:"unit"`
	Check    string `json:"check,omitempty"`
	Finding  string `json:"finding"`
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
	Revision uint64 `json:"revision"`
}

// WorkDispute is work that did not get finished, with what its judgment needs:
// a unit handed back unfinished again, or work that Stopped.
type WorkDispute struct {
	ActionID      string       `json:"actionId"`
	Unit          string       `json:"unit"`
	Stopped       *StoppedWork `json:"stopped,omitempty"`
	Returns       int          `json:"returns,omitempty"`
	Summary       string       `json:"summary,omitempty"`
	RemainingWork string       `json:"remainingWork,omitempty"`
	// Check is the command that failed, Failure what it returned on the delivered
	// content and AtStart what it returned before the delivery.
	Check     string    `json:"check,omitempty"`
	CheckRun  string    `json:"checkRun,omitempty"`
	Failure   string    `json:"failure,omitempty"`
	AtStart   *StartRun `json:"atStart,omitempty"`
	Decisions []string  `json:"decisions"`
}

// StoppedWork is work that goes on only after a judgment: its worker reported
// the BlockingFact that keeps it from going on, or no attempt is left after
// Failures of them. The same work given to another worker would stop again.
type StoppedWork struct {
	ID           string                  `json:"id"`
	Failures     int                     `json:"failures"`
	Status       string                  `json:"status,omitempty"`
	Reason       string                  `json:"reason"`
	FailureClass definition.FailureClass `json:"failureClass,omitempty"`
	BlockingFact string                  `json:"blockingFact,omitempty"`
}

// SentBackWork is why the main agent sent unfinished work back to its worker,
// and what the failed check returned before the delivery.
type SentBackWork struct {
	Reason  string    `json:"reason"`
	Check   string    `json:"check,omitempty"`
	AtStart *StartRun `json:"atStart,omitempty"`
}

// handedBack reports an execution whose developer ended normally. One that was
// interrupted handed nothing back.
func (s *State) handedBack(ref ExecutionRef) bool {
	_, execution, err := s.Execution(ref)
	end := execution.Termination()
	return err == nil && end != nil && end.Cause == ExecutionCompleted && !execution.externallyInterrupted()
}

// timesHandedBack counts the executions that handed back a result of this work.
func (s *State) timesHandedBack(r WorkerResult) int {
	executions := map[ExecutionRef]bool{}
	for _, result := range append(slices.Clone(s.RecoverableResults[r.ActionID]), r) {
		delivered := result.Validation != nil && result.Validation.Development != nil
		if delivered && s.handedBack(result.Execution) {
			executions[result.Execution] = true
		}
	}
	return len(executions)
}

func (s *State) developmentRulings(r WorkerResult) []WorkRuling {
	return s.workRulings(func(ruling WorkRuling) bool { return ruling.ActionID == r.ActionID && ruling.Result == r.Digest })
}

func (s *State) stopRulings(stop *StoppedWork) []WorkRuling {
	return s.workRulings(func(ruling WorkRuling) bool { return ruling.Stop == stop.ID })
}

func (s *State) workRulings(judged func(WorkRuling) bool) []WorkRuling {
	return slices.DeleteFunc(slices.Clone(s.WorkRulings), func(ruling WorkRuling) bool { return !judged(ruling) })
}

func ruled(rulings []WorkRuling, decisions ...string) bool {
	return slices.ContainsFunc(rulings, func(ruling WorkRuling) bool { return slices.Contains(decisions, ruling.Decision) })
}

// stoppedWork is what stopped the attempt, until a judgment sends it back.
func (s *State) stoppedWork(attempt Attempt) *StoppedWork {
	stop := &StoppedWork{Failures: attempt.BusinessFailures}
	if rejected, ended := s.RejectedResults[attempt.ActionID]; ended {
		stop.Status, stop.Reason = rejected.Status, rejected.Reason
		stop.FailureClass, stop.BlockingFact = rejected.Payload.FailureClass, rejected.Payload.BlockingFact
	} else if execution, _ := attempt.CurrentExecution(); execution.TurnRetry != nil {
		stop.Reason, stop.FailureClass = execution.TurnRetry.Failure.Reason, execution.TurnRetry.Failure.FailureClass
	} else {
		stop.Reason = s.ObsoleteActions[attempt.ActionID].Reason
	}
	stop.ID = fmt.Sprintf("%s:%d:%s", attempt.ActionID, stop.Failures, stop.BlockingFact)
	if stop.BlockingFact == "" && !attempt.BudgetExhausted() || ruled(s.stopRulings(stop), FindingNew) {
		return nil
	}
	return stop
}

// stoppedDisputes lists the stopped work ready to be judged. An execution that
// still lacks calls its cases left open can also return those cases.
func (s *State) stoppedDisputes(cd *definition.CompiledDefinition) []WorkDispute {
	if s.requirementChangePending() || s.abortRequested() {
		return nil
	}
	var disputes []WorkDispute
	for key := range s.Tasks {
		attempt, stop := s.stoppedAttempt(key, cd)
		if stop == nil || ruled(s.stopRulings(stop), FindingReturned) {
			continue
		}
		dispute := WorkDispute{ActionID: attempt.ActionID, Unit: s.dutyName(key, cd), Stopped: stop, Decisions: []string{FindingNew}}
		if len(s.openCalls(key, cd)) != 0 {
			dispute.Decisions = append(dispute.Decisions, FindingReturned)
		}
		if !ruled(s.stopRulings(stop), FindingRequirement) {
			dispute.Decisions = append(dispute.Decisions, FindingRequirement)
		}
		disputes = append(disputes, dispute)
	}
	slices.SortFunc(disputes, func(a, b WorkDispute) int { return strings.Compare(a.ActionID, b.ActionID) })
	return disputes
}

// openCalls are the places of the cases whose call the execution has to write
// and has not supplied.
func (s *State) openCalls(key TaskKey, cd *definition.CompiledDefinition) []string {
	target := s.currentValidationWave().target(key.String())
	if target == nil || target.Kind != validationTargetQA {
		return nil
	}
	plans, err := s.qaCheckPlans(target, cd)
	if err != nil {
		return nil
	}
	var places []string
	for _, plan := range missingQACommands(plans) {
		places = append(places, plan.QA.Source)
	}
	return places
}

// returnedOpenCalls are the open calls that a judgment returned to the designer
// of the cases, and that judgment.
func (s *State) returnedOpenCalls(key TaskKey, cd *definition.CompiledDefinition) ([]string, WorkRuling) {
	if _, stop := s.stoppedAttempt(key, cd); stop != nil {
		for _, ruling := range s.stopRulings(stop) {
			if ruling.Decision == FindingReturned {
				return s.openCalls(key, cd), ruling
			}
		}
	}
	return nil, WorkRuling{}
}

// awaitsRuling reports unfinished work that went back to its developer once and
// was handed back unfinished again. Every such result is judged.
func (s *State) awaitsRuling(r WorkerResult) bool {
	return s.handedBack(r.Execution) && s.timesHandedBack(r) > 1 && !ruled(s.developmentRulings(r), FindingNew)
}

// workDisputes lists all unfinished work ready to be judged.
func (s *State) workDisputes(cd *definition.CompiledDefinition) []WorkDispute {
	return append(s.developmentDisputes(), s.stoppedDisputes(cd)...)
}

// developmentAwaitingRuling lists the unfinished work that waits for a judgment.
func (s *State) developmentAwaitingRuling() []WorkerResult {
	if s.requirementChangePending() || s.abortRequested() {
		return nil
	}
	var waiting []WorkerResult
	pending := s.PendingActions()
	for _, action := range slices.Sorted(maps.Keys(s.Results)) {
		r := s.Results[action]
		_, open := pending[action]
		if open && s.editResultCurrent(r) && s.developmentUnfinished(r) && s.awaitsRuling(r) {
			waiting = append(waiting, r)
		}
	}
	return waiting
}

// deferredRuling is the judgment that a failed check was there before the
// delivery. It covers that check of the work only while its content stays.
func (s *State) deferredRuling(failed CheckParameters) *WorkRuling {
	for i := range s.WorkRulings {
		ruling := &s.WorkRulings[i]
		if ruling.Decision != FindingDeferred || ruling.ActionID != failed.SourceActionID {
			continue
		}
		intent, _ := s.HostIntent(ruling.Run)
		judged, err := checkParameters(intent)
		if err == nil && judged.Check == failed.Check && judged.SourceDigest == failed.SourceDigest {
			return ruling
		}
	}
	return nil
}

// checkSettled reports a check that no longer holds up its edit.
func (s *State) checkSettled(fact ExecutionOperationFact) bool {
	return fact.Evidence.Succeeded() || s.deferredRuling(fact.Parameters) != nil
}

// lastSentBack is when a judgment last sent this work back before its current
// result, or zero. Checks that failed until then no longer answer for the work:
// they run again even when the content did not change.
func (s *State) lastSentBack(r WorkerResult) uint64 {
	for _, ruling := range slices.Backward(s.WorkRulings) {
		if ruling.ActionID == r.ActionID && ruling.Result != r.Digest && ruling.Decision == FindingNew {
			return ruling.Revision
		}
	}
	return 0
}

// checksThrough are the checks of an edit from the first to the failed one.
func (s *State) checksThrough(r WorkerResult, failed ExecutionOperationFact) []developmentplan.DevelopmentCheck {
	checks := s.editChecks(r)
	return checks[:slices.Index(checks, failed.Parameters.Check)+1]
}

// failedAtStart is what the failed check of an edit returned before the delivery.
func (s *State) failedAtStart(r WorkerResult, failed ExecutionOperationFact) *StartRun {
	runs, done := s.startRuns(s.checksThrough(r, failed))
	if !done {
		return nil
	}
	return &runs[len(runs)-1]
}

// developmentDisputes lists the unfinished work ready to be judged. A failed
// check is judged with what its command returned before the delivery; only one
// that failed there too can be left as it is.
func (s *State) developmentDisputes() []WorkDispute {
	var disputes []WorkDispute
	for _, r := range s.developmentAwaitingRuling() {
		delivered := r.Validation.Development
		dispute := WorkDispute{ActionID: r.ActionID, Unit: s.developmentUnitName(r), Returns: s.timesHandedBack(r), Summary: delivered.Summary, RemainingWork: delivered.RemainingWork, Decisions: []string{FindingNew}}
		if fact, failed := s.failedCheck(r); failed {
			dispute.Check, dispute.CheckRun, dispute.Failure = fact.Parameters.Check.Command, fact.ActionID, fact.failure()
			dispute.AtStart = s.failedAtStart(r, fact)
			if dispute.AtStart == nil {
				continue
			}
			if !dispute.AtStart.Passed {
				dispute.Decisions = append(dispute.Decisions, FindingDeferred)
			}
		}
		// The user kept the requirement when this result was judged to need a change.
		if !ruled(s.developmentRulings(r), FindingRequirement) {
			dispute.Decisions = append(dispute.Decisions, FindingRequirement)
		}
		disputes = append(disputes, dispute)
	}
	return disputes
}

// developmentUnitName is what the plan calls the work.
func (s *State) developmentUnitName(r WorkerResult) string {
	if batch, planned := s.editBatch(r); planned {
		return "开发单元“" + batch.Deliverable + "”"
	}
	return "返修"
}

// acceptWorkRulings records the judgments. Work without an attempt left gets one
// more when it is sent back.
func (s *State) acceptWorkRulings(disputes []WorkDispute, rulings []FindingJudgment, revision uint64) (revise bool, err error) {
	for index, dispute := range disputes {
		ruling := rulings[index]
		if err := openDecision(index, dispute.Decisions, ruling); err != nil {
			return false, err
		}
		judged := WorkRuling{ActionID: dispute.ActionID, Unit: dispute.Unit, Decision: ruling.Decision, Reason: ruling.Reason, Revision: revision}
		if stop := dispute.Stopped; stop != nil {
			judged.Stop, judged.Finding = stop.ID, stop.Reason
			if attempt, _ := s.AttemptForAction(dispute.ActionID); ruling.Decision == FindingNew && attempt.BudgetExhausted() {
				attempt.MaxAttempts++
				s.storeAttempt(attempt, attempt.Ended)
			}
		} else {
			judged.Result, judged.Run, judged.Check = s.Results[dispute.ActionID].Digest, dispute.CheckRun, dispute.Check
			judged.Finding = strings.TrimSpace(dispute.Summary + "\n" + dispute.RemainingWork)
		}
		s.WorkRulings = append(s.WorkRulings, judged)
		revise = revise || ruling.Decision == FindingRequirement
	}
	return revise, nil
}

// openDecision checks a judgment against those still open for its place.
func openDecision(index int, open []string, ruling FindingJudgment) error {
	if !slices.Contains(open, ruling.Decision) {
		return judgmentError(index, "decision 须从 "+strings.Join(open, "、")+" 中选择")
	}
	return nil
}

// name tells the user which work was judged.
func (ruling WorkRuling) name() string {
	if ruling.Check == "" {
		return ruling.Unit
	}
	return ruling.Unit + "的检查 " + ruling.Check
}

// ruledWork lists the judgments of unfinished work, and of failures of complete
// checks that were there before the delivery.
func (s *State) ruledWork() []RuledCase {
	var ruled []RuledCase
	for _, ruling := range s.WorkRulings {
		value := RuledCase{Work: true, Name: ruling.name(), Finding: ruling.Finding, Ruling: qa.CaseRuling{Decision: ruling.Decision, Reason: ruling.Reason, Revision: ruling.Revision}}
		if ruling.Decision == FindingRequirement {
			value.Request = validationRequirementID(workAdjudication, ruling.Revision)
		}
		ruled = append(ruled, value)
	}
	for _, id := range slices.Sorted(maps.Keys(s.Validation.Findings)) {
		f := s.Validation.Findings[id]
		for _, judged := range f.History {
			if judged.Decision == FindingDeferred && f.ExecutionFailure != nil {
				ruled = append(ruled, RuledCase{Work: true, Name: "最终候选的检查 " + f.ExecutionFailure.Cases[0], Finding: judged.RootCause, Ruling: qa.CaseRuling{Decision: judged.Decision, Reason: judged.Reason, Revision: judged.AcceptedRevision}})
			}
		}
	}
	return ruled
}

// sentBackWork tells a worker why the work came back after judgments: of its
// current result, and of every stop of the same work.
func (s *State) sentBackWork(action string) []SentBackWork {
	attempt, _ := s.AttemptForAction(action)
	r := s.Results[action]
	var works []SentBackWork
	for _, ruling := range s.WorkRulings {
		judged, _ := s.AttemptForAction(ruling.ActionID)
		sameWork := judged.Task == attempt.Task && judged.Generation == attempt.Generation
		if ruling.Decision != FindingNew || !sameWork || ruling.Stop == "" && ruling.Result != r.Digest {
			continue
		}
		work := SentBackWork{Reason: ruling.Reason, Check: ruling.Check}
		if fact, failed := s.failedCheck(r); failed && ruling.Check != "" {
			work.AtStart = s.failedAtStart(r, fact)
		}
		works = append(works, work)
	}
	return works
}

// deferredUnitChecks lists the failures left as they were in checks that only
// units run. Each command counts as it last ran. The complete checks run again
// on the final candidate, whose own judgment stands for them.
func (s *State) deferredUnitChecks() []ProblemDisposition {
	latest := map[string]ExecutionOperationFact{}
	issued := func(fact ExecutionOperationFact) uint64 {
		intent, _ := s.HostIntent(fact.ActionID)
		return intent.Revision
	}
	for action, r := range s.Results {
		if !s.editResultCurrent(r) {
			continue
		}
		for _, check := range s.editChecks(r) {
			if completeCheck(check) {
				continue
			}
			fact, done := s.checkReceipt(action, check.ID, nil)
			if done && issued(fact) >= issued(latest[check.Command]) {
				latest[check.Command] = fact
			}
		}
	}
	var deferred []ProblemDisposition
	for _, command := range slices.Sorted(maps.Keys(latest)) {
		fact := latest[command]
		if fact.Evidence.Succeeded() {
			continue
		}
		if ruling := s.deferredRuling(fact.Parameters); ruling != nil {
			deferred = append(deferred, ProblemDisposition{ProblemID: ruling.Run, Target: ruling.Run, Name: ruling.name(), Message: "没有通过", Decided: "改动前就有，裁决时决定本次不处理", Reason: ruling.Reason})
		}
	}
	return deferred
}
