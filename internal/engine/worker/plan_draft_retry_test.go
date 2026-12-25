package worker

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/workflow"
)

func TestIncrementalPlanPreservesCurrentDraftAccounting(t *testing.T) {
	for _, preparation := range []bool{false, true} {
		t.Run(map[bool]string{false: "technical-review", true: "preparation"}[preparation], func(t *testing.T) {
			for _, scenario := range []struct {
				name, initial, proposal, failure string
				matching, added, removed, split  bool
				expected                         []developmentplan.PlanNote
			}{
				{name: "identity-preserves-explicit-removal", matching: true, initial: `{"verificationTier":"FINAL","batches":[{"reuse":1,"draft":2},{"reuse":2}],"removed":[{"draft":1,"reason":"merged first draft into second"}]}`, proposal: `{}`, expected: []developmentplan.PlanNote{{Draft: "second", Batch: "first"}, {Draft: "first", Removed: true, Reason: "merged first draft into second"}}},
				{name: "identity-repeats-crossed-proposal", matching: true, initial: `{"verificationTier":"FINAL","batches":[{"reuse":1,"draft":2},{"reuse":2}],"removed":[{"draft":1,"reason":"merged first draft into second"}]}`, proposal: `{"verificationTier":"FINAL","batches":[{"reuse":1,"draft":2},{"reuse":2}],"removed":[{"draft":1,"reason":"merged first draft into second"}]}`, expected: []developmentplan.PlanNote{{Draft: "second", Batch: "first"}, {Draft: "first", Removed: true, Reason: "merged first draft into second"}}},
				{name: "identity-current-removal", matching: true, proposal: `{"removed":[{"draft":1,"reason":"current draft removal"}]}`, expected: []developmentplan.PlanNote{{Draft: "first", Removed: true, Reason: "current draft removal"}}},
				{name: "identity-replaces-removal-reason", matching: true, initial: `{"verificationTier":"FINAL","batches":[{"reuse":1,"draft":2},{"reuse":2}],"removed":[{"draft":1,"reason":"merged first draft into second"}]}`, proposal: `{"removed":[{"draft":1,"reason":"current draft removal"}]}`, expected: []developmentplan.PlanNote{{Draft: "first", Removed: true, Reason: "current draft removal"}, {Draft: "second", Batch: "first"}}},
				{name: "identity-current-associations", matching: true, initial: `{"verificationTier":"FINAL","batches":[{"reuse":1,"draft":2},{"reuse":2}],"removed":[{"draft":1,"reason":"merged first draft into second"}]}`, proposal: `{"batches":[{"reuse":1,"draft":1},{"reuse":2,"draft":2}]}`},
				{name: "identity-cannot-replace-removed-association", matching: true, initial: `{"verificationTier":"FINAL","batches":[{"reuse":1,"draft":2},{"reuse":2}],"removed":[{"draft":1,"reason":"merged first draft into second"}]}`, proposal: `{"batches":[{"reuse":2}],"removed":[{"reuse":1,"reason":"merged first into second"}]}`, failure: "draft unit 2"},
				{name: "identity-current-replaces-removed-association", matching: true, initial: `{"verificationTier":"FINAL","batches":[{"reuse":1,"draft":2},{"reuse":2}],"removed":[{"draft":1,"reason":"merged first draft into second"}]}`, proposal: `{"batches":[{"reuse":2,"draft":2}],"removed":[{"reuse":1,"reason":"merged first into second"}]}`, expected: []developmentplan.PlanNote{{Batch: "first", Removed: true, Reason: "merged first into second"}, {Draft: "first", Removed: true, Reason: "merged first draft into second"}}},
				{name: "split-omitted", split: true, proposal: `{}`, expected: []developmentplan.PlanNote{{Draft: "draft-input", Batch: "first"}, {Draft: "draft-input", Batch: "second"}}},
				{name: "split-reused", split: true, proposal: `{"batches":[{"reuse":1},{"reuse":2}]}`, expected: []developmentplan.PlanNote{{Draft: "draft-input", Batch: "first"}, {Draft: "draft-input", Batch: "second"}}},
				{name: "split-explicit-association", split: true, proposal: `{"batches":[{"reuse":1},{"reuse":2,"draft":1}]}`, expected: []developmentplan.PlanNote{{Draft: "draft-input", Batch: "second"}, {Draft: "draft-input", Batch: "first"}}},
				{name: "split-reassociated-unit", split: true, added: true, proposal: `{"batches":[{"reuse":1,"draft":2},{"reuse":2}]}`, expected: []developmentplan.PlanNote{{Draft: "draft-extra", Batch: "first"}, {Draft: "draft-input", Batch: "second"}}},
				{name: "split-explicit-removal", split: true, proposal: `{"removed":[{"draft":1,"reason":"removed draft responsibility"}]}`, expected: []developmentplan.PlanNote{{Draft: "draft-input", Removed: true, Reason: "removed draft responsibility"}}},
				{name: "split-needs-removal", split: true, added: true, proposal: `{"batches":[{"reuse":1,"draft":2},{"reuse":2,"draft":2}]}`, failure: "draft unit 1"},
				{name: "split-removal-conflicts-with-current-association", split: true, proposal: `{"batches":[{"reuse":1,"draft":1},{"reuse":2}],"removed":[{"draft":1,"reason":"removed draft responsibility"}]}`, failure: "removed 第 1 项：须选择没有单元承接的草案单元"},
				{name: "omitted-batches", proposal: `{}`, expected: []developmentplan.PlanNote{{Draft: "draft-input", Batch: "first"}, {Draft: "draft-output", Batch: "second"}}},
				{name: "reused-batches", proposal: `{"batches":[{"reuse":1},{"reuse":2}]}`, expected: []developmentplan.PlanNote{{Draft: "draft-input", Batch: "first"}, {Draft: "draft-output", Batch: "second"}}},
				{name: "matching-identities", matching: true, proposal: `{}`},
				{name: "removed-draft", initial: `{"verificationTier":"FINAL","batches":[{"reuse":1,"draft":1},{"reuse":2}],"removed":[{"draft":2,"reason":"merged into first"}]}`, proposal: `{}`, expected: []developmentplan.PlanNote{{Draft: "draft-input", Batch: "first"}, {Draft: "draft-output", Removed: true, Reason: "merged into first"}}},
				{name: "explicit-association", proposal: `{"batches":[{"reuse":1,"draft":2},{"reuse":2,"draft":1}]}`, expected: []developmentplan.PlanNote{{Draft: "draft-output", Batch: "first"}, {Draft: "draft-input", Batch: "second"}}},
				{name: "explicit-removal", proposal: `{"batches":[{"reuse":1},{"reuse":2}],"removed":[{"draft":2,"reason":"merged into first"}]}`, expected: []developmentplan.PlanNote{{Draft: "draft-output", Removed: true, Reason: "merged into first"}, {Draft: "draft-input", Batch: "first"}}},
				{name: "removal-needs-reason", proposal: `{"removed":[{"draft":2,"reason":""}]}`, failure: "removed 第 1 项.reason：不能为空"},
				{name: "replacement-needs-removal", proposal: `{"batches":[{"reuse":1,"draft":2},{"reuse":2}]}`, failure: "draft unit 1"},
				{name: "removed-batch-needs-draft-reason", proposal: `{"batches":[{"reuse":1}],"removed":[{"reuse":2,"reason":"merged into first"}]}`, failure: "draft unit 2"},
				{name: "added-draft", added: true, proposal: `{}`, failure: "draft unit 3"},
				{name: "removed-draft-unit", removed: true, proposal: `{}`, expected: []developmentplan.PlanNote{{Draft: "draft-output", Batch: "second"}}},
				{name: "removed-draft-reassociated", initial: `{"verificationTier":"FINAL","batches":[{"reuse":1,"draft":1},{"reuse":2}],"removed":[{"draft":2,"reason":"merged into first"}]}`, proposal: `{"batches":[{"reuse":1},{"reuse":2,"draft":2}]}`, expected: []developmentplan.PlanNote{{Draft: "draft-output", Batch: "second"}, {Draft: "draft-input", Batch: "first"}}},
			} {
				t.Run(scenario.name, func(t *testing.T) {
					draft := nativePlanForInheritance()
					draft.VerificationTier, draft.CheckpointGroups, draft.CheckpointReason = "FINAL", nil, ""
					if !scenario.matching {
						draft.Batches[0].ID, draft.Batches[1].ID = "draft-input", "draft-output"
					}
					if scenario.split {
						draft.Batches = draft.Batches[:1]
					}
					input := readinessProposalInput(t, draft)
					if preparation {
						input.Handler, input.Review, input.Validation = "engine.development.plan.v1", nil, &workflow.ValidationInput{}
					}
					wrap := func(plan string) []byte {
						if preparation {
							return []byte(`{"granularityReview":` + plan + `}`)
						}
						return []byte(`{"findings":[],"granularityReview":` + plan + `}`)
					}
					initial := scenario.initial
					if initial == "" && scenario.split {
						initial = `{"verificationTier":"FINAL","batches":[{"reuse":1,"draft":1},{"reuse":2,"draft":1}]}`
					}
					if initial == "" {
						initial = `{"verificationTier":"FINAL","batches":[{"reuse":1,"draft":1},{"reuse":2,"draft":2}]}`
					}
					original, err := DecodeResultWithFacts(input, "first", wrap(initial), "original-native", nil, nil)
					if err != nil {
						t.Fatal("initial proposal", err)
					}
					if preparation {
						input.ApprovedPlan = original.Result.Validation.GranularityReview
					} else {
						input.ApprovedPlan = original.Result.Review.GranularityReview
					}
					input.PlanRedo = &workflow.PlanRedo{Reason: "local correction"}
					if scenario.added {
						extra := draft.Batches[0]
						extra.ID = "draft-extra"
						extra.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "extra-task", Description: "extra capability"}}
						draft.Batches = append(draft.Batches, extra)
					}
					if scenario.removed {
						draft.Batches = draft.Batches[1:]
					}
					input.RouteDraft = draft
					frozen, err := json.Marshal(input)
					if err != nil {
						t.Fatal(err)
					}
					var restored workflow.WorkerInput
					if err := json.Unmarshal(frozen, &restored); err != nil {
						t.Fatal(err)
					}
					for _, current := range []workflow.WorkerInput{input, restored} {
						raw := wrap(scenario.proposal)
						event, err := DecodeResultWithFacts(current, "retry", raw, "retry-native", nil, nil)
						if scenario.failure != "" {
							if err == nil || !strings.Contains(err.Error(), scenario.failure) {
								t.Fatal("missing draft reason accepted", err)
							}
							continue
						}
						if err != nil {
							t.Fatal("unchanged draft facts rejected", err)
						}
						plan := event.Result.Review
						var notes []developmentplan.PlanNote
						if plan != nil {
							notes = plan.GranularityReview.Notes
						} else {
							notes = event.Result.Validation.GranularityReview.Notes
						}
						if !reflect.DeepEqual(notes, scenario.expected) {
							t.Fatalf("draft accounting changed: got %+v want %+v", notes, scenario.expected)
						}
					}
				})
			}
		})
	}
}
