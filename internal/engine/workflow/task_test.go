package workflow

import (
	"reflect"
	"sort"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
)

// goldenTaskEdges 是任务状态机合法转移全表（只前进；重跑走新实例）。
var goldenTaskEdges = []TaskEdge{
	{TaskIssued, TaskRunning},
	{TaskIssued, TaskTerminal},
	{TaskQueued, TaskIssued},
	{TaskQueued, TaskTerminal},
	{TaskRunning, TaskTerminal},
	{TaskRunning, TaskValidating},
	{TaskValidating, TaskTerminal},
}

func TestTaskTransitionTableGolden(t *testing.T) {
	if got := taskTransitionTable(); !reflect.DeepEqual(got, goldenTaskEdges) {
		t.Fatalf("task transition table mismatch:\n got  %v\n want %v", got, goldenTaskEdges)
	}
	tbl := taskTransitionTable()
	first := tbl[0]
	tbl[0].To = TaskQueued
	if !taskCanTransition(first.From, first.To) {
		t.Error("static task authority must be unaffected by mutating the returned copy")
	}
}

// TestTaskTransitionsExhaustive 在全部点对上核对合法/非法：正常链
// QUEUED→ISSUED→RUNNING→VALIDATING→TERMINAL、两条提前终止边合法；
// 一切回退、跳步与非法枚举值拒绝。
func TestTaskTransitionsExhaustive(t *testing.T) {
	legal := make(map[TaskEdge]bool, len(goldenTaskEdges))
	for _, e := range goldenTaskEdges {
		legal[e] = true
	}
	statuses := []TaskStatus{TaskQueued, TaskIssued, TaskRunning, TaskValidating, TaskTerminal}
	all := append(append([]TaskStatus{}, statuses...), "NOT_A_STATUS", "")
	for _, from := range all {
		for _, to := range all {
			e := TaskEdge{From: from, To: to}
			err := TaskTransition(from, to)
			if legal[e] {
				if err != nil {
					t.Errorf("TaskTransition(%s -> %s) = %v, want nil", from, to, err)
				}
				if !taskCanTransition(from, to) {
					t.Errorf("taskCanTransition(%s -> %s) = false, want true", from, to)
				}
			} else if err == nil || taskCanTransition(from, to) {
				t.Errorf("TaskTransition(%s -> %s) accepted illegal edge", from, to)
			} else if !strings.Contains(err.Error(), "illegal task transition") {
				t.Errorf("TaskTransition(%s -> %s) error = %q, want illegal task transition", from, to, err.Error())
			}
		}
	}
	// TERMINAL 无出边。
	for _, to := range statuses {
		if taskCanTransition(TaskTerminal, to) {
			t.Errorf("TERMINAL must have no outgoing edge, got TERMINAL -> %s", to)
		}
	}
}

func TestTaskKey(t *testing.T) {
	k, err := NewTaskKey("dev", "impl", "child-2")
	if err != nil {
		t.Fatalf("NewTaskKey: %v", err)
	}
	if got, want := k.String(), "dev/impl/child-2"; got != want {
		t.Fatalf("key = %q, want %q", got, want)
	}
	// scope 为空时省略尾段：静态步骤键形态。
	plain, err := NewTaskKey("review", "product", "")
	if err != nil {
		t.Fatalf("NewTaskKey: %v", err)
	}
	if got, want := plain.String(), "review/product"; got != want {
		t.Fatalf("key = %q, want %q", got, want)
	}
	// node/step 必填；scope 不参与合法性。
	for _, tc := range []struct{ node, step string }{
		{"", ""}, {"", "impl"}, {"dev", ""},
	} {
		if _, err := NewTaskKey(definition.NodeID(tc.node), definition.StepID(tc.step), ""); err == nil {
			t.Errorf("NewTaskKey(%q, %q) accepted empty node/step", tc.node, tc.step)
		}
	}
	// 段内含 "/" 或 "\" 的键可碰撞（{n,a/b} 与 {n/a,b} 同为
	// n/a/b），构造即拒绝；错误消息说明字符约束。
	for _, tc := range []struct{ name, node, step, scope string }{
		{"slash in step", "dev", "im/pl", ""},
		{"slash in node", "de/v", "impl", ""},
		{"slash in scope", "dev", "impl", "child/2"},
		{"backslash in step", "dev", `im\pl`, ""},
	} {
		_, err := NewTaskKey(definition.NodeID(tc.node), definition.StepID(tc.step), tc.scope)
		if err == nil {
			t.Errorf("NewTaskKey(%q, %q, %q) accepted a separator inside a segment", tc.node, tc.step, tc.scope)
			continue
		}
		if !strings.Contains(err.Error(), "must not contain") {
			t.Errorf("NewTaskKey(%q, %q, %q) error lacks constraint explanation: %q", tc.node, tc.step, tc.scope, err.Error())
		}
	}
	// 不同 scope 是不同键；相同三元组是相同键。
	if k == plain {
		t.Fatal("distinct keys must not be equal")
	}
	k2, _ := NewTaskKey("dev", "impl", "child-2")
	if k != k2 {
		t.Fatal("same triple must produce the same key")
	}
	if (TaskKey{Node: "n", Step: "s"}).Valid() != true {
		t.Error("node+step key must be valid")
	}
	if (TaskKey{Node: "n"}).Valid() {
		t.Error("key without step must be invalid")
	}
}

// taskTransitionTable 返回合法转移全表（副本；静态权威不可变）。
func taskTransitionTable() []TaskEdge {
	out := make([]TaskEdge, len(taskEdges))
	copy(out, taskEdges)
	sort.Slice(out, func(i, j int) bool {
		if out[i].From != out[j].From {
			return out[i].From < out[j].From
		}
		return out[i].To < out[j].To
	})
	return out
}
