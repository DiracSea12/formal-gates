package cli

import (
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
)

func TestWorkflowChildReplyPreservesFailure(t *testing.T) {
	child := app.Run{RunID: "child", Blocked: map[string]string{"workflow": "original child failed"}}
	reply := &workflowUserReply{RunID: child.RunID, Accepted: true, Reason: "original decision"}
	result := workflowConsumptionFrom(app.AdvanceResult{
		Run:      app.Run{RunID: "parent"},
		Children: map[string]app.Run{child.RunID: child},
		Blocked:  map[string]string{"child:workflow": child.Blocked["workflow"]},
	})
	got := result.Children[child.RunID]
	err := collectWorkflowUserReplies(&got, IO{userReply: reply}, nil, t.TempDir(), child.RunID)
	if err != nil || result.Boundary != workflowBlocked || got.Boundary != workflowBlocked || got.Blocked["workflow"] != child.Blocked["workflow"] ||
		got.UserReply == nil || *got.UserReply != *reply {
		t.Fatal("reply hid its original child failure", result, err)
	}
}

func TestWorkflowChildBoundaryUsesChildOrder(t *testing.T) {
	first := app.Run{RunID: "a-host", Next: workflow.NextResult{Kind: workflow.KindHostAction}}
	second := app.Run{RunID: "b-host"}
	confirmation := &workflowHostConfirmation{Tool: "confirm_control"}
	result := workflowConsumptionFrom(app.AdvanceResult{
		Run:               app.Run{RunID: "parent"},
		Children:          map[string]app.Run{second.RunID: second, first.RunID: first},
		Operations:        []workflow.ExecutionOperation{{Kind: workflow.ExecutionStart, Ref: workflow.ExecutionRef{RunID: first.RunID}}},
		InteractionErrors: map[string]error{second.RunID: confirmation},
	})
	runs := result.controlRuns()
	if result.Boundary != workflowHostActionBoundary || result.Children[first.RunID].Boundary != workflowHostActionBoundary ||
		result.Children[second.RunID].Boundary != workflowHostConfirmationBoundary || len(runs) != 3 || runs[1].RunID != first.RunID || runs[2].RunID != second.RunID {
		t.Fatal("parent lost its original operations or the order of its child responses", result)
	}
}

func TestWorkflowChildSnapshotPreservesItsOriginalAsk(t *testing.T) {
	child := app.Run{RunID: "child", PendingAsks: []app.PendingAskFace{{RequestID: "original-request"}}}
	result := workflowConsumptionFrom(app.AdvanceResult{Run: app.Run{RunID: "parent"}, Children: map[string]app.Run{child.RunID: child}})
	projected := result.Children[child.RunID]
	if result.Boundary != workflowAsk || projected.Boundary != workflowAsk ||
		len(projected.Run.PendingAsks) != 1 || projected.Run.PendingAsks[0].RequestID != "original-request" {
		t.Fatal("child snapshot did not retain the original Ask", result)
	}
}
