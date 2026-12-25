package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

// The requirement decision covers the unfinished business duty even when its
// last execution is over. CARRY keeps its allowance; REDO replaces the duty.
func TestEndedWorkRequiresRequirementDisposition(t *testing.T) {
	t.Parallel()
	for _, disposition := range []string{"CARRY", "REDO"} {
		for _, reopen := range []bool{false, true} {
			name := disposition + map[bool]string{false: "/normal", true: "/reopen"}[reopen]
			t.Run(name, func(t *testing.T) {
				d := newValidationDriver(t, "quality")
				oldID, original := d.action("engine.development.batch.v6")
				task := original.Binding.Task
				for i := 0; i < attemptLimit; i++ {
					id, in := d.action("engine.development.batch.v6")
					oldID = id
					if in.Binding.Task != task {
						t.Fatal("mechanical retry changed duty")
					}
					d.receipt(id)
					d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomeRuntimeError, FailureClass: definition.FailureAgentRecoverable, PayloadDigest: string(d.eventID())}})
				}
				if reopen {
					d.reopen()
					d.drive()
				}
				before, err := d.f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				prior := before.State.EndedAttempts()[task]
				evidence, _ := json.Marshal(before.State.RejectedResults)
				matches := 0
				for _, work := range d.run.RequirementWork {
					if work.Task == task {
						matches++
						if work.ActionID != oldID || work.RequirementRevision != original.Binding.RequirementRevision {
							t.Fatalf("work lost original current attempt: %+v", work)
						}
					}
				}
				if matches != 1 {
					t.Fatalf("unfinished exhausted duty must occur once in user's work decision; got %d, work=%+v", matches, d.run.RequirementWork)
				}
				redo := ""
				if disposition == "REDO" {
					redo = oldID
				}
				priorPlan := before.State.ReadinessProposal()
				confirmValidationWork(d, redo)
				if reopen {
					d.reopen()
				}
				d.drive()
				snap, err := d.f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				if disposition == "CARRY" {
					for _, in := range d.run.ValidationInputs {
						if in.Handler == "engine.development.batch.v6" {
							t.Fatal("CARRY reset exhausted duty by issuing new work")
						}
					}
					kept := snap.State.EndedAttempts()[task]
					if kept.BusinessFailures != prior.BusinessFailures || kept.MaxAttempts != prior.MaxAttempts || !kept.BudgetExhausted() {
						t.Fatalf("CARRY changed retry allowance: before=%+v after=%+v", prior, kept)
					}
					if works := stoppedWorks(d); len(works) != 1 || works[0].ActionID != kept.ActionID {
						t.Fatal("CARRY lost the judgment of its original work", works)
					}
					sendBackStoppedWork(d)
				} else {
					if works := stoppedWorks(d); len(works) != 0 {
						t.Fatal("REDO left the prior work to be judged", works)
					}
					if _, active := snap.State.EndedAttempts()[task]; active {
						t.Fatal("REDO kept a parallel retry authority")
					}
				}
				refreshValidationPlan(d, priorPlan)
				id, in := d.action("engine.development.batch.v6")
				if disposition == "CARRY" && (in.Binding.Task != task || in.Binding.RequirementRevision != original.Binding.RequirementRevision) {
					t.Fatal("CARRY rewrote signed original responsibility")
				}
				if disposition == "REDO" && in.Binding.Task == task {
					t.Fatal("REDO did not replace responsibility")
				}
				d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "input contract"}})
				d.materialize()
				d.materialize()
				gate, gi := d.action("engine.gate.v3")
				d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
				d.reopen()
				d.drive()
				if d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Status != "COMPLETE" {
					t.Fatal("decided duty cannot complete")
				}
				if d.run.Adjudication != nil {
					t.Fatal("the completed duty is still judged", d.run.Adjudication)
				}
				after, err := d.f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				raw, _ := json.Marshal(after.State.RejectedResults)
				if !bytes.Equal(evidence, raw) {
					t.Fatal("requirement disposition rewrote original rejected execution evidence")
				}
			})
		}
	}
}

// Failed executions remain decisions about the same duty across both pre-wave
// authoring and frozen validation targets, including a carried invalidated wave.
func TestEndedValidationWorkRetainsItsOwnerAcrossRequirementChange(t *testing.T) {
	t.Parallel()
	for _, role := range []string{"engine.qa.design.v6", "engine.qa.review.rationale.v2", "engine.qa.execution.v4", "engine.gate.v3"} {
		for _, redo := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/redo=%t", role, redo), func(t *testing.T) {
				d := newValidationDriver(t, "blackbox", "quality")
				retainNativeEvidence(t, d.f)
				if role == "engine.qa.execution.v4" || role == "engine.gate.v3" {
					d.reviewReady()
				} else if role == "engine.qa.review.rationale.v2" {
					id, in := d.action("engine.qa.design.v6")
					m := simpleManifest(in)
					d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m})
					d.drive()
				}
				id, original := d.action(role)
				for i := 0; i < attemptLimit; i++ {
					id, in := d.action(role)
					if in.Binding != original.Binding {
						t.Fatal("retry changed signed responsibility")
					}
					d.receipt(id)
					d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomeRuntimeError, FailureClass: definition.FailureAgentRecoverable, PayloadDigest: string(d.eventID())}})
				}
				snap, err := d.f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				ended := snap.State.EndedAttempts()[original.Binding.Task]
				id = ended.ActionID
				raw, _ := json.Marshal(snap.State.RejectedResults)
				matched := 0
				for _, w := range d.run.RequirementWork {
					if w.Task == original.Binding.Task {
						matched++
						if w.ActionID != id || w.ResultDigest != snap.State.RejectedResults[id].Payload.Digest {
							t.Fatal("requirement package does not bind last execution evidence")
						}
					}
				}
				if matched != 1 {
					t.Fatalf("duty occurs %d times: %+v", matched, d.run.RequirementWork)
				}
				selected := ""
				if redo {
					selected = id
				}
				var candidate qa.ValidationCandidate
				if role == "engine.qa.execution.v4" || role == "engine.gate.v3" {
					candidate = *d.run.Validation.Candidate
				}
				if role == "engine.qa.execution.v4" && !redo {
					// A different target's REDO invalidates the wave, while this
					// exhausted QA duty is explicitly carried with its old binding.
					selected, _ = d.gateAction("quality")
				}
				priorPlan := snap.State.ReadinessProposal()
				confirmValidationWork(d, selected)
				d.reopen()
				d.drive()
				d.drive()
				if !redo {
					if works := stoppedWorks(d); len(works) != 1 || works[0].ActionID != id {
						t.Fatal("carry lost exhausted target", works)
					}
					sendBackStoppedWork(d)
				} else {
					if _, present := d.run.EndedAttempts[original.Binding.Task]; present {
						t.Fatal("redo retained ended control")
					}
					if works := stoppedWorks(d); len(works) != 0 {
						t.Fatal("redo left the prior work to be judged", works)
					}
				}
				refreshValidationPlan(d, priorPlan)
				if candidate.Identity != "" && (redo || selected != "") {
					materializeUnchangedCandidate(d, candidate)
				}
				if redo && role == "engine.qa.review.rationale.v2" {
					design, di := d.action("engine.qa.design.v6")
					m := di.Manifest
					d.business(design, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Manifest: &m})
				}
				d.drive()
				id, in := d.action(role)
				if !redo && in.Binding != original.Binding || redo && in.Binding.Task == original.Binding.Task {
					t.Fatal("requirement decision changed the wrong responsibility")
				}
				if !redo {
					a := d.run.Attempts[in.Binding.Task]
					if a.BusinessFailures != attemptLimit || a.MaxAttempts != attemptLimit+1 {
						t.Fatalf("carry reset allowance: %+v", a)
					}
				}
				switch role {
				case "engine.qa.design.v6":
					m := simpleManifest(in)
					d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m})
				case "engine.qa.review.rationale.v2":
					r := approvedReview(in.Manifest)
					d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &r})
				case "engine.qa.execution.v4":
					r := executionFor(in)
					tool, environment := workflow.ExecutionIdentities(in.ExecutionFacts)
					d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &r, Tool: tool, Environment: environment})
				case "engine.gate.v3":
					d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS"})
				}
				if candidate.Identity == "" {
					dev, di := d.action("engine.development.batch.v6")
					d.business(dev, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "input behavior"}})
					d.drive()
					d.materialize()
					d.drive()
				}
				if role == "engine.qa.design.v6" {
					rid, ri := d.action("engine.qa.review.rationale.v2")
					r := approvedReview(ri.Manifest)
					d.business(rid, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Review: &r})
				}
				if candidate.Identity == "" {
					d.drive()
					d.materialize()
				}
				d.drive()
				if role != "engine.qa.execution.v4" {
					qa, qi := d.action("engine.qa.execution.v4")
					r := executionFor(qi)
					tool, environment := workflow.ExecutionIdentities(qi.ExecutionFacts)
					d.business(qa, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Execution: &r, Tool: tool, Environment: environment})
				}
				if role != "engine.gate.v3" {
					gate, gi := d.gateAction("quality")
					d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
				}
				d.reopen()
				d.drive()
				if w := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]; w.Status != "COMPLETE" {
					t.Fatalf("current wave not complete: %+v", w)
				}
				after, err := d.f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				got, _ := json.Marshal(after.State.RejectedResults)
				if !bytes.Equal(raw, got) {
					t.Fatal("original rejected payload changed")
				}
				if len(d.run.EndedAttempts) != 0 {
					t.Fatal("completed work retained retry control")
				}
			})
		}
	}
}

func TestRepeatedRequirementCarryKeepsOriginalRetryBinding(t *testing.T) {
	t.Parallel()
	for _, redo := range []bool{false, true} {
		t.Run(fmt.Sprintf("replace=%t", redo), func(t *testing.T) {
			d := newValidationDriver(t, "quality")
			_, original := d.action("engine.development.batch.v6")
			fail := func() string {
				id, in := d.action("engine.development.batch.v6")
				if in.Binding != original.Binding {
					t.Fatal("same duty changed binding")
				}
				d.receipt(id)
				d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomeRuntimeError, FailureClass: definition.FailureAgentRecoverable, PayloadDigest: string(d.eventID())}})
				return id
			}
			for range attemptLimit {
				fail()
			}
			confirmValidationWork(d, "")
			d.drive()
			sendBackStoppedWork(d)
			refreshValidationPlan(d, commandPlan())
			last := fail()
			for _, w := range d.run.RequirementWork {
				if w.Task == original.Binding.Task && (w.ActionID != last || w.RequirementRevision != original.Binding.RequirementRevision) {
					t.Fatalf("carried retry work changed its signed revision: %+v, binding=%+v", w, original.Binding)
				}
			}
			selected := ""
			if redo {
				selected = last
			}
			confirmValidationDocument(d, selected, nil, validationDocument+"\n\n", false)
			if redo {
				refreshValidationPlan(d, commandPlan())
			}
			d.reopen()
			d.drive()
			if redo {
				id, in := d.action("engine.development.batch.v6")
				if in.Binding.Task == original.Binding.Task {
					t.Fatal("redo retained old duty")
				}
				confirmValidationDocument(d, "", nil, validationDocument+"\n\n\n", false)
				refreshValidationPlan(d, commandPlan())
				d.reopen()
				d.drive()
				if _, old := d.run.EndedAttempts[original.Binding.Task]; old {
					t.Fatal("later carry revived replaced duty")
				}
				if got := d.run.ValidationInputs[id].Binding; got != in.Binding {
					t.Fatal("replacement carry rewrote signed work")
				}
			} else {
				a := d.run.EndedAttempts[original.Binding.Task]
				if a.BusinessFailures != attemptLimit+1 || a.MaxAttempts != attemptLimit+1 || !a.BudgetExhausted() {
					t.Fatalf("second carry reset finite allowance: %+v", a)
				}
				if works := stoppedWorks(d); len(works) != 1 || works[0].Stopped.Failures != attemptLimit+1 {
					t.Fatal("the carried work is not judged after its additional attempt", works)
				}
				for _, in := range d.run.ValidationInputs {
					if in.Handler == "engine.development.batch.v6" {
						t.Fatal("exhausted carried work was auto-issued")
					}
				}
			}
		})
	}
}

func TestCarriedRepairRemainsOwedWhileAnotherTargetIsRedone(t *testing.T) {
	t.Parallel()
	for _, thaw := range []bool{false, true} {
		t.Run(fmt.Sprintf("thaw=%t", thaw), func(t *testing.T) {
			d, finding, wave := validationWithGateFinding(t)
			resolveGateFinding(d, finding, wave)
			_, original := d.action("engine.repair.v7")
			for i := 0; i < attemptLimit; i++ {
				id, _ := d.action("engine.repair.v7")
				d.receipt(id)
				d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomeRuntimeError, FailureClass: definition.FailureAgentRecoverable, PayloadDigest: string(d.eventID())}})
			}
			var redo string
			for _, work := range d.run.RequirementWork {
				if work.Task.Step == "validation.gate" {
					redo = work.ActionID
				}
			}
			if redo == "" {
				t.Fatalf("missing completed gate: %+v", d.run.RequirementWork)
			}
			originalState, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			oldGate := originalState.State.Results[redo]
			confirmValidationWork(d, redo)
			d.reopen()
			d.drive()
			found := false
			for _, work := range d.run.RequirementWork {
				if work.Task == original.Binding.Task {
					found = true
				}
			}
			if !found {
				t.Fatalf("carried repair disappeared while requirement target awaits redo: %+v", d.run.RequirementWork)
			}
			if works := stoppedWorks(d); len(works) != 1 || works[0].ActionID != d.run.EndedAttempts[original.Binding.Task].ActionID {
				t.Fatal("the carried repair is not judged", works)
			}
			if thaw {
				d.chooseValidation(workflow.ValidationRequest{Kind: "THAW", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", AffectedCases: []string{"normal"}}, "")
				d.reopen()
				d.drive()
				if _, active := d.run.EndedAttempts[original.Binding.Task]; active {
					t.Fatal("THAW kept carried repair control")
				}
				if works := stoppedWorks(d); len(works) != 0 {
					t.Fatal("THAW left the carried repair to be judged", works)
				}
				for _, in := range d.run.ValidationInputs {
					if in.Handler == "engine.repair.v7" {
						t.Fatal("THAW revived previously carried repair")
					}
				}
				refreshValidationPlan(d, commandPlan())
				d.action("engine.qa.design.v6")
				return
			}
			if len(d.run.AdapterIntents) != 0 {
				t.Fatal("candidate issued before carried repair finished")
			}
			before, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(before.State.RejectedResults)
			sendBackStoppedWork(d)
			refreshValidationPlan(d, commandPlan())
			id, in := d.action("engine.repair.v7")
			if in.Binding != original.Binding || d.run.Attempts[in.Binding.Task].BusinessFailures != attemptLimit || d.run.Attempts[in.Binding.Task].MaxAttempts != attemptLimit+1 {
				t.Fatal("carried repair changed signed duty or allowance")
			}
			repairResult := gateRepairResult(in)
			d.business(id, repairResult)
			d.verifyRepair(repairResult)
			d.materialize()
			if d.run.Validation.Waves[0].Status != "REPAIRED" {
				t.Fatal("accepted repair did not settle original duty")
			}
			d.materialize()
			d.recordExecutionScope(qa.ReviewBlackbox, "normal")
			gate, gi := d.gateAction("quality")
			if gi.Binding.Task == oldGate.Validation.Binding.Task {
				t.Fatal("carried repair discharged explicitly redone gate")
			}
			d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
			qaDispatch, qi := d.action("engine.qa.execution.v4")
			if qi.Execution.Scope != qa.ScopeAffected {
				t.Fatal("repair changed its required affected scope")
			}
			r := executionFor(qi)
			tool, environment := workflow.ExecutionIdentities(qi.ExecutionFacts)
			d.business(qaDispatch, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Execution: &r, Tool: tool, Environment: environment})
			d.assertRequiredValidationComplete(qa.ScopeAffected)
			d.reopen()
			d.drive()
			if d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Status != "COMPLETE" {
				t.Fatal("carried repair and redone gate did not complete")
			}
			after, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			got, _ := json.Marshal(after.State.RejectedResults)
			if !bytes.Equal(raw, got) {
				t.Fatal("repair carry changed original failure evidence")
			}
			archived := false
			for _, result := range after.State.ObsoleteResults[redo] {
				if reflect.DeepEqual(result, oldGate) {
					archived = true
				}
			}
			if !archived {
				t.Fatal("gate REDO lost original result")
			}
		})
	}
}

func TestRequirementBarrierSettlesFailedAttemptByItsDecision(t *testing.T) {
	t.Parallel()
	for _, redo := range []bool{false, true} {
		t.Run(fmt.Sprintf("redo=%t", redo), func(t *testing.T) {
			d := newValidationDriver(t, "quality")
			_, original := d.action("engine.development.batch.v6")
			// Every attempt but the last ends before the requirement change.
			for earlier := 1; earlier < attemptLimit; earlier++ {
				first, _ := d.action("engine.development.batch.v6")
				d.receipt(first)
				d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: first, Provider: fixtureProvider, Outcome: workflow.OutcomeRuntimeError, FailureClass: definition.FailureAgentRecoverable, PayloadDigest: fmt.Sprintf("execution %d failed", earlier)}})
			}
			id, in := d.action("engine.development.batch.v6")
			d.receipt(id)
			operation, err := fixtureExecution(t, d.f, id)
			if err != nil {
				t.Fatal(err)
			}
			var choices []workflow.RequirementWorkDecision
			for _, w := range d.run.RequirementWork {
				disposition := workflow.RequirementWorkCarry
				if redo && w.Task == original.Binding.Task {
					disposition = workflow.RequirementWorkRedo
				}
				choices = append(choices, workflow.RequirementWorkDecision{Work: w, Disposition: disposition, Reason: "explicitly decide the in-flight duty"})
			}
			document := validationDocument + "\n"
			revision := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(document)))
			receipt := driverState(t, d).CurrentIntakeConfirmation()
			if err := os.WriteFile(filepath.Join(d.f.root, receipt.RequirementSource), []byte(document), 0600); err != nil {
				t.Fatal(err)
			}
			intake, err := intakeFiles{}.prepareConfirmed(d.f.root, receipt, true)
			if err != nil {
				t.Fatal(err)
			}
			pkg := workflow.RequirementDecisionPackage{Intake: &intake.IntakeCandidate, CandidateRevision: revision, DeltaDigest: "sha256:formatting", ImpactDigest: "sha256:work-selection", Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved, RedoStartReadiness: true, RedoRoute: true, Impact: &workflow.RequirementImpact{ChangedItems: []string{"document formatting"}, CarryReasons: []string{"public command and unaffected execution inputs remain unchanged"}}, WorkDecisions: choices}
			request, err := testkit.NewRequirementRequestEvent(d.eventID(), pkg, workflow.AskOption{ID: "proceed", Label: "Confirm"}, workflow.AskOption{ID: "abort", Label: "Keep requirement"})
			if err != nil {
				t.Fatal(err)
			}
			d.submit(request)
			failure := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Execution: operation.Ref, Provider: fixtureProvider, Outcome: workflow.OutcomeRuntimeError, FailureClass: definition.FailureAgentRecoverable, PayloadDigest: "second execution failed"}}
			ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
			arrival, run, _, err := d.f.submit(failure, "", false, *ended.Execution)
			if err != nil || arrival.Status != "QUARANTINED" {
				t.Fatal("the original failure was not held during the requirement change", arrival, err)
			}
			d.run = run
			d.reopen()
			d.drive()
			held := driverState(t, d)
			_, execution, err := held.Execution(operation.Ref)
			if err != nil || !reflect.DeepEqual(execution.Termination(), ended.Execution) || !reflect.DeepEqual(held.QuarantinedResults[string(failure.ID)].WorkerResultPayload, *failure.Result) {
				t.Fatal("the held result or terminal evidence changed across reopen", err)
			}
			if d.run.Attempts[in.Binding.Task].BusinessFailures != attemptLimit-1 {
				t.Fatal("held failure was consumed before decision")
			}
			ask := d.run.PendingRequirementAsk
			d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "proceed", Requirement: &workflow.RequirementDecisionPayload{RequirementDecisionPackage: workflow.RequirementDecisionPackage{Intake: pkg.Intake, CandidateRevision: revision, DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: pkg.Classification, RedoStartReadiness: pkg.RedoStartReadiness, RedoRoute: pkg.RedoRoute, Impact: pkg.Impact, WorkDecisions: choices}, BaseRevision: ask.BaseRevision, Reason: "confirm exact work dispositions"}}}.WithRequirementDocument(document))
			d.reopen()
			d.drive()
			snap, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if redo {
				if _, old := snap.State.EndedAttempts()[original.Binding.Task]; old {
					t.Fatal("held REDO reconstructed old ended duty")
				}
				if len(snap.State.ObsoleteResults[id]) != 1 || snap.State.ObsoleteResults[id][0].PayloadDigest != failure.Result.PayloadDigest {
					t.Fatal("held REDO lost exact original result")
				}
			} else {
				a := snap.State.EndedAttempts()[original.Binding.Task]
				if a.BusinessFailures != attemptLimit || a.MaxAttempts != attemptLimit || !a.BudgetExhausted() {
					t.Fatalf("held CARRY did not consume failure exactly once: %+v", a)
				}
				sendBackStoppedWork(d)
			}
			if redo {
				d.completeWorkerTerminations()
				d.drive()
			}
			refreshValidationPlan(d, commandPlan())
			dev, di := d.action("engine.development.batch.v6")
			if !redo && di.Binding != original.Binding || redo && di.Binding.Task == original.Binding.Task {
				t.Fatal("barrier decision lost duty identity")
			}
			before, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			d.submit(failure)
			after, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(before, after) {
				t.Fatal("duplicate held result consumed another attempt")
			}
			d.business(dev, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "input behavior"}})
			d.materialize()
			d.materialize()
			gate, gi := d.gateAction("quality")
			d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
			if d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Status != "COMPLETE" {
				t.Fatal("held decision did not complete")
			}
		})
	}
}
