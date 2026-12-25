// Package contracttests verifies engine contracts with independent fixtures.
// Tests cover authoring, compilation, state transitions and durable protocols.
package contracttests

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
)

// 夹具覆盖 Local、HostAction、Agent 以及依赖顺序。
const fxDefVersion = definition.DefinitionVersion("1")

// fxOrdinals 是按 (nodeID, stepID) 选点的确定性 Kahn 拓扑序。
var fxOrdinals = map[string]int{
	"s.parse": 0, "s.dispatch": 1, "s.review": 2, "s.cost": 3,
}

var fxOrderedIDs = []string{"s.parse", "s.dispatch", "s.review", "s.cost"}

func fxHeader(id, node string, deps ...string) definition.Header {
	ds := make([]definition.StepID, 0, len(deps))
	for _, d := range deps {
		ds = append(ds, definition.StepID(d))
	}
	return definition.Header{
		ID: definition.StepID(id), NodeID: definition.NodeID(node),
		Dependencies: ds, DefinitionVersion: fxDefVersion,
	}
}

// fxIO 构造夹具的 typed input/output codec 引用。
func fxIO() definition.IO {
	return definition.IO{InputCodec: "c.in", OutputCodec: "c.out"}
}

// mk*Step 系列是夹具用的 constructor 薄包装：失败即 Fatal（夹具步骤都应是
// 合法定义）。
func mkLocalStep(t *testing.T, h definition.Header, io definition.IO, spec definition.LocalSpec) definition.LocalStep {
	t.Helper()
	s, err := definition.NewLocalStep(h, io, spec)
	if err != nil {
		t.Fatalf("fixture NewLocalStep: %v", err)
	}
	return s
}

func mkHostActionStep(t *testing.T, h definition.Header, io definition.IO, spec definition.HostActionSpec) definition.HostActionStep {
	t.Helper()
	s, err := definition.NewHostActionStep(h, io, spec)
	if err != nil {
		t.Fatalf("fixture NewHostActionStep: %v", err)
	}
	return s
}

func mkAgentStep(t *testing.T, h definition.Header, io definition.IO, spec definition.AgentSpec) definition.AgentStep {
	t.Helper()
	s, err := definition.NewAgentStep(h, io, spec)
	if err != nil {
		t.Fatalf("fixture NewAgentStep: %v", err)
	}
	return s
}

func fxParse(t *testing.T) definition.LocalStep {
	t.Helper()
	return mkLocalStep(t, fxHeader("s.parse", "n0"), fxIO(),
		definition.LocalSpec{Handler: "h.s.parse"})
}

func fxDispatch(t *testing.T) definition.HostActionStep {
	t.Helper()
	return mkHostActionStep(t, fxHeader("s.dispatch", "n1", "s.parse"), fxIO(),
		definition.HostActionSpec{
			Handler: "h.s.dispatch", Boundary: definition.BoundaryExternalCapability,
			Operation: "op.x", Schema: "schema.x", Timeout: 5 * time.Second,
		})
}

func fxReview(t *testing.T) definition.AgentStep {
	t.Helper()
	io := fxIO()
	io.Postconditions = []definition.PredicateRef{{ID: "pred.done"}}
	return mkAgentStep(t, fxHeader("s.review", "n1", "s.parse"), io,
		definition.AgentSpec{
			Handler: "h.s.review", Reason: definition.ReasonSemanticJudgment, Timeout: time.Minute,
		})
}

func fxCost(t *testing.T) definition.LocalStep {
	t.Helper()
	return mkLocalStep(t, fxHeader("s.cost", "n3", "s.dispatch", "s.review"),
		fxIO(), definition.LocalSpec{
			Handler: "h.s.cost", Retry: &definition.RetryPolicy{MaxAttempts: 2},
		})
}

func fxAllSteps(t *testing.T) []definition.Step {
	t.Helper()
	return []definition.Step{
		fxParse(t), fxDispatch(t), fxReview(t), fxCost(t),
	}
}

func fxDefinition(t *testing.T, steps ...definition.Step) *definition.Definition {
	t.Helper()
	if len(steps) == 0 {
		steps = fxAllSteps(t)
	}
	return &definition.Definition{Version: fxDefVersion, EntryNode: "n0", Steps: steps}
}

// fxRegistry 注册夹具定义引用的全部封闭 ID。
func fxRegistry(t *testing.T) *definition.Registry {
	t.Helper()
	return fxRegistryBase(t, false)
}

// fxRegistryExtra 在夹具注册之上追加额外（未被夹具定义引用）的注册，
// 供 digest 敏感性/止损用例替换字段值。
func fxRegistryExtra(t *testing.T) *definition.Registry {
	t.Helper()
	return fxRegistryBase(t, true)
}

func fxRegistryBase(t *testing.T, extras bool, skip ...string) *definition.Registry {
	t.Helper()
	reg := definition.NewRegistry()
	handlers := []struct {
		id     definition.HandlerID
		runner definition.RunnerKind
	}{
		{"h.s.parse", definition.RunnerEngineLocal},
		{"h.s.dispatch", definition.RunnerHostAdapter},
		{"h.s.review", definition.RunnerAgentWorker},
		{"h.s.cost", definition.RunnerEngineLocal},
	}
	if extras {
		handlers = append(handlers,
			struct {
				id     definition.HandlerID
				runner definition.RunnerKind
			}{"h.alt", definition.RunnerEngineLocal},
			struct {
				id     definition.HandlerID
				runner definition.RunnerKind
			}{"h.newbiz", definition.RunnerEngineLocal})
	}
	for _, h := range handlers {
		if slices.Contains(skip, string(h.id)) {
			continue
		}
		if err := reg.RegisterHandler(h.id, h.runner); err != nil {
			t.Fatalf("fixture registry: %v", err)
		}
	}
	registryMisc(t, reg, extras, skip...)
	return reg
}

func registryMisc(t *testing.T, reg *definition.Registry, extras bool, skip ...string) {
	t.Helper()
	codecs := []definition.CodecID{"c.in", "c.out"}
	if extras {
		codecs = append(codecs, "c.alt")
	}
	for _, id := range codecs {
		if slices.Contains(skip, string(id)) {
			continue
		}
		if err := reg.RegisterCodec(id); err != nil {
			t.Fatal(err)
		}
	}
	preds := []definition.PredicateID{"pred.done"}
	if extras {
		preds = append(preds, "pred.alt")
	}
	for _, id := range preds {
		if slices.Contains(skip, string(id)) {
			continue
		}
		if err := reg.RegisterPredicate(id); err != nil {
			t.Fatal(err)
		}
	}
	schemas := []definition.SchemaID{"schema.x"}
	if extras {
		schemas = append(schemas, "schema.alt")
	}
	for _, id := range schemas {
		if slices.Contains(skip, string(id)) {
			continue
		}
		if err := reg.RegisterSchema(id); err != nil {
			t.Fatal(err)
		}
	}
	ops := []definition.OperationID{"op.x"}
	if extras {
		ops = append(ops, "op.alt")
	}
	for _, id := range ops {
		if slices.Contains(skip, string(id)) {
			continue
		}
		if err := reg.RegisterOperation(id); err != nil {
			t.Fatal(err)
		}
	}

}

// fxRegistryWithout 返回缺少 skip 中列出 ID 的夹具 registry（模拟未注册）。
func fxRegistryWithout(t *testing.T, skip ...string) *definition.Registry {
	t.Helper()
	return fxRegistryBase(t, false, skip...)
}

func fxCompile(t *testing.T, def *definition.Definition, reg *definition.Registry) *definition.CompiledDefinition {
	t.Helper()
	cd, err := definition.Compile(def, reg)
	if err != nil {
		t.Fatalf("fixture compile: %v", err)
	}
	return cd
}

// stepID 返回任一夹具变体的步骤 ID。
func stepID(s definition.Step) string {
	switch v := s.(type) {
	case definition.LocalStep:
		return string(v.Header.ID)
	case definition.HostActionStep:
		return string(v.Header.ID)
	case definition.AgentStep:
		return string(v.Header.ID)
	}
	return "?"
}

// withStep 用 repl 替换 steps 中同 ID 的步骤（顺序无关紧要：assembly 顺序不进入产物）。
func withStep(steps []definition.Step, id string, repl definition.Step) []definition.Step {
	out := make([]definition.Step, 0, len(steps))
	for _, s := range steps {
		if stepID(s) != id {
			out = append(out, s)
		}
	}
	return append(out, repl)
}

func withoutStep(steps []definition.Step, id string) []definition.Step {
	out := make([]definition.Step, 0, len(steps))
	for _, s := range steps {
		if stepID(s) != id {
			out = append(out, s)
		}
	}
	return out
}

// wantCompileErr 断言 err 是 *compiler.Error、Class 符合且消息包含全部 substr。
func wantCompileErr(t *testing.T, err error, class definition.FailureClass, substr ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected compiler error, got nil")
	}
	var ce *definition.Error
	if !errors.As(err, &ce) {
		t.Fatalf("error %v (%T) is not *definition.Error", err, err)
	}
	if ce.Class != class {
		t.Fatalf("error class = %s, want %s (msg %q)", ce.Class, class, ce.Msg)
	}
	for _, s := range substr {
		if !strings.Contains(ce.Msg, s) {
			t.Fatalf("error msg %q missing substring %q", ce.Msg, s)
		}
	}
}

func wantErrContaining(t *testing.T, err error, substr ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	for _, s := range substr {
		if !strings.Contains(err.Error(), s) {
			t.Fatalf("error %q missing substring %q", err.Error(), s)
		}
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(filepath.Join(wd, "..", "..", ".."))
}

func readCheckedInArtifact(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), "definitions", "workflow.json"))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// findStep 在编译产物中按 ID 定位步骤。
func findStep(t *testing.T, cd *definition.CompiledDefinition, id string) *definition.CompiledStep {
	t.Helper()
	for i := range cd.Steps {
		if string(cd.Steps[i].Header.ID) == id {
			return &cd.Steps[i]
		}
	}
	t.Fatalf("step %q not found in compiled definition", id)
	return nil
}

// tamperArtifact 把制品字节经 map 修改后重新序列化（保持信封常量，除非用例
// 刻意改写），用于 Decode 严格性用例。
func tamperArtifact(t *testing.T, data []byte, mut func(m map[string]any)) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("tamper: unmarshal: %v", err)
	}
	mut(m)
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("tamper: marshal: %v", err)
	}
	return out
}
