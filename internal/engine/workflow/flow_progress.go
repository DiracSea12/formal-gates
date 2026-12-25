package workflow

import (
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
)

// FlowProgress is the read-only flow-structure projection the panel renders:
// the current proposal or confirmed plan's batches, their task status, and which
// slice children have actually entered the mainline. All facts come from the
// loaded engine state; nothing here is inferred or persisted.
type FlowProgress struct {
	// PlanConfirmed alone identifies execution authorization. PlanRevision is
	// only a display identity for the route's structure.
	PlanConfirmed        bool                       `json:"planConfirmed"`
	PlanSource           string                     `json:"planSource,omitempty"`
	PlanRevision         string                     `json:"planRevision,omitempty"`
	RouteChanges         []string                   `json:"routeChanges,omitempty"`
	DevelopmentBatches   []DevelopmentBatchProgress `json:"developmentBatches,omitempty"`
	EnteredMainlineSlice []string                   `json:"enteredMainlineSlices,omitempty"`
}

// DevelopmentBatchProgress is one batch of the confirmed plan. Required is
// false for batches the engine does not require under this run's merge
// ownership; their Status stays empty and the owning slice child's own run
// supplies its progress instead.
type DevelopmentBatchProgress struct {
	Gate    *DevelopmentGateProgress `json:"gate,omitempty"`
	Segment int                      `json:"segment,omitempty"`
	developmentplan.DevelopmentBatch
	OwnerDisplayName string     `json:"ownerDisplayName"`
	ParallelWith     []string   `json:"parallelWith,omitempty"`
	Checkpoint       int        `json:"checkpoint,omitempty"`
	Required         bool       `json:"required"`
	Status           TaskStatus `json:"status,omitempty"`
	Running          bool       `json:"running"`
	WaitingReason    string     `json:"waitingReason,omitempty"`
}

// DevelopmentGateProgress is derived from the selected ordinary gates and
// their original batch/candidate duties; it carries no control authority.
type DevelopmentGateProgress struct {
	Status       string   `json:"status"`
	Selected     []string `json:"selected"`
	Candidate    string   `json:"candidate,omitempty"`
	SourceAction string   `json:"sourceAction,omitempty"`
}

func (s *State) developmentGateProgress(task TaskKey, batch developmentplan.DevelopmentBatch) *DevelopmentGateProgress {
	progress := &DevelopmentGateProgress{Status: "QUEUED", Selected: s.developmentGates()}
	if batch.Spike {
		progress.Status = "NOT_APPLICABLE"
	} else if len(progress.Selected) == 0 {
		progress.Status = "DISABLED"
	} else if s.developmentGatesComplete(task) {
		progress.Status = "PASS"
	}
	if result, source := s.developmentResultProof(task); result != nil {
		progress.SourceAction = result.ActionID
		progress.Candidate = source.Identity
	}
	if progress.Status != "QUEUED" || s.Validation == nil {
		return progress
	}
	for i := len(s.Validation.Waves) - 1; i >= 0; i-- {
		wave := &s.Validation.Waves[i]
		if !slices.Contains(wave.SourceTasks, task) || wave.Generation != s.Validation.Generation || wave.RouteDigest != s.validationRouteDigest(s.RouteConfirmed) {
			continue
		}
		for _, target := range wave.Targets {
			if target.Kind != "GATE" || target.BatchID != "" && target.BatchID != batch.ID {
				continue
			}
			if target.Status == "FAIL" {
				progress.Status = "FAIL"
				return progress
			}
			if s.TaskStatusOf(target.Task) != TaskQueued && target.Status != "PASS" {
				progress.Status = "RUNNING"
			}
		}
		break
	}
	return progress
}

// flowProgress reads the plan and slice facts off the loaded state. Batches
// the engine does not require under this run's merge ownership are listed
// without status; a slice child's own run supplies its own progress.
func (s *State) flowProgress(cd *definition.CompiledDefinition, running map[TaskKey]bool) FlowProgress {
	progress := FlowProgress{}
	_, plan, _ := s.confirmedDevelopmentPlan()
	if plan != nil {
		progress = DevelopmentPlanFlow(plan, "confirmed")
		progress.PlanConfirmed = true
		for i, batch := range plan.Batches {
			entry := &progress.DevelopmentBatches[i]
			entry.Required = s.developmentBatchRequired(batch)
			if entry.Required {
				task := s.currentPlanTask(cd, plan, batch.ID)
				entry.Status = s.TaskStatusOf(task)
				entry.Running = running[task]
				entry.Gate = s.developmentGateProgress(task, batch)
				if entry.Status == TaskQueued && s.developmentEditResult(task) == nil {
					entry.WaitingReason = s.developmentBatchWaitingReason(plan, batch, cd)
				}
			}
		}
	} else if s.SettledPlan != nil {
		progress = DevelopmentPlanFlow(s.SettledPlan.Proposal, "proposal")
	} else if proposal := s.ReadinessProposal(); proposal != nil {
		progress = DevelopmentPlanFlow(proposal, "proposal")
		progress.RouteChanges = developmentplan.PlanChanges(s.currentPlan(), proposal)
	} else {
		progress = DevelopmentPlanFlow(s.routeDraft(), "draft")
	}
	for sliceID, childID := range s.SliceChildren {
		if s.SliceEnteredMainline(childID) {
			progress.EnteredMainlineSlice = append(progress.EnteredMainlineSlice, sliceID)
		}
	}
	slices.Sort(progress.EnteredMainlineSlice)
	return progress
}

func (s *State) developmentBatchWaitingReason(plan *developmentplan.GranularityReview, batch developmentplan.DevelopmentBatch, cd *definition.CompiledDefinition) string {
	if reason := s.childIntegrationWaitingReason(); reason != "" {
		return reason
	}
	if !s.developmentDependenciesReady(plan, batch, cd) {
		var reasons []string
		for _, dependency := range batch.DependsOn {
			prior := s.currentPlanTask(cd, plan, dependency)
			if s.developmentResult(prior) == nil {
				reasons = append(reasons, batch.ID+" 等待 "+dependency+" 完成开发与检查")
			} else if !s.developmentGatesComplete(prior) {
				reasons = append(reasons, batch.ID+" 等待 "+dependency+" 通过门")
			}
		}
		return strings.Join(reasons, "；")
	}
	allowed, _ := s.planCheckpoint(cd, plan)
	if !slices.Contains(allowed, s.currentPlanTask(cd, plan, batch.ID)) {
		var checkpoint []string
		for _, prior := range plan.Batches {
			if slices.Contains(allowed, s.currentPlanTask(cd, plan, prior.ID)) {
				checkpoint = append(checkpoint, prior.ID)
			}
		}
		return batch.ID + " 等待检查点验证（" + strings.Join(checkpoint, "、") + "）"
	}
	if !s.workspaceReady(s.currentPlanTask(cd, plan, batch.ID), cd) {
		return batch.ID + " 等待开发工作区可用"
	}
	return ""
}

func (s *State) childIntegrationWaitingReason() string {
	if !s.mergeMaster() || s.Validation == nil || s.DevelopmentSnapshot() != "" {
		return ""
	}
	var reasons []string
	merged := s.integratedSlices()
	for _, sliceID := range s.Topology.Slices {
		childID := s.SliceChildren[sliceID]
		if childID == "" {
			reasons = append(reasons, "等待工作区 "+sliceID+" 创建子运行")
			continue
		}
		receipt, accepted := s.SliceReceipts[childID]
		if !accepted || receipt.Receipt.Status != PhaseSliceReady || !s.SliceReceiptQualified(receipt) {
			reasons = append(reasons, "等待子运行 "+childID)
		} else if !slices.Contains(merged, sliceID) {
			reasons = append(reasons, "等待子运行 "+childID+" 合入")
		}
	}
	return strings.Join(reasons, "；")
}
