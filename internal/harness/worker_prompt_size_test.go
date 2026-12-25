package harness

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/prompts"
	"formal-gates/internal/requirement"
)

// issuedDutyInput issues one duty with the given number of acceptance cases,
// each covering its own requirement point.
func issuedDutyInput(handler string, action review.Action, kind qa.ReviewKind, cases int) workflow.WorkerInput {
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Provider: "claude", Handler: handler,
		Pending: workflow.PendingAction{ActionID: "issued-action", AttemptID: "issued-attempt"}}
	input.RequirementDocument.Content = "# 报表工具\n输入缺少字段时给出原因。\n"
	manifest := qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: kind}, Sources: []string{"public-entry"}}
	ids := []string{}
	for index := range cases {
		point, id := fmt.Sprintf("AC-%03d", index+1), fmt.Sprintf("case-%d", index+1)
		input.RequirementPoints = append(input.RequirementPoints, requirement.Point{ID: point, Text: "缺少第" + point + "列的输入被拒绝，并说明缺少哪一列", Oracle: "退出码 1，错误信息写出列名"})
		item := qa.AcceptanceCase{CaseID: id, Scenario: "FAILURE", Oracle: "退出码 1，标准错误写出缺少的列名", Operations: []qa.Operation{
			{Kind: qa.OperationArgv, Argv: []string{"report", "build", "--input", id + ".csv"}},
			{Kind: qa.OperationArgv, Argv: []string{"report", "status", "--json"}},
		}}
		if kind == qa.ReviewBlackbox {
			item.PublicEntry, item.Preconditions, item.Steps = "report build", "输入文件缺少一列", "运行构建命令，再查看状态"
		}
		manifest.Points = append(manifest.Points, qa.AcceptancePoint{PointID: point})
		manifest.Cases = append(manifest.Cases, item)
		manifest.Edges = append(manifest.Edges, qa.CoverageEdge{ReviewKind: kind, SourceID: "public-entry", PointID: point, CaseID: id})
		ids = append(ids, id)
	}
	if action != "" {
		input.Review = &workflow.WorkerReviewInput{Action: action}
		return input
	}
	input.Validation = &workflow.ValidationInput{Handler: handler, Manifest: manifest}
	switch handler {
	case definition.HandlerQADesign:
		input.Validation.AffectedCases = ids
	case definition.HandlerQAReview:
		input.Validation.ReviewScope = qa.ScopeFull
	case definition.HandlerGate:
		input.Validation.Gate = &workflow.GateInput{Gate: "implementation-quality-gate"}
	case definition.HandlerDevelopmentBatch:
		batch := plan.DevelopmentBatch{ID: "unit"}
		for _, point := range input.RequirementPoints {
			batch.RequirementPoints = append(batch.RequirementPoints, point.ID)
			batch.DoD = append(batch.DoD, plan.DevelopmentCriterion{ID: point.ID, Description: point.Text})
		}
		input.Validation.Development = &workflow.DevelopmentInput{Batch: batch}
	}
	return input
}

func TestWorkerToolsKeepTheirSizeHoweverMuchIsIssued(t *testing.T) {
	catalog, err := prompts.LoadPromptCatalog(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, duty := range []struct {
		name    string
		handler string
		action  review.Action
		kind    qa.ReviewKind
		limit   int // characters of all declared tools with the submission format
	}{
		{"blackbox design", definition.HandlerQADesign, "", qa.ReviewBlackbox, 16000},
		{"whitebox design", definition.HandlerQADesign, "", qa.ReviewWhitebox, 16000},
		{"blackbox case review", definition.HandlerQAReview, "", qa.ReviewBlackbox, 9000},
		{"whitebox case review", definition.HandlerQAReview, "", qa.ReviewWhitebox, 9000},
		{"technical review", definition.HandlerReadinessPlan, review.StartReadiness, "", 12500},
		{"product review", definition.HandlerReviewWorker, review.ProductReview, "", 6300},
		{"quality gate", definition.HandlerGate, "", "", 6500},
		{"development", definition.HandlerDevelopmentBatch, "", "", 7000},
	} {
		t.Run(duty.name, func(t *testing.T) {
			first := ""
			for _, cases := range []int{0, 15, 60} {
				input := issuedDutyInput(duty.handler, duty.action, duty.kind, cases)
				var gate *prompts.PromptDefinition
				if input.Validation != nil && input.Validation.Gate != nil {
					source, ok := catalog.Gate(input.Validation.Gate.Gate)
					if !ok {
						t.Fatal("the packaged gate is missing")
					}
					gate = &source
				}
				material, err := worker.Render(input, catalog, gate)
				if err != nil {
					t.Fatal(err)
				}
				request := mustJSON(t, map[string]any{"provider": input.Provider, "workspace": t.TempDir(), "read_only": material.ReadOnly,
					"engine": map[string]any{"workerMaterial": map[string]any{"actionId": input.Pending.ActionID}}})
				tools, err := WorkerToolDeclarations(request, material)
				if err != nil {
					t.Fatal(err)
				}
				format := ""
				for line := range strings.Lines(tools) {
					var tool struct {
						Name        string
						InputSchema json.RawMessage
					}
					if err := json.Unmarshal([]byte(line), &tool); err != nil {
						t.Fatal(err)
					}
					if tool.Name == hostWorkerSubmitOperation {
						format = string(tool.InputSchema)
					}
				}
				prompt := material.ExecutionPrompt(tools)
				t.Logf("%d cases: format %d, tools %d, first prompt %d characters", cases, utf8.RuneCountInString(format), utf8.RuneCountInString(tools), utf8.RuneCountInString(prompt))
				if length := utf8.RuneCountInString(tools); length > duty.limit {
					t.Errorf("%d cases: the tools have %d characters, limit %d", cases, length, duty.limit)
				}
				if first == "" {
					first = tools
				}
				if tools != first {
					t.Errorf("%d cases changed what the worker is told about its tools", cases)
				}
				if strings.Count(prompt, format) != 1 {
					t.Errorf("the first prompt carries the format %d times", strings.Count(prompt, format))
				}
			}
		})
	}
}
