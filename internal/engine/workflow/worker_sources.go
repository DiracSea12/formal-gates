package workflow

import (
	"cmp"
	"slices"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
)

// WorkerSourceRef locates existing execution evidence. State retains source
// qualification; the reference neither owns nor copies the original records.
type WorkerSourceRef struct {
	Execution     ExecutionRef `json:"execution"`
	Directory     string       `json:"directory"`
	RequestDigest string       `json:"requestDigest"`
	Reference     NativeHandle `json:"reference"`
	ToolCalls     bool         `json:"toolCalls,omitempty"`
}

type WorkerCheckResult struct {
	Check    developmentplan.DevelopmentCheck `json:"check"`
	Evidence CheckEvidence                    `json:"evidence"`
	// Deferred is why a failure was judged to be there before the delivery.
	Deferred string `json:"deferred,omitempty"`
}

func sourceWriter(handler string) bool {
	return handler == definition.HandlerDevelopmentBatch || handler == definition.HandlerRepair || handler == definition.HandlerMergeResolve
}

// WorkerSourceSlices selects child evidence through the same issued duties as
// local sources. Applications resolve only these established child bindings.
func (s *State) WorkerSourceSlices(input WorkerInput) []string {
	var selected []string
	add := func(slice string) {
		if s.SliceChild != nil && s.SliceChild.SliceID == slice {
			return
		}
		if slice != "" && slice != developmentplan.MasterMergeOwner && !slices.Contains(selected, slice) {
			selected = append(selected, slice)
		}
	}
	v := input.Validation
	if v == nil {
		return nil
	}
	if input.Handler == definition.HandlerGate && v.Gate != nil {
		target := s.validationWave(v.Binding.WaveID).target(input.Pending.Task.String())
		if target != nil && target.SliceID != "" {
			add(target.SliceID)
		} else {
			for _, slice := range v.Gate.Slices {
				add(slice.SliceID)
			}
		}
	}
	if sourceWriter(input.Handler) {
		if v.Conflict != nil {
			add(v.Conflict.Parameters.SliceID)
		}
		if v.Development != nil {
			_, plan, _ := s.confirmedDevelopmentPlan()
			if plan != nil {
				for _, batch := range plan.Batches {
					if developmentplan.BatchDependsOn(plan, v.Development.Batch.ID, batch.ID) {
						add(batch.Owner)
					}
				}
			}
		}
	}
	if sourceWriter(input.Handler) || input.Handler == definition.HandlerQAExecution || input.Handler == definition.HandlerRepairVerify {
		if wave := s.validationWave(v.Binding.WaveID); wave != nil {
			for _, slice := range wave.IntegratedSlices {
				add(slice)
			}
		}
	}
	slices.Sort(selected)
	return selected
}

// WorkerSourceReceipt is the slice receipt whose delivery the input's work
// reads: the one it merges, or the one that its content holds.
func (s *State) WorkerSourceReceipt(input WorkerInput, slice string) (SliceReceipt, bool) {
	v := input.Validation
	if v.Conflict != nil && v.Conflict.Parameters.SliceID == slice {
		return s.sliceReceipt(v.Conflict.Parameters.ChildReceiptDigest)
	}
	content := s.mainlineTip().evidence.Identity
	if wave := s.validationWave(v.Binding.WaveID); wave != nil {
		content = wave.Candidate.Identity
	}
	return s.sliceReceipt(s.mergedDeliveries(content)[slice])
}

// SliceWorkerSources reads the source wave of an original child checkpoint;
// the parent separately verifies that checkpoint's current qualification.
func (s *State) SliceWorkerSources(receipt SliceReceipt, calls bool, cd *definition.CompiledDefinition) ([]WorkerSourceRef, []WorkerCheckResult, error) {
	known := s.SliceReceipt != nil && s.SliceReceipt.Digest == receipt.Digest || slices.ContainsFunc(s.SliceReceiptHistory, func(prior SliceReceipt) bool { return prior.Digest == receipt.Digest })
	if receipt.Receipt.ChildRunID != s.RunID || receipt.verify() != nil || !known {
		return nil, nil, validationError("child source has no original checkpoint receipt")
	}
	wave := s.validationWave(receipt.Receipt.Validation.WaveID)
	if wave == nil || wave.Candidate != receipt.Receipt.Validation.Candidate {
		return nil, nil, validationError("child source differs from the checkpoint candidate")
	}
	handler := definition.HandlerQAExecution
	var gate *GateInput
	if calls {
		handler, gate = definition.HandlerGate, &GateInput{Candidate: wave.Candidate}
		if final, ok := s.finalGateCandidate(wave, false); ok {
			gate.applyView(final)
		}
	}
	refs, checks := s.workerSources(WorkerInput{Handler: handler, Validation: &ValidationInput{Binding: WorkBinding{WaveID: wave.ID}, Gate: gate}}, cd)
	return refs, checks, nil
}

func (s *State) workerSources(input WorkerInput, cd *definition.CompiledDefinition) ([]WorkerSourceRef, []WorkerCheckResult) {
	grants := map[TaskKey]bool{input.Pending.Task: sourceWriter(input.Handler)}
	results := map[string]WorkerResult{}
	var addResult func(WorkerResult, bool)
	addResult = func(result WorkerResult, calls bool) {
		if _, exists := results[result.ActionID]; exists || result.Validation == nil {
			return
		}
		results[result.ActionID] = result
		task := result.Validation.Binding.Task
		grants[task] = grants[task] || calls && sourceWriter(s.validationRole(task, cd))
		if calls {
			dependency := s.developmentInput(task, cd)
			if work := s.repairMember(task); work != nil {
				dependency = s.repairDevelopmentInput(*work)
			}
			if dependency != nil {
				for _, prior := range dependency.Dependencies {
					addResult(prior, true)
				}
			}
		}
	}
	addTask := func(task TaskKey, calls bool) {
		if result := s.developmentResultRecord(task); result != nil {
			addResult(*result, calls)
		}
	}
	v := input.Validation
	if v != nil {
		writer := sourceWriter(input.Handler)
		if writer && v.Development != nil {
			for _, result := range v.Development.Dependencies {
				addResult(result, true)
			}
		}
		if writer && v.Repair != nil {
			for _, result := range v.Repair.MemberResults {
				addResult(result, true)
			}
			for _, work := range s.repairWork() {
				if work.task == input.Pending.Task {
					for _, task := range work.wave.SourceTasks {
						addTask(task, true)
					}
				}
			}
		}
		if input.Handler == definition.HandlerGate || input.Handler == definition.HandlerQAExecution || input.Handler == definition.HandlerRepairVerify {
			calls := input.Handler == definition.HandlerGate
			if work, _, ok := s.repairGateMember(input.Pending.Task, s.repairWork()); ok {
				addTask(work.task, calls)
			} else if wave := s.validationWave(v.Binding.WaveID); wave != nil {
				for _, task := range wave.SourceTasks {
					if target := wave.Targets[input.Pending.Task.String()]; calls && target != nil && target.BatchID != "" {
						result := s.developmentResultRecord(task)
						if result == nil || result.Validation.Binding.BatchID != target.BatchID {
							continue
						}
					}
					addTask(task, calls)
				}
			}
			if input.Handler == definition.HandlerRepairVerify && v.Repair != nil {
				for _, result := range v.Repair.MemberResults {
					addResult(result, false)
				}
			}
		}
		if input.Handler == definition.HandlerValidationObservation && v.Observation != nil {
			for _, impact := range v.Observation.GateImpacts {
				addResult(impact.Evidence, false)
			}
		}
	}
	var refs []WorkerSourceRef
	for _, attempt := range s.Attempts {
		calls, allowed := grants[attempt.Task]
		if !allowed {
			continue
		}
		anchor, exists := s.Tasks[attempt.Task]
		if !exists || anchor.Generation != attempt.Generation && !s.validationWorkCarryAuthorized(attempt.ActionID, attempt.Task) {
			continue
		}
		if attempt.Work != nil && s.Validation != nil && (attempt.Work.Generation != s.Validation.Generation || attempt.Work.RequirementRevision != s.Validation.RequirementRevision) && !s.validationWorkCarryAuthorized(attempt.ActionID, attempt.Task) {
			continue
		}
		for _, execution := range attempt.Executions {
			if execution.RequestDigest != "" && execution.Directory != "" && execution.Reference.Provider != "" {
				refs = append(refs, WorkerSourceRef{Execution: ExecutionRef{RunID: s.RunID, Task: attempt.Task, Generation: attempt.Generation, AttemptID: attempt.ID, ExecutionID: execution.ID}, Directory: execution.Directory, RequestDigest: execution.RequestDigest, Reference: execution.Reference, ToolCalls: calls})
			}
		}
	}
	slices.SortFunc(refs, func(a, b WorkerSourceRef) int {
		if n := cmp.Compare(s.DispatchIssueRevisions[s.Attempts[a.Execution.AttemptID].ActionID], s.DispatchIssueRevisions[s.Attempts[b.Execution.AttemptID].ActionID]); n != 0 {
			return n
		}
		if n := cmp.Compare(a.Execution.AttemptID, b.Execution.AttemptID); n != 0 {
			return n
		}
		aAttempt := s.Attempts[a.Execution.AttemptID]
		return cmp.Compare(slices.IndexFunc(aAttempt.Executions, func(e Execution) bool { return e.ID == a.Execution.ExecutionID }), slices.IndexFunc(aAttempt.Executions, func(e Execution) bool { return e.ID == b.Execution.ExecutionID }))
	})
	var checks []WorkerCheckResult
	if sourceWriter(input.Handler) || input.Handler == definition.HandlerGate {
		if result := s.developmentEditResult(input.Pending.Task); result != nil {
			results[result.ActionID] = *result
		}
		actions := make([]string, 0, len(results))
		for action := range results {
			actions = append(actions, action)
		}
		slices.Sort(actions)
		for _, action := range actions {
			var source *CandidateEvidence
			if v != nil && v.Gate != nil {
				proof, ok := s.editSourceProof(action)
				if !ok || !v.Gate.includesCheckSource(proof) {
					continue
				}
				source = &proof
			}
			for _, check := range s.editChecks(results[action]) {
				if fact, ok := s.checkReceipt(action, check.ID, source); ok {
					result := WorkerCheckResult{Check: check, Evidence: fact.Evidence}
					if ruling := s.deferredRuling(fact.Parameters); ruling != nil && !fact.Evidence.Succeeded() {
						result.Deferred = ruling.Reason
					}
					checks = append(checks, result)
				}
			}
		}
	}
	return refs, checks
}
