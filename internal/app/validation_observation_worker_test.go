package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestSemanticObservationFixesAffectedScopeAndGateImpactTogether(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, scenario := range []string{"complete", "mandatory-and-selected", "illegal-impact", "requirement-held"} {
		t.Run(scenario, func(t *testing.T) {
			d := gateImpactBoundary(t)
			id, input := d.action("engine.validation.observation.v3")
			issued := input.Observation
			if issued == nil || len(issued.Scopes) != 1 || len(issued.GateImpacts) != 1 || issued.Scopes[0].Mode != qa.ReviewBlackbox || !slices.Equal(issued.Scopes[0].MustExecute, []string{"invalid"}) || !slices.Contains(issued.Scopes[0].ApprovedCases, "normal") {
				t.Fatalf("affected scope lost actual legal complement: %#v", issued)
			}
			impact := issued.GateImpacts[0]
			if impact.Gate != "security" || impact.Range == nil || impact.Evidence.Validation == nil || impact.Evidence.Validation.Status != "PASS" || impact.Evidence.Validation.Execution != nil || impact.Evidence.Validation.Manifest != nil {
				t.Fatalf("impact does not preserve its original gate range/evidence: %#v", impact)
			}
			snapshot, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			original := snapshot.State.WorkerInputs(d.f.definition)[id]
			judgment := worker.ObservationJudgments{Scopes: []worker.ScopeJudgment{{Cases: []int{}, Reason: "Only rejection diagnostic changed; original normal behavior remains unaffected"}}, GateImpacts: []worker.ImpactJudgment{{Decision: "INHERIT", Reason: "Original authorization security responsibility and reviewed range remain unaffected"}}}
			if scenario == "mandatory-and-selected" {
				judgment.Scopes[0].Cases = []int{slices.Index(issued.Scopes[0].ApprovedCases, "normal") + 1}
			}
			if scenario == "illegal-impact" {
				judgment.GateImpacts[0].Decision = "PASS"
			}
			raw, err := json.Marshal(judgment)
			if err != nil {
				t.Fatal(err)
			}
			d.receipt(id)
			operation, err := fixtureExecution(t, d.f, id)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "illegal-impact" {
				before := driverState(t, d).Validation
				toolServerWorker(t, d.f, operation).rejected(t, string(raw), "gateImpacts 第 1 项", `"PASS"`, "INHERIT", "RERUN")
				if !reflect.DeepEqual(before, driverState(t, d).Validation) {
					t.Fatal("failed package partly fixed scope/impact")
				}
				return
			}
			event, err := worker.DecodeResultWithFacts(original, d.eventID(), raw, "actual-semantic-native-output", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "requirement-held" {
				started := driverState(t, d)
				_, execution, err := started.Execution(operation.Ref)
				if err != nil || execution.ClaimRevision == 0 || execution.Reference.Provider == "" || execution.Observed == nil || execution.Observed.Kind != workflow.ExecutionStarted {
					t.Fatal("scope result was not claimed and started before the barrier", err)
				}
				request := testkit.RequestEvent(d.eventID(), workflow.ControlRequestRequirementChange, workflow.AskOption{ID: "proceed", Label: "Revise"}, workflow.AskOption{ID: "abort", Label: "Keep"})
				d.submit(request)
			}
			before, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			var accepted workflow.Acceptance
			if scenario == "requirement-held" {
				event.Result.Execution = operation.Ref
				ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
				var run Run
				accepted, run, _, err = d.f.submit(event, "", false, *ended.Execution)
				if err != nil {
					t.Fatal("original scope/impact result did not arrive", err)
				}
				d.run = run
			} else {
				accepted = d.submit(event)
			}
			if scenario == "requirement-held" {
				if accepted.Status != "QUARANTINED" {
					t.Fatal("original scope/impact result was not held", accepted)
				}
				held := driverState(t, d)
				original := held.QuarantinedResults[string(event.ID)]
				if !reflect.DeepEqual(held.Validation, before.State.Validation) || original.Execution != operation.Ref {
					t.Fatal("held scope/impact result changed domain or original execution")
				}
				typed := workflow.Event{ID: d.eventID(), Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: input.Observation.WaveID, Validation: &workflow.ValidationObservation{Kind: "EXECUTION_SCOPE", Mode: issued.Scopes[0].Mode, AffectedCases: issued.Scopes[0].MustExecute, Reason: "original scope remains blocked until the requirement decision"}}}
				if _, _, err := d.f.Submit(typed); err == nil || !reflect.DeepEqual(driverState(t, d).Validation, held.Validation) {
					t.Fatal("typed execution scope bypassed the real requirement barrier", err)
				}
				ask := d.run.PendingRequirementAsk
				d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "abort"}})
				settled := driverState(t, d)
				if !reflect.DeepEqual(settled.Results[id], original) || len(settled.QuarantinedResults) != 0 {
					t.Fatal("scope/impact settlement did not use the original common result admission")
				}
			}
			if accepted.Status != "ACCEPTED" && scenario != "requirement-held" {
				t.Fatalf("legal original scope/impact rejected: %#v", accepted)
			}
			after, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			wave := after.State.Validation.Waves[len(after.State.Validation.Waves)-1]
			required := []string{"invalid"}
			if scenario == "mandatory-and-selected" {
				required = append(required, "normal")
			}
			for _, target := range wave.Targets {
				if target.Kind == "QA" && (!slices.Equal(target.RequiredCases, required) || target.ScopeReason == "") {
					t.Fatal("program did not retain exact affected subset")
				}
				if target.Gate == "security" && (target.GateImpact.Decision != "INHERIT" || target.ResultAction != impact.Evidence.ActionID) {
					t.Fatal("impact rewrote original PASS evidence")
				}
			}
			if after.State.Results[id].PayloadDigest != "actual-semantic-native-output" {
				t.Fatal("semantic worker lost original output evidence")
			}
			repeated, _, err := d.f.Submit(event)
			if err != nil || !reflect.DeepEqual(accepted, repeated) {
				t.Fatalf("repeat changed original acceptance: %#v %v", repeated, err)
			}
			type releasedCheck struct {
				intent workflow.HostActionIntent
				params workflow.CheckParameters
				item   qa.AcceptanceCase
			}
			released := map[string]releasedCheck{}
			manifest := after.State.Validation.Sets[qa.ReviewBlackbox].Manifest
			for _, intent := range after.State.ExecutableHostActions(d.f.definition) {
				if intent.Adapter == nil || intent.Adapter.Operation != "op.check" {
					continue
				}
				raw, err := json.Marshal(intent.Adapter.Params)
				if err != nil {
					t.Fatal(err)
				}
				var params workflow.CheckParameters
				if err := json.Unmarshal(raw, &params); err != nil {
					t.Fatal(err)
				}
				if params.QA == nil || params.Binding.WaveID != wave.ID {
					continue
				}
				caseID := params.QA.CaseID
				if _, repeated := released[caseID]; repeated || !slices.Contains(required, caseID) {
					t.Fatalf("released check is repeated or outside the approved scope %v: %+v", required, params)
				}
				item := manifest.Cases[slices.IndexFunc(manifest.Cases, func(item qa.AcceptanceCase) bool {
					return item.CaseID == caseID
				})]
				if params.QA.Ordinal != 0 || params.QA.Source != "case:"+caseID || !reflect.DeepEqual(params.QA.Operation, item.Operations[0]) {
					t.Fatalf("released check lost its original recipe: %+v", params)
				}
				if params.QA.Execution.Candidate != issued.Candidate || params.QA.Execution.Scope != qa.ScopeAffected || !slices.Equal(params.QA.Execution.ExpectedCaseIDs, issued.Scopes[0].ApprovedCases) {
					t.Fatal("released check changed the approved execution scope", params.QA.Execution)
				}
				if params.Binding.Candidate != issued.Candidate.Identity || params.Binding.RequirementRevision != wave.RequirementRevision || params.Binding.Generation != wave.Generation || params.SourceIdentity != issued.Candidate.Identity || params.SourceDigest != issued.Candidate.Digest {
					t.Fatal("released check changed its current work binding", params)
				}
				released[caseID] = releasedCheck{intent: intent, params: params, item: item}
			}
			if len(released) != len(required) {
				t.Fatalf("released %d checks for the approved cases %v", len(released), required)
			}
			for range released {
				if !d.observeFixtureAdapter() {
					t.Fatal("released native recipe was not observed")
				}
			}
			after, err = d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			executed := map[string]workflow.ExecutionOperationFact{}
			for caseID, check := range released {
				intent, params := check.intent, check.params
				receipt := after.State.HostActionReceipts[intent.ActionID]
				var evidence workflow.CheckEvidence
				if receipt.AdapterEvidence == nil {
					t.Fatal("original check receipt has no native evidence")
				}
				values, err := json.Marshal(receipt.AdapterEvidence.Values)
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(values, &evidence); err != nil {
					t.Fatal(err)
				}
				invocation, _ := json.Marshal(check.item.Operations[0].Argv)
				code := 0
				stdout := "completed approved operation: " + string(invocation)
				if caseID == "invalid" {
					code = 2
					stdout = "rejected invalid input"
				}
				if receipt.Status != workflow.HostActionStatusExecuted || receipt.PayloadDigest != intent.PayloadDigest || evidence.ParametersDigest != intent.PayloadDigest || evidence.SourceIdentity != params.SourceIdentity || evidence.SourceDigest != params.SourceDigest || evidence.WorkspaceID != params.WorkspaceID {
					t.Fatalf("native receipt lost its original inputs: %+v %+v", receipt, evidence)
				}
				if evidence.Invocation != string(invocation) || evidence.ExitCode != code || evidence.StdoutText != stdout || evidence.StderrText != "" || evidence.Error != "" || evidence.WorkingDirectory != filepath.Join(params.QA.WorkspaceRoot, params.QA.Directory) {
					t.Fatal("native receipt changed its observed invocation or outcome", evidence)
				}
				executed[caseID] = workflow.ExecutionOperationFact{ActionID: intent.ActionID, Parameters: params, Evidence: evidence}
				raw, _ := json.Marshal(executed[caseID])
				t.Logf("approved case receipt: %s", raw)
			}
			d.reopen()
			d.drive()
			_, qaDispatch := d.action("engine.qa.execution.v4")
			if len(qaDispatch.ExecutionFacts) != len(required) {
				t.Fatal("comparison did not receive every required native case")
			}
			for _, fact := range qaDispatch.ExecutionFacts {
				original, found := executed[fact.CaseID]
				if !found || len(fact.Operations) != 1 || !reflect.DeepEqual(fact.Operations[0], original) {
					t.Fatal("comparison changed the original execution receipt", fact)
				}
			}
			if !slices.Equal(qaDispatch.RequiredCases, required) {
				t.Fatal("scope dropped required or selected case")
			}
			if scenario == "mandatory-and-selected" {
				if len(qaDispatch.Inherited) != 0 {
					t.Fatal("executed selected case was falsely inherited")
				}
			} else if len(qaDispatch.Inherited) != 1 || qaDispatch.Inherited[0].CaseID != "normal" || qaDispatch.Inherited[0].Result != qa.ExecutedPass {
				t.Fatal("scope bypassed original complementary inheritance")
			}

		})
	}
}

func TestTypedObservationRetiresOnlySupersededExecution(t *testing.T) {
	t.Parallel()
	for _, execution := range []string{"unclaimed", "claimed", "spawned", "unknown"} {
		t.Run(execution, func(t *testing.T) {
			t.Parallel()
			d := gateImpactBoundary(t)
			id, input := d.action("engine.validation.observation.v3")
			state := driverState(t, d)
			original := state.WorkerInputs(d.f.definition)[id]
			refs, _, err := d.f.workerMaterials(state, true)
			if err != nil {
				t.Fatal(err)
			}
			ref := refs[id]
			var operation workflow.ExecutionOperation
			var reserved workflow.ExecutionRef
			switch execution {
			case "unclaimed":
				reserved, _, err = d.f.engine.ReserveExecution(id, "fixture-controller", runstate.Observation{})

			default:
				operation, err = fixtureExecution(t, d.f, id)
				if err == nil && execution == "spawned" {
					d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID())))
				} else if err == nil && execution == "unknown" {
					fact := executionStarted(t, operation)
					fact.Kind, fact.Reference = workflow.ExecutionStartUncertain, workflow.NativeHandle{}
					fact.Reason = "original creation reply unavailable"
					d.submit(executionEvent(t, fact))
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			scope := input.Observation.Scopes[0]
			event := workflow.Event{ID: d.eventID(), Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: input.Observation.WaveID, Validation: &workflow.ValidationObservation{Kind: "EXECUTION_SCOPE", Mode: scope.Mode, AffectedCases: scope.MustExecute, Reason: "Only the failed rejection case changes"}}}
			accepted := d.submit(event)
			if accepted.Status != "ACCEPTED" {
				t.Fatal("original typed scope was rejected", accepted)
			}
			state = driverState(t, d)
			_, pending := state.PendingActions()[id]
			if pending != (execution != "unclaimed") || state.ObsoleteActions[id].AttemptID != ref.AttemptID {
				t.Fatal("retirement lost actual execution ownership", state.PendingActions(), state.ObsoleteActions[id])
			}
			if len(state.ObsoleteResults[id]) != 0 || state.Results[id].ActionID != "" {
				t.Fatal("retirement fabricated worker completion")
			}
			if execution == "unclaimed" {
				if _, _, err := d.f.engine.ReserveExecution(id, "fixture-controller", runstate.Observation{}); err == nil {
					t.Fatal("prepared superseded work passed original launch admission")
				}

			} else {
				d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID())))
				d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID())))
			}
			state = driverState(t, d)
			if _, pending := state.PendingActions()[id]; pending {
				t.Fatal("observed stop did not retire the original execution")
			}
			d.reopen()
			if repeated := d.submit(event); !reflect.DeepEqual(accepted, repeated) {
				t.Fatal("reopen replay changed typed acceptance", repeated)
			}
			d.drive()
			_, remaining := d.action("engine.validation.observation.v3")
			if len(remaining.Observation.Scopes) != 0 || len(remaining.Observation.GateImpacts) != 1 {
				t.Fatal("partial typed facts lost the remaining issued duty", remaining.Observation)
			}
			judgment := worker.ObservationJudgments{Scopes: []worker.ScopeJudgment{{Cases: []int{}, Reason: "Only the original failed case changes"}}, GateImpacts: []worker.ImpactJudgment{{Decision: "INHERIT", Reason: "The independently verified authorization boundary remains unchanged"}}}
			raw, _ := json.Marshal(judgment)
			late, err := worker.DecodeResultWithFacts(original, d.eventID(), raw, "original-observation-output", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			late.Result.Execution = operation.Ref
			if execution == "unclaimed" {
				late.Result.Execution = reserved
				before := driverState(t, d)
				if _, _, err := d.f.Submit(late); err == nil || !reflect.DeepEqual(before, driverState(t, d)) {
					t.Fatal("unclaimed execution accepted a worker result or changed state", err)
				}
				return
			}
			before := driverState(t, d)
			if received := d.submit(late); received.Status != "OBSOLETE_RESULT" {
				t.Fatal("late output bypassed original obsolete admission", received)
			}
			after := driverState(t, d)
			if !reflect.DeepEqual(before.Validation, after.Validation) || len(after.ObsoleteResults[id]) != 1 {
				t.Fatal("late output changed accepted scope or was lost")
			}
		})
	}
}

func TestJudgementWorkerUsesItsNodeChoice(t *testing.T) {
	t.Parallel()
	for name, choice := range map[string]settings.ExecutionChoice{
		"unset":  {},
		"chosen": {Provider: host.Codex, Model: "judge-model", ReasoningEffort: "high"},
	} {
		t.Run(name, func(t *testing.T) {
			d := newValidationDriver(t, "blackbox", "quality", "security")
			if name == "chosen" {
				home, err := os.UserHomeDir()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := settings.EditConfiguration(d.f.root, home, "project", driverState(t, d).ConfigurationName(), nil, func(configuration *settings.Configuration) error {
					if configuration.Execution == nil {
						configuration.Execution = map[string]settings.ExecutionChoice{}
					}
					configuration.Execution["judgement"] = choice
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				d.drive()
			}
			reachGateImpacts(d)
			id, _ := d.action("engine.validation.observation.v3")
			state := driverState(t, d)
			want := state.EffectiveExecutionChoice("")
			if name == "chosen" {
				want = choice
			}
			if got, known := state.ActionExecutionChoice(id); !known || !got.Equal(want) {
				t.Fatalf("judgement issued with %+v, want %+v", got, want)
			}
		})
	}
}
