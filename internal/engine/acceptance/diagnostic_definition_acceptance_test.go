// 验证三种步骤类型的协议测试图：完整注册表可编码且无诊断，缺少注册时
// diagnostic 定义携带 marker，encoder 与 Decide 均拒绝该定义。
package acceptance_test

import (
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	testWorkflow "formal-gates/internal/engine/testkit/workflow"
	"formal-gates/internal/engine/workflow"
)

func TestAcceptanceDiagnosticDefinitionExecutability(t *testing.T) {
	t.Parallel()
	// executable 路径：完整 registry 编译，源级全步骤断言零诊断、无 marker。
	t.Run("fully registered test graph encodes without diagnostics", func(t *testing.T) {
		compileWorkflow(t, testWorkflow.Workflow(), workflowRegistry(t))
		dr, err := definition.CompileDiagnostic(testWorkflow.Workflow(), workflowRegistry(t))
		if err != nil {
			t.Fatalf("diagnostic compile: %v", err)
		}
		if len(dr.Diagnostics) != 0 || dr.Definition.MissingEngineAdapter {
			t.Fatalf("complete registry must yield zero diagnostics, got %+v", dr.Diagnostics)
		}
	})

	// diagnostic fixture：只在本测试持有（registry 缺 op.fan.transport 注册），
	// 正常 compile 以 BLOCKED_BUG 拒绝，diagnostic compile 产出带 marker 定义。
	t.Run("diagnostic definition rejected by encoder and decision", func(t *testing.T) {
		reg := workflowRegistry(t, "op.fan.transport")

		if _, err := definition.Compile(testWorkflow.Workflow(), reg); err == nil {
			t.Fatal("normal compile must reject the incomplete definition")
		}

		dr, err := definition.CompileDiagnostic(testWorkflow.Workflow(), reg)
		if err != nil {
			t.Fatalf("diagnostic compile must load incomplete definitions: %v", err)
		}
		if !dr.Definition.MissingEngineAdapter || len(dr.Diagnostics) != 1 {
			t.Fatalf("fixture must carry the marker and one diagnostic, got %+v", dr.Diagnostics)
		}
		want := definition.Diagnostic{Step: "fan.transport", Ref: "op.fan.transport", Want: definition.KindOperation}
		if dr.Diagnostics[0] != want {
			t.Fatalf("diagnostic = %+v, want %+v", dr.Diagnostics[0], want)
		}

		// fixture 进不了 executable 路径：canonical encoder 与决策核心都硬拒绝。
		_, err = definition.Encode(dr.Definition)
		wantErr(t, err, "MISSING_ENGINE_ADAPTER marker")
		s, err := workflow.NewPlanningState(dr.Definition.Version, workflow.PhaseDevelopmentParallel)
		if err != nil {
			t.Fatalf("new state: %v", err)
		}
		if _, err = workflow.Decide(s, workflow.Facts{}, dr.Definition); err == nil ||
			!strings.Contains(err.Error(), "MISSING_ENGINE_ADAPTER") {
			t.Fatalf("decide on marker definition err = %v, want MISSING_ENGINE_ADAPTER rejection", err)
		}
	})

	t.Run("nil definition rejected", func(t *testing.T) {
		_, err := definition.Encode(nil)
		wantErr(t, err, "nil definition")
	})
}

// 协议测试图七步的 kind/authority/runner 物化值必须与各步骤类型一致。
func TestAcceptanceProtocolGraphStepKinds(t *testing.T) {
	t.Parallel()
	cd, _, _ := compileWorkflow(t, testWorkflow.Workflow(), workflowRegistry(t))
	want := map[string]struct {
		kind definition.StepKind
		auth definition.DecisionAuthority
		run  definition.RunnerKind
	}{
		"entry.parse":      {definition.KindLocal, definition.AuthorityEngine, definition.RunnerEngineLocal},
		"review.worker":    {definition.KindAgent, definition.AuthorityAgent, definition.RunnerAgentWorker},
		"review.readiness": {definition.KindAgent, definition.AuthorityAgent, definition.RunnerAgentWorker},
		"fan.slice":        {definition.KindLocal, definition.AuthorityEngine, definition.RunnerEngineLocal},
		"fan.transport":    {definition.KindHostAction, definition.AuthorityEngine, definition.RunnerHostAdapter},
		"fan.join":         {definition.KindLocal, definition.AuthorityEngine, definition.RunnerEngineLocal},
		"report.cost":      {definition.KindLocal, definition.AuthorityEngine, definition.RunnerEngineLocal},
	}
	if len(cd.Steps) != len(want) {
		t.Fatalf("step count = %d, want %d", len(cd.Steps), len(want))
	}
	for _, cs := range cd.Steps {
		w, ok := want[string(cs.Header.ID)]
		if !ok {
			t.Fatalf("unexpected step %q", cs.Header.ID)
		}
		if cs.Header.Kind != w.kind || cs.Header.Authority != w.auth || cs.Header.Runner != w.run {
			t.Errorf("step %q kind/auth/runner = %s/%s/%s, want %s/%s/%s",
				cs.Header.ID, cs.Header.Kind, cs.Header.Authority, cs.Header.Runner, w.kind, w.auth, w.run)
		}
	}
}
