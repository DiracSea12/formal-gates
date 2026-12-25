package cli

import (
	"errors"
	"io"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
)

func TestWorkflowReplyKeepsInteractionAndViewFailures(t *testing.T) {
	f, root, streams := codexConsumer(t)
	path, err := saveWorkflowUserReply(root, workflowUserReply{RunID: f.RunID(), RequestID: "previous", Choice: "accept"})
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, path, "{")
	original := &workflowControlFeedbackRequired{problem: "display refused", feedback: "original question"}
	result := app.AdvanceResult{
		Run:               app.Run{RunID: f.RunID()},
		InteractionErrors: map[string]error{f.RunID(): original},
	}
	value, err := workflowReply(streams, f, result, original)
	if !errors.Is(err, original) || !errors.Is(err, io.ErrUnexpectedEOF) || value.Feedback != original.feedback {
		t.Fatal("reply lost the interaction or the view failure", value.Feedback, err)
	}

	start := workflow.ExecutionOperation{Kind: workflow.ExecutionStart, Ref: workflow.ExecutionRef{RunID: f.RunID(), ExecutionID: "issued"}}
	result.Operations = []workflow.ExecutionOperation{start}
	value, err = workflowReply(streams, f, result, original)
	reason := value.Blocked[f.RunID()]
	if err != nil || value.Boundary != workflowBlocked || len(value.Operations) != 1 || value.Operations[0].Ref != start.Ref ||
		!strings.Contains(reason, original.Error()) || !strings.Contains(reason, io.ErrUnexpectedEOF.Error()) {
		t.Fatal("issued operation did not carry both causes", value.Operations, reason, err)
	}
}

func TestWorkflowRecoveryBoundaryExplainsOriginalFailure(t *testing.T) {
	const message = "native selected model missing"
	task := workflow.TaskKey{Node: "review", Step: "review.worker"}
	run := app.Run{
		RunID: "original-run", DutyNames: map[workflow.TaskKey]string{task: "产品审"},
		PendingAsks:     []app.PendingAskFace{{Control: workflow.ControlRecovery, RequestID: "recovery", Execution: &workflow.ExecutionRef{Task: task}}},
		RecoveryRecords: []workflow.RecoveryRecord{{ActionID: "product-review", RequestID: "recovery", Task: task, Action: workflow.RecoveryAsk, InterruptionReason: "RuntimeBlocked: ZCODE_CONFIG: " + message}},
	}
	result := workflowConsumptionFrom(app.AdvanceResult{Run: run})
	if result.Boundary != workflowAsk || len(result.Blocked) != 0 || len(workflowQuestions(result.Run)) != 1 {
		t.Fatalf("recovery did not return its original question: boundary=%s blocked=%v", result.Boundary, result.Blocked)
	}
	cleared := run
	cleared.PendingAsks = nil
	cleared.Blocked = map[string]string{"independent": "independent error", "product-review": "different execution failure"}
	blocked := workflowConsumptionFrom(app.AdvanceResult{Run: cleared})
	if blocked.Blocked["independent"] != "independent error" || blocked.Blocked["product-review"] != "different execution failure" {
		t.Fatal("resolved recovery cleared independent blocking facts", blocked.Blocked)
	}
	text := workflowConsumptionText(result)
	if !strings.Contains(text, "「产品审」") || strings.Count(text, "\n宿主原文："+message) != 1 || strings.Contains(text, "ZCODE_CONFIG") {
		t.Fatal("failure response does not name the stopped work and quote its cause once", text)
	}
}
