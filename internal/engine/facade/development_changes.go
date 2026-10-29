package facade

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"formal-gates/internal/engine/decision"
	"formal-gates/internal/engine/protocol"
)

// PrepareReplan uses the existing complete requirement/plan confirmation and
// exact work dispositions. It accepts no unconfirmed batch definitions.
func (f *Facade) PrepareReplan(input RequirementChangeInput) (ControlCandidate, error) {
	run, err := f.Show()
	if err != nil {
		return ControlCandidate{}, err
	}
	if run.Status != "ACTIVE" || run.PendingRequirementAsk != nil {
		return ControlCandidate{}, fmt.Errorf("replan requires an active run without a requirement barrier")
	}
	if input.Classification != "" && input.Classification != protocol.RequirementClassificationPreserved || len(input.Redo) != 0 {
		return ControlCandidate{}, fmt.Errorf("replan keeps the requirement and topology; use ordinary requirement change for a changed requirement")
	}
	input.Classification = protocol.RequirementClassificationPreserved
	input.Redo = []string{"route"}
	candidate, err := f.PrepareControl(ControlInput{Request: protocol.ControlRequestRequirementChange, Requirement: &input})
	if err != nil {
		return ControlCandidate{}, err
	}
	if strings.TrimPrefix(candidate.Event.Request.Package.CandidateRevision, "sha256:") != strings.TrimPrefix(run.Review.RequirementRevision, "sha256:") {
		return ControlCandidate{}, fmt.Errorf("replan requires the original unchanged confirmed requirement bytes")
	}
	return candidate, nil
}
func (f *Facade) RequestWorkerHandoff(worker int, reason string) (Run, error) {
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
	event := protocol.Event{Kind: protocol.KindRequestControl, Request: &protocol.RequestPayload{
		Control: protocol.ControlRecovery, Handoff: &protocol.DevelopmentHandoffRequest{ActionID: ids[worker-1], Reason: reason},
	}}
	event.ID = protocol.EventID("handoff:" + controlDigest(struct {
		Run   string
		Event protocol.Event
	}{snap.State.RunID, event}))
	for {
		previous, exists := snap.State.Events[string(event.ID)]
		if !exists {
			break
		}
		resolved := false
		for _, recovery := range snap.State.RecoveryRecords {
			if recovery.RequestID == previous.Acceptance.RequestID && snap.State.Decisions[recovery.RequestID].Choice == "resume" {
				event.ID = protocol.EventID("handoff:" + controlDigest(struct {
					Run      string
					Event    protocol.Event
					Previous string
				}{snap.State.RunID, event, recovery.RequestID}))
				resolved = true
				break
			}
		}
		if !resolved {
			break
		}
	}
	_, err = f.engine.Submit(event, protocol.Observation{})
	release()
	if err != nil {
		return Run{}, err
	}
	return f.Show()
}

func (f *Facade) handoffResumeObservation(intent protocol.HostActionIntent) (protocol.Observation, error) {
	read := func() (decision.Observation, error) {
		value := "UNCLAIMED"
		dir := workerActionDirectory(f.stateDir, intent.Resume.WorkerActionID)
		entries, err := os.ReadDir(dir)
		if os.IsNotExist(err) {
			entries, err = nil, nil
		}
		if err != nil {
			return decision.Observation{}, err
		}
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			directory := filepath.Join(dir, entry.Name())
			_, err := os.Stat(filepath.Join(directory, "native-request.json"))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return decision.Observation{}, err
			}
			invocation, err := readNativeWorkerInvocation(f.root, f.runID, directory)
			if err != nil {
				return decision.Observation{}, err
			}
			if invocation.binding.ResumeActionID == intent.ActionID {
				value = "UNKNOWN"
			}
		}
		return decision.Observation{Facts: []decision.Fact{{Source: decision.SourceHost, Key: "native-invocation:" + intent.ActionID, Value: value}}}, nil
	}
	facts, err := read()
	return protocol.Observation{Facts: facts, Read: read}, err
}
