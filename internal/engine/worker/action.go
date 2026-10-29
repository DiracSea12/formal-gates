package worker

import (
	"fmt"

	"formal-gates/internal/engine/authoring"
)

// workerAction is the executable role binding used by both material rendering
// and definition admission. QA modes are selected from their typed input.
func workerAction(handler string) (action string, independent, editable bool, err error) {
	switch handler {
	case authoring.HandlerReviewWorker:
		return "product-review", true, false, nil
	case authoring.HandlerReadinessPlan:
		return "start-readiness", true, false, nil
	case authoring.HandlerDevelopmentPlan:
		return "development-plan", false, false, nil
	case authoring.HandlerDevelopmentBatch:
		return "development-worker", false, true, nil
	case authoring.HandlerRepair:
		return "repair-worker", false, true, nil
	case authoring.HandlerMergeResolve:
		return "merge-resolution", false, true, nil
	case authoring.HandlerRepairVerify:
		return "repair-verification", false, false, nil
	case authoring.HandlerQADesign:
		return "qa-design", false, false, nil
	case authoring.HandlerQAReview:
		return "qa-review", true, false, nil
	case authoring.HandlerQAExecution:
		return "qa-execution", false, false, nil
	case authoring.HandlerValidationObservation:
		return "validation-observation", true, false, nil
	case authoring.HandlerGate:
		return "gate", true, false, nil
	default:
		return "", false, false, fmt.Errorf("unsupported worker role %s", handler)
	}
}
