package app

import (
	"fmt"
	"strings"

	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

// PrepareReplan uses the existing complete requirement/plan confirmation and
// exact work dispositions. It accepts no unconfirmed batch definitions. The
// candidate is one submission: it opens the barrier, or binds the already open
// one, and the user's decision adopts it.
func (f *Application) PrepareReplan(input RequirementChangeInput) (ControlCandidate, error) {
	run, err := f.Show()
	if err != nil {
		return ControlCandidate{}, err
	}
	if run.Status != "ACTIVE" {
		return ControlCandidate{}, fmt.Errorf("replan requires an active run")
	}
	control := ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &input}
	if pending := run.PendingRequirementAsk; pending != nil {
		if pending.Package != nil {
			return ControlCandidate{}, fmt.Errorf("a prepared requirement revision already awaits its decision; decide it before replanning")
		}
		control.Ask = run.requirementAskPosition()
	}
	if input.Classification != "" && input.Classification != workflow.RequirementClassificationPreserved || len(input.Redo) != 0 {
		return ControlCandidate{}, fmt.Errorf("replan keeps the requirement and topology; use ordinary requirement change for a changed requirement")
	}
	input.Classification = workflow.RequirementClassificationPreserved
	input.Redo = []string{"route"}
	// A replan with changes is re-planned by the technical review (or, with
	// it closed, by the renewed plan preparation); only a reconfirmation
	// without changes replays the confirmed plan.
	if len(input.Impact.ChangedItems) != 0 {
		snapshot, err := f.engine.Load()
		if err != nil {
			return ControlCandidate{}, err
		}
		if snapshot.State.FlowNodeEnabled(string(review.StartReadiness)) {
			input.Redo = append(input.Redo, string(review.StartReadiness))
		}
	}
	candidate, err := f.PrepareControl(control)
	if err != nil {
		return ControlCandidate{}, err
	}
	if strings.TrimPrefix(candidate.Event.Request.Package.CandidateRevision, "sha256:") != strings.TrimPrefix(run.Review.RequirementRevision, "sha256:") {
		return ControlCandidate{}, fmt.Errorf("replan requires the original unchanged confirmed requirement bytes")
	}
	return candidate, nil
}
func (f *Application) RequestWorkerHandoff(caller host.Call, worker int, reason string) (Run, error) {
	release, err := f.acquireWriteWindow()
	if err != nil {
		return Run{}, err
	}
	snap, err := f.engine.Load()
	if err != nil {
		release()
		return Run{}, err
	}
	ids := workerActionOrder(snap.State.WorkerInputs(f.definition))
	if worker < 1 || worker > len(ids) {
		release()
		return Run{}, fmt.Errorf("handoff worker is not one of the current workers")
	}
	event := workflow.Event{Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{
		Control: workflow.ControlRecovery, Handoff: &workflow.DevelopmentHandoffRequest{ActionID: ids[worker-1], Reason: reason},
	}}
	event.ID = workflow.EventID("handoff:" + controlDigest(struct {
		Run   string
		Event workflow.Event
	}{snap.State.RunID, event}))
	release()
	_, run, err := f.submitAs(caller, event)
	return run, err
}
