package app_test

import (
	"slices"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
)

func retryFindingDecisions(t *testing.T, f *app.Application, count int) validationResponse {
	t.Helper()
	work := driveValidation(t, f, nil).Work
	index := slices.IndexFunc(work, func(item validationWork) bool { return item.Kind == "JUDGE" })
	if index < 0 || len(work[index].Input.Findings) != count {
		t.Fatal("missing gate or QA judgment", work)
	}
	var judgments []workflow.FindingJudgment
	for _, entry := range work[index].Input.Findings {
		judgment := gateJudgment()
		if entry.Finding.ExecutionFailure != nil {
			judgment = failedExecutionJudgment()
		}
		judgments = append(judgments, judgment)
	}
	result := driveValidation(t, f, map[string]any{
		"item": work[index].Item, "findings": judgments,
	})
	if result.Acceptance == nil || result.Acceptance.Status != "ACCEPTED" {
		t.Fatal("QA judgment rejected", result)
	}
	return result
}

func chooseValidationTarget(t *testing.T, f *app.Application, response validationResponse, choice, target string) app.Run {
	t.Helper()
	if len(response.Work) != 1 || response.Work[0].Kind != "DECISION" {
		t.Fatal("missing repair decision", response)
	}
	item := response.Work[0]
	for _, option := range item.Options {
		if option.Choice == choice && slices.Contains(option.Targets, target) {
			result := driveValidation(t, f, map[string]any{
				"item": item.Item, "choice": choice, "targets": option.numbers(target), "reason": "only the selected duty",
			})
			if result.Acceptance == nil || result.Acceptance.Status != "ACCEPTED" {
				t.Fatal("target not accepted", choice, result)
			}
			return requireValidationProgress(t, f, result)
		}
	}
	t.Fatalf("missing %s target %s in %v", choice, target, item.Options)
	return app.Run{}
}

func TestDriveQARetryKeepsUnresolvedFailureAfterGateWaiver(t *testing.T) {
	admission := validationAdmission(t)
	for _, mode := range []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox} {
		t.Run(string(mode), func(t *testing.T) {
			f, complete := app.ValidationRetryFixture(t, admission)
			decision := retryFindingDecisions(t, f, 2)
			before := requireValidationProgress(t, f, decision)
			wave := before.Validation.Waves[0]
			var target string
			for id, execution := range wave.Targets {
				if execution.Mode == mode {
					target = id
				}
			}
			chooseValidationTarget(t, f, decision, "retry_qa", target)
			complete(mode)
			if mode == qa.ReviewBlackbox {
				decision = retryFindingDecisions(t, f, 1)
			} else {
				decision = driveValidation(t, f, nil)
			}
			after := requireValidationProgress(t, f, decision)
			if len(after.Validation.Waves) != 2 {
				t.Fatal("missing retry wave")
			}
			retry := after.Validation.Waves[1]
			if wave.Repair == nil || retry.Repair == nil || retry.Repair.Task != wave.Repair.Task || len(retry.Repair.Problems) != 2 {
				t.Fatal("missing shared repair of the gate and the case", retry.Status, retry.Repair)
			}
			for id, original := range wave.Targets {
				if original.Mode != mode && (retry.Targets[id] == nil || retry.Targets[id].ResultAction != original.ResultAction) {
					t.Fatal("retry replaced an unselected result", id)
				}
			}
			var gateProblem string
			for _, finding := range after.Validation.Findings {
				if finding.Raw != nil {
					gateProblem = finding.History[0].ProblemID
				}
			}
			run := chooseValidationTarget(t, f, decision, "waive", gateProblem)
			remaining := slices.DeleteFunc(slices.Clone(retry.Repair.Problems), func(id string) bool { return id == gateProblem })
			if current := run.Validation.Waves[1]; current.Status != "REPAIR" || !slices.Equal(current.Repair.Problems, remaining) || len(run.PendingAsks) != 1 {
				t.Fatal("the gate waiver settled the failed case as well", current.Status, current.Repair, run.PendingAsks)
			}
		})
	}
}
