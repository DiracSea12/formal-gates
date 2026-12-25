package cli

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
)

// A completed run says what was delivered, how long it took and what it cost.
// Usage that was not measured is said to be missing, never shown as zero.
func TestCompletedRunTellsWhatItDelivered(t *testing.T) {
	elapsed := (2*time.Hour + 5*time.Minute).Milliseconds()
	measured := workflow.DispatchCost{Source: workflow.CostTranscript}
	unmeasured := workflow.DispatchCost{Source: workflow.CostUnavailable, Reason: "no transcript"}
	owner := &workflow.OwnerCost{Source: workflow.CostTranscript}
	cost := func(owner *workflow.OwnerCost, dispatches ...workflow.DispatchCost) *workflow.RunCost {
		cost := &workflow.RunCost{TotalInputTokens: 1200, InputCacheHitTokens: 900, InputCacheMissTokens: 300, OutputTokens: 80, Owner: owner, Dispatches: map[string]workflow.DispatchCost{}}
		for index, dispatch := range dispatches {
			cost.Dispatches[fmt.Sprint(index)] = dispatch
		}
		return cost
	}
	const total = "用量：输入 1200 token（其中 900 来自缓存），输出 80 token"
	childWithoutOwner := map[string]workflow.SliceReceipt{"child": {Receipt: workflow.SliceTerminalReceipt{Cost: &workflow.RunCost{Owner: &workflow.OwnerCost{Source: workflow.CostUnavailable}}}}}
	for _, scenario := range []struct {
		name     string
		cost     *workflow.RunCost
		receipts map[string]workflow.SliceReceipt
		usage    string
	}{
		{"everything measured", cost(owner, measured), nil, total},
		{"executions unmeasured", cost(owner, measured, unmeasured, unmeasured), nil, total + "；2 次执行的用量没有计量完整，实际更多"},
		{"main agent unmeasured", cost(nil, measured), nil, total + "；主代理的用量没有计量完整，实际更多"},
		{"main agent unmeasured in a child run", cost(owner, measured, unmeasured), childWithoutOwner, total + "；1 次执行和主代理的用量没有计量完整，实际更多"},
		{"nothing measured", &workflow.RunCost{Dispatches: map[string]workflow.DispatchCost{"0": unmeasured}}, nil, "用量：没有计量到"},
		{"no usage record", nil, nil, "用量：没有计量到"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			run := app.Run{RunID: "finished", Status: "COMPLETE", Cost: scenario.cost, Termination: &workflow.State{SliceReceipts: scenario.receipts}, NotGuaranteed: []string{"没有做白盒验证。"},
				Outcome: &app.Outcome{Version: "r12", Committed: []string{"a.go", "b.go", "c.go"}, Batches: []string{"按行转换文件", "去掉重复标签"}, ElapsedMillis: &elapsed, Cases: []workflow.CaseTally{
					{Kind: qa.ReviewBlackbox, Passed: 5, Failed: 2, Reassigned: 1, Unverified: 1, Later: qa.ReviewWhitebox}, {Kind: qa.ReviewWhitebox, Passed: 3}}}}
			want := "流程：finished\n流程已完成。\n交付版本：r12\n改动文件：3 个\n交付内容：\n1. 按行转换文件\n2. 去掉重复标签\n用例：黑盒通过 5 条，没有通过 2 条，改由白盒验证 1 条，不验证 1 条；白盒通过 3 条\n用时：2 小时 5 分钟，包含等待用户决定的时间\n" +
				scenario.usage + "\n本次交付不作保证，请逐条告诉用户：\n- 没有做白盒验证。"
			if got := (workflowConsumption{Run: run, Boundary: "COMPLETE"}).conversation(nil, "").text(); got != want {
				t.Fatalf("completion report = %q, want %q", got, want)
			}
			if got := workflowStateText([]app.Run{run}); got != want {
				t.Fatalf("status = %q, want %q", got, want)
			}
		})
	}
}

// A terminated run says what it leaves behind and how to undo it. It delivers
// nothing, so there is no guarantee to speak of.
func TestTerminatedRunTellsWhatItLeaves(t *testing.T) {
	var many []string
	for index := range 22 {
		many = append(many, fmt.Sprintf("file-%02d.go", index))
	}
	for _, scenario := range []struct {
		name    string
		outcome app.Outcome
		want    string
	}{
		{"nothing left", app.Outcome{}, "项目里没有留下改动。"},
		{"committed and uncommitted", app.Outcome{Version: "r12", Committed: []string{"a.go"}, Pending: []string{"b.go"}, Restore: []string{"先收起", "再撤销"}},
			"还留在工作区、没有提交的文件有 1 个，其中可能有用户自己改的，还原前先核对：\n- b.go\n已经提交的改动到版本 r12 为止，涉及 1 个文件。\n想还原时：\n1. 先收起\n2. 再撤销"},
		{"committed only", app.Outcome{Version: "r12", Committed: []string{"a.go"}, Restore: []string{"撤销"}},
			"工作区里没有未提交的改动。\n已经提交的改动到版本 r12 为止，涉及 1 个文件。\n想还原时：\n1. 撤销"},
		{"many uncommitted files", app.Outcome{Pending: many, Restore: []string{"收起"}},
			"还留在工作区、没有提交的文件有 22 个，其中可能有用户自己改的，还原前先核对：\n- " + strings.Join(many[:20], "\n- ") + "\n- 另有 2 个\n流程没有提交过改动。\n想还原时：\n1. 收起"},
		{"project not readable", app.Outcome{Unread: "svn: E155004"}, "有些情况没有读到，上面的内容不完整：svn: E155004"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			run := app.Run{RunID: "stopped", Status: "ABORTED", NotGuaranteed: []string{"没有做白盒验证。"}, Outcome: &scenario.outcome}
			want := "流程：stopped\n流程已终止。\n" + scenario.want
			if got := (workflowConsumption{Run: run, Boundary: "ABORTED"}).conversation(nil, "").text(); got != want {
				t.Fatalf("termination report = %q, want %q", got, want)
			}
			if got := workflowStateText([]app.Run{run}); got != want {
				t.Fatalf("status = %q, want %q", got, want)
			}
		})
	}
}
