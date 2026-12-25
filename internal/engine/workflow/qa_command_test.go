package workflow

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	commandfixture "formal-gates/internal/engine/testkit/command"
)

func TestQACommandBindingKeepsApprovalAndOriginalRecipe(t *testing.T) {
	t.Parallel()
	s, cd, target := qaOperationState(t)
	manifest := &s.currentValidationWave().Coverage.Manifests[0]
	manifest.Cases[0].Operations = nil
	before, _ := json.Marshal(manifest.Cases[0])
	missing := s.qaCommandPlans(target, cd)
	if !s.qaComparisonReady(target, cd) || len(missing) != 1 || missing[0].QA.CaseID != "case" || missing[0].QA.Source != "case:case" {
		t.Fatal("approved missing invocation was not exposed as input")
	}
	plans, err := s.qaCheckPlans(target, cd)
	if err != nil {
		t.Fatal(err)
	}
	e := &Engine{cfg: Config{Definition: cd}}
	commands := ValidationResult{Binding: plans[0].Binding, Checkpoint: true, Status: "PASS", QACommands: []QACaseOperations{{CaseID: "case", Operations: []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf rejected; exit 7", "[Console]::Write('rejected'); exit 7")}, {Kind: qa.OperationArgv, Argv: []string{"./app", ""}, Stdin: "original input"}}}}}
	program := commandfixture.Invocation(commands.QACommands[0].Operations[0].Command)[0]
	if err := fixtureValidateQACommands(e, s, commands, program); err != nil {
		t.Fatal("missing invocation binding", err)
	}
	addQACommandCheckpoint(s, commands)
	if first, ready := nextQACheck(s, target.Task, cd); !ready || first.QA.Source != "shared:setup" {
		t.Fatal("bound command bypassed its shared preparation prefix")
	}
	if err := fixtureValidateQACommands(e, s, commands, program); err == nil {
		t.Fatal("already bound invocation was filled again")
	}
	if len(s.qaCommandPlans(target, cd)) != 0 {
		t.Fatal("original recipe was not retained by its intent")
	}
	plans, err = s.qaCheckPlans(target, cd)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range plans {
		if intent := s.latestNativeIntent("check:" + digestOfCanonical(p)); intent.ActionID != "" && !s.NativeActionWritable(intent, cd) {
			t.Fatal("bound recipe lost its legitimate execution order")
		}
		if p.QA.Source == "shared:setup" {
			addQAOperationReceipt(t, s, p, "ready", 0)
			continue
		}
		addQAOperationReceipt(t, s, p, p.QA.Source, 7)
	}
	facts := s.qaExecutionFacts(target, cd)
	if len(facts) != 1 || len(facts[0].Operations) != 3 || facts[0].Operations[1].Parameters.QA.Operation.Command != commands.QACommands[0].Operations[0].Command || facts[0].Operations[2].Parameters.QA.Operation.Argv[1] != "" {
		t.Fatalf("actual bound command/order lost: %+v", facts)
	}
	after, _ := json.Marshal(manifest.Cases[0])
	if string(before) != string(after) {
		t.Fatal("execution binding modified the approved steps or oracle")
	}
	body, _ := json.Marshal(s)
	var restored State
	if err := json.Unmarshal(body, &restored); err != nil {
		t.Fatal(err)
	}
	if _, ready := nextQACheck(&restored, target.Task, cd); ready || !reflect.DeepEqual(restored.qaExecutionFacts(restored.currentValidationWave().Targets[target.Task.String()], cd), facts) {
		t.Fatal("recovery repeated or changed the bound native recipe")
	}
}

func TestRepairComparisonPlansUseCorrectedInvocation(t *testing.T) {
	t.Parallel()
	s, cd, target := qaOperationState(t)
	wave := s.currentValidationWave()
	wave.Coverage.Manifests[0].Cases[0].Operations = nil
	binding := s.qaCheckBinding(target, cd)
	bad := []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"./app", "bad-command-input"}}}
	corrected := []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"./app", ""}, Stdin: "input"}}
	addQACommandCheckpoint(s, ValidationResult{Binding: binding, QACommands: []QACaseOperations{{CaseID: "case", Operations: bad}}})
	plans, err := s.qaCheckPlans(target, cd)
	if err != nil || len(plans) != 2 {
		t.Fatal("missing original source preparation and test invocation", plans, err)
	}
	original := addQAOperationReceipt(t, s, plans[1], "test command stopped before calling the product", 19)
	addQACommandCheckpoint(s, ValidationResult{Binding: binding, QACommandIssues: []QACommandIssue{{CaseID: "case", ActionID: original.ActionID, Reason: "wrong test input"}}})
	if got := s.qaApprovedRecipe(wave, qa.ReviewBlackbox, "case", "case:case"); len(got) != 0 {
		t.Fatal("reported invocation can be reused before correction", got)
	}
	repairBinding := binding
	repairBinding.QACommandIssue = original.ActionID
	s.Results = map[string]WorkerResult{"corrected": {WorkerResultPayload: WorkerResultPayload{ActionID: "corrected", Validation: &ValidationResult{Binding: repairBinding, QACommands: []QACaseOperations{{CaseID: "case", Operations: corrected}}}}}}
	plans, err = s.qaCheckPlans(target, cd)
	if err != nil || len(plans) != 2 || !reflect.DeepEqual(plans[1].QA.Recipe, corrected) {
		t.Fatal("correction did not replace only the known bad recipe", plans, err)
	}
	addQAOperationReceipt(t, s, plans[1], "product actually rejected input", 7)
	context := repairComparison{binding: binding, wave: wave, affected: []string{"case"}, resource: s.NativeResources[binding.WorkspaceID], source: CandidateEvidence{Identity: "repaired-candidate", Digest: "repaired-tree"}}
	repair, err := s.repairComparisonPlans(context, cd)
	if err != nil || len(repair) != 2 || !reflect.DeepEqual(repair[1].QA.Recipe, corrected) || s.HostActionReceipts[original.ActionID].ActionID != original.ActionID {
		t.Fatal("later product repair did not retain the corrected approved invocation and original history", repair, err)
	}
}

func TestRepeatedDefectiveQAInvocationUsesExistingAttemptLimit(t *testing.T) {
	t.Parallel()
	s, cd, target := qaOperationState(t)
	s.currentValidationWave().Coverage.Manifests[0].Cases[0].Operations = nil
	binding := s.qaCheckBinding(target, cd)
	first := []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"./app", "bad"}}}
	second := []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"./app", "still wrong"}}}
	addQACommandCheckpoint(s, ValidationResult{Binding: binding, QACommands: []QACaseOperations{{CaseID: "case", Operations: first}}})
	plans, err := s.qaCheckPlans(target, cd)
	if err != nil || len(plans) != 2 {
		t.Fatal("missing first invocation", err)
	}
	firstReceipt := addQAOperationReceipt(t, s, plans[1], "first defect", 19)
	addQACommandCheckpoint(s, ValidationResult{Binding: binding, QACommandIssues: []QACommandIssue{{CaseID: "case", ActionID: firstReceipt.ActionID, Reason: "first command defect"}}})
	repairBinding := binding
	repairBinding.QACommandIssue = firstReceipt.ActionID
	s.Results = map[string]WorkerResult{"first-repair": {WorkerResultPayload: WorkerResultPayload{ActionID: "first-repair", Validation: &ValidationResult{Binding: repairBinding, QACommands: []QACaseOperations{{CaseID: "case", Operations: second}}}}}}
	plans, err = s.qaCheckPlans(target, cd)
	if err != nil || len(plans) != 2 {
		t.Fatal("missing replacement invocation", err)
	}
	secondReceipt := addQAOperationReceipt(t, s, plans[1], "another defect", 20)
	checkpoint := ValidationResult{Binding: binding, QACommandIssues: []QACommandIssue{{CaseID: "case", ActionID: secondReceipt.ActionID, Reason: "different command still stops before product"}}}
	addQACommandCheckpoint(s, checkpoint)
	attempt := Attempt{IssuedAction: IssuedAction{ActionID: "original-qa-attempt", Task: target.Task}, ID: "original-qa", Work: &binding, Business: true, MaxAttempts: definition.BusinessAttemptLimit, BusinessFailures: definition.BusinessAttemptLimit - 1}
	s.ObsoleteActions = map[string]ObsoleteAction{}
	s.setAttemptFixture(target.Task, attempt, false)
	attempt, _ = s.CurrentAttempt(target.Task)
	s.waitForQACommandRepair(attempt, checkpoint.QACommandIssues)
	ended, stop := s.stoppedAttempt(target.Task, cd)
	if stop == nil || !ended.Ended || !ended.BudgetExhausted() || len(s.qaCommandRepairTasks(target, cd)) != 0 {
		t.Fatal("a different broken command expanded the original automatic allowance", ended)
	}
	if !strings.Contains(stop.Reason, "different command still stops before product") {
		t.Fatal("the judgment does not show why the command stopped", stop.Reason)
	}
	if _, err := s.acceptWorkRulings([]WorkDispute{{ActionID: ended.ActionID, Stopped: stop, Decisions: []string{FindingNew}}}, []FindingJudgment{{Decision: FindingNew, Reason: "create the input first"}}, 21); err != nil || len(s.qaCommandRepairTasks(target, cd)) != 1 {
		t.Fatal("work that was sent back cannot continue the same command duty", err)
	}
}

// A supplied invocation is not corrected while its case is about to return with
// an approved operation that cannot run.
func TestDefectiveQAInvocationWaitsWithCasesThatReturn(t *testing.T) {
	t.Parallel()
	s, cd, target := qaOperationState(t)
	wave := s.currentValidationWave()
	wave.Scope = qa.ScopeFull
	item := &wave.Coverage.Manifests[0].Cases[0]
	item.SharedSteps, item.Operations = nil, nil
	s.Topology = &TopologyBinding{}
	wave.RouteDigest = s.validationRouteDigest(s.RouteConfirmed)
	binding := s.qaCheckBinding(target, cd)
	addQACommandCheckpoint(s, ValidationResult{Binding: binding, QACommands: []QACaseOperations{{CaseID: "case", Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"./app", "bad"}}}}}})
	plans, err := s.qaCheckPlans(target, cd)
	if err != nil || len(plans) != 2 {
		t.Fatal("missing the supplied and the approved invocation", err)
	}
	defect := addQAOperationReceipt(t, s, plans[0], "wrong test input", 19)
	addQACommandCheckpoint(s, ValidationResult{Binding: binding, QACommandIssues: []QACommandIssue{{CaseID: "case", ActionID: defect.ActionID, Reason: "wrong test input"}}})
	duty := s.qaCommandRepairTasks(target, cd)[0]
	// The signed work keeps its workspace; the correction needs none of its own.
	s.setAttemptFixture(target.Task, Attempt{IssuedAction: IssuedAction{ActionID: "qa", Task: target.Task}, ID: "qa", Work: &binding, MaxAttempts: definition.BusinessAttemptLimit}, true)
	s.NativeRoot = ""
	correction := func() RequiredTask {
		t.Helper()
		view := PlanningState{RequiredTasks: map[definition.StepID][]RequiredTask{}}
		s.projectValidationTasks(&view, cd)
		index := slices.IndexFunc(view.RequiredTasks[duty.Step], func(task RequiredTask) bool { return task.Task == duty })
		if index < 0 {
			t.Fatal("the defective invocation has no correction duty")
		}
		return view.RequiredTasks[duty.Step][index]
	}
	if correction().BlockedBy != "" {
		t.Fatal("the correction is held although every approved operation can run")
	}
	failed := addQAOperationReceipt(t, s, plans[1], "", -1)
	s.HostActionReceipts[failed.ActionID].AdapterEvidence.Values["error"] = "the program could not start"
	if correction().BlockedBy == "" {
		t.Fatal("a correction was issued for cases that return to their designer")
	}
}

func TestQACommandIssuesAcrossCheckpointsCountOneRepeatedFailure(t *testing.T) {
	t.Parallel()
	s, cd, target := qaOperationState(t)
	wave := s.currentValidationWave()
	wave.Scope = qa.ScopeFull
	var recipes []QACaseOperations
	for i := range wave.Coverage.Manifests[0].Cases {
		item := &wave.Coverage.Manifests[0].Cases[i]
		item.SharedSteps, item.Operations = nil, nil
		bad := qa.Operation{Kind: qa.OperationArgv, Argv: []string{"./app", "missing-" + item.CaseID}}
		recipes = append(recipes, QACaseOperations{CaseID: item.CaseID, Operations: []qa.Operation{bad}})
	}
	binding := s.qaCheckBinding(target, cd)
	addQACommandCheckpoint(s, ValidationResult{Binding: binding, QACommands: recipes})
	plans, err := s.qaCheckPlans(target, cd)
	if err != nil || len(plans) != 2 {
		t.Fatal("missing two runtime commands", err)
	}
	first := addQAOperationReceipt(t, s, plans[1], "missing test input", 19)
	addQACommandCheckpoint(s, ValidationResult{Binding: binding, QACommandIssues: []QACommandIssue{{CaseID: "complement", ActionID: first.ActionID, Reason: "missing test input"}}})
	repair := binding
	repair.QACommandIssue = first.ActionID
	replacement := QACaseOperations{CaseID: "complement", Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"./app", "still-missing"}}}}
	s.Results = map[string]WorkerResult{"correction": {WorkerResultPayload: WorkerResultPayload{ActionID: "correction", Validation: &ValidationResult{Binding: repair, QACommands: []QACaseOperations{replacement}}}}}
	plans, err = s.qaCheckPlans(target, cd)
	if err != nil || len(plans) != 2 {
		t.Fatal("missing replacement command", err)
	}
	for _, plan := range plans {
		addQAOperationReceipt(t, s, plan, "missing "+plan.QA.Operation.Argv[1], 19)
	}
	s.setPendingFixture("retry", PendingAction{Task: target.Task})
	s.DispatchBindings["retry"] = binding
	s.ObsoleteActions = map[string]ObsoleteAction{}
	attempt, _ := s.CurrentAttempt(target.Task)
	attempt.Work = &binding
	s.storeAttempt(attempt, false)
	ref := appendExecution(t, s, target.Task, "comparison")
	for _, id := range []string{"case", "complement"} {
		input := s.qaExecutionInput(target, cd)
		if len(input.ExecutionFacts) == 0 || input.ExecutionFacts[0].CaseID != id {
			t.Fatal("unexpected remaining comparison", input.ExecutionCaseIDs())
		}
		op := input.ExecutionFacts[0].Operations[0]
		issue := QACommandIssue{CaseID: id, ActionID: op.ActionID, Reason: op.Evidence.StdoutText}
		report := &ValidationResult{Binding: binding, Checkpoint: true, QACommandIssues: []QACommandIssue{issue}, Execution: &qa.ExecutionReport{Binding: *input.Execution}}
		report.Tool, report.Environment = ExecutionIdentities(input.ExecutionFacts)
		if err := s.acceptExecution(target, *report, cd); err != nil {
			t.Fatal("report lost its original receipt", err)
		}
		record := workerResultRecord(&WorkerResultPayload{ActionID: "retry", Execution: ref, Outcome: OutcomePass, SourceResult: input.SourceResult, Validation: report})
		s.RecoverableResults["retry"] = append(s.RecoverableResults["retry"], record)
	}
	finishExecutionFixture(t, s, ref, ExecutionCompleted)
	e := &Engine{cfg: Config{Definition: cd}}
	for _, revision := range []uint64{4, 5} {
		if err := e.advanceExecutions(s, revision, Observation{}); err != nil {
			t.Fatal(err)
		}
		if ended := s.Attempts[ref.AttemptID]; !ended.Ended || ended.BusinessFailures != 1 {
			t.Fatal("partial reports must consume the repeated defect once", ended.Ended, ended.BusinessFailures)
		}
	}
}

func TestQACommandBindingRejectsUnissuedOrChangedInvocations(t *testing.T) {
	t.Parallel()
	for _, invalid := range []string{"unknown-case", "empty", "declared", "changed-binding"} {
		t.Run(invalid, func(t *testing.T) {
			s, cd, target := qaOperationState(t)
			if invalid != "declared" {
				s.currentValidationWave().Coverage.Manifests[0].Cases[0].Operations = nil
			}
			plans, err := s.qaCheckPlans(target, cd)
			if err != nil {
				t.Fatal(err)
			}
			result := ValidationResult{Binding: plans[0].Binding, QACommands: []QACaseOperations{{CaseID: "case", Operations: []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf original", "[Console]::Write('original')")}}}}}
			program := commandfixture.Invocation(result.QACommands[0].Operations[0].Command)[0]
			switch invalid {
			case "unknown-case":
				result.QACommands[0].CaseID = "outside-whitelist"
			case "empty":
				result.QACommands[0].Operations = nil
			case "changed-binding":
				result.Binding.Candidate = "other"
			}
			e := &Engine{cfg: Config{Definition: cd}}
			before, _ := json.Marshal(s)
			if err := fixtureValidateQACommands(e, s, result, program); err == nil {
				t.Fatal("invalid invocation binding accepted")
			}
			after, _ := json.Marshal(s)
			if string(before) != string(after) {
				t.Fatal("failed binding changed state")
			}
		})
	}
}

func TestQACommandCheckpointAcceptsOnlyCurrentOrderedDuties(t *testing.T) {
	t.Parallel()
	s, cd, target := qaOperationState(t)
	wave := s.currentValidationWave()
	wave.Scope = qa.ScopeFull
	manifest := &wave.Coverage.Manifests[0]
	manifest.SharedSteps[0].Operations = nil
	for i := range manifest.Cases {
		manifest.Cases[i].Operations = nil
	}
	missing := s.qaCommandPlans(target, cd)
	if len(missing) != 3 {
		t.Fatal("fixture must expose three original invocation duties")
	}
	command := func(p CheckParameters) QACaseOperations {
		return QACaseOperations{CaseID: p.QA.CaseID, Source: p.QA.Source, Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"./app", p.QA.Source}}}}
	}
	preparation, first, last := command(missing[0]), command(missing[1]), command(missing[2])
	e := &Engine{cfg: Config{Definition: cd}}
	check := func(commands ...QACaseOperations) error {
		return fixtureValidateQACommands(e, s, ValidationResult{Binding: missing[0].Binding, QACommands: commands})
	}
	for _, commands := range [][]QACaseOperations{nil, {first, preparation}, {first, first}, {{CaseID: first.CaseID, Source: last.Source, Operations: last.Operations}}} {
		if err := check(commands...); err == nil {
			t.Fatal("empty, out-of-order, duplicate or mismatched duties accepted", commands)
		}
	}
	if err := check(last); err != nil {
		t.Fatal("an independent later case must be accepted while earlier work is missing", err)
	}
	addQACommandCheckpoint(s, ValidationResult{Binding: missing[0].Binding, QACommands: []QACaseOperations{last}})
	if p, ready := nextQACheck(s, target.Task, cd); !ready || p.QA.Source != last.Source || p.QA.Ordinal != 0 {
		t.Fatal("an independent bound operation must be executable at its own original ordinal", p.QA)
	}
	if err := check(last); err == nil {
		t.Fatal("previously accepted duty was eligible for replacement")
	}
	if err := check(preparation, first); err != nil {
		t.Fatal("remaining original duties were not eligible for acceptance", err)
	}
}

func TestQACommandRetryReleasesOtherCallsAfterProgress(t *testing.T) {
	t.Parallel()
	s, cd, target := qaOperationState(t)
	s.Validation.Document.Content = "Verify the original public input and rejection paths"
	wave := s.currentValidationWave()
	wave.Scope = qa.ScopeFull
	manifest := &wave.Coverage.Manifests[0]
	manifest.SharedSteps[0].Operations = nil
	for i := range manifest.Cases {
		manifest.Cases[i].Operations = nil
	}
	binding := s.qaCheckBinding(target, cd)
	s.setPendingFixture("original", PendingAction{Task: target.Task})
	s.DispatchBindings["original"] = binding
	original, _ := s.CurrentAttempt(target.Task)
	failure := WorkerResult{WorkerResultPayload: WorkerResultPayload{ActionID: original.ActionID, Outcome: OutcomeRuntimeError, FailureClass: definition.FailureAgentRecoverable}}
	rejected := RejectedResult{ActionID: original.ActionID, AttemptID: original.ID, Task: target.Task, Payload: failure, Status: "REJECTED_INCOMPLETE_RESULT"}
	s.RejectedResults = map[string]RejectedResult{original.ActionID: rejected}
	s.setAttemptFixture(target.Task, original, true)
	s.setAttemptFixture(target.Task, Attempt{IssuedAction: IssuedAction{ActionID: "retry"}, PreviousAction: original.ActionID, Work: &binding}, false)
	s.DispatchBindings["retry"] = binding
	input := func() *ValidationInput {
		t.Helper()
		issued, ok := s.WorkerInput("retry", cd)
		if !ok {
			t.Fatal("missing command duty")
		}
		return issued.Validation
	}
	blocked := rejected
	blocked.Payload.BlockingFact = "TOOL_UNAVAILABLE"
	s.RejectedResults[original.ActionID] = blocked
	if got := input(); got.Interruption == nil || got.Interruption.BlockingFact != "TOOL_UNAVAILABLE" || len(got.CommandSources) != 3 {
		t.Fatal("an unavailable tool hid independent work or lost its evidence", got.CommandSources)
	}
	s.RejectedResults[original.ActionID] = rejected
	if got := input(); !slices.Equal(got.CommandSources, []string{"shared:setup"}) {
		t.Fatal("retry did not isolate the pending preparation", got.CommandSources)
	}
	e := &Engine{cfg: Config{Definition: cd}}
	preparation := QACaseOperations{CaseID: "case", Source: "shared:setup", Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"./prepare"}}}}
	later := QACaseOperations{CaseID: "complement", Operations: []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"./app", "other"}}}}
	checkpoint := ValidationResult{Binding: binding, Status: "PASS", Checkpoint: true}
	for _, commands := range [][]QACaseOperations{{later}, {preparation, later}} {
		checkpoint.QACommands = commands
		if err := fixtureValidateQACommands(e, s, checkpoint); err == nil {
			t.Fatal("engine accepted an invocation outside the retry's issued source")
		}
	}
	checkpoint.QACommands = []QACaseOperations{preparation}
	if err := fixtureValidateQACommands(e, s, checkpoint); err != nil {
		t.Fatal(err)
	}
	progress := workerResultRecord(&WorkerResultPayload{ActionID: "retry", Outcome: OutcomePass, Validation: &checkpoint})
	s.RecoverableResults = map[string][]WorkerResult{"retry": {progress}}
	if got := input(); got.SourceResult != progress.Digest || got.Interruption != nil || !slices.Equal(got.CommandSources, []string{"case:case", "case:complement"}) {
		t.Fatal("new progress did not restore the other invocations in order", got.CommandSources)
	}
	if err := fixtureValidateQACommands(e, s, ValidationResult{Binding: binding, QACommands: []QACaseOperations{later}}); err != nil {
		t.Fatal("an independent call remained blocked after preparation", err)
	}
}

func TestQAIndependentCasesAdvanceWhileOriginalCheckWaits(t *testing.T) {
	t.Parallel()
	s, cd, target := qaOperationState(t)
	s.currentValidationWave().Scope = qa.ScopeFull
	s.currentValidationWave().Coverage.Manifests[0].Cases[1].SharedSteps = []string{"setup"}
	e := &Engine{cfg: Config{Definition: cd}}
	first, ready := nextQACheck(s, target.Task, cd)
	if !ready {
		t.Fatal("first approved preparation was not ready")
	}
	intent, err := e.prepareAdapterIntent(s, 1, "op.check", first, "")
	if err != nil {
		t.Fatal(err)
	}
	s.PendingHostActions[intent.ActionID] = intent
	second, ready := nextQACheck(s, target.Task, cd)
	if !ready || second.QA.CaseID == first.QA.CaseID || second.QA.Ordinal != 0 {
		t.Fatal("waiting preparation blocked an independent case or skipped its prefix")
	}
	other, err := e.prepareAdapterIntent(s, 2, "op.check", second, "")
	if err != nil {
		t.Fatal(err)
	}
	s.PendingHostActions[other.ActionID] = other
	if _, ready := nextQACheck(s, target.Task, cd); ready {
		t.Fatal("later operation ran before either original preparation receipt")
	}
	if len(s.CommonPreparationIntents(second)) != 2 {
		t.Fatal("parallel common preparation did not share the original native owner set")
	}
	if s.NativeActionWritable(other, cd) || s.ExecutableHostActions(cd)[other.ActionID].ActionID != "" {
		t.Fatal("early common preparation intent bypassed the original consumer case")
	}
}

func TestQAClaimKeepsIssuedCallsAndComparisonsWhileSiblingCompletes(t *testing.T) {
	for _, duty := range []string{"command", "comparison"} {
		t.Run(duty, func(t *testing.T) {
			t.Parallel()
			s, cd, target := qaOperationState(t)
			s.Validation.Document.Content = "Compare the original exit and streams"
			wave := s.currentValidationWave()
			wave.Scope = qa.ScopeFull
			item := &wave.Coverage.Manifests[0].Cases[0]
			item.SharedSteps = nil
			recipe := item.Operations
			if duty == "command" {
				item.Operations = nil
			}
			plans, err := s.qaCheckPlans(target, cd)
			if err != nil || len(plans) != 2 {
				t.Fatal("expected two independent calls", err)
			}
			s.ReconciledEffects = map[string]ReconciledEffect{}
			if duty == "comparison" {
				first := addQAOperationReceipt(t, s, plans[0], "rejected", 7)
				s.retireNative(first, "FULFILLED", first.PayloadDigest, nil, 1)
			}
			e := &Engine{cfg: Config{Definition: cd}}
			second, err := e.prepareAdapterIntent(s, 2, "op.check", plans[1], "")
			if err != nil {
				t.Fatal(err)
			}
			s.PendingHostActions[second.ActionID] = second
			binding := plans[0].Binding
			s.setPendingFixture("qa", PendingAction{Task: target.Task})
			s.DispatchBindings["qa"] = binding
			attempt, _ := s.CurrentAttempt(target.Task)
			attempt.Work = &binding
			attempt.Executions = []Execution{{ID: "writer", ClaimRevision: 3}}
			s.storeAttempt(attempt, false)
			before, ready := s.WorkerInput("qa", cd)
			if !ready || !s.qaComparisonReady(target, cd) {
				t.Fatal("a sibling in flight blocked the issued obligation", duty)
			}
			late := addQAOperationReceipt(t, s, plans[1], "independent output", 9)
			receipt := s.HostActionReceipts[late.ActionID]
			receipt.AdapterEvidence.Values["tool"] = "independent-tool"
			receipt.AdapterEvidence.Values["environment"] = "independent-environment"
			s.HeldHostSettles = []string{late.ActionID}
			held, ready := s.WorkerInput("qa", cd)
			if !ready || !reflect.DeepEqual(before.Validation, held.Validation) {
				t.Fatal("a receipt awaiting settlement changed the signed material", duty)
			}
			s.retireNative(late, "FULFILLED", late.PayloadDigest, nil, 4)
			s.HeldHostSettles = nil
			body, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			var restored State
			if err := json.Unmarshal(body, &restored); err != nil {
				t.Fatal(err)
			}
			target = restored.currentValidationWave().Targets[target.Task.String()]
			after, ready := restored.WorkerInput("qa", cd)
			if !ready || !reflect.DeepEqual(before.Validation, after.Validation) {
				t.Fatal("a later receipt changed the signed material", duty)
			}
			projected := *target
			checkpoint := ValidationResult{Binding: binding, Checkpoint: true, Status: OutcomePass}
			if duty == "command" {
				if !slices.Equal(after.Validation.CommandCases, []string{item.CaseID}) {
					t.Fatal("lost issued call", after.Validation.CommandCases)
				}
				checkpoint.QACommands = []QACaseOperations{{CaseID: item.CaseID, Operations: recipe}}
				if err := fixtureValidateQACommands(e, &restored, checkpoint); err != nil {
					t.Fatal("receipt invalidated issued command", err)
				}
			} else {
				if !slices.Equal(after.Validation.ExecutionCaseIDs(), []string{item.CaseID}) {
					t.Fatal("lost issued comparison", after.Validation.ExecutionCaseIDs())
				}
				procedure, observation, err := before.Validation.ExecutionFacts[0].Render()
				if err != nil {
					t.Fatal(err)
				}
				checkpoint.Execution = &qa.ExecutionReport{Binding: *before.Validation.Execution}
				checkpoint.Execution.Binding.ActualCaseIDs = []string{item.CaseID}
				for _, edge := range before.Validation.Whitelist.Entries {
					if edge.CaseID == item.CaseID {
						checkpoint.Execution.Records = append(checkpoint.Execution.Records, qa.ExecutionRecord{
							ReviewKind: edge.ReviewKind, SourceID: edge.SourceID, PointID: edge.PointID, CaseID: edge.CaseID,
							Result: qa.ExecutedPass, Provenance: qa.ProvenanceExecuted,
							Procedure: procedure, Observation: observation, Comparison: "The approved input was rejected with exit seven",
						})
					}
				}
				checkpoint.Tool, checkpoint.Environment = ExecutionIdentities(before.Validation.ExecutionFacts)
				if err := restored.acceptExecution(target, checkpoint, cd); err != nil {
					t.Fatal("receipt invalidated issued identities", err)
				}
			}
			progress := workerResultRecord(&WorkerResultPayload{ActionID: "qa", Outcome: OutcomePass, Validation: &checkpoint})
			restored.RecoverableResults = map[string][]WorkerResult{"qa": {progress}}
			next, ready := restored.WorkerInput("qa", cd)
			if !ready || next.Validation.SourceResult != progress.Digest || !slices.Equal(next.Validation.ExecutionCaseIDs(), []string{"complement"}) {
				t.Fatal("the next checkpoint did not expose the deferred receipt exactly once", duty)
			}
			// The carrying wave projects an unfinished target. The checkpoint
			// belongs to the wave named in the still-active dispatch.
			carried := *restored.currentValidationWave()
			carried.ID = "carried-wave"
			carried.Targets = map[string]*ValidationTarget{target.Task.String(): &projected}
			restored.currentValidationWave().Status = validationInvalidated
			restored.Validation.Waves = append(restored.Validation.Waves, carried)
			current := restored.qaExecutionInput(&projected, cd)
			if !slices.Equal(current.ExecutionCaseIDs(), next.Validation.ExecutionCaseIDs()) || !slices.Equal(current.Completed, next.Validation.Completed) {
				t.Fatal("carried scheduling did not use the checkpoint of the signed obligation", current.ExecutionCaseIDs())
			}
		})
	}
}

// Approved shared procedures retain their invocation duties and source identity.
func TestSharedInvocationPlansKeepOrderedRecipesAcrossRecoveryAndRepair(t *testing.T) {
	t.Parallel()
	s, cd, target := qaOperationState(t)
	wave := s.currentValidationWave()
	wave.Scope = qa.ScopeFull
	manifest := &wave.Coverage.Manifests[0]
	manifest.SharedSteps = []qa.SharedStep{{ID: "setup", Procedure: "prepare first", Independent: true, Artifacts: []string{"built/input"}}, {ID: "ready", Procedure: "prepare second"}}
	for i := range manifest.Cases {
		manifest.Cases[i].SharedSteps = []string{"setup", "ready"}
		manifest.Cases[i].Operations = nil
	}
	wave.Reviews[0].SharedStepDecisions = append(wave.Reviews[0].SharedStepDecisions, qa.ReviewDecision{ID: "ready", Status: qa.StatusPass})
	approved, _ := json.Marshal(manifest)
	missing := s.qaCommandPlans(target, cd)
	wantSources := []string{"shared:setup", "shared:ready", "case:case", "case:complement"}
	if len(missing) != len(wantSources) {
		t.Fatalf("missing duties=%+v", missing)
	}
	for i, p := range missing {
		if p.QA.Source != wantSources[i] {
			t.Fatalf("duty %d=%s", i, p.QA.Source)
		}
	}
	if _, ready := nextQACheck(s, target.Task, cd); ready {
		t.Fatal("case operation bypassed unbound preparation")
	}
	recipes := [][]qa.Operation{
		{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf first", "[Console]::Write('first')")}, {Kind: qa.OperationArgv, Argv: []string{"./build", "one"}}},
		{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf second", "[Console]::Write('second')")}},
		{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf case", "[Console]::Write('case')")}, {Kind: qa.OperationArgv, Argv: []string{"./read", "two"}, Stdin: "original input"}},
		{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf other", "[Console]::Write('other')")}},
	}
	result := ValidationResult{Binding: missing[0].Binding}
	for i, p := range missing {
		command := QACaseOperations{CaseID: p.QA.CaseID, Operations: recipes[i]}
		if p.QA.Preparation != nil {
			command.Source = p.QA.Source
		}
		result.QACommands = append(result.QACommands, command)
	}
	e := &Engine{cfg: Config{Definition: cd}}
	before, _ := json.Marshal(s)
	program := commandfixture.Invocation(recipes[0][0].Command)[0]
	if err := fixtureValidateQACommands(e, s, result, program); err != nil {
		t.Fatal("validating shared commands", err)
	}
	after, _ := json.Marshal(s)
	if string(before) != string(after) {
		t.Fatal("preparation mutated live state before transaction")
	}
	addQACommandCheckpoint(s, result)
	if len(s.qaCommandPlans(target, cd)) != 0 {
		t.Fatal("shared recipe was not reused by other approved case")
	}
	if err := fixtureValidateQACommands(e, s, result, program); err == nil {
		t.Fatal("duplicate invocation filling accepted")
	}
	plans, err := s.qaCheckPlans(target, cd)
	if err != nil || len(plans) != 9 {
		t.Fatalf("expanded plans %d %v", len(plans), err)
	}
	for i, index := range []int{0, 2, 3, 8} {
		p := plans[index].QA
		if p.Source != wantSources[i] || p.Ordinal != []int{0, 2, 3, 3}[i] || !reflect.DeepEqual(p.Recipe, recipes[i]) {
			t.Fatalf("planned source/ordinal/recipe=%+v", p)
		}
	}
	for _, p := range plans {
		if p.QA.Source == "shared:setup" && (!p.QA.Preparation.Independent || !reflect.DeepEqual(p.QA.Preparation.Artifacts, []string{"built/input"}) || !reflect.DeepEqual(p.QA.Preparation.Operations, recipes[0])) {
			t.Fatal("approved preparation attributes lost")
		}
	}
	binding := result.Binding
	s.setAttemptsFixture(map[TaskKey]Attempt{target.Task: {Work: &binding}}, false)
	raw, _ := json.Marshal(s)
	var recovered State
	if err := json.Unmarshal(raw, &recovered); err != nil {
		t.Fatal(err)
	}
	got, err := recovered.qaCheckPlans(recovered.currentValidationWave().Targets[target.Task.String()], cd)
	if err != nil || !reflect.DeepEqual(got, plans) {
		t.Fatal("unexecuted recipes changed after recovery", err)
	}
	for _, p := range plans {
		addQAOperationReceipt(t, s, p, "actual:"+p.QA.Source, 0)
	}
	facts := s.qaExecutionFacts(target, cd)
	if len(facts) != 2 || len(facts[0].Operations) != 5 || len(facts[1].Operations) != 4 {
		t.Fatalf("incomplete original facts=%+v", facts)
	}
	s.ReconciledEffects = map[string]ReconciledEffect{}
	for id, intent := range s.PendingHostActions {
		copy := intent
		s.ReconciledEffects[id] = ReconciledEffect{Intent: &copy, Status: "FULFILLED"}
		delete(s.PendingHostActions, id)
	}
	raw, _ = json.Marshal(s)
	if err := json.Unmarshal(raw, &recovered); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(recovered.qaExecutionFacts(recovered.currentValidationWave().Targets[target.Task.String()], cd), facts) {
		t.Fatal("reconciled original receipt/recipe identity changed")
	}
	for i, source := range wantSources[:3] {
		if !reflect.DeepEqual(s.qaApprovedRecipe(wave, qa.ReviewBlackbox, "complement", source), recipes[i]) && i < 2 {
			t.Fatalf("shared recipe cannot be carried into repair: %s", source)
		}
	}
	context := repairComparison{binding: binding, wave: wave, resource: s.NativeResources[binding.WorkspaceID], source: CandidateEvidence{Identity: "repaired-candidate", Digest: "repaired-tree"}, affected: []string{"case", "complement"}}
	repair, err := s.repairComparisonPlans(context, cd)
	if err != nil || len(repair) != len(plans) {
		t.Fatalf("repair plans=%+v %v", repair, err)
	}
	for i, p := range repair {
		if !reflect.DeepEqual(p.QA.Execution.ExpectedCaseIDs, context.affected) {
			t.Fatalf("repair case %s lost its frozen case environment identity: %v", p.QA.CaseID, p.QA.Execution.ExpectedCaseIDs)
		}
		if p.QA.Source != plans[i].QA.Source || p.QA.Ordinal != plans[i].QA.Ordinal || !reflect.DeepEqual(p.QA.Recipe, plans[i].QA.Recipe) || !reflect.DeepEqual(p.QA.Operation, plans[i].QA.Operation) || p.SourceIdentity != "repaired-candidate" {
			t.Fatalf("repair changed original recipe identity %d %+v", i, p)
		}
	}

	raw, _ = json.Marshal(s)
	var carried State
	if err := json.Unmarshal(raw, &carried); err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(carried.currentValidationWave())
	var current ValidationWave
	if err := json.Unmarshal(raw, &current); err != nil {
		t.Fatal(err)
	}
	carried.Validation.Waves[0].Status = "INVALIDATED"
	current.ID, current.Generation, current.RequirementRevision = "carried-wave", 2, "new-req"
	carried.RequirementRevisions = append(carried.RequirementRevisions, ConfirmedRevision{Revision: "new-req", StateRevision: 2, WorkDecisions: []RequirementWorkDecision{{Work: RequirementWork{Task: target.Task}, Disposition: RequirementWorkCarry}}})
	carried.Validation.Generation, carried.Validation.RequirementRevision = 2, "new-req"
	carried.Validation.Waves = append(carried.Validation.Waves, current)
	carriedPlans, err := carried.qaCheckPlans(carried.currentValidationWave().Targets[target.Task.String()], cd)
	if err != nil || !reflect.DeepEqual(carriedPlans, plans) || !reflect.DeepEqual(carried.qaExecutionFacts(carried.currentValidationWave().Targets[target.Task.String()], cd), facts) {
		t.Fatal("carried original recipe/receipt changed", err)
	}
	for _, p := range carriedPlans {
		if !carried.qaCheckInputsCurrent(p, nil) {
			t.Fatal("shared recipe lost original carried native authority")
		}
	}
	afterApproval, _ := json.Marshal(manifest)
	if string(approved) != string(afterApproval) {
		t.Fatal("binding rewrote frozen approval")
	}
}

func TestSharedMissingInvocationPreservesDeclaredCaseAndSharedOperations(t *testing.T) {
	t.Parallel()
	s, cd, target := qaOperationState(t)
	manifest := &s.currentValidationWave().Coverage.Manifests[0]
	manifest.SharedSteps[0].Operations = nil
	before, _ := json.Marshal(manifest)
	missing := s.qaCommandPlans(target, cd)
	if len(missing) != 1 || missing[0].QA.Source != "shared:setup" {
		t.Fatal("known case invocation was requested again")
	}
	recipe := []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf ready", "[Console]::Write('ready')")}}
	result := ValidationResult{Binding: missing[0].Binding, QACommands: []QACaseOperations{{CaseID: "case", Source: "shared:setup", Operations: recipe}}}
	if err := fixtureValidateQACommands(&Engine{cfg: Config{Definition: cd}}, s, result, commandfixture.Invocation(recipe[0].Command)[0]); err != nil {
		t.Fatal(err)
	}
	addQACommandCheckpoint(s, result)
	plans, err := s.qaCheckPlans(target, cd)
	if err != nil || len(plans) != 2 || !reflect.DeepEqual(plans[1].QA.Operation, manifest.Cases[0].Operations[0]) || len(plans[1].QA.Recipe) != 0 {
		t.Fatalf("known case changed %+v %v", plans, err)
	}
	after, _ := json.Marshal(manifest)
	if string(before) != string(after) {
		t.Fatal("manifest changed")
	}
}

func TestQACommandBindingRejectsUnavailableExecutable(t *testing.T) {
	for _, operation := range []qa.Operation{
		{Kind: qa.OperationArgv, Argv: []string{"formal-gates-unavailable-tool"}},
		{Kind: qa.OperationShell, Command: "formal-gates-unavailable-tool argument"},
	} {
		s, cd, target := qaOperationState(t)
		s.currentValidationWave().Coverage.Manifests[0].Cases[0].Operations = nil
		plans, err := s.qaCheckPlans(target, cd)
		if err != nil {
			t.Fatal(err)
		}
		result := ValidationResult{Binding: plans[0].Binding, QACommands: []QACaseOperations{{CaseID: "case", Operations: []qa.Operation{operation}}}}
		before, _ := json.Marshal(s)
		e := &Engine{cfg: Config{Definition: cd}}
		if err := fixtureValidateQACommands(e, s, result, "formal-gates-unavailable-tool"); err == nil || !strings.Contains(err.Error(), "PATH") {
			t.Fatal("unavailable executable was bound", err)
		}
		after, _ := json.Marshal(s)
		if string(before) != string(after) {
			t.Fatal("rejected executable changed state")
		}
	}
}

func TestQACommandBindingAllowsProducedExecutable(t *testing.T) {
	s, cd, target := qaOperationState(t)
	s.currentValidationWave().Coverage.Manifests[0].Cases[0].Operations = nil
	plans, err := s.qaCheckPlans(target, cd)
	if err != nil {
		t.Fatal(err)
	}
	operations := []qa.Operation{
		{Kind: qa.OperationArgv, Argv: []string{"go", "build", "-o", "produced", "."}},
		{Kind: qa.OperationArgv, Argv: []string{"./produced", "argument"}},
	}
	result := ValidationResult{Binding: plans[0].Binding, QACommands: []QACaseOperations{{CaseID: "case", Operations: operations}}}
	if err := fixtureValidateQACommands(&Engine{cfg: Config{Definition: cd}}, s, result, "go"); err != nil {
		t.Fatal("preparation cannot bind its not-yet-produced executable", err)
	}
	addQACommandCheckpoint(s, result)
	plans, err = s.qaCheckPlans(target, cd)
	if err != nil || len(plans) != 3 || !reflect.DeepEqual(plans[1].QA.Recipe, operations) {
		t.Fatalf("binding changed the authored build/run order: %+v %v", plans, err)
	}
}
