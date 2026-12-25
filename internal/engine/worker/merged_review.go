package worker

import (
	"encoding/json"
	"slices"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
)

// KeptReviewNotice tells a reviewer how to correct a refused case review.
const KeptReviewNotice = "已交的条目都会保留，只交要补和要改的，同编号以新交的为准。"

// MergeReview completes a case review with the decisions that its reviewer
// gave in the previous submission and leaves out of this one. A decision whose
// number is not asked for, or is given twice, is not carried on. It returns nil
// for a submission that holds no decisions.
func MergeReview(input workflow.WorkerInput, previous, body []byte) ([]byte, error) {
	var kept, submitted map[string]any
	if err := json.Unmarshal(body, &submitted); err != nil {
		return nil, err
	}
	if input.Handler != definition.HandlerQAReview || !Blank(submitted["interruptionReason"]) {
		return nil, nil
	}
	if previous == nil {
		return body, nil
	}
	if err := json.Unmarshal(previous, &kept); err != nil {
		return nil, err
	}
	for _, group := range qa.ReviewGroups() {
		field, _ := CaseReview{}.decisions(group)
		earlier, _ := kept[field].([]any)
		given, listed := submitted[field].([]any)
		if !listed && !Blank(submitted[field]) {
			continue
		}
		rows := slices.Clone(given)
		for _, index := range owedDecisions(input.Validation, group) {
			numbered := func(row any) bool {
				decision, _ := row.(map[string]any)
				return decision["entry"] == float64(index+1)
			}
			first := slices.IndexFunc(earlier, numbered)
			if first >= 0 && !slices.ContainsFunc(earlier[first+1:], numbered) && !slices.ContainsFunc(given, numbered) {
				rows = append(rows, earlier[first])
			}
		}
		if len(rows) > 0 {
			submitted[field] = rows
		}
	}
	return json.Marshal(submitted)
}
