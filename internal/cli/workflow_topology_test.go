package cli

import (
	"bytes"
	"strings"
	"testing"

	"formal-gates/internal/app"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/workflow"
)

// A changed child slice plan is confirmed by route selection, whose decision
// carries the complete proposal the user is asked to adopt.
func TestRouteSelectionShowsCompleteUnitsAndParallelBoundaries(t *testing.T) {
	plan := &developmentplan.GranularityReview{Reason: "Separate independent parsers from their integration", Batches: []developmentplan.DevelopmentBatch{
		{ID: "parser", Deliverable: "Parse input", Subtasks: []developmentplan.DevelopmentSubtask{{ID: "tokens", Description: "Preserve token boundaries"}}, RequirementPoints: []string{"AC-001"}, Owner: "parser-workspace", ContextCost: "Keep parser state together"},
		{ID: "format", Deliverable: "Format output", Subtasks: []developmentplan.DevelopmentSubtask{{ID: "layout", Description: "Preserve output layout"}}, RequirementPoints: []string{"AC-002"}, Owner: "format-workspace", ContextCost: "Keep formatting state together"},
		{ID: "integration", Deliverable: "Connect the command", Subtasks: []developmentplan.DevelopmentSubtask{{ID: "entry", Description: "Connect public entry"}}, RequirementPoints: []string{"AC-003"}, DependsOn: []string{"parser"}, ContextCost: "Integrate in the main workspace"},
	}}
	run := app.Run{PendingAsks: []app.PendingAskFace{{RequestID: "route", Control: workflow.ControlSelectRoute, Options: []workflow.AskOption{{ID: "approve", Label: "采用分片开发计划"}}}}}
	route := &developmentplan.RouteDecision{DevelopmentPlan: &developmentplan.DevelopmentPlanConfirmation{Digest: developmentplan.ContractDigest(plan), Proposal: plan}}
	decision := workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: "route", Choice: "approve", Review: &workflow.ReviewDecisionPayload{Route: route}}}
	text := workflowControlPresentation(app.ControlCandidate{Run: run, Event: decision}, false).text()
	for _, expected := range []string{"Parse input", "Preserve token boundaries", "AC-001", "parser-workspace", "Keep parser state together", "Format output", "AC-002", "format-workspace", "Connect the command", "AC-003", "主工作区", "依赖：开发单元 1", "可并行：开发单元 2"} {
		if !strings.Contains(text, expected) {
			t.Errorf("missing %q from route presentation:\n%s", expected, text)
		}
	}
	if strings.Contains(text, "no-split") || strings.Contains(text, "是否分片") {
		t.Fatal("presentation exposes a separate workspace-splitting question")
	}
}

func TestWorkflowRedoHelpNamesAcceptedKinds(t *testing.T) {
	choices := []string{"product-review", "route", "start-readiness", "topology"}
	for _, command := range []string{"next", "replan"} {
		var output bytes.Buffer
		execute := runWorkflowNext
		if command == "replan" {
			execute = runWorkflowReplan
		}
		code, err := execute([]string{"--help"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &output})
		if code != 0 || err != nil {
			t.Fatal(code, err)
		}
		if !strings.Contains(output.String(), "business item to redo: "+strings.Join(choices, ", ")) {
			t.Fatalf("%s help does not use accepted choices: %s", command, output.String())
		}
		for _, value := range choices {
			if !strings.Contains(output.String(), value) {
				t.Errorf("%s help omits %s", command, value)
			}
		}
	}
}
