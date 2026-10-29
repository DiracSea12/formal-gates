package worker

import "fmt"

// workerAction is the executable role binding used by both material rendering
// and definition admission. QA modes are selected from their typed input.
func workerAction(handler string) (action string, independent, editable bool, err error) {
	switch handler {
	case "engine.review.worker.v3":
		return "product-review", true, false, nil
	case "engine.readiness.plan.v6":
		return "start-readiness", true, false, nil
	case "engine.development.plan.v1":
		return "development-plan", false, false, nil
	case "engine.development.batch.v6":
		return "development-worker", false, true, nil
	case "engine.repair.v7":
		return "repair-worker", false, true, nil
	case "engine.merge.resolve.v3":
		return "merge-resolution", false, true, nil
	case "engine.repair.verify.v2":
		return "repair-verification", false, false, nil
	case "engine.qa.design.v6":
		return "qa-design", false, false, nil
	case "engine.qa.review.rationale.v2":
		return "qa-review", true, false, nil
	case "engine.qa.execution.v4":
		return "qa-execution", false, false, nil
	case "engine.validation.observation.v2":
		return "validation-observation", true, false, nil
	case "engine.gate.v3":
		return "gate", true, false, nil
	default:
		return "", false, false, fmt.Errorf("unsupported worker role %s", handler)
	}
}
