package workflow

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	testWorkflow "formal-gates/internal/engine/testkit/workflow"
)

// testProvider 是 fake host 的 provider 身份（run 绑定）。
const testProvider = "fake-host"

// newTestEngine 在隔离临时目录构造引擎（绑定 checked-in 定义与注册表、
// 容量 4；无外部事实依赖——指纹为空观察的确定 digest），返回引擎与其
// 状态目录。
func newTestEngine(t *testing.T) (*fixtureEngine, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := persistence.NewStore(dir, persistence.Config{PackageDigest: "sha256:test-package"})
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	engine, err := newFixtureEngine(store, Config{InternalSteps: fixtureInternalSteps(),
		Definition: compiledWorkflow(t), Registry: testWorkflow.Registry(), Capacity: 4,
	})
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	return engine, dir
}

// stateBytesOf 读取落盘的 state.json 原始字节（零状态变化断言用）。
func stateBytesOf(t *testing.T, dir string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}
	return data
}

// mustStore 在既有目录上重开持久 Store（重启语义）。
func mustStore(t *testing.T, dir string) *persistence.Store {
	t.Helper()
	store, err := persistence.NewStore(dir, persistence.Config{PackageDigest: "sha256:test-package"})
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	return store
}

// compiledWorkflow 编译 checked-in 定义（签发链路复用全套派生）。
func compiledWorkflow(t *testing.T) *definition.CompiledDefinition {
	t.Helper()
	cd, err := definition.Compile(testWorkflow.Workflow(), testWorkflow.Registry())
	if err != nil {
		t.Fatalf("compile workflow: %v", err)
	}
	return cd
}

// preparedEngine 构造已初始化、entry 两步已完成的引擎，并返回 review
// worker 的 Ready 计划（issue 测试的标准起点）。phase 从 INTAKE_REGISTERED
// 起步：提交边界的 phase-账本一致性校验会拒绝账本无法证明的更晚 phase。
func preparedEngine(t *testing.T) (*fixtureEngine, string, *Plan, *definition.CompiledDefinition) {
	t.Helper()
	engine, dir := newTestEngine(t)
	cd := compiledWorkflow(t)
	view, err := NewPlanningState(testWorkflow.Version, PhaseIntakeRegistered)
	if err != nil {
		t.Fatalf("new view: %v", err)
	}
	for _, step := range []definition.StepID{"entry.parse"} {
		if err := view.CompleteStep(step, cd); err != nil {
			t.Fatalf("complete %s: %v", step, err)
		}
	}
	if err := engine.InitWithMetadata(view, testProvider, fixtureObservation{}, "", nil, "", "", nil); err != nil {
		t.Fatalf("init: %v", err)
	}
	plan, _, err := engine.Plan(fixtureObservation{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if plan.Next.Kind != KindReady {
		t.Fatalf("plan kind = %s, want READY", plan.Next.Kind)
	}
	return engine, dir, plan, cd
}

// reviewTaskKey 是 checked-in 定义的 agent 任务键（review/review.worker）。
func reviewTaskKey() TaskKey {
	return TaskKey{Node: "review", Step: "review.worker"}
}

// TestInitLoadLifecycle：初始化落盘 revision 1；重复初始化与未初始化
// 读取可区分拒绝；重复初始化零状态变化。
func TestInitLoadLifecycle(t *testing.T) {
	t.Parallel()
	engine, dir := newTestEngine(t)
	if _, err := engine.Load(); err == nil {
		t.Fatal("load before init accepted")
	} else if code := rejectionCode(t, err); code != CodeNotInitialized {
		t.Fatalf("load before init code = %q", code)
	}
	view, err := NewPlanningState("3", PhaseIntakeRegistered)
	if err != nil {
		t.Fatalf("new view: %v", err)
	}
	if err := engine.InitWithMetadata(view, testProvider, fixtureObservation{}, "", nil, "", "", nil); err != nil {
		t.Fatalf("init: %v", err)
	}
	snap, err := engine.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if snap.Revision != 1 {
		t.Fatalf("initial revision = %d, want 1", snap.Revision)
	}
	if snap.State.Phase != PhaseIntakeRegistered || string(snap.State.DefinitionVersion) != "3" {
		t.Fatalf("view not persisted: %+v", snap.State.PlanningState)
	}
	before := stateBytesOf(t, dir)
	if err := engine.InitWithMetadata(view, testProvider, fixtureObservation{}, "", nil, "", "", nil); err == nil {
		t.Fatal("re-init accepted")
	} else if code := rejectionCode(t, err); code != CodeAlreadyInitialized {
		t.Fatalf("re-init code = %q", code)
	}
	if after := stateBytesOf(t, dir); !reflect.DeepEqual(before, after) {
		t.Fatal("rejected re-init changed state bytes")
	}
	if err := engine.InitWithMetadata(nil, testProvider, fixtureObservation{}, "", nil, "", "", nil); err == nil {
		t.Fatal("nil view accepted")
	}
}

// TestIssueFromPlanRecordsModel：签发落账 expected 清单、当前 Attempt
// （确定性 ID）与 pendingActions，任务视图推进 ISSUED，且重启后仍在档。
func TestIssueFromPlanRecordsModel(t *testing.T) {
	t.Parallel()
	engine, dir, plan, _ := preparedEngine(t)
	observedInput := fixtureObservation{}
	issued, revision, err := engine.IssueFromPlan(plan, Admission{Capacity: 4}, observedInput)
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if len(issued) != 1 || issued[0].ActionID != "act:review/review.worker" {
		t.Fatalf("issued set = %+v", issued)
	}
	if revision != 2 {
		t.Fatalf("issue revision = %d, want 2", revision)
	}
	key := reviewTaskKey()
	snap, err := engine.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(snap.State.Expected) != 1 || snap.State.Expected[0] != key {
		t.Fatalf("expected = %+v", snap.State.Expected)
	}
	attempt, ok := snap.State.ActiveAttempts()[key]
	if !ok || attempt.ID != "att:review/review.worker:2" || attempt.ActionID != "act:review/review.worker" {
		t.Fatalf("attempt = %+v ok=%v", attempt, ok)
	}
	wantIdentity, err := identityOfPlan(plan)
	if err != nil {
		t.Fatalf("plan identity: %v", err)
	}
	sampleDigest, _ := observedInput.Facts.Digest()
	nativeDefault := ""
	if !attempt.Bindings.Equal(AttemptBindings{Task: key, Snapshot: sampleDigest, Responsibility: testProvider, Model: &nativeDefault, ReasoningEffort: &nativeDefault}) || attempt.Plan != wantIdentity {
		t.Fatalf("attempt bindings/plan = %+v / %+v", attempt.Bindings, attempt.Plan)
	}
	pending, ok := snap.State.PendingActions()["act:review/review.worker"]
	if !ok || pending.AttemptID != attempt.ID || pending.Task != key || pending.Step != "review.worker" {
		t.Fatalf("pending action = %+v ok=%v", pending, ok)
	}
	if snap.State.TaskStatusOf(key) != TaskIssued {
		t.Fatalf("task status = %s, want ISSUED", snap.State.TaskStatusOf(key))
	}

	// 独立引擎实例（同一状态目录）重读：签发落账持久。
	store2, err := persistence.NewStore(dir, persistence.Config{PackageDigest: "sha256:test-package"})
	if err != nil {
		t.Fatalf("store2: %v", err)
	}
	engine2, err := newFixtureEngine(store2, Config{InternalSteps: fixtureInternalSteps(),
		Definition: compiledWorkflow(t), Registry: testWorkflow.Registry(), Capacity: 4,
	})
	if err != nil {
		t.Fatalf("engine2: %v", err)
	}
	snap2, err := engine2.Load()
	if err != nil {
		t.Fatalf("engine2 load: %v", err)
	}
	if !reflect.DeepEqual(snap.State, snap2.State) {
		t.Fatal("state differs across engine instances")
	}
}

// TestIssueRejectsForgedPlanComponents：definition/state/observation 中任一
// canonical binding 被改写，都在签发落账前拒绝。
func TestIssueRejectsForgedPlanComponents(t *testing.T) {
	t.Parallel()
	engine, dir, plan, _ := preparedEngine(t)
	observedInput := fixtureObservation{}
	before := stateBytesOf(t, dir)
	cases := []struct {
		name   string
		mutate func(*Plan)
	}{
		{"definition", func(p *Plan) { p.DefinitionDigest = "sha256:forged-definition" }},
		{"state", func(p *Plan) { p.StateDigest = "sha256:forged-state" }},
		{"observation", func(p *Plan) { p.ObservationDigest = "sha256:forged-observation" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			candidate := *plan
			tc.mutate(&candidate)
			if _, _, err := engine.IssueFromPlan(&candidate, Admission{Capacity: 4}, observedInput); err == nil {
				t.Fatal("forged plan was issued")
			} else if code := rejectionCode(t, err); code != CodePlanBindingMismatch {
				t.Fatalf("forged plan code = %q", code)
			}
			if after := stateBytesOf(t, dir); !reflect.DeepEqual(before, after) {
				t.Fatal("forged plan changed state bytes")
			}
		})
	}
}

// TestIssueStalePlanRejected：首次签发改变 state identity 后，原计划不能
// 再次签发，且拒绝保持零状态变化。
func TestIssueStalePlanRejected(t *testing.T) {
	t.Parallel()
	engine, dir, plan, _ := preparedEngine(t)
	observedInput := fixtureObservation{}
	if _, _, err := engine.IssueFromPlan(plan, Admission{Capacity: 4}, observedInput); err != nil {
		t.Fatalf("first issue: %v", err)
	}
	before := stateBytesOf(t, dir)
	snapBefore, err := engine.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	_, _, err = engine.IssueFromPlan(plan, Admission{Capacity: 4}, observedInput)
	if err == nil {
		t.Fatal("duplicate issue accepted")
	} else if code := rejectionCode(t, err); code != CodePlanBindingMismatch {
		t.Fatalf("stale plan issue code = %q", code)
	}
	if after := stateBytesOf(t, dir); !reflect.DeepEqual(before, after) {
		t.Fatal("rejected duplicate issue changed state bytes")
	}
	snapAfter, err := engine.Load()
	if err != nil {
		t.Fatalf("load after: %v", err)
	}
	if snapBefore.Revision != snapAfter.Revision || !reflect.DeepEqual(snapBefore.State, snapAfter.State) {
		t.Fatal("rejected duplicate issue changed state")
	}
}

// TestIssueNegativePaths：未初始化签发拒绝；非 Ready 计划签发拒绝。
func TestIssueNegativePaths(t *testing.T) {
	t.Parallel()
	engine, _, _, _ := preparedEngine(t)
	_, _, err := engine.IssueFromPlan(nil, Admission{Capacity: 1}, fixtureObservation{})
	if err == nil {
		t.Fatal("nil plan accepted")
	}

	fresh, _ := newTestEngine(t)
	view, err := NewPlanningState("3", PhaseIntakeRegistered)
	if err != nil {
		t.Fatalf("new view: %v", err)
	}
	cd := compiledWorkflow(t)
	waitPlan, err := Decide(view, Facts{}, cd)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if _, _, err := fresh.IssueFromPlan(waitPlan, Admission{Capacity: 1}, fixtureObservation{}); err == nil {
		t.Fatal("issue before init accepted")
	} else if code := rejectionCode(t, err); code != CodeNotInitialized {
		t.Fatalf("issue before init code = %q", code)
	}
	// 初始化后同一非 Ready 计划：SelectIssued 的派生拒绝原样上抛。
	if err := fresh.InitWithMetadata(view, testProvider, fixtureObservation{}, "", nil, "", "", nil); err != nil {
		t.Fatalf("init: %v", err)
	}
	waitPlan, _, err = fresh.Plan(fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := fresh.IssueFromPlan(waitPlan, Admission{Capacity: 1}, fixtureObservation{}); err == nil {
		t.Fatal("non-ready plan accepted")
	} else if !strings.Contains(err.Error(), "not READY") {
		t.Fatalf("non-ready plan error = %v", err)
	}
}

func TestRetiredObservationKindsCannotWriteState(t *testing.T) {
	t.Parallel()
	engine, dir, plan, _ := preparedEngine(t)
	if _, _, err := engine.IssueFromPlan(plan, Admission{Capacity: 4}, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	before := stateBytesOf(t, dir)
	for _, kind := range []EventKind{"TASK_PROGRESS", "LIFECYCLE_EVENT"} {
		event := Event{ID: EventID(kind), Kind: kind}
		if _, err := engine.Submit(event, fixtureObservation{}); err == nil || rejectionCode(t, err) != CodeUnknownEventKind {
			t.Fatalf("%s is still a writable event kind: %v", kind, err)
		}
	}
	if after := stateBytesOf(t, dir); string(after) != string(before) {
		t.Fatal("a rejected observation changed the state bytes")
	}
}

// TestSubmitFingerprintIntegration：期望指纹与实际不符时由持久层拒绝
// （写前拒绝、零状态变化）——协议层不绕过指纹纪律。
func TestSubmitFingerprintIntegration(t *testing.T) {
	t.Parallel()
	engine, dir, plan, _ := preparedEngine(t)
	observedInput := fixtureObservation{}
	if _, _, err := engine.IssueFromPlan(plan, Admission{Capacity: 4}, observedInput); err != nil {
		t.Fatalf("issue: %v", err)
	}
	before := stateBytesOf(t, dir)
	request := requestEvent("evt-req-fp", ControlAbort, AskOption{ID: "abort", Label: "终止"})
	diverged := userConfirmation()
	diverged.Facts = Facts{Facts: []Fact{{Source: SourceFile, Key: "input", Value: "different-observation"}}}
	_, err := engine.Submit(request, diverged)
	var changed *persistence.FingerprintChangedError
	if !errors.As(err, &changed) {
		t.Fatalf("fingerprint mismatch error is %v, want *persistence.FingerprintChangedError", err)
	}
	if after := stateBytesOf(t, dir); !reflect.DeepEqual(before, after) {
		t.Fatal("fingerprint rejection changed state bytes")
	}
	if _, ok := engine.LoadMustSucceed(t).State.PendingAsks["evt-req-fp"]; ok {
		t.Fatal("ask created despite fingerprint rejection")
	}
}

// LoadMustSucceed 是测试辅助：Load 或 Fatal。
func (e *fixtureEngine) LoadMustSucceed(t *testing.T) Snapshot {
	t.Helper()
	snap, err := e.Load()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	return snap
}
