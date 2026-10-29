package protocol

import (
	"fmt"
	"strconv"
	"strings"

	"formal-gates/internal/engine/authoring"
	"formal-gates/internal/engine/decision"
)

// admitDevelopmentHandoff enters the existing recovery decision path without
// recording a failure. The run keeps its host, work binding and logical task.
func (e *Engine) admitDevelopmentHandoff(state *State, request *DevelopmentHandoffRequest, nextRevision uint64) (string, error) {
	action, reason := request.ActionID, request.Reason
	pending, active := state.PendingActions[action]
	spawn, started := state.SpawnReceipts[action]
	if _, issued := state.WorkerInput(action, e.cfg.Definition); !issued || !active || !started || !inflightWitnessReceipt(spawn.Status) || spawn.agentIdentity() == "" || strings.TrimSpace(reason) == "" || state.validationRole(pending.Task, e.cfg.Definition) != authoring.HandlerDevelopmentBatch {
		return "", fmt.Errorf("HANDOFF_BINDING: current unfinished developer and actual user reason required")
	}
	for _, previous := range state.RecoveryRecords {
		if previous.Handoff && previous.ActionID == action && previous.AttemptID == pending.AttemptID && previous.RequestID != "" && !state.PendingAsks[previous.RequestID].Resolved {
			return previous.RequestID, nil
		}
	}
	var pendingResume bool
	if recovery, exists := state.pendingAttemptRecovery(action, pending.AttemptID); exists {
		for _, intent := range state.PendingHostActions {
			if recovery.Action == RecoveryWait && intent.Resume != nil && intent.Correlation == recovery.RequestID && intent.Resume.WorkerActionID == action && intent.Resume.AttemptID == pending.AttemptID {
				pendingResume = true
			}
		}
		if !pendingResume {
			return recovery.RequestID, nil
		}
	}
	record := RecoveryRecord{Handoff: true, ActionID: action, Task: pending.Task, AttemptID: pending.AttemptID, Action: RecoveryAsk, Detail: reason, Revision: nextRevision}
	if pendingResume {
		record.RequestID = "recover:" + action + ":" + strconv.FormatUint(nextRevision, 10)
		state.PendingAsks[record.RequestID] = PendingAsk{RequestID: record.RequestID, Control: ControlRecovery}
	} else if !state.registerRecoveryAsk(&record, nextRevision) {
		return "", fmt.Errorf("HANDOFF_BINDING: current recovery must settle first")
	}
	ask := state.PendingAsks[record.RequestID]
	ask.Options = []AskOption{{ID: "fresh", Label: "Transfer unfinished work to a new developer on the same host"}, {ID: "abort", Label: "Abort the run"}}
	if pendingResume {
		ask.Options = append([]AskOption{{ID: "resume", Label: "resume"}}, ask.Options...)
	}
	state.PendingAsks[record.RequestID] = ask
	state.RecoveryRecords = append(state.RecoveryRecords, record)
	return record.RequestID, nil
}

// HandoffResume identifies a previously chosen native resume that a confirmed
// handoff must reconcile before it can replace the same execution.
func (state *State) HandoffResume(request string) (HostActionIntent, bool, error) {
	record, known := state.recoveryRequest(request)
	if !known || !record.Handoff {
		return HostActionIntent{}, false, nil
	}
	var original HostActionIntent
	for _, intent := range state.PendingHostActions {
		if intent.Resume == nil || intent.Resume.WorkerActionID != record.ActionID || intent.Resume.AttemptID != record.AttemptID {
			continue
		}
		decision, found := state.Decisions[intent.Correlation]
		if !found || decision.Control != ControlRecovery || decision.Choice != "resume" || original.ActionID != "" {
			return HostActionIntent{}, false, fmt.Errorf("HANDOFF_PENDING: original resume identity is not uniquely established")
		}
		original = intent
	}
	return original, original.ActionID != "", nil
}

func (e *Engine) acceptHandoffResume(state *State, request string, revision uint64) error {
	intent, pending, err := state.HandoffResume(request)
	if err != nil || !pending {
		return err
	}
	observations, unclaimed := 0, false
	for _, fact := range e.sourceFacts.Facts {
		if fact.Source == decision.SourceHost && fact.Key == "native-invocation:"+intent.ActionID {
			observations++
			unclaimed = fact.Value == "UNCLAIMED"
		}
	}
	if observations != 1 || !unclaimed {
		return fmt.Errorf("HANDOFF_PENDING: original resume has a native reservation or lacks an observation")
	}
	worker, attempt, current := state.workerActionTarget(intent.Resume.WorkerActionID)
	if !current || e.cfg.WorkerExecutionStopped == nil {
		return fmt.Errorf("HANDOFF_PENDING: original worker stop cannot be verified")
	}
	stopped, err := e.cfg.WorkerExecutionStopped(worker, attempt)
	if err != nil {
		return err
	}
	if !stopped {
		return fmt.Errorf("HANDOFF_PENDING: original worker is not confirmed stopped")
	}
	digest, err := e.facts().Digest()
	if err != nil {
		return err
	}
	state.retireNative(intent, "WITHDRAWN", digest, nil, revision)
	return nil
}
