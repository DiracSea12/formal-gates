package workflow

import (
	"fmt"
	"slices"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
)

// settleFrontierSteps executes eligible transaction-local handlers and settles
// external boundaries from their durable facts. CompleteStep owns completion,
// version binding and dependency order.
func (s *State) settleFrontierSteps(compiled *definition.CompiledDefinition, bindings map[definition.HandlerID]InternalStep) error {
	// Business completion is frozen by the same control facts used by write
	// admission. Control requests and signed external effects retain their own
	// reconciliation paths; they do not authorize ordinary frontier execution.
	if s.requirementChangePending() || s.abortRequested() {
		return nil
	}
	for pass := 0; pass < len(compiled.Steps); pass++ {
		progressed := false
		var view *PlanningState
		completedSet := make(map[definition.StepID]bool, len(s.Completed))
		for _, id := range s.Completed {
			completedSet[id] = true
		}
		for i := range compiled.Steps {
			step := &compiled.Steps[i]
			if completedSet[step.Header.ID] {
				continue
			}
			if len(step.Header.Dependencies) != 0 && view == nil {
				current := s.decisionView(compiled)
				view = &current
			}
			if !dependenciesSatisfied(step, compiled, view) {
				continue
			}
			settle := false
			switch payload := step.Payload.(type) {
			case definition.CompiledHostActionStep:
				if step.Header.ID == "children.workspace" {
					settle = s.creationStepSettled(step.Header.ID)
				} else if payload.Operation == "op.workspace" || payload.Operation == "op.cleanup" || payload.Operation == "op.check" {
					settle = s.DeliveryComplete(compiled) && (payload.Operation != "op.cleanup" || s.SliceChild != nil || s.ResourcesCleaned())
				} else if payload.Operation == "op.candidate" {
					continue
				}
				if !nativeOperation(payload.Operation) {
					settle = s.hasSettledHostActionForStep(step.Header.ID)
				}
			case definition.CompiledLocalStep:
				binding := bindings[internalStepHandler(*step)]
				var err error
				settle, err = binding.Run(s, *step)
				view = nil
				if err != nil {
					return fmt.Errorf("protocol: execute step %s: %w", step.Header.ID, err)
				}
			case definition.CompiledAgentStep:
				if node := flowStepNode(*step); node != "" && node != "repair" && !s.FlowNodeEnabled(node) {
					settle = true
				} else if payload.Handler == definition.HandlerDevelopmentPlan {
					settle = s.readinessPreparationReady()
				} else if validationHandler(*step) != "" {
					settle = s.DeliveryComplete(compiled)
				} else {
					settle = s.carrierLatched(payload)
				}
			default:
				return fmt.Errorf("protocol: settle: unknown compiled payload %T", step.Payload)
			}
			if !settle {
				continue
			}
			if err := s.CompleteStep(step.Header.ID, compiled); err != nil {
				return fmt.Errorf("protocol: settle step %s: %w", step.Header.ID, err)
			}
			if view != nil {
				view.Completed = s.Completed
			}
			completedSet[step.Header.ID] = true
			progressed = true
		}
		if !progressed {
			break
		}
	}
	return nil
}

// carrierLatched 报告载体步（携带账本审查系列标记的 agent 步）的完成条
// 件：所属系列首过闩已置位（首次 effective PASS 的同一事务内由内核
// refresh 写入）。闩单调：置位后纠正/重走只改 effective 投影，不回退步
// 完成。child 不自行跑审查轮，其载体步的完成事实来自继承结论（判据与
// effectivePass 的 child 分支同构：inheritedReviewPass）。
func (s *State) carrierLatched(payload definition.CompiledAgentStep) bool {
	series, ok := s.ReviewSeries.Series(review.Action(payload.ReviewSeries))
	if !ok {
		return false
	}
	if s.SliceChild != nil {
		return s.inheritedReviewPass(series)
	}
	return series.FirstPass
}

// passResultCompletesStep 报告一条入账 PASS 结果是否完成其步骤：非载体
// agent 步直接完成；载体步完成 ⟺ 所属系列首过闩——语义 FAIL 的证据不置
// 闩，载体步保持开放等待下一轮。已完成的步幂等跳过（后续轮次的 PASS 不
// 重复完成）。
func (s *State) passResultCompletesStep(stepID definition.StepID, seriesOf func(definition.StepID) review.Action) bool {
	if s.stepCompleted(stepID) {
		return false
	}
	series, ok := s.ReviewSeries.Series(seriesOf(stepID))
	if !ok {
		return true
	}
	return series.FirstPass
}

func (s *State) nextHostActionStep(compiled *definition.CompiledDefinition, operation definition.OperationID) definition.StepID {
	return s.nextUnboundStep(compiled, func(step *definition.CompiledStep) bool {
		payload, ok := step.Payload.(definition.CompiledHostActionStep)
		return ok && payload.Operation == operation && !s.hostActionStepBound(step.Header.ID, payload.Operation != "op.candidate" && !nativeOperation(payload.Operation))
	})
}

func (s *State) nextUnboundStep(compiled *definition.CompiledDefinition, accepts func(*definition.CompiledStep) bool) definition.StepID {
	var view *PlanningState
	for i := range compiled.Steps {
		step := &compiled.Steps[i]
		if s.stepCompleted(step.Header.ID) || !accepts(step) {
			continue
		}
		if len(step.Header.Dependencies) != 0 && view == nil {
			current := s.decisionView(compiled)
			view = &current
		}
		if dependenciesSatisfied(step, compiled, view) {
			return step.Header.ID
		}
	}
	return ""
}

func (s *State) hostActionStepBound(stepID definition.StepID, includeReceipts bool) bool {
	for _, intent := range s.PendingHostActions {
		if intent.Step == stepID {
			return true
		}
	}
	for _, receipt := range s.HostActionReceipts {
		if includeReceipts && receipt.Step == stepID {
			return true
		}
	}
	return false
}

func (s *State) hasSettledHostActionForStep(stepID definition.StepID) bool {
	for _, receipt := range s.HostActionReceipts {
		if receipt.Step == stepID && receipt.Status == HostActionStatusExecuted {
			return true
		}
	}
	return false
}

func (s *State) stepCompleted(stepID definition.StepID) bool {
	return slices.Contains(s.Completed, stepID)
}

func dependenciesSatisfied(step *definition.CompiledStep, compiled *definition.CompiledDefinition, view *PlanningState) bool {
	for _, dep := range step.Header.Dependencies {
		if !view.StepSatisfied(dep, compiled) {
			return false
		}
	}
	return true
}
