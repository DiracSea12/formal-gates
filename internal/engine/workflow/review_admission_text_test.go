package workflow

import (
	"encoding/json"
	"strings"
	"testing"

	"formal-gates/internal/engine/review"
	"formal-gates/internal/settings"
)

func TestReviewAdmissionExplainsItsActualCauseAndCorrection(t *testing.T) {
	for _, scenario := range []struct{ name, problem, remedy string }{
		{"wrong task", "来自另一项任务", "提交自己的结果"},
		{"missing task", "没有对应的已签发审查任务", "由程序签发审查任务"},
		{"unconfirmed material", "需求版本尚未确认", "已确认完整需求"},
		{"redo material", "使用的是另一版需求", "最新确认的完整需求"},
		{"old redo task", "决定重做审查之前的任务", "重做后由程序签发"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			state := State{ReviewSeries: review.NewSetWithLimits(settings.DefaultRoundLimit, settings.DefaultRoundLimit, 0), IntakeConfirmationReceipt: &IntakeConfirmationReceipt{RequirementRevision: "confirmed-material"}}
			evidence := ReviewResultEvidence{Action: review.ProductReview, DispatchID: "original-task", RequirementRevision: "unconfirmed-material"}
			if scenario.name == "wrong task" {
				evidence.DispatchID = "other-task"
			}
			if scenario.name != "missing task" {
				state.ReviewSeries.ProductReview.DispatchRounds["original-task"] = review.RoundExecution{}
			}
			issued := uint64(0)
			if scenario.name == "redo material" || scenario.name == "old redo task" {
				state.ReviewSeries.ProductReview.FreshOwed = true
				state.ReviewSeries.ProductReview.FreshFloor = 2
			}
			if scenario.name == "old redo task" {
				evidence.RequirementRevision = "confirmed-material"
			}
			before, _ := json.Marshal(state)
			err := state.reviewAdmission(&evidence, "original-task", issued)
			if err == nil {
				t.Fatal("invalid original review was admitted")
			}
			for _, part := range []string{"问题：", "影响：", "建议改法：", scenario.problem, scenario.remedy} {
				if !strings.Contains(err.Error(), part) {
					t.Fatal("rejection lost its actual cause or correction", part, err)
				}
			}
			for _, detail := range []string{"original-task", "other-task", "confirmed-material", "unconfirmed-material", "sha256:"} {
				if strings.Contains(err.Error(), detail) {
					t.Fatal("internal identity replaced readable feedback", err)
				}
			}
			after, _ := json.Marshal(state)
			if string(before) != string(after) {
				t.Fatal("readable rejection changed original evidence")
			}
		})
	}
}
