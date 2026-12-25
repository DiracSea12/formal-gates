package workflow

import (
	"fmt"
	"formal-gates/internal/engine/definition"
	"strings"
)

// admitDevelopmentHandoff binds the actual user request to the exact current
// developer. The original writer must stop before a replacement receives work.
func (e *Engine) admitDevelopmentHandoff(state *State, request *DevelopmentHandoffRequest, revision uint64) (string, error) {
	pending, active := state.PendingActions()[request.ActionID]
	ref, exists := state.ExecutionRef(pending.Task)
	_, issued := state.WorkerInput(request.ActionID, e.cfg.Definition)
	if !issued || !active || !exists || strings.TrimSpace(request.Reason) == "" || state.validationRole(pending.Task, e.cfg.Definition) != definition.HandlerDevelopmentBatch {
		return "", fmt.Errorf("HANDOFF_BINDING: current unfinished developer and actual user reason required")
	}
	if recovery, pending := state.pendingAttemptRecovery(request.ActionID, pending.AttemptID); pending {
		return recovery.RequestID, nil
	}
	if _, err := state.WorkerExecutionIdentity(ref, e.cfg.Definition); err != nil {
		return "", fmt.Errorf("HANDOFF_BINDING: %w", err)
	}
	id := recoveryRequestID(request.ActionID, revision)
	state.PendingAsks[id] = PendingAsk{RequestID: id, Control: ControlRecovery, Execution: &ref, Handoff: request, Options: []AskOption{{ID: "fresh", Label: "由同一宿主的新开发者接手未完成工作", Default: true}, AbortOption()}}
	return id, nil
}
