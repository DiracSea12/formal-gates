// sequence_acceptance_test.go 覆盖 step 乱序/遗漏/重复判据，
// 用 testkit/workflow 的七步骤、三变体协议图编译产物驱动
// State.CompleteStep——合法完成序列 golden + 三类非法序列全拒 + 对 golden
// 每个前缀的穷举走查（每个未满足依赖的步骤、每个已完成步骤、每个未知步骤
// 在每个前缀上都必须被拒，且拒绝不得改变状态）。
package acceptance_test

import (
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	testWorkflow "formal-gates/internal/engine/testkit/workflow"
	"formal-gates/internal/engine/workflow"
)

// workflowGoldenOrder 是一个合法完成序列（拓扑序；sibling 先后任意，此处
// 取合法的拓扑顺序）：parse → slice → transport → join → review → readiness → cost。
var workflowGoldenOrder = []string{
	"entry.parse", "fan.slice", "fan.transport", "fan.join",
	"review.worker", "review.readiness", "report.cost",
}

func newRunState(t *testing.T, cd *definition.CompiledDefinition) *workflow.PlanningState {
	t.Helper()
	s, err := workflow.NewPlanningState(cd.Version, workflow.PhaseDevelopmentParallel)
	if err != nil {
		t.Fatalf("new state: %v", err)
	}
	return s
}

// replay 重放 golden 的前 k 步，返回独立状态（穷举走查的每个探针都在
// 干净状态上执行，探针之间互不污染）。
func replay(t *testing.T, cd *definition.CompiledDefinition, k int) *workflow.PlanningState {
	t.Helper()
	s := newRunState(t, cd)
	for _, id := range workflowGoldenOrder[:k] {
		if err := s.CompleteStep(definition.StepID(id), cd); err != nil {
			t.Fatalf("replay %q: %v", id, err)
		}
	}
	return s
}

// TestAcceptanceLegalCompletionSequenceGolden：golden 序列逐步合法完成；全部
// 完成后 Decide 投影 COMPLETE、frontier 清空。
func TestAcceptanceLegalCompletionSequenceGolden(t *testing.T) {
	t.Parallel()
	cd, _, _ := compileWorkflow(t, testWorkflow.Workflow(), workflowRegistry(t))
	s := newRunState(t, cd)
	for i, id := range workflowGoldenOrder {
		if err := s.CompleteStep(definition.StepID(id), cd); err != nil {
			t.Fatalf("step %d %q: %v", i, id, err)
		}
		if len(s.Completed) != i+1 {
			t.Fatalf("after %q: completed = %d, want %d", id, len(s.Completed), i+1)
		}
	}
	plan, err := workflow.Decide(s, workflow.Facts{}, cd)
	if err != nil {
		t.Fatalf("decide at terminal state: %v", err)
	}
	if plan.Next.Kind != workflow.KindComplete {
		t.Fatalf("next kind = %s, want COMPLETE after all steps done", plan.Next.Kind)
	}
	if len(plan.Frontier) != 0 {
		t.Fatalf("frontier after completion = %v, want empty", plan.Frontier)
	}
}

// TestAcceptanceIllegalCompletionSequencesRejected：三类非法序列全拒。
func TestAcceptanceIllegalCompletionSequencesRejected(t *testing.T) {
	t.Parallel()
	cd, _, _ := compileWorkflow(t, testWorkflow.Workflow(), workflowRegistry(t))

	t.Run("out-of-order", func(t *testing.T) {
		s := newRunState(t, cd)
		err := s.CompleteStep("fan.slice", cd)
		wantErr(t, err, `dependency "entry.parse" not completed (out-of-order or skipped)`)
		if len(s.Completed) != 0 {
			t.Fatalf("rejected completion mutated state: %v", s.Completed)
		}
	})

	t.Run("skipped dependency", func(t *testing.T) {
		// 只完成入口和一条支路，缺另一条支路时 fan.join 必须被拒。
		s := replay(t, cd, 2)
		err := s.CompleteStep("fan.join", cd)
		wantErr(t, err, `dependency "fan.transport" not completed`)
		if len(s.Completed) != 2 {
			t.Fatalf("rejected completion mutated state: %d completed", len(s.Completed))
		}
	})

	t.Run("duplicate", func(t *testing.T) {
		s := replay(t, cd, 1)
		err := s.CompleteStep("entry.parse", cd)
		wantErr(t, err, `already completed (duplicate)`)
		if len(s.Completed) != 1 {
			t.Fatalf("rejected completion mutated state: %d completed", len(s.Completed))
		}
	})

	// 穷举走查：golden 每个前缀 k 上，对定义中每一步骤探针一次——
	//   - 已完成 → 重复拒绝；
	//   - 依赖未全满足 → 乱序/遗漏拒绝（错误点名缺失依赖）；
	//   - 其余（依赖满足且未完成）→ 必须可完成；
	// 未知步骤在每个前缀上恒拒；所有拒绝都不改变状态。
	t.Run("exhaustive walk over golden prefixes", func(t *testing.T) {
		deps := map[definition.StepID][]definition.StepID{}
		for _, cs := range cd.Steps {
			deps[cs.Header.ID] = cs.Header.Dependencies
		}
		for k := 0; k < len(workflowGoldenOrder); k++ {
			done := map[definition.StepID]bool{}
			for _, id := range workflowGoldenOrder[:k] {
				done[definition.StepID(id)] = true
			}
			for _, cs := range cd.Steps {
				sid := cs.Header.ID
				s := replay(t, cd, k)
				err := s.CompleteStep(sid, cd)
				if done[sid] {
					if err == nil || !strings.Contains(err.Error(), "duplicate") {
						t.Fatalf("prefix %d: re-complete %q err = %v, want duplicate rejection", k, sid, err)
					}
				} else {
					var missing []string
					for _, dep := range deps[sid] {
						if !done[dep] {
							missing = append(missing, string(dep))
						}
					}
					if len(missing) > 0 {
						if err == nil {
							t.Fatalf("prefix %d: %q completed with unmet deps %v", k, sid, missing)
						}
						// CompleteStep 点名第一个未满足依赖（依赖集合有序）；
						// 断言错误至少命中缺失依赖之一且归类乱序/遗漏。
						named := false
						for _, dep := range missing {
							if strings.Contains(err.Error(), dep) {
								named = true
							}
						}
						if !named || !strings.Contains(err.Error(), "out-of-order") {
							t.Fatalf("prefix %d: %q rejection %q must name a missing dependency of %v as out-of-order", k, sid, err, missing)
						}
					} else if err != nil {
						t.Fatalf("prefix %d: dep-satisfied %q rejected: %v", k, sid, err)
					}
				}
				if err != nil && len(s.Completed) != k {
					t.Fatalf("prefix %d: rejected probe on %q changed state (%d -> %d)", k, sid, k, len(s.Completed))
				}
			}
			// 未知步骤在前缀 k 上恒拒。
			s := replay(t, cd, k)
			wantErr(t, s.CompleteStep("no.such.step", cd), "not in definition")
			if len(s.Completed) != k {
				t.Fatalf("prefix %d: unknown-step probe changed state", k)
			}
		}
	})
}
