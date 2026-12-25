package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

func TestExecutionScopeControlsDispatchAndAdmission(t *testing.T) {
	t.Parallel()
	for _, reopen := range []bool{false, true} {
		t.Run(map[bool]string{false: "normal", true: "reopened"}[reopen], func(t *testing.T) {
			t.Parallel()
			d := newValidationDriver(t, "blackbox", "quality")
			d.fixtureTool, d.fixtureEnvironment = "tool-v1", "environment-v1"
			d.reviewReady()
			qaDispatch, qi := d.action("engine.qa.execution.v4")
			prior := qi.Binding.Candidate
			report := executionFor(qi)
			d.business(qaDispatch, nativeExecutionResult(qi, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Execution: &report}))
			gate, gi := d.action("engine.gate.v3")
			d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "FAIL", Findings: []review.Finding{{Severity: "P2", Message: "invalid input prints wrong diagnostic"}}})
			wave := d.run.Validation.Waves[0]
			var finding string
			for id := range d.run.Validation.Findings {
				finding = id
			}
			resolution := workflow.FindingResolution{FindingID: finding, Decision: "NEW", RootCause: "diagnostic formatter", Severity: "P2", Reason: "observed actual output"}
			d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave.ID, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{resolution}}}})
			d.drive()
			repair, ri := d.action("engine.repair.v7")
			edit := workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "correct diagnostic", AffectedCases: []string{"invalid"}, CaseRuns: []workflow.RepairCaseEvidence{{Mode: qa.ReviewBlackbox, CaseID: "invalid", Result: qa.ExecutedPass, Procedure: "app run invalid", Observation: "correct diagnostic", Comparison: "matches specified error"}}}}
			d.business(repair, edit)
			d.verifyRepair(edit)
			d.fixtureTool, d.fixtureEnvironment = "tool-v2", "environment-v2"
			d.materialize()
			d.materialize()
			if reopen {
				d.reopen()
				d.drive()
			}

			for _, in := range d.run.ValidationInputs {
				if in.Handler == "engine.qa.execution.v4" {
					t.Fatal("QA dispatched before host fixed its execution scope")
				}
			}
			if d.run.Next.Operator == nil {
				t.Fatal("missing scope is not exposed as an operator boundary")
			}
			wave = d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
			d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave.ID, Validation: &workflow.ValidationObservation{Kind: "EXECUTION_SCOPE", Mode: qa.ReviewBlackbox, AffectedCases: []string{"invalid"}, Reason: "host checked diagnostic repair path; normal input remains unaffected"}}})
			d.drive()
			qaDispatch, qi = d.action("engine.qa.execution.v4")
			if qi.Execution.Scope != qa.ScopeAffected {
				t.Fatal("host scope changed the required AFFECTED wave")
			}
			raw, _ := json.Marshal(qi)
			var input map[string]json.RawMessage
			json.Unmarshal(raw, &input)
			var required []string
			json.Unmarshal(input["requiredCases"], &required)
			if len(required) != 1 || required[0] != "invalid" {
				t.Fatalf("signed input lacks exact host subset: %v", required)
			}
			before, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			beforeBytes, _ := json.Marshal(before.State)
			_, _, err = d.f.Submit(workflow.Event{ID: d.eventID(), Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave.ID, Validation: &workflow.ValidationObservation{Kind: "EXECUTION_SCOPE", Mode: qa.ReviewBlackbox, AffectedCases: []string{"normal", "invalid"}, Reason: "attempt to expand after dispatch"}}})
			if err == nil {
				t.Fatal("scope was mutable after dispatch")
			}
			after, _ := d.f.engine.Load()
			afterBytes, _ := json.Marshal(after.State)
			if !bytes.Equal(beforeBytes, afterBytes) {
				t.Fatal("rejected scope change mutated persistent state")
			}
			report = scopedExecutionReport(qi, prior, false)
			operation, err := fixtureExecution(t, d.f, qaDispatch)
			if err != nil {
				t.Fatal(err)
			}
			d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID())))
			ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
			outOfScopeExecutionResult := nativeExecutionResult(qi, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Execution: &report})
			accepted, run, _, err := d.f.submit(workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: qaDispatch, Execution: operation.Ref, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "out-of-scope-execution", Validation: &outOfScopeExecutionResult}}, "", false, *ended.Execution)
			if err != nil {
				t.Fatal(err)
			}
			d.run = run
			if accepted.Status != "REJECTED_INVALID_RESULT" {
				t.Fatalf("outside EXECUTED accepted: %s", accepted.Status)
			}
			original := qi.Binding
			d.drive()
			qaDispatch, qi = d.action("engine.qa.execution.v4")
			if qi.Binding.Task != original.Task || qi.Binding.WaveID != original.WaveID {
				t.Fatal("invalid result changed logical scope responsibility")
			}
			operation, err = fixtureExecution(t, d.f, qaDispatch)
			if err != nil {
				t.Fatal(err)
			}
			d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID())))
			// The judgment of the only host-selected case completes the scope:
			// the decoder carries the original PASS of every unselected case.
			context, err := d.f.dependencies.ExecutionContext(operation.Directory)
			if err != nil {
				t.Fatal(err)
			}
			judgment := []byte(`{"records":[{"case":2,"result":"EXECUTED_PASS","comparison":"The observed output and exit match the approved invalid input oracle"}]}`)
			legal, err := worker.DecodeResultWithFacts(context, d.eventID(), judgment, definition.Digest(judgment), nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			scoped := legal.Result.Validation
			if scoped.Checkpoint || !slices.Equal(scoped.Execution.Binding.ActualCaseIDs, []string{"invalid", "normal"}) || !slices.ContainsFunc(scoped.Execution.Records, func(row qa.ExecutionRecord) bool {
				return row.CaseID == "normal" && row.Provenance == qa.ProvenanceInherited && row.InheritedFromCandidate == prior
			}) {
				t.Fatalf("the selected judgment did not complete the scope with its inherited PASS: %+v", scoped)
			}
			legal.Result.Execution = operation.Ref
			ended = fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
			accepted, run, _, err = d.f.submit(legal, "", false, *ended.Execution)
			if err != nil {
				t.Fatal(err)
			}
			d.run = run
			if accepted.Status != "ACCEPTED" {
				t.Fatalf("legal exact subset and original PASS rejected: %s", accepted.Status)
			}
			d.drive()
			d.assertRequiredValidationComplete(qa.ScopeAffected)
			snapshot, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			originalWave := snapshot.State.Validation.Waves[1]
			for _, target := range originalWave.Targets {
				if target.Kind == "QA" && (len(target.RequiredCases) != 1 || target.RequiredCases[0] != "invalid" || target.ScopeReason == "") {
					t.Fatal("frozen host scope did not persist")
				}
			}
			if len(snapshot.State.RejectedResults) == 0 {
				t.Fatal("rejected out-of-scope evidence was lost")
			}
		})
	}
}
func scopedExecutionReport(in workflow.ValidationInput, prior string, inherit bool) qa.ExecutionReport {
	r := qa.ExecutionReport{Binding: *in.Execution}
	seen := map[string]bool{}
	for _, edge := range in.Whitelist.Entries {
		row := qa.ExecutionRecord{ReviewKind: edge.ReviewKind, SourceID: edge.SourceID, PointID: edge.PointID, CaseID: edge.CaseID, Result: qa.ExecutedPass, Provenance: qa.ProvenanceExecuted, Procedure: "run app with approved input", Observation: "captured command output and status", Comparison: "output agrees with approved oracle"}
		if index := slices.IndexFunc(in.ExecutionFacts, func(fact workflow.ExecutionFact) bool { return fact.CaseID == edge.CaseID }); index >= 0 {
			var err error
			row.Procedure, row.Observation, err = in.ExecutionFacts[index].Render()
			if err != nil {
				panic(err)
			}
		}
		if inherit && row.CaseID == "normal" {
			index := slices.IndexFunc(in.Inherited, func(record qa.ExecutionRecord) bool {
				return record.ReviewKind == edge.ReviewKind && record.SourceID == edge.SourceID && record.PointID == edge.PointID && record.CaseID == edge.CaseID
			})
			if index >= 0 {
				row = in.Inherited[index]
			} else {
				row.Provenance = qa.ProvenanceInherited
				row.InheritedFromCandidate = prior
				row.ReuseEvidence = "original normal input PASS outside host selected diagnostic repair scope"
				row.Procedure, row.Observation, row.Comparison = "", "", ""
			}
		}
		r.Records = append(r.Records, row)
		if !seen[row.CaseID] {
			r.Binding.ActualCaseIDs = append(r.Binding.ActualCaseIDs, row.CaseID)
			seen[row.CaseID] = true
		}
	}
	return r
}

func (d *validationDriver) recordExecutionScope(mode qa.ReviewKind, cases ...string) {
	d.t.Helper()
	wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave.ID, Validation: &workflow.ValidationObservation{Kind: "EXECUTION_SCOPE", Mode: mode, AffectedCases: cases, Reason: "host checked the repair and prior results; these cases require execution"}}})
	d.drive()
}

func repairedExecutionDriver(t *testing.T, drivers ...*validationDriver) *validationDriver {
	t.Helper()
	d, finding, wave := validationWithGateFinding(t, drivers...)
	resolveGateFinding(d, finding, wave)
	id, in := d.action("engine.repair.v7")
	if !d.mockNative {
		if err := os.WriteFile(filepath.Join(in.Workspace.Path, "app.go"), []byte("package main\nfunc main() { println(\"ordered\") }\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	edit := gateRepairResult(in)
	d.business(id, edit)
	d.verifyRepair(edit)
	d.materialize()
	d.materialize()
	return d
}

func rejectExecutionScope(d *validationDriver, cases ...string) {
	d.t.Helper()
	before, err := d.f.engine.Load()
	if err != nil {
		d.t.Fatal(err)
	}
	wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	_, _, err = d.f.Submit(workflow.Event{ID: d.eventID(), Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave.ID, Validation: &workflow.ValidationObservation{Kind: "EXECUTION_SCOPE", Mode: qa.ReviewBlackbox, AffectedCases: cases, Reason: "host scope submission for boundary validation"}}})
	if err == nil {
		d.t.Fatal("invalid execution scope was accepted")
	}
	after, _ := d.f.engine.Load()
	a, _ := json.Marshal(before.State)
	b, _ := json.Marshal(after.State)
	if !bytes.Equal(a, b) {
		d.t.Fatal("rejected host scope mutated persistent state")
	}
}

func TestExecutionScopeFollowsItsResponsibility(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, change := range []string{"route", "carry", "carry-route", "redo", "qa-retry"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			var d *validationDriver
			if change == "carry" {
				root := t.TempDir()
				base := snapshotRepoCommits(t, root)[0]
				d = repairedExecutionDriver(t, plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), "blackbox", "quality"))
			} else {
				d = repairedExecutionDriver(t)
			}
			d.recordExecutionScope(qa.ReviewBlackbox, "normal")
			original, input := d.action("engine.qa.execution.v4")
			candidate := *d.run.Validation.Candidate
			source := d.run.Validation.Waves[0].Candidate.Identity
			switch change {
			case "route":
				unlockRouteByRequirementRedo(d)
				d.confirmRoute(routeDecisionForGates([]string{"blackbox", "quality", "security"}))
			case "carry":
				priorPlan := driverState(t, d).ReadinessProposal()
				confirmValidationWork(d, "")
				refreshValidationPlan(d, priorPlan)
			case "carry-route":
				priorPlan := driverState(t, d).ReadinessProposal()
				confirmValidationWork(d, "")
				refreshValidationPlan(d, priorPlan)
				unlockRouteByRequirementRedo(d)
				d.confirmRoute(routeDecisionForGates([]string{"blackbox", "quality", "security"}))
			case "redo":
				priorPlan := driverState(t, d).ReadinessProposal()
				confirmValidationWork(d, original)
				refreshValidationPlan(d, priorPlan)
				materializeUnchangedCandidate(d, candidate)
			case "qa-retry":
				d.submit(workflow.Event{Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: workflow.ControlValidation, Options: []workflow.AskOption{{ID: "approve", Label: "Repeat selected QA"}}, Validation: &workflow.ValidationRequest{Kind: "QA_RETRY", Target: d.run.Validation.Waves[len(d.run.Validation.Waves)-1].ID}}})
				decideValidation(d, d.validationAsk("QA_RETRY"), "approve", input.Binding.Task.String())
			}
			d.reopen()
			d.drive()
			if change == "redo" || change == "qa-retry" {
				for _, in := range d.run.ValidationInputs {
					if in.Handler == "engine.qa.execution.v4" {
						t.Fatal("new semantic responsibility reused old host scope")
					}
				}
				d.recordExecutionScope(qa.ReviewBlackbox, "normal", "invalid")
			}
			id, in := d.action("engine.qa.execution.v4")
			if change == "route" || change == "carry" || change == "carry-route" {
				if change == "carry" && (id != original || in.Binding != input.Binding) || len(in.RequiredCases) != 1 || in.RequiredCases[0] != "normal" {
					t.Fatal("unchanged responsibility lost its signed scope")
				}
			}
			report := executionFor(in)
			if change == "route" || change == "carry" || change == "carry-route" {
				for _, r := range report.Records {
					if r.CaseID == "invalid" && (r.Provenance != qa.ProvenanceInherited || r.InheritedFromCandidate != source) {
						t.Fatal("original inherited evidence was lost")
					}
				}
			}
			d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report}))
			if change == "route" || change == "carry-route" {
				id, in = d.gateAction("security")
				d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS"})
			}
			d.reopen()
			if change != "carry" {
				d.drive()
			}
			if change == "route" || change == "carry-route" {
				assembleConfirmedRequirement(d)
			}
			d.assertRequiredValidationComplete(qa.ScopeAffected)
			if change == "carry" {
				d.drive()
				s := driverState(t, d)
				if d.run.Status != "COMPLETE" || len(s.PendingHostActions) != 0 || promotionCount(t, s) != 1 {
					t.Fatalf("carried execution was not delivered once: status=%s promotions=%d pending=%+v", d.run.Status, promotionCount(t, s), s.PendingHostActions)
				}
			}
		})
	}
}

func TestHostScopeRequiresEveryFailureAndCannotUseDisposedCheckpoint(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, evidence := range []string{"failure", "disposed-checkpoint"} {
		t.Run(evidence, func(t *testing.T) {
			d := newValidationDriver(t, "blackbox", "quality")
			d.reviewReady()
			qaDispatch2, qi := d.action("engine.qa.execution.v4")
			report := executionFor(qi)
			if evidence == "failure" {
				for i := range report.Records {
					if report.Records[i].CaseID == "invalid" {
						report.Records[i].Result = qa.ExecutedFail
					}
				}
				d.business(qaDispatch2, nativeExecutionResult(qi, workflow.ValidationResult{Binding: qi.Binding, Status: "FAIL", Execution: &report, Findings: []review.Finding{{Severity: "P2", Message: "invalid input failed"}}}))
			} else {
				report.Records = report.Records[:1]
				report.Binding.ActualCaseIDs = []string{report.Records[0].CaseID}
				d.receipt(qaDispatch2)
				partialExecutionResult := nativeExecutionResult(qi, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Checkpoint: true, Execution: &report})
				d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: qaDispatch2, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "partial-execution", Validation: &partialExecutionResult}})
				for i := 0; i < 2; i++ {
					if i > 0 {
						qaDispatch2, qi = d.action("engine.qa.execution.v4")
						d.receipt(qaDispatch2)
					}
					d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: qaDispatch2, Provider: fixtureProvider, Outcome: workflow.OutcomeRuntimeError, FailureClass: "TRANSIENT_ENGINE_ERROR", PayloadDigest: string(d.eventID())}})
					d.drive()
				}
				d.chooseValidation(workflow.ValidationRequest{Kind: "DISPOSE", Target: qi.Binding.Task.String()}, "")
			}
			gate, gi := d.gateAction("quality")
			findings := []review.Finding(nil)
			status := "PASS"
			if evidence == "disposed-checkpoint" {
				status = "FAIL"
				findings = []review.Finding{{Severity: "P2", Message: "normal input output order mismatch"}}
			}
			d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: status, Findings: findings})
			wave := d.run.Validation.Waves[0]
			var resolutions []workflow.FindingResolution
			for id, f := range d.run.Validation.Findings {
				if f.Raw != nil {
					resolutions = append(resolutions, gateFindingResolution(id))
				}
				if f.ExecutionFailure != nil {
					resolutions = append(resolutions, executionFailureResolution(id))
				}
			}
			d.adjudicate(wave.ID, resolutions...)
			d.drive()
			id, in := d.action("engine.repair.v7")
			edit := gateRepairResult(in)
			d.business(id, edit)
			if edit.Binding.PureP2 {
				d.verifyRepair(edit)
			}
			d.materialize()
			d.materialize()
			rejectExecutionScope(d)
			rejectExecutionScope(d, "normal", "normal")
			rejectExecutionScope(d, "unknown")
			rejectExecutionScope(d, "normal")
			d.recordExecutionScope(qa.ReviewBlackbox, "normal", "invalid")
			id, in = d.action("engine.qa.execution.v4")
			report = executionFor(in)
			for _, row := range report.Records {
				if row.Provenance != qa.ProvenanceExecuted {
					t.Fatal("missing authoritative evidence became inherited PASS")
				}
			}
			d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report}))
			d.drive()
			for _, in := range d.run.ValidationInputs {
				if in.Handler == "engine.gate.v3" {
					id, gi = d.gateAction("quality")
					d.business(id, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
					break
				}
			}
			d.drive()
			d.assertRequiredValidationComplete(qa.ScopeAffected)
			if evidence == "disposed-checkpoint" {
				old := d.run.Validation.Waves[0].Targets[qi.Binding.Task.String()]
				if old.ResultAction != "" || old.Status != "DISPOSED" || len(old.Execution.Records) != 1 {
					t.Fatal("disposed checkpoint was rewritten as authority")
				}
			}
		})
	}
}

func TestExecutionScopeKeepsOriginalEvidenceAcrossDeliveryOrder(t *testing.T) {
	t.Parallel()
	for _, held := range []bool{false, true} {
		for _, resultFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("held=%t/result-first=%t", held, resultFirst), func(t *testing.T) {
				t.Parallel()
				d := repairedExecutionDriver(t)
				d.recordExecutionScope(qa.ReviewBlackbox, "normal")
				qaDispatch3, in := d.action("engine.qa.execution.v4")
				operation, err := fixtureExecution(t, d.f, qaDispatch3)
				if err != nil {
					t.Fatal(err)
				}
				started := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID()))
				ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
				waveID := in.Binding.WaveID
				report := executionFor(in)
				scopedExecutionResult := nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report})
				event := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: qaDispatch3, Execution: operation.Ref, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "scoped-execution", Validation: &scopedExecutionResult}}
				var request workflow.Event
				if held {
					request = holdRequirement(t, d)
				}
				if !resultFirst {
					d.submit(started)
				}
				accepted := d.submit(event)
				wantStatus := "STAGED"
				if held {
					wantStatus = "QUARANTINED"
				}
				if accepted.Status != wantStatus {
					t.Fatalf("semantic result bypassed its pending native facts: %+v", accepted)
				}
				d.reopen()
				pending := driverState(t, d)
				attempt, execution, err := pending.Execution(operation.Ref)
				if err != nil || len(attempt.Executions) != 1 || execution.Termination() != nil || (execution.Reference.Provider == "") != resultFirst {
					t.Fatal("semantic submission changed the original native facts", err)
				}
				saved := pending.StagedResults[operation.Ref.ExecutionID]
				if held {
					saved = pending.QuarantinedResults[string(event.ID)]
				}
				if saved.Execution != operation.Ref || saved.PayloadDigest != event.Result.PayloadDigest || !reflect.DeepEqual(saved.Validation, event.Result.Validation) {
					t.Fatal("pending result lost its original execution or evidence")
				}
				if resultFirst {
					d.submit(started)
				}
				d.submit(ended)
				if held {
					snap, _ := d.f.engine.Load()
					if snap.State.Validation.Waves[1].Targets[in.Binding.Task.String()].Execution != nil {
						t.Fatal("held evidence applied before barrier release")
					}
					releaseRequirement(t, d, request)
				}
				d.reopen()
				d.drive()
				snap, err := d.f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				raw := snap.State.Results[qaDispatch3].Validation
				if raw == nil || !reflect.DeepEqual(raw.Execution, &report) || raw.Binding != in.Binding {
					t.Fatal("delivery order changed original execution evidence")
				}
				for _, w := range snap.State.Validation.Waves {
					if w.ID == waveID {
						target := w.Targets[in.Binding.Task.String()]
						if target.ScopeReason == "" || !reflect.DeepEqual(target.RequiredCases, []string{"normal"}) {
							t.Fatal("delivery order lost frozen host scope")
						}
					}
				}
				before, _ := json.Marshal(snap.State)
				d.submit(event)
				after, _ := d.f.engine.Load()
				afterBytes, _ := json.Marshal(after.State)
				if !bytes.Equal(before, afterBytes) {
					t.Fatal("duplicate scoped result wrote state")
				}
				d.assertRequiredValidationComplete(qa.ScopeAffected)
			})
		}
	}
}

func TestHostCanFixScopeAfterRequirementCarryBeforeDispatch(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	d := repairedExecutionDriver(t, plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), "blackbox", "quality"))
	priorPlan := driverState(t, d).ReadinessProposal()
	confirmValidationWork(d, "")
	refreshValidationPlan(d, priorPlan)
	d.reopen()
	d.drive()
	d.recordExecutionScope(qa.ReviewBlackbox, "normal")
	id, in := d.action("engine.qa.execution.v4")
	report := executionFor(in)
	if in.Binding.RequirementRevision != d.run.Validation.RequirementRevision || len(in.RequiredCases) != 1 || in.RequiredCases[0] != "normal" {
		t.Fatal("new dispatch lost current requirement or scope")
	}
	d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report}))
	d.assertRequiredValidationComplete(qa.ScopeAffected)
}

func TestQAExecutionWaitsForAllRequirementAsksAndKeepsOriginalReceipts(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, reopen := range []bool{false, true} {
		t.Run(map[bool]string{false: "normal", true: "reopened"}[reopen], func(t *testing.T) {
			d := repairedExecutionDriver(t)
			d.recordExecutionScope(qa.ReviewBlackbox, "normal")
			qa, input := d.action("engine.qa.execution.v4")
			operation, err := fixtureExecution(t, d.f, qa)
			if err != nil {
				t.Fatal(err)
			}
			started := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID()))
			ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
			report := executionFor(input)
			result := nativeExecutionResult(input, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Execution: &report})
			event := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: qa, Execution: operation.Ref, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "scoped-execution", Validation: &result}}
			original, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			receipts, err := json.Marshal(original.State.HostActionReceipts)
			if err != nil {
				t.Fatal(err)
			}
			first := holdRequirement(t, d)
			second := restoreRequirementAsk(t, d, first)
			d.submit(started)
			accepted, run, _, err := d.f.submit(event, "", false, *ended.Execution)
			if err != nil {
				t.Fatal(err)
			}
			d.run = run
			if accepted.Status != "QUARANTINED" {
				t.Fatalf("held QA result was not quarantined: %+v", accepted)
			}
			resolve := func(request workflow.Event) {
				var token string
				for _, ask := range d.run.PendingAsks {
					if ask.RequestID == string(request.ID) {
						token = ask.Token
					}
				}
				if token == "" {
					t.Fatal("missing original requirement ask")
				}
				d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(request.ID), Token: token, Choice: "abort"}})
			}
			resolve(first)
			held, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if len(held.State.QuarantinedResults) != 1 || held.State.Results[qa].Validation != nil || held.State.Validation.Waves[1].Targets[input.Binding.Task.String()].Execution != nil {
				t.Fatal("QA was applied while another requirement ask remained pending")
			}
			before, err := json.Marshal(held.State)
			if err != nil {
				t.Fatal(err)
			}
			plan, _, err := d.f.engine.Drive(runstate.Observation{})
			if err != nil || plan.Next.Ask == nil || plan.Next.Ready != nil || plan.Next.HostAction != nil {
				t.Fatalf("pending requirement ask allowed dispatch instead of returning the user boundary: %+v %v", plan, err)
			}
			unchanged, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			after, err := json.Marshal(unchanged.State)
			if err != nil || unchanged.Revision != held.Revision || !bytes.Equal(before, after) {
				t.Fatal("blocked drive changed state")
			}
			if reopen {
				d.reopen()
			}
			resolve(second)
			settled, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if len(settled.State.QuarantinedResults) != 0 || !reflect.DeepEqual(settled.State.Results[qa].Validation, &result) {
				t.Fatal("last requirement decision lost the original QA evidence")
			}
			target := settled.State.Validation.Waves[1].Targets[input.Binding.Task.String()]
			if target.Status != "PASS" || target.ResultAction != qa || target.ScopeReason == "" || !reflect.DeepEqual(target.RequiredCases, []string{"normal"}) || !reflect.DeepEqual(target.Execution, &report) {
				t.Fatal("QA replay changed its frozen scope or applied evidence")
			}
			actualReceipts, err := json.Marshal(settled.State.HostActionReceipts)
			if err != nil || !bytes.Equal(actualReceipts, receipts) {
				t.Fatal("QA replay changed original native receipts")
			}
			before, err = json.Marshal(settled.State)
			if err != nil {
				t.Fatal(err)
			}
			d.submit(event)
			duplicate, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			after, err = json.Marshal(duplicate.State)
			if err != nil || duplicate.Revision != settled.Revision || !bytes.Equal(before, after) {
				t.Fatal("duplicate original QA event changed state")
			}
		})
	}
}
