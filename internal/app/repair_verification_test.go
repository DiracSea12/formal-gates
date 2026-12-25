package app

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

func TestRepairCompleteVerificationUsesApprovedCommands(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, regression := range []bool{true, false} {
		t.Run(map[bool]string{true: "regression", false: "passed"}[regression], func(t *testing.T) {
			root := t.TempDir()
			base := snapshotRepoCommits(t, root)[0]
			plan := commandPlan()
			d := nativeMasterAt(t, root, base, nil)
			passPreDevelopmentReviews(t, d, plan)

			d.confirmRoute(routeDecisionForGates([]string{"blackbox", "quality"}))
			d.drive()
			id, in := d.action("engine.qa.design.v6")
			m := simpleManifest(in)
			for i := range m.Cases {
				argument := "valid"
				if m.Cases[i].CaseID == "invalid" {
					argument = "invalid"
				}
				m.Cases[i].Operations = []qa.Operation{builtAppOperation(argument)}
			}
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m})
			d.drive()
			id, in = d.action("engine.qa.review.rationale.v2")
			approved := approvedReview(m)
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &approved})
			d.drive()
			id, in = d.action("engine.development.batch.v6")
			app := "package main\nimport \"os\"\nfunc main(){if len(os.Args)>1&&os.Args[1]==\"invalid\"{os.Exit(2)}}\n"
			for name, body := range map[string]string{"go.mod": "module command\n\ngo 1.22\n", "app.go": app} {
				if err := os.WriteFile(filepath.Join(in.Workspace.Path, name), []byte(body), 0644); err != nil {
					t.Fatal(err)
				}
			}
			edit := batchEvidence(in)
			edit.Paths = []string{"app.go", "go.mod"}
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: edit})
			id, in = awaitInput(d, definition.HandlerQAExecution)
			report := executionFor(in)
			tool, environment := workflow.ExecutionIdentities(in.ExecutionFacts)
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report, Tool: tool, Environment: environment})
			id, in = d.gateAction("quality")
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "FAIL", Findings: []review.Finding{{Severity: "P2", Message: "normal command diagnostic needs repair"}}})
			d.drive()
			wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
			finding := ""
			for key, f := range d.run.Validation.Findings {
				if f.WaveID == wave.ID {
					finding = key
				}
			}
			resolution := workflow.FindingResolution{FindingID: finding, Decision: "NEW", RootCause: "diagnostic", Severity: "P2", Reason: "observed command output"}
			d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave.ID, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{resolution}}}})
			d.drive()
			id, in = d.action("engine.repair.v7")
			if in.Development != nil {
				t.Fatal("small repair unexpectedly requires a batch plan")
			}
			testBody := "package main\nimport \"testing\"\nfunc TestRegression(t *testing.T) {}\n"
			if regression {
				testBody = "package main\nimport \"testing\"\nfunc TestRegression(t *testing.T){t.Fatal(\"normal regression remains\")}\n"
			}
			if err := os.WriteFile(filepath.Join(in.Workspace.Path, "app_test.go"), []byte(testBody), 0644); err != nil {
				t.Fatal(err)
			}
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}, Summary: "Implemented command repair", AffectedCases: []string{"normal"}, CaseRuns: []workflow.RepairCaseEvidence{{Mode: qa.ReviewBlackbox, CaseID: "normal", Procedure: "textual claimed run", Observation: "claimed exit zero", Comparison: "claimed match", Result: qa.ExecutedPass}}}})
			var actual workflow.CheckEvidence
			await(d, "the complete-test receipt of the repair", func() bool {
				for _, receipt := range driverState(t, d).HostActionReceipts {
					if receipt.AdapterOperation != "op.check" || receipt.Status != workflow.HostActionStatusExecuted {
						continue
					}
					var evidence workflow.CheckEvidence
					if decodeReceiptEvidence(receipt, &evidence) != nil || evidence.SourceActionID != id {
						continue
					}
					var request struct {
						Argv []string `json:"argv"`
					}
					operation, err := qa.CommandOperation(plan.Batches[0].Checks[1].Command)
					if err != nil {
						t.Fatal(err)
					}
					if readCheckDocument(filepath.Join(evidence.Directory, "request.json"), &request) == nil && slices.Equal(request.Argv, operation.Argv) {
						actual = evidence
						return true
					}
				}
				return false
			})
			if regression {
				if actual.ExitCode != 1 {
					t.Fatalf("complete suite actualexit=%d", actual.ExitCode)
				}
				state := driverState(t, d)
				if state.Results[id].Outcome != workflow.OutcomePass {
					t.Fatal("raw edit result was rewritten")
				}
				if state.Validation.Waves[len(state.Validation.Waves)-1].Candidate.Identity != wave.Candidate.Identity {
					t.Fatal("failed full tests promoted repaired source")
				}
				continuation, available := state.WorkerInput(id, d.f.definition)
				if !available || continuation.Pending.ActionID != id || continuation.Validation.Binding != in.Binding {
					t.Fatal("failed full tests lost the original repair continuation")
				}
				out, err := os.ReadFile(filepath.Join(actual.Directory, "stdout.log"))
				if err != nil || !strings.Contains(string(out), "normal regression remains") {
					t.Fatalf("original failed suite output %q %v", out, err)
				}
				return
			}
			if actual.ExitCode != 0 {
				t.Fatalf("passing complete suite failed: %+v", actual)
			}
			verification, input := awaitInput(d, definition.HandlerRepairVerify)
			comparisons := []worker.Observation{}
			for _, caseID := range input.Repair.VerificationCases {
				index := slices.IndexFunc(input.ExecutionFacts, func(fact workflow.ExecutionFact) bool { return fact.CaseID == caseID })
				if index < 0 {
					t.Fatal("repair comparison lacks original native facts for its issued case")
				}
				comparisons = append(comparisons, worker.Observation{Case: approvedCase(caseID, input.Contract.Manifests...), Comparison: "actual exit and output match the approved normal oracle", Result: qa.ExecutedPass})
			}
			raw, err := json.Marshal(worker.Execution{Records: comparisons})
			if err != nil {
				t.Fatal(err)
			}
			snapshot, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			workerInput := snapshot.State.WorkerInputs(d.f.definition)[verification]
			event, err := worker.DecodeResultWithFacts(workerInput, d.eventID(), raw, "sha256:semantic-original", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			d.receipt(verification)
			d.submit(event)
			d.drive()
			state := driverState(t, d)
			stored := state.Results[verification].Validation.Development
			if stored == nil || len(stored.CaseRuns) != 1 || stored.CaseRuns[0].Observation == "claimed exit zero" {
				t.Fatal("comparison did not retain program-derived actual facts")
			}
			d.reopen()
			d.drive()
			if driverState(t, d).Results[verification].Digest != state.Results[verification].Digest {
				t.Fatal("reopen changed original comparison result")
			}

		})
	}
}

func childWithP2GateRepair(t *testing.T) (*validationDriver, string, workflow.ValidationInput) {
	t.Helper()
	master := receiptMaster(t)
	child := receiptChild(t, master, "core", "lane-core")
	quality, input := child.gateAction("quality")
	child.business(quality, workflow.ValidationResult{Binding: input.Binding, Status: "FAIL", Findings: []review.Finding{{Severity: "P2", Message: "documented output order differs"}}})
	security, input := child.gateAction("security")
	child.business(security, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
	wave := child.run.Validation.Waves[0]
	var finding string
	for id := range child.run.Validation.Findings {
		finding = id
	}
	resolveGateFinding(child, finding, wave.ID)
	repair, input := child.action("engine.repair.v7")
	return child, repair, input
}

func assertChildRepairHasNoComparisonWorker(t *testing.T, child *validationDriver) {
	t.Helper()
	state := driverState(t, child)
	if len(state.Validation.Sets) != 0 {
		t.Fatal("child unexpectedly selected QA")
	}
	authorized := map[string]bool{}
	for _, binding := range state.DispatchBindings {
		if binding.Task.Step == "repair.verification" {
			t.Fatal("empty oracle comparison created an external worker")
		}
		authorized[binding.Task.String()] = true
	}
	for _, wave := range state.Validation.Waves {
		for _, target := range wave.Targets {
			if target.Kind != "CHECK" {
				authorized[target.Task.String()] = true
			}
		}
		if wave.Repair != nil {
			authorized[wave.Repair.Task.String()] = true
			for _, target := range wave.Repair.Targets {
				authorized[target.Task.String()] = true
			}
		}
	}
	if state.Guard == nil || state.Guard.RequestAllowance != len(authorized) {
		t.Fatalf("empty semantic work added a budget slot: guard=%+v actual obligations=%v", state.Guard, authorized)
	}
	for _, result := range state.Results {
		if result.Validation != nil && result.Validation.Binding.Task.Step == "repair.verification" {
			t.Fatal("empty comparison fabricated a worker result")
		}
	}
}

// completeChecks reads the full build and test runs of a delivery, or of the
// current final candidate when sourceAction is empty.
func completeChecks(t *testing.T, child *validationDriver, sourceAction string) map[string]workflow.CheckEvidence {
	t.Helper()
	state := driverState(t, child)
	checks := map[string]workflow.CheckEvidence{}
	for action, receipt := range state.HostActionReceipts {
		if receipt.AdapterOperation != "op.check" || receipt.Status != workflow.HostActionStatusExecuted {
			continue
		}
		intent := state.PendingHostActions[action]
		if intent.Adapter == nil {
			if effect := state.ReconciledEffects[action]; effect.Intent != nil {
				intent = *effect.Intent
			}
		}
		if intent.Adapter == nil {
			t.Fatal("native check lost its original intent")
		}
		raw, err := json.Marshal(intent.Adapter.Params)
		if err != nil {
			t.Fatal(err)
		}
		var params workflow.CheckParameters
		if err := json.Unmarshal(raw, &params); err != nil {
			t.Fatal(err)
		}
		if params.Repair != nil || params.SourceActionID != sourceAction || sourceAction == "" && params.Binding.WaveID != currentWave(child).ID {
			continue
		}
		if params.Check.Purpose != developmentplan.CheckFullBuild && params.Check.Purpose != developmentplan.CheckFullTests {
			continue
		}
		var evidence workflow.CheckEvidence
		if err := decodeReceiptEvidence(receipt, &evidence); err != nil {
			t.Fatal(err)
		}
		if evidence.SourceIdentity != params.SourceIdentity || evidence.SourceDigest != params.SourceDigest || evidence.ParametersDigest != intent.PayloadDigest || evidence.Error != "" {
			t.Fatal("full check lost its exact original source and parameters")
		}
		command := commandPlan().Batches[0].Checks[0].Command
		if params.Check.Purpose == developmentplan.CheckFullTests {
			command = commandPlan().Batches[0].Checks[1].Command
		}
		if params.Check.Command != command {
			t.Fatal("full check did not execute the original approved command")
		}
		checks[params.Check.Purpose] = evidence
	}
	return checks
}

func TestChildRepairWithoutQACasesUsesNativeCompletion(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, regression := range []bool{false, true} {
		t.Run(map[bool]string{false: "passed", true: "regression"}[regression], func(t *testing.T) {
			child, repair, input := childWithP2GateRepair(t)
			body := "package main\nfunc main() {}\n// documented output order\n"
			if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			paths := []string{"app.go"}
			if regression {
				if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app_test.go"), []byte("package main\nimport \"testing\"\nfunc TestCommand(t *testing.T) { t.Fatal(\"documented output still fails\") }\n"), 0600); err != nil {
					t.Fatal(err)
				}
				paths = append(paths, "app_test.go")
			}
			child.business(repair, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: paths, Summary: "corrected ordering"}})
			child.drive()
			checks := completeChecks(t, child, repair)
			if len(checks) != 2 || checks[developmentplan.CheckFullBuild].ExitCode != 0 || (checks[developmentplan.CheckFullTests].ExitCode != 0) != regression {
				t.Fatalf("repair skipped or misclassified original full checks: %+v", checks)
			}
			if !regression {
				// The candidate is the content on which the repair just passed.
				await(child, "complete checks of the repaired candidate", func() bool {
					return len(child.run.Validation.Waves) == 2 && slices.ContainsFunc(slices.Collect(maps.Values(currentWave(child).Targets)), func(target *workflow.ValidationTarget) bool {
						return target.Kind == "CHECK" && target.Status == "PASS"
					})
				})
				if again := completeChecks(t, child, ""); len(again) != 0 {
					t.Fatal("the checks ran again on the content that already passed", again)
				}
			}
			state := driverState(t, child)
			assertChildRepairHasNoComparisonWorker(t, child)
			for _, resource := range state.NativeResources {
				if resource.Role == "repair-verification" {
					t.Fatal("single empty comparison created an unused workspace")
				}
			}
			if state.Results[repair].Validation.Status != "PASS" || state.Results[repair].Validation.Development.Summary != "corrected ordering" {
				t.Fatal("mechanical completion rewrote original repair evidence")
			}
			if regression {
				if state.Validation.Waves[0].Status == "REPAIRED" || state.DevelopmentSnapshot() != "" {
					t.Fatal("failed full tests completed the repair")
				}
				continuation, available := state.WorkerInput(repair, child.f.definition)
				if !available || continuation.Pending.ActionID != repair || continuation.Validation.Binding != input.Binding {
					t.Fatal("failed empty-case repair lost its original continuation")
				}
			} else {
				if state.Validation.Waves[0].Status != "REPAIRED" || state.DevelopmentSnapshot() == "" {
					t.Fatal("native checks did not complete the empty repair and source assembly")
				}
				actual, err := (vcs.ExecRunner{}).Run(child.f.root, "git", "show", state.DevelopmentSnapshot()+":app.go")
				if err != nil || actual != strings.TrimSpace(body) {
					t.Fatalf("assembled source differs from checked implementation: %q %v", actual, err)
				}
			}
			child.reopen()
			child.drive()
			child.drive()
			assertChildRepairHasNoComparisonWorker(t, child)
			if len(driverState(t, child).HostActionReceipts) != len(state.HostActionReceipts) {
				t.Fatal("reopen repeated completed native verification")
			}
		})
	}
}

func TestChildRepairWithoutQACasesChecksIntegratedSource(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, regression := range []bool{false, true} {
		t.Run(map[bool]string{false: "passed", true: "regression"}[regression], func(t *testing.T) {
			t.Parallel()
			child, repair, input := childWithP2GateRepair(t)
			plan := repairBatchPlan("FINAL")
			plan.Batches = plan.Batches[:2]
			if regression {
				plan.Batches[1].Artifacts = append(plan.Batches[1].Artifacts, "logging_test.go")
			}
			child.business(repair, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", GranularityReview: plan})
			child.drive()
			var actions []string
			for _, batch := range []string{"parser", "logging"} {
				action, member := planBatchAction(child, batch)
				body := "package main\nfunc " + batch + "() {}\n"
				if err := os.WriteFile(filepath.Join(member.Workspace.Path, batch+".go"), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
				if regression && batch == "logging" {
					body := "package main\nimport (\"os\"; \"testing\")\nfunc TestComposition(t *testing.T) { if _, err := os.Stat(\"parser.go\"); err == nil { t.Fatal(\"integrated composition fails\") } }\n"
					if err := os.WriteFile(filepath.Join(member.Workspace.Path, "logging_test.go"), []byte(body), 0600); err != nil {
						t.Fatal(err)
					}
				}
				child.business(action, workflow.ValidationResult{Binding: member.Binding, Status: "PASS", Development: batchEvidence(member)})
				child.drive()
				checks := completeChecks(t, child, action)
				if len(checks) != 2 || checks[developmentplan.CheckFullBuild].ExitCode != 0 || checks[developmentplan.CheckFullTests].ExitCode != 0 {
					t.Fatalf("member checks did not pass before integration: %+v", checks)
				}
				actions = append(actions, action)
				child.reopen()
				child.drive()
			}
			await(child, "complete checks of the integrated candidate", func() bool {
				return len(child.run.Validation.Waves) == 2 && len(completeChecks(t, child, "")) == 2
			})
			checks := completeChecks(t, child, "")
			if len(checks) != 2 || checks[developmentplan.CheckFullBuild].ExitCode != 0 || (checks[developmentplan.CheckFullTests].ExitCode != 0) != regression {
				t.Fatalf("integrated source did not run both original full checks: %+v", checks)
			}
			build, tests := checks[developmentplan.CheckFullBuild], checks[developmentplan.CheckFullTests]
			if build.SourceIdentity != tests.SourceIdentity || build.SourceDigest != tests.SourceDigest {
				t.Fatal("integrated full checks observed different sources")
			}
			for _, batch := range []string{"parser", "logging"} {
				actual, err := (vcs.ExecRunner{}).Run(child.f.root, "git", "show", build.SourceIdentity+":"+batch+".go")
				if err != nil || actual != "package main\nfunc "+batch+"() {}" {
					t.Fatalf("full checks omitted integrated member %s: %q %v", batch, actual, err)
				}
			}
			state := driverState(t, child)
			assertChildRepairHasNoComparisonWorker(t, child)
			if state.Validation.Waves[0].Status != "REPAIRED" || state.DevelopmentSnapshot() == "" {
				t.Fatal("the delivered repair did not release the source assembly owner")
			}
			for _, sourceAction := range actions {
				result := state.Results[sourceAction].Validation.Development
				if result.Completion == nil || len(result.Completion.DoD) == 0 || result.Completion.Handoff == "" {
					t.Fatal("mechanical final completion lost original member DoD and handoff")
				}
			}
			for _, target := range currentWave(child).Targets {
				if target.Kind == "CHECK" && (target.Status == "FAIL") != regression {
					t.Fatal("the integrated candidate misstates its complete checks", target.Status)
				}
			}
			child.reopen()
			child.drive()
			child.drive()
			assertChildRepairHasNoComparisonWorker(t, child)
			if len(driverState(t, child).HostActionReceipts) != len(state.HostActionReceipts) {
				t.Fatal("recovery repeated the integrated native full checks")
			}
		})
	}
}

func TestPureP2RepairWithApprovedCasesRequiresAffectedCases(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d, input, repair := nativeRepairReady(t, "P2")
	if len(input.Contract.Manifests) == 0 || !input.Binding.PureP2 {
		t.Fatal("normal repair lacks the approved QA prerequisite")
	}
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte("package main\nfunc main() {}\n// documented ordering\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.business(repair, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "corrected ordering"}})
	state := driverState(t, d)
	if _, rejected := state.RejectedResults[repair]; !rejected {
		t.Fatal("pure P2 repair accepted an empty affected set despite approved QA cases")
	}
	if result := state.Results[repair]; result.Validation != nil && result.Validation.Development != nil {
		t.Fatal("incomplete repair declaration became valid completion evidence")
	}
	for _, intent := range state.PendingHostActions {
		if intent.Adapter != nil && (intent.Adapter.Operation == "op.check" || intent.Adapter.Operation == "op.candidate") {
			t.Fatal("rejected empty declaration scheduled native verification or source assembly")
		}
	}
}
