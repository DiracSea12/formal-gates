package cli

import (
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
)

// The question counts each interruption handed to the user once, apart from the
// failures that use up attempts; other tasks and automatic retries never count.
func TestRecoveryQuestionCountsInterruptionsApartFromFailures(t *testing.T) {
	task := workflow.TaskKey{Step: "development.worker", Scope: "batch-1"}
	other := workflow.TaskKey{Step: "qa.design"}
	run := app.Run{
		PendingAsks:   []app.PendingAskFace{{RequestID: "recover:b:9", Control: workflow.ControlRecovery, Execution: &workflow.ExecutionRef{Task: task}}},
		DutyNames:     map[workflow.TaskKey]string{task: "开发：batch-1", other: "黑盒用例设计"},
		EndedAttempts: map[workflow.TaskKey]workflow.Attempt{task: {BusinessFailures: 2, MaxAttempts: definition.BusinessAttemptLimit}},
		RecoveryRecords: []workflow.RecoveryRecord{
			{Task: task, Action: workflow.RecoveryAsk, Class: definition.FailureUserActionRequired, RequestID: "recover:a:3"},
			{Task: task, Action: workflow.RecoveryAsk, Class: definition.FailureUserActionRequired, RequestID: "recover:a:3"},
			{Task: task, Action: workflow.RecoveryAsk, Class: definition.FailureUserActionRequired, RequestID: "recover:b:9"},
			{Task: task, Action: workflow.RecoveryRetryEffect, Class: definition.FailureTransientEngine},
			{Task: other, Action: workflow.RecoveryAsk, Class: definition.FailureUserActionRequired, RequestID: "recover:c:4"},
		},
	}
	text := workflowControlPresentation(app.ControlCandidate{Run: run}, false).text()
	if !strings.HasPrefix(text, "「开发：batch-1」执行中断，这是第 2 次，需要你决定如何继续。\n已失败 2/3 次，中断不计入失败次数。\n没有记录到中断原因。") {
		t.Fatal("the question merged interruptions with failures or counted other work", text)
	}
}
