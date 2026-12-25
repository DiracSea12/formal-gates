package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func TestCompletedRepairRedoPreservesOriginalEvidenceAndReplacesCandidateSource(t *testing.T) {
	t.Parallel()
	d := plannedValidationDriver(t, nil, commandPlan(), "quality")
	dev, di := planBatchAction(d, "command")
	d.business(dev, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: batchEvidence(di)})
	d.materialize()
	d.materialize()
	gate, gi := d.gateAction("quality")
	d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "FAIL", Findings: []review.Finding{{Severity: "P1", SeverityRationale: "Supported success path is unusable", Requirement: "AC-001", NormalPath: "app run valid", ActualError: "valid input exits nonzero", DeferralImpact: "command cannot be used", Locations: []string{"app.go:1"}, Message: "Command rejects supported input"}}})
	wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	var finding string
	for id, f := range d.run.Validation.Findings {
		if f.WaveID == wave.ID {
			finding = id
		}
	}
	resolution := workflow.FindingResolution{FindingID: finding, Decision: "NEW", RootCause: "valid input rejected", Severity: "P1", Reason: "Reproduced public input rejection"}
	d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave.ID, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{resolution}}}})
	d.drive()
	repair, ri := d.action("engine.repair.v7")
	d.business(repair, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "Correct dispatch"}})
	d.materialize()
	d.materialize()
	gate, gi = d.gateAction("quality")
	d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
	d.drive()
	d.reopen()
	passedGate := gate
	passedInput := gi
	passedResult, _ := json.Marshal(driverState(t, d).Results[passedGate])
	originalWave, _ := json.Marshal(d.run.Validation.Waves[0])
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	originalResult, _ := json.Marshal(snapshot.State.Results[repair])
	found := false
	for _, w := range d.run.RequirementWork {
		if w.ActionID == repair {
			found = true
		}
	}
	if !found {
		t.Fatal("completed repair missing from explicit requirement decisions")
	}
	priorPlan := driverState(t, d).ReadinessProposal()
	confirmValidationWork(d, repair)
	refreshValidationPlan(d, priorPlan)
	d.reopen()
	d.drive()
	for _, intent := range d.run.AdapterIntents {
		data, _ := json.Marshal(intent.Adapter.Params)
		var params workflow.CandidateParameters
		if err := json.Unmarshal(data, &params); err != nil {
			t.Fatal(err)
		}
		for _, source := range params.SourceTasks {
			if source == ri.Binding.Task {
				t.Fatalf("explicitly REDO completed repair still sources candidate: stage=%s source=%s base=%s", params.Stage, source, params.Base)
			}
		}
	}
	if len(d.run.AdapterIntents) > 0 {
		for _, intent := range d.run.AdapterIntents {
			data, _ := json.Marshal(intent.Adapter.Params)
			var params workflow.CandidateParameters
			json.Unmarshal(data, &params)
			if params.Stage != "DEVELOPMENT" {
				t.Fatal("final candidate prepared before required repair replacement")
			}
		}
		d.materialize()
		d.drive()
	}
	next, nextInput := d.action("engine.repair.v7")
	if nextInput.Binding.Task == ri.Binding.Task {
		t.Fatal("replacement reused retired repair task")
	}
	d.business(next, workflow.ValidationResult{Binding: nextInput.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "Reimplement confirmed repair responsibility"}})
	seen := false
	for _, intent := range d.run.AdapterIntents {
		data, _ := json.Marshal(intent.Adapter.Params)
		var params workflow.CandidateParameters
		json.Unmarshal(data, &params)
		for _, task := range params.SourceTasks {
			if task == ri.Binding.Task {
				t.Fatal("retired repair reentered final source set")
			}
			if task == nextInput.Binding.Task {
				seen = true
			}
		}
	}
	if !seen {
		t.Fatal("completed replacement missing from actual candidate source set")
	}
	d.materialize()
	d.materialize()
	d.reopen()
	d.drive()
	state := driverState(t, d)
	carried := false
	for _, decision := range state.RequirementRevisions[len(state.RequirementRevisions)-1].WorkDecisions {
		if decision.Work.ActionID == passedGate && decision.Disposition == workflow.RequirementWorkCarry {
			carried = true
		}
	}
	currentResult, _ := json.Marshal(state.Results[passedGate])
	if !carried || !bytes.Equal(passedResult, currentResult) {
		t.Fatal("confirmed gate carry changed its original result or lost explicit authority")
	}
	currentWave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	if nextInput.Binding.PureP2 || currentWave.Candidate.Identity == passedInput.Binding.Candidate || !slices.Contains(currentWave.SourceTasks, nextInput.Binding.Task) {
		t.Fatal("P1 replacement did not establish its new candidate and source responsibility")
	}
	gate, gi = d.gateAction("quality")
	if gate == passedGate || gi.Binding.Candidate != currentWave.Candidate.Identity || gi.Binding.Task == passedInput.Binding.Task {
		t.Fatal("new P1 candidate reused the original gate input")
	}
	d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
	d.drive()
	for _, target := range d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Targets {
		if target.Gate == "quality" && (target.Status != "PASS" || target.ResultAction != gate) {
			t.Fatal("final candidate lost its accepted gate responsibility")
		}
	}
	if d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Status != "COMPLETE" {
		t.Fatal("replacement repair cannot finish final validation")
	}
	retained, _ := json.Marshal(d.run.Validation.Waves[0])
	if !bytes.Equal(originalWave, retained) {
		t.Fatal("redo rewrote the original completed repair wave")
	}
	snapshot, err = d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	historyMatched := false
	for _, record := range snapshot.State.ObsoleteResults[repair] {
		retained, _ = json.Marshal(record)
		if bytes.Equal(originalResult, retained) {
			historyMatched = true
		}
	}
	if !historyMatched {
		t.Fatal("redo failed to retain exact original repair result")
	}
}

func TestMultipleRepairRedosKeepCausalOrderAndActualBases(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"normal", "reopen", "inflight", "mixed-severity"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			reopen := scenario == "reopen"
			inflight := scenario == "inflight"
			d := plannedValidationDriver(t, nil, commandPlan(), "quality")
			id, in := planBatchAction(d, "command")
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: batchEvidence(in)})
			d.materialize()
			d.materialize()
			var actions []string
			var oldInputs []workflow.ValidationInput
			for n := 0; n < 2; n++ {
				gate, gi := d.gateAction("quality")
				findingEvidence := review.Finding{Severity: "P2", Message: "documented output order differs"}
				if scenario == "mixed-severity" && n == 0 {
					findingEvidence = review.Finding{Severity: "P1", SeverityRationale: "supported success path cannot complete", Requirement: "AC-001", NormalPath: "app run valid", ActualError: "valid input exits nonzero", DeferralImpact: "command unusable", Locations: []string{"app.go:1"}, Message: "valid input rejected"}
				}
				d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "FAIL", Findings: []review.Finding{findingEvidence}})
				wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
				var finding string
				for key, f := range d.run.Validation.Findings {
					if f.WaveID == wave.ID {
						finding = key
					}
				}
				if scenario == "mixed-severity" && n == 0 {
					resolution := workflow.FindingResolution{FindingID: finding, Decision: "NEW", RootCause: "input dispatch branch", Severity: "P1", Reason: "reproduced command failure"}
					d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave.ID, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{resolution}}}})
				} else {
					resolveGateFinding(d, finding, wave.ID)
				}
				d.drive()
				repair, ri := d.action("engine.repair.v7")
				actions = append(actions, repair)
				oldInputs = append(oldInputs, ri)
				if n == 1 && inflight {
					break
				}
				edit := workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "apply exact output correction"}}
				d.business(repair, edit)
				d.materialize()
				d.materialize()
				// Pure P2's successful carry may complete without a new gate. Requesting a
				// requirement gate REDO supplies the next independently observed obligation.
				if n == 0 {
					var gateAction string
					for _, w := range d.run.RequirementWork {
						if w.Task.Step == gi.Binding.Task.Step {
							gateAction = w.ActionID
						}
					}
					if scenario == "mixed-severity" {
						gateAction, _ = d.gateAction("quality")
					}
					priorPlan := driverState(t, d).ReadinessProposal()
					confirmValidationWork(d, gateAction)
					refreshValidationPlan(d, priorPlan)
					d.drive()
					for len(d.run.AdapterIntents) > 0 {
						d.materialize()
					}
				}
			}
			document := validationDocument + "\n\n"
			revision := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(document)))
			var choices []workflow.RequirementWorkDecision
			for _, w := range d.run.RequirementWork {
				disposition := workflow.RequirementWorkCarry
				if slices.Contains(actions, w.ActionID) && !(inflight && w.ActionID == actions[1]) {
					disposition = workflow.RequirementWorkRedo
				}
				choices = append(choices, workflow.RequirementWorkDecision{Work: w, Disposition: disposition, Reason: "explicitly repeat both original corrections"})
			}
			intakeReceipt := driverState(t, d).CurrentIntakeConfirmation()
			if err := os.WriteFile(filepath.Join(d.f.root, intakeReceipt.RequirementSource), []byte(document), 0600); err != nil {
				t.Fatal(err)
			}
			intake, err := intakeFiles{}.prepareConfirmed(d.f.root, intakeReceipt, true)
			if err != nil {
				t.Fatal(err)
			}
			priorPlan := driverState(t, d).ReadinessProposal()
			pkg := workflow.RequirementDecisionPackage{Intake: &intake.IntakeCandidate, CandidateRevision: revision, DeltaDigest: "formatting", ImpactDigest: "two original corrections", Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved, Impact: &workflow.RequirementImpact{ChangedItems: []string{"document formatting"}, CarryReasons: []string{"unaffected original correction obligations remain applicable"}}, RedoStartReadiness: true, RedoRoute: true, WorkDecisions: choices}
			request, err := testkit.NewRequirementRequestEvent(d.eventID(), pkg, workflow.AskOption{ID: "proceed", Label: "Confirm"})
			if err != nil {
				t.Fatal(err)
			}
			d.submit(request)
			ask := d.run.PendingRequirementAsk
			d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "proceed", Requirement: &workflow.RequirementDecisionPayload{RequirementDecisionPackage: workflow.RequirementDecisionPackage{Intake: pkg.Intake, CandidateRevision: revision, DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: pkg.Classification, Impact: pkg.Impact, RedoStartReadiness: pkg.RedoStartReadiness, RedoRoute: pkg.RedoRoute, WorkDecisions: choices}, BaseRevision: ask.BaseRevision, Reason: "confirm both obligations"}}}.WithRequirementDocument(document))
			if reopen {
				d.reopen()
			}
			refreshValidationPlan(d, priorPlan)
			if inflight {
				id, in := d.action("engine.repair.v7")
				if in.Binding != oldInputs[1].Binding {
					t.Fatal("pending carried repair lost signed input")
				}
				edit := workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "finish carried correction"}}
				d.business(id, edit)
			}
			d.materialize()
			var replacements []workflow.WorkBinding
			countRedos := 2
			if inflight {
				countRedos = 1
			}
			for n := 0; n < countRedos; n++ {
				repair, ri := d.action("engine.repair.v7")
				if ri.Binding.Task == oldInputs[n].Binding.Task || ri.Binding.WaveID != oldInputs[n].Binding.WaveID || ri.Binding.Candidate != driverState(t, d).DevelopmentSnapshot() {
					t.Fatal("repair lost original order or actual materialized base")
				}
				if ri.Repair == nil || len(ri.Repair.Findings) == 0 || len(ri.Repair.Problems) == 0 || ri.Repair.Obligation.Task != ri.Binding.Task {
					t.Fatal("repair input requires hidden problem lookup")
				}
				count := 0
				for _, input := range d.run.ValidationInputs {
					if input.Handler == "engine.repair.v7" {
						count++
					}
				}
				if count != 1 {
					t.Fatal("multiple same-workspace repairs dispatched")
				}
				replacements = append(replacements, ri.Binding)
				edit := workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "redo original correction on actual current production base"}}
				d.business(repair, edit)
				if reopen {
					d.reopen()
				}
				d.materialize()
			}
			if len(replacements) == 2 && (replacements[0].Task == replacements[1].Task || replacements[0].Candidate == replacements[1].Candidate) {
				t.Fatal("redo duties or their actual bases were folded")
			}
			var issued workflow.CandidateParameters
			var finalIntent workflow.HostActionIntent
			for _, intent := range d.run.AdapterIntents {
				if intent.Adapter == nil || intent.Adapter.Operation != "op.candidate" {
					continue
				}
				var params workflow.CandidateParameters
				if err := decodeNativeParams(intent, &params); err != nil {
					t.Fatal(err)
				}
				if params.Stage == "REVIEW_READY" {
					if finalIntent.ActionID != "" {
						t.Fatal("multiple final candidate writers")
					}
					finalIntent, issued = intent, params
				}
			}
			if finalIntent.ActionID == "" {
				t.Fatal("missing final candidate intent")
			}
			d.fixtureCandidate(finalIntent.ActionID, finalIntent, issued)
			d.drive()
			frozen := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
			state := driverState(t, d)
			receipt := state.HostActionReceipts[finalIntent.ActionID]
			var evidence workflow.CandidateEvidence
			if receipt.AdapterEvidence == nil {
				t.Fatal("final candidate has no original native evidence")
			}
			data, _ := json.Marshal(receipt.AdapterEvidence.Values)
			if err := json.Unmarshal(data, &evidence); err != nil {
				t.Fatal(err)
			}
			if receipt.Status != workflow.HostActionStatusExecuted || receipt.PayloadDigest != finalIntent.PayloadDigest || state.ReconciledEffects[finalIntent.ActionID].ObservationDigest != receipt.Digest || evidence.ParametersDigest != finalIntent.PayloadDigest || evidence.Identity != frozen.Candidate.Identity || evidence.Digest != frozen.Candidate.Digest {
				t.Fatal("final candidate lost its exact signed effect and accepted receipt")
			}
			if !slices.Equal(frozen.SourceTasks, issued.SourceTasks) {
				t.Fatal("wave lost exact accepted candidate sources")
			}
			for _, binding := range replacements {
				if !slices.Contains(frozen.SourceTasks, binding.Task) {
					t.Fatal("candidate omitted actual replacement source")
				}
			}
			if scenario == "mixed-severity" {
				gate, gi := d.gateAction("quality")
				d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
				if !d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Counted {
					t.Fatal("mixed P1/P2 redo was classified solely by the last P2 repair")
				}
				return
			}
			if d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Counted {
				t.Fatal("pure P2 replacement consumed semantic repair round")
			}
			if d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Status != "COMPLETE" {
				t.Fatalf("precise repaired gate carry did not complete: %+v targets=%+v", d.run.Validation.Waves[len(d.run.Validation.Waves)-1], d.run.ValidationInputs)
			}
		})
	}
}
