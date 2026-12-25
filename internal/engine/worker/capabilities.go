package worker

import (
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/workflow"
)

// NativeCommands identifies implementation duties. Their native command tools
// use the host's permissions; workflow decisions still belong to the engine.
func NativeCommands(handler string) bool {
	switch handler {
	case definition.HandlerDevelopmentBatch, definition.HandlerRepair, definition.HandlerMergeResolve:
		return true
	default:
		return false
	}
}

// ManagedToolRefusal is the hook reason returned when a managed worker calls a native tool.
func ManagedToolRefusal(handler string) string {
	return "issued host workers must use formal-gates worker tools; native tools bypass the issued workspace and edit checks. " + ManagedToolInstructions(handler)
}

func ManagedToolInstructions(handler string) string {
	text := "Use only formal-gates worker operations for this duty. Do not invoke native tools or rerun commands. A formal-gates tool restriction does not establish HOST_PERMISSION_DENIED. Continue in this session with worker operation=workspace, then use operation=submit."
	if handler == definition.HandlerGate {
		text += " action=context returns checkResults with the rest of the evidence. Read toolCalls or nativeCalls by section, then select an entry and a record from its index to read the original. Verify the source and snapshot before applying evidence to the current candidate. Keep independent QA outside this review."
	}
	return text
}

// EditCheckDefinitions returns the signed check declarations attached to edits.
func EditCheckDefinitions(input workflow.WorkerInput) []plan.DevelopmentCheck {
	if input.Handler != definition.HandlerDevelopmentBatch && input.Handler != definition.HandlerRepair {
		return nil
	}
	if input.Validation != nil && input.Validation.Development != nil {
		return input.Validation.Development.Batch.Checks
	}
	if input.Handler == definition.HandlerRepair {
		return input.RepairChecks
	}
	return nil
}
