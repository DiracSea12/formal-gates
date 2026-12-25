package worker

import (
	"fmt"

	"formal-gates/internal/engine/definition"
)

// workerAction is the executable role binding used by both material rendering
// and definition admission. QA modes are selected from their typed input.
func workerAction(handler string) (action string, independent, editable bool, err error) {
	switch handler {
	case definition.HandlerReviewWorker:
		return "product-review", true, false, nil
	case definition.HandlerReadinessPlan:
		return "start-readiness", true, false, nil
	case definition.HandlerDevelopmentPlan:
		return "development-plan", false, false, nil
	case definition.HandlerDevelopmentBatch:
		return "development-worker", false, true, nil
	case definition.HandlerRepair:
		return "repair-worker", false, true, nil
	case definition.HandlerMergeResolve:
		return "merge-resolution", false, true, nil
	case definition.HandlerRepairVerify:
		return "repair-verification", false, false, nil
	case definition.HandlerQADesign:
		return "qa-design", false, false, nil
	case definition.HandlerQAReview:
		return "qa-review", true, false, nil
	case definition.HandlerQAExecution:
		return "qa-execution", false, false, nil
	case definition.HandlerValidationObservation:
		return "validation-observation", true, false, nil
	case definition.HandlerGate:
		return "gate", true, false, nil
	default:
		return "", false, false, fmt.Errorf("unsupported worker role %s", handler)
	}
}
