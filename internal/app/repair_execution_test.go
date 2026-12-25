package app

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
)

func TestRepairMemberRedoUsesCurrentSourceClosure(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d, initial, id := nativeRepairReady(t, "P2")
	p := repairBatchPlan("FINAL")
	p.Batches = p.Batches[:2]
	d.business(id, workflow.ValidationResult{Binding: initial.Binding, Status: "PASS", GranularityReview: p})
	d.drive()
	parser, pi := planBatchAction(d, "parser")
	logging, li := planBatchAction(d, "logging")
	nativeMemberCompletion(t, d, parser, pi)
	nativeMemberCompletion(t, d, logging, li)
	verify, old := repairComparisonAction(t, d, "")
	if old.Repair.FinalCandidate == nil {
		t.Fatal("initial closure lacks final verification")
	}
	oldSource := old.Repair.FinalCandidate.Identity
	document := validationDocument + "\n"
	revision := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(document)))
	if err := os.WriteFile(filepath.Join(d.f.root, "requirements.md"), []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	intake, err := intakeFiles{}.prepareConfirmed(d.f.root, d.run.IntakeConfirmationReceipt, true)
	if err != nil {
		t.Fatal(err)
	}
	var choices []workflow.RequirementWorkDecision
	for _, item := range d.run.RequirementWork {
		disposition := workflow.RequirementWorkCarry
		if item.Task == pi.Binding.Task || item.Task == li.Binding.Task {
			disposition = workflow.RequirementWorkRedo
		}
		choices = append(choices, workflow.RequirementWorkDecision{Work: item, Disposition: disposition, Reason: "repeat selected implementation under confirmed document"})
	}
	pkg := workflow.RequirementDecisionPackage{Intake: &intake.IntakeCandidate, CandidateRevision: revision, DeltaDigest: "formatting", ImpactDigest: "member-source", Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved, RedoStartReadiness: true, RedoRoute: true, Impact: &workflow.RequirementImpact{ChangedItems: []string{"document formatting"}, CarryReasons: []string{"public command and unaffected execution inputs remain unchanged"}}, WorkDecisions: choices}
	event, err := testkit.NewRequirementRequestEvent(d.eventID(), pkg, workflow.AskOption{ID: "proceed", Label: "Confirm"})
	if err != nil {
		t.Fatal(err)
	}
	d.submit(event)
	ask := d.run.PendingRequirementAsk
	d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "proceed", Requirement: &workflow.RequirementDecisionPayload{RequirementDecisionPackage: workflow.RequirementDecisionPackage{Intake: pkg.Intake, CandidateRevision: revision, DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: pkg.Classification, RedoStartReadiness: pkg.RedoStartReadiness, RedoRoute: pkg.RedoRoute, Impact: pkg.Impact, WorkDecisions: choices}, BaseRevision: ask.BaseRevision, Reason: "confirm member replacement"}}}.WithRequirementDocument(document))
	d.reopen()
	refreshValidationPlan(d, commandPlan())
	d.drive()
	var current []workflow.WorkBinding
	for _, batch := range []string{"logging", "parser"} {
		action, input := planBatchAction(d, batch)
		if input.Binding.Task == pi.Binding.Task || input.Binding.Task == li.Binding.Task {
			t.Fatal("REDO did not replace execution identity")
		}
		if input.Binding.Generation == initial.Binding.Generation {
			t.Fatal("replacement lost current requirement occurrence")
		}
		nativeMemberCompletion(t, d, action, input)
		current = append(current, input.Binding)
		d.reopen()
		d.drive()
	}
	var action string
	var input workflow.ValidationInput
	for id, pending := range d.run.ValidationInputs {
		if pending.Repair != nil && pending.Repair.FinalCandidate != nil && pending.Binding.Task != old.Binding.Task {
			action, input = id, pending
		}
	}
	if input.Repair == nil || input.Repair.FinalCandidate == nil || len(input.Repair.MemberResults) != 2 || input.Repair.FinalCandidate.Identity == oldSource || action == verify {
		t.Fatal("replacement sources reused the old assembly or verification")
	}
	for _, binding := range current {
		found := false
		for _, result := range input.Repair.MemberResults {
			found = found || result.Validation.Binding.Task == binding.Task
		}
		if !found {
			t.Fatal("final closure omitted a current member")
		}
	}
	nativeRepairComparison(t, d, action, input)
	d.reopen()
	d.drive()
	for _, pending := range d.run.ValidationInputs {
		if pending.Repair != nil && pending.Repair.FinalCandidate != nil {
			t.Fatal("accepted final self-run repeated after reopen")
		}
	}
	for _, binding := range current {
		for _, oldBinding := range []workflow.WorkBinding{pi.Binding, li.Binding} {
			if binding.Task == oldBinding.Task {
				t.Fatal("current source retained a retired member identity")
			}
		}
	}
}

func repairBatchPlan(tier string) *plan.GranularityReview {
	p := commandPlan()
	base := p.Batches[0]
	p.Batches = nil
	for _, id := range []string{"parser", "logging", "command"} {
		b := base
		b.ID = id
		b.Artifacts = []string{id + ".go"}
		b.Subtasks = []plan.DevelopmentSubtask{{ID: id + "-contract", Description: "implement " + id}}
		if id == "command" {
			b.DependsOn = []string{"parser"}
		}
		p.Batches = append(p.Batches, b)
	}
	p.VerificationTier = tier
	if tier == "CHECKPOINT" {
		p.CheckpointGroups = [][]string{{"parser", "logging"}, {"command"}}
		p.CheckpointReason = "command consumes completed parser and logging boundaries"
	}
	return p
}

func nativeRepairReady(t *testing.T, severity string, configure ...func(*qa.AcceptanceManifest)) (*validationDriver, workflow.ValidationInput, string) {
	return nativeRepairReadyFrom(t, nativeMasterDriver(t), severity, configure...)
}

// nativeRepairReadyFrom drives a started master run to its gate repair.
func nativeRepairReadyFrom(t *testing.T, d *validationDriver, severity string, configure ...func(*qa.AcceptanceManifest)) (*validationDriver, workflow.ValidationInput, string) {
	t.Helper()
	passPreDevelopmentReviews(t, d, commandPlan())

	d.confirmRoute(routeDecisionForGates([]string{"blackbox", "quality"}))
	d.drive()
	id, in := d.action("engine.qa.design.v6")
	manifest := simpleManifest(in)
	for i := range manifest.Cases {
		argument := "valid"
		if manifest.Cases[i].CaseID == "invalid" {
			argument = "invalid"
		}
		manifest.Cases[i].Operations = []qa.Operation{builtAppOperation(argument)}
	}
	for _, change := range configure {
		change(&manifest)
	}
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &manifest})
	d.drive()
	id, in = d.action("engine.qa.review.rationale.v2")
	approved := approvedReview(manifest)
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &approved})
	d.drive()
	id, in = d.action("engine.development.batch.v6")
	for path, body := range map[string]string{"go.mod": "module command\n\ngo 1.22\n", "app.go": "package main\nimport \"os\"\nfunc main(){if len(os.Args)>1&&os.Args[1]==\"invalid\"{os.Exit(2)}}\n"} {
		if err := os.WriteFile(filepath.Join(in.Workspace.Path, path), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	e := batchEvidence(in)
	e.Paths = []string{"app.go", "go.mod"}
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: e})
	d.drive()
	id, in = d.action("engine.qa.execution.v4")
	report := executionFor(in)
	tool, environment := workflow.ExecutionIdentities(in.ExecutionFacts)
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report, Tool: tool, Environment: environment})
	return nativeRepairAfterGate(t, d, severity)
}

// builtAppOperation builds the delivered program in the directory of its case
// and runs it with argument.
func builtAppOperation(argument string) qa.Operation {
	return qa.Operation{Kind: qa.OperationShell, Command: commandfixture.Shell(
		`app="$FORMAL_GATES_QA_WORK_DIR/tested-app"; go build -o "$app" . && "$app" `+argument,
		`$app = $env:FORMAL_GATES_QA_WORK_DIR + '/tested-app.exe'; go build -o $app .; if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }; & $app `+argument+`; exit $LASTEXITCODE`)}
}

func nativeRepairAfterGate(t *testing.T, d *validationDriver, severity string) (*validationDriver, workflow.ValidationInput, string) {
	t.Helper()
	id, in := d.gateAction("quality")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "FAIL", Findings: []review.Finding{{Severity: severity, Message: "command must compose its documented parser and logging behavior", SeverityRationale: "documented command cannot compose required output", Requirement: "AC-001", NormalPath: "app run valid-input", ActualError: "composition absent", DeferralImpact: "documented output unavailable", Locations: []string{"app.go:1"}}}})
	d.drive()
	w := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	if w.Status != "ADJUDICATING" {
		t.Fatalf("native setup not collected: wave=%+v targets=%+v inputs=%+v", w, w.Targets, d.run.ValidationInputs)
	}
	var finding string
	for id, f := range d.run.Validation.Findings {
		if f.WaveID == w.ID {
			finding = id
		}
	}
	r := workflow.FindingResolution{FindingID: finding, Decision: "NEW", RootCause: "composition", Severity: severity, Reason: "native output comparison"}
	d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: w.ID, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{r}}}})
	d.drive()
	id, in = d.action("engine.repair.v7")
	return d, in, id
}

func nativeMemberCompletion(t *testing.T, d *validationDriver, id string, in workflow.ValidationInput) {
	t.Helper()
	batch := in.Development.Batch.ID
	body := map[string]string{"parser": "package main\nfunc parse() string { return \"parsed\" }\n", "logging": "package main\nfunc logMessage() string { return \"logged\" }\n", "command": "package main\nfunc command() string { return parse() }\n"}[batch]
	if batch == "command" {
		b, err := os.ReadFile(filepath.Join(in.Workspace.Path, "parser.go"))
		if err != nil || string(b) != "package main\nfunc parse() string { return \"parsed\" }\n" {
			t.Fatalf("dependency content absent at execution prefix: %q %v", b, err)
		}
	}
	if err := os.WriteFile(filepath.Join(in.Workspace.Path, batch+".go"), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	e := batchEvidence(in)
	e.AffectedCases = []string{"normal"}
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: e})
	d.drive()
	if in.Binding.PureP2 {
		action, comparison := repairComparisonAction(t, d, id)
		if comparison.Binding.VerificationSource != id {
			t.Fatal("member comparison lost original edit")
		}
		nativeRepairComparison(t, d, action, comparison)
		d.drive()
	}
}

func TestRepairNativeDependenciesAndFinalSelfRun(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, severity := range []string{"P1", "P2"} {
		for _, tier := range []string{"FINAL", "CHECKPOINT"} {
			t.Run(fmt.Sprintf("%s/%s", severity, tier), func(t *testing.T) {
				t.Parallel()
				d, initial, id := nativeRepairReady(t, severity)
				requireNoDisposition := func() {
					t.Helper()
					for _, ask := range d.run.PendingAsks {
						if ask.Validation != nil && ask.Validation.Kind == "VALIDATION_DETAIL_DISPOSITION" {
							t.Fatalf("offered disposition %s during multi-member repair", ask.RequestID)
						}
					}
				}
				original := driverState(t, d)
				candidate := original.Validation.Waves[0].Candidate
				frozen := original.Validation.Sets[qa.ReviewBlackbox].Version
				d.business(id, workflow.ValidationResult{Binding: initial.Binding, Status: "PASS", GranularityReview: repairBatchPlan(tier)})
				d.drive()
				parser, pi := planBatchAction(d, "parser")
				logging, li := planBatchAction(d, "logging")
				if parser == logging || pi.Binding.WorkspaceID == li.Binding.WorkspaceID || len(d.run.RequirementWork) < 3 {
					t.Fatal("repair frontier or control inventory collapsed")
				}
				for _, input := range d.run.ValidationInputs {
					if input.Development != nil && input.Development.Batch.ID == "command" {
						t.Fatal("dependent command issued before parser")
					}
				}
				nativeMemberCompletion(t, d, logging, li)
				requireNoDisposition()
				if driverState(t, d).DevelopmentSnapshot() != "" {
					t.Fatal("partial repair became Dn")
				}
				d.reopen()
				d.drive()
				requireNoDisposition()
				nativeMemberCompletion(t, d, parser, pi)
				finishGates := func() {
					seen := map[string]bool{}
					for {
						requireNoDisposition()
						var action string
						var input workflow.ValidationInput
						for id, in := range d.run.ValidationInputs {
							if in.Handler == "engine.gate.v3" && in.Binding.Candidate != candidate.Identity {
								action, input = id, in
								break
							}
						}
						if action == "" {
							return
						}
						if seen[action] {
							t.Fatalf("same gate repeated after completion: %s target=%+v rejected=%+v", action, driverState(t, d).Validation.Waves[0].Repair.Targets[input.Binding.Task.String()], driverState(t, d).RejectedResults[action])
						}
						seen[action] = true
						if input.Gate == nil || input.Gate.Gate != "quality" {
							t.Fatalf("custom slice gate inputs: %+v", input)
						}
						d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
						d.drive()
					}
				}
				finishGates()
				command, ci := planBatchAction(d, "command")
				if ci.Development.Dependencies["parser"].Validation.Binding != pi.Binding {
					t.Fatal("dependency handoff identity changed")
				}
				nativeMemberCompletion(t, d, command, ci)
				finishGates()
				d.reopen()
				d.drive()
				requireNoDisposition()
				if severity == "P2" {
					verify, vi := repairComparisonAction(t, d, "")
					if vi.Repair.FinalCandidate == nil || vi.Binding.Candidate != vi.Repair.FinalCandidate.Identity || len(vi.Repair.MemberResults) != 3 {
						t.Fatalf("final integrated self-run binding: %+v", vi)
					}
					for _, name := range []string{"parser.go", "logging.go", "command.go"} {
						if _, err := os.ReadFile(filepath.Join(vi.Workspace.Path, name)); err != nil {
							t.Fatal(err)
						}
					}
					nativeRepairComparison(t, d, verify, vi)
					d.drive()
				}
				if d.run.Validation.Sets[qa.ReviewBlackbox].Version != frozen {
					t.Fatal("repair changed frozen QA")
				}
				state := driverState(t, d)
				wave := state.Validation.Waves[len(state.Validation.Waves)-1]
				for _, task := range []workflow.WorkBinding{pi.Binding, li.Binding, ci.Binding} {
					if !slices.Contains(wave.SourceTasks, task.Task) {
						t.Fatalf("final source set omitted member %s: %v", task.Task, wave.SourceTasks)
					}
				}
				for path, expected := range map[string]string{"parser.go": "package main\nfunc parse() string { return \"parsed\" }\n", "logging.go": "package main\nfunc logMessage() string { return \"logged\" }\n", "command.go": "package main\nfunc command() string { return parse() }\n"} {
					actual, err := (vcs.ExecRunner{}).Run(d.f.root, "git", "show", state.DevelopmentSnapshot()+":"+path)
					if err != nil || actual != strings.TrimSpace(expected) {
						t.Fatalf("final native content %s: %q %v", path, actual, err)
					}
				}
				if len(state.SliceChildren) != 0 || state.Topology.Decision != "no-split" {
					t.Fatal("repair created child lifecycle or changed topology")
				}
				if severity == "P2" {
					for _, in := range d.run.ValidationInputs {
						if in.Handler == "engine.gate.v3" {
							t.Fatal("pure P2 repeated a gate review")
						}
					}
				}
				if !slices.Contains(d.run.Validation.Waves[0].Repair.Problems, initial.Repair.Problems[0].ID) {
					t.Fatal("original repair problem changed")
				}
			})
		}
	}
}

func TestRepairNativeGateFailureKeepsFrozenSource(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d, initial, id := nativeRepairReady(t, "P1")
	p := repairBatchPlan("FINAL")
	p.Batches = p.Batches[:2]
	d.business(id, workflow.ValidationResult{Binding: initial.Binding, Status: "PASS", GranularityReview: p})
	d.drive()
	parser, pi := planBatchAction(d, "parser")
	logging, li := planBatchAction(d, "logging")
	nativeMemberCompletion(t, d, logging, li)
	nativeMemberCompletion(t, d, parser, pi)
	var failed string
	for _, batch := range []string{"parser", "logging"} {
		var action string
		var input workflow.ValidationInput
		for id, in := range d.run.ValidationInputs {
			if in.Handler == "engine.gate.v3" && in.Binding.BatchID == batch {
				action, input = id, in
				break
			}
		}
		if action == "" {
			t.Fatalf("missing %s gate", batch)
		}
		result := workflow.ValidationResult{Binding: input.Binding, Status: "PASS"}
		if batch == "logging" {
			failed = action
			result.Findings = []review.Finding{{Severity: "P2", Message: "normal output log text differs from the documented text"}}
		}
		d.business(action, result)
		d.drive()
	}
	wave := d.run.Validation.Waves[0]
	if d.run.Adjudication == nil || len(d.run.Adjudication.Findings) != 1 || wave.Status != "REPAIR" {
		t.Fatal("a member gate with a P2 finding advanced before the main agent judged it", wave.Status)
	}
	if d.run.Next.Kind != workflow.KindOperator {
		t.Fatal("the pending member gate judgment is not the operator's next step", d.run.Next.Kind)
	}
	for _, in := range d.run.ValidationInputs {
		if in.Repair != nil && in.Repair.FinalCandidate != nil {
			t.Fatal("repair integrated a member whose gate finding is not judged")
		}
	}
	var finding string
	for id, f := range d.run.Validation.Findings {
		if f.Target == d.run.Validation.Waves[0].Repair.Targets[driverState(t, d).Results[failed].Validation.Binding.Task.String()].Task.String() {
			finding = id
		}
	}
	resolution := workflow.FindingResolution{FindingID: finding, Decision: "NEW", RootCause: "normal text", Severity: "P2", Reason: "verified source-specific text mismatch"}
	d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave.ID, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{resolution}}}})
	d.drive()
	d.reopen()
	d.drive()
	correction, ci := planBatchAction(d, "logging")
	if ci.Binding.Task == li.Binding.Task || ci.Repair.OriginTask != initial.Repair.OriginTask {
		t.Fatal("correction lost its source generation or original obligation")
	}
	prior, err := os.ReadFile(filepath.Join(ci.Workspace.Path, "logging.go"))
	if err != nil || string(prior) != "package main\nfunc logMessage() string { return \"logged\" }\n" {
		t.Fatalf("correction did not start at the exact completed source: %q %v", prior, err)
	}
	changed := "package main\nfunc logMessage() string { return \"documented log\" }\n"
	if err := os.WriteFile(filepath.Join(ci.Workspace.Path, "logging.go"), []byte(changed), 0644); err != nil {
		t.Fatal(err)
	}
	e := batchEvidence(ci)
	e.AffectedCases = []string{"normal"}
	d.business(correction, workflow.ValidationResult{Binding: ci.Binding, Status: "PASS", Development: e})
	d.drive()
	comparison, compared := repairComparisonAction(t, d, correction)
	if compared.Binding.VerificationSource != correction {
		t.Fatal("correction comparison lost source edit")
	}
	nativeRepairComparison(t, d, comparison, compared)
	d.drive()
	d.reopen()
	d.drive()
	for _, in := range d.run.ValidationInputs {
		if in.Handler == "engine.gate.v3" && in.Binding.BatchID == "logging" {
			t.Fatal("P2 member correction repeated gate review")
		}
	}
	verify, vi := repairComparisonAction(t, d, "")
	if vi.Repair.FinalCandidate == nil || len(vi.Repair.MemberResults) != 2 {
		t.Fatal("P2 member correction omitted final integrated self-run")
	}
	actual, err := os.ReadFile(filepath.Join(vi.Workspace.Path, "logging.go"))
	if err != nil || string(actual) != changed {
		t.Fatalf("integrated corrected source differs: %q %v", actual, err)
	}
	nativeRepairComparison(t, d, verify, vi)
	d.drive()
	state := driverState(t, d)
	if state.Results[failed].Validation.Status != "PASS" || state.Results[failed].Validation.Findings[0].Message != "normal output log text differs from the documented text" {
		t.Fatal("repair rewrote original gate evidence")
	}
	d.recordExecutionScope(qa.ReviewBlackbox, "normal")
	for {
		var action string
		var input workflow.ValidationInput
		for id, in := range d.run.ValidationInputs {
			if in.Handler == "engine.qa.execution.v4" || in.Handler == "engine.gate.v3" {
				action, input = id, in
				break
			}
		}
		if action == "" {
			break
		}
		result := workflow.ValidationResult{Binding: input.Binding, Status: "PASS"}
		if input.Handler == "engine.qa.execution.v4" {
			report := executionFor(input)
			result.Execution = &report
			result.Tool, result.Environment = workflow.ExecutionIdentities(input.ExecutionFacts)
		}
		d.business(action, result)
		d.drive()
	}
	d.reopen()
	d.drive()
	state = driverState(t, d)
	last := state.Validation.Waves[len(state.Validation.Waves)-1]
	if last.Status != "COMPLETE" || last.Scope != qa.ScopeAffected {
		t.Fatalf("required affected validation did not complete: %+v", last)
	}
	problem := state.Validation.Findings[finding].History[0].ProblemID
	if !state.Validation.Problems[problem].Resolved {
		t.Fatal("completed member source problem stayed open")
	}
	for _, input := range d.run.ValidationInputs {
		if input.Handler == "engine.repair.v7" {
			t.Fatal("completed source problem created another repair")
		}
	}
	if state.Results[failed].Validation.Status != "PASS" || state.Results[failed].Validation.Findings[0].Message != "normal output log text differs from the documented text" {
		t.Fatal("final completion rewrote source FAIL")
	}
}

func nativeRepairComparison(t *testing.T, d *validationDriver, action string, input workflow.ValidationInput) {
	t.Helper()
	if input.Handler != "engine.repair.verify.v2" || len(input.ExecutionFacts) != len(input.Repair.VerificationCases) {
		t.Fatal("comparison lacks complete native case facts")
	}
	records := []worker.Observation{}
	for _, fact := range input.ExecutionFacts {
		if fact.CaseID != "normal" || len(fact.Operations) == 0 {
			t.Fatal("comparison omitted the frozen normal invocation")
		}
		last := fact.Operations[len(fact.Operations)-1]
		if last.Evidence.ExitCode != 0 || last.Evidence.StdoutText != "" || last.Evidence.StderrText != "" {
			t.Fatalf("normal public invocation actual facts: %+v", last.Evidence)
		}

	}
	for _, caseID := range input.Repair.VerificationCases {
		index := slices.IndexFunc(input.ExecutionFacts, func(fact workflow.ExecutionFact) bool { return fact.CaseID == caseID })
		if index < 0 {
			t.Fatal("repair comparison lacks original facts for its selected case")
		}
		records = append(records, worker.Observation{Case: approvedCase(caseID, input.Contract.Manifests...), Comparison: "actual command exit and output match the frozen oracle", Result: qa.ExecutedPass})
	}
	raw, err := json.Marshal(worker.Execution{Records: records})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResultWithFacts(snapshot.State.WorkerInputs(d.f.definition)[action], d.eventID(), raw, "sha256:semantic-comparison", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	d.receipt(action)
	d.submit(event)
	stored := driverState(t, d).Results[action].Validation.Development
	if stored == nil || !slices.Equal(stored.Paths, input.Repair.VerificationPaths) || !slices.Equal(stored.AffectedCases, input.Repair.VerificationCases) {
		t.Fatal("native comparison did not preserve program-derived union")
	}
	for _, fact := range input.ExecutionFacts {
		procedure, observation, err := fact.Render()
		if err != nil {
			t.Fatal(err)
		}
		index := slices.IndexFunc(stored.CaseRuns, func(row workflow.RepairCaseEvidence) bool { return row.CaseID == fact.CaseID })
		if index < 0 || stored.CaseRuns[index].Procedure != procedure || stored.CaseRuns[index].Observation != observation {
			t.Fatal("comparison changed native facts")
		}
	}
}

func repairComparisonAction(t *testing.T, d *validationDriver, sourceAction string) (string, workflow.ValidationInput) {
	t.Helper()
	for action, input := range d.run.ValidationInputs {
		if input.Handler == "engine.repair.verify.v2" && (sourceAction != "" && input.Binding.VerificationSource == sourceAction || sourceAction == "" && input.Repair != nil && len(input.Repair.MemberResults) > 1) {
			return action, input
		}
	}
	t.Fatalf("missing comparison for exact edit %q; current inputs=%+v next=%+v", sourceAction, d.run.ValidationInputs, d.run.Next)
	return "", workflow.ValidationInput{}
}

// A batch repeated in one workspace and the repair of the content that holds
// every batch both stay in the delivery, whichever is finished first.
func TestRepeatedBatchKeepsRepairInItsWorkspace(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, batchFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("batch first=%t", batchFirst), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			base := snapshotRepoCommits(t, root)[0]
			d := nativeMasterAt(t, root, base, nil, &workflow.FlowSelection{Disabled: []string{"qa"}})
			saveVerificationRoute(t, d, "quality")
			plan := slicePlan("first", "second")
			for i := range plan.Batches {
				plan.Batches[i].Owner = ""
			}
			plan.Batches[1].DependsOn = []string{"first"}
			passPreDevelopmentReviews(t, d, plan)
			d.adoptPlan()
			r := &answeredRun{validationDriver: d, plan: plan, version: "first", repairs: "ordering.go"}
			r.drive()
			for len(r.state().Validation.Waves) < 2 && r.answer() {
			}
			r.finding, r.hold = "quality", definition.HandlerRepair
			r.settle()
			r.version = "second"
			r.change()
			if !batchFirst {
				r.hold = ""
			}
			r.settle()
			r.assertDelivered(0, map[string]string{"first.go": developedFile("second", "first"), "second.go": developedFile("first", "second"), "ordering.go": repairedFile})
		})
	}
}
