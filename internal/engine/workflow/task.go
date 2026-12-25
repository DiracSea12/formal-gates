package workflow

import (
	"fmt"
	"strings"

	"formal-gates/internal/engine/definition"
)

// TaskKey 是动态任务的稳定键：由 node/step/
// scope 三段派生。node/step 绑定 definition 中的所属节点与步骤；scope
// 区分同一步骤上的并行实例（child、case 等动态扇出），静态步骤为空串。
// 键值即 String() 的规范形态，跨进程/持久化稳定。
type TaskKey struct {
	Node  definition.NodeID
	Step  definition.StepID
	Scope string
}

// NewTaskKey 构造并校验稳定键：node 与 step 必填（scope 可空）；三段均不得
// 包含 "/" 或 "\"——String() 以 "/" 连接三段，段内分隔符会使不同键坍缩为
// 同一字符串形态（{n,a/b} 与 {n/a,b} 同为 n/a/b）。
func NewTaskKey(node definition.NodeID, step definition.StepID, scope string) (TaskKey, error) {
	k := TaskKey{Node: node, Step: step, Scope: scope}
	if !k.Valid() {
		return TaskKey{}, fmt.Errorf("runtime: task key requires node and step, got %q", k.String())
	}
	for _, seg := range []struct{ name, value string }{
		{"node", string(k.Node)}, {"step", string(k.Step)}, {"scope", k.Scope},
	} {
		if !definition.ValidKeySegment(seg.value) {
			return TaskKey{}, fmt.Errorf("runtime: task key %s %q must not contain '/' or '\\' (canonical string form joins node/step/scope with '/')", seg.name, seg.value)
		}
	}
	return k, nil
}

// Valid 报告键是否可解析：node 与 step 非空。
func (k TaskKey) Valid() bool {
	return k.Node != "" && k.Step != ""
}

// String 返回稳定键形态 "node/step" 或 "node/step/scope"（scope 为空时
// 省略尾段与分隔符）。同一 TaskKey 恒得同一字符串。
func (k TaskKey) String() string {
	if k.Scope == "" {
		return string(k.Node) + "/" + string(k.Step)
	}
	return string(k.Node) + "/" + string(k.Step) + "/" + k.Scope
}

// MarshalText exposes the canonical task identity to structured encoders.
// encoding/json uses this representation for both TaskKey values and map
// keys, so the domain type itself owns its persistent identity.
func (k TaskKey) MarshalText() ([]byte, error) {
	if k == (TaskKey{}) {
		return []byte{}, nil
	}
	validated, err := NewTaskKey(k.Node, k.Step, k.Scope)
	if err != nil {
		return nil, err
	}
	return []byte(validated.String()), nil
}

// UnmarshalText restores the canonical node/step[/scope] representation.
// Empty text represents the zero value used by optional task fields; map
// keys written by the engine are always non-empty valid task identities.
func (k *TaskKey) UnmarshalText(text []byte) error {
	if k == nil {
		return fmt.Errorf("runtime: unmarshal task key into nil receiver")
	}
	value := string(text)
	if value == "" {
		*k = TaskKey{}
		return nil
	}
	parts := strings.Split(value, "/")
	if len(parts) != 2 && len(parts) != 3 {
		return fmt.Errorf("runtime: task key %q is not node/step[/scope]", value)
	}
	scope := ""
	if len(parts) == 3 {
		scope = parts[2]
	}
	parsed, err := NewTaskKey(definition.NodeID(parts[0]), definition.StepID(parts[1]), scope)
	if err != nil {
		return err
	}
	if parsed.String() != value {
		return fmt.Errorf("runtime: task key %q is not canonical", value)
	}
	*k = parsed
	return nil
}

// TaskStatus 是单个动态任务的状态机。任务级结果是 TaskStatus 之外的
// 数据（由 typed result 承载），状态机本身只描述调度位置。
type TaskStatus string

const (
	// TaskQueued：依赖已满足、等待签发（含"尚未登记"——状态投影中缺省
	// 即 QUEUED）。
	TaskQueued TaskStatus = "QUEUED"
	// TaskIssued：protocol 的签发事务已登记最终 actionID、Attempt 与 pending
	// action 并经 CAS 持久化，尚未观察到运行。
	TaskIssued TaskStatus = "ISSUED"
	// TaskRunning is a supported persisted task phase. Native writer activity
	// is recorded separately on Execution.
	TaskRunning TaskStatus = "RUNNING"
	// TaskValidating is a supported persisted task phase for result validation.
	TaskValidating TaskStatus = "VALIDATING"
	// TaskTerminal：任务终态（PASS/FAIL/RUNTIME_ERROR 等结果分类不进入
	// 状态机）。无出边。
	TaskTerminal TaskStatus = "TERMINAL"
)

// TaskEdge 是一条合法的任务状态转移边。
type TaskEdge struct {
	From TaskStatus
	To   TaskStatus
}

// taskTransitionTable 是任务状态机合法转移全表。状态机只前进：
//
//	QUEUED    → ISSUED      protocol 签发事务登记并提交
//	QUEUED    → TERMINAL    未签发的任务被取消或替代
//	ISSUED    → RUNNING     持久任务状态的运行阶段
//	ISSUED    → TERMINAL    签发后被终止（abort/reset 级联）
//	RUNNING   → VALIDATING  worker 结果返回，进入校验
//	RUNNING   → TERMINAL    运行期失败（RUNTIME_ERROR 类）不进结果校验
//	VALIDATING → TERMINAL   校验完成
//
// 任务转移表不存在回退边。重跑复用 TaskKey，以新 Attempt 承载执行；当前
// Tasks 投影重新置为 QUEUED，已结束执行由 EndedAttempts/ObsoleteActions 留证。
var taskEdges = []TaskEdge{
	{TaskQueued, TaskIssued},
	{TaskQueued, TaskTerminal},
	{TaskIssued, TaskRunning},
	{TaskIssued, TaskTerminal},
	{TaskRunning, TaskValidating},
	{TaskRunning, TaskTerminal},
	{TaskValidating, TaskTerminal},
}

// taskAllowed 是转移表的索引视图。
var taskAllowed = func() map[TaskEdge]bool {
	m := make(map[TaskEdge]bool, len(taskEdges))
	for _, e := range taskEdges {
		m[e] = true
	}
	return m
}()

// taskCanTransition 报告 from → to 是否合法。非法枚举值与未列出点对
// （回退、跳过 RUNNING 直达等）一律 false。
func taskCanTransition(from, to TaskStatus) bool {
	return taskAllowed[TaskEdge{From: from, To: to}]
}

// TaskTransition 校验转移合法性；非法转移返回错误。调用方在成功后才可
// 写入状态投影。
func TaskTransition(from, to TaskStatus) error {
	if taskCanTransition(from, to) {
		return nil
	}
	return fmt.Errorf("runtime: illegal task transition %s -> %s", from, to)
}
