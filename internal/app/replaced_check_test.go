package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
)

// checkGate holds every check that starts before later exists until release
// exists. Checks that start afterwards end by themselves.
type checkGate struct{ held, later, release string }

func newCheckGate(t *testing.T) checkGate {
	dir := filepath.ToSlash(t.TempDir())
	return checkGate{held: dir + "/held", later: dir + "/later", release: dir + "/release"}
}

func (g checkGate) command() string {
	hold, shell := heldScripts(g.release)
	return commandfixture.Shell(
		"if [ ! -e '"+g.later+"' ]; then mkdir -p '"+g.held+"/'$$; "+hold+"fi; printf ok",
		"if (-not (Test-Path '"+g.later+"')) { [void][IO.Directory]::CreateDirectory('"+g.held+"/' + $PID); "+shell+"}; [Console]::Write('ok')")
}

// passLater lets the checks that start from now on end by themselves.
func (g checkGate) passLater(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(g.later, nil, 0600); err != nil {
		t.Fatal(err)
	}
}

// holdChecks drives the run until count checks are held, and lets later ones pass.
func (g checkGate) holdChecks(t *testing.T, d *validationDriver, count int) []workflow.HostActionIntent {
	t.Helper()
	checks := startedChecks(t, d, count, waitsFor(g.release))
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
		if held, _ := os.ReadDir(g.held); len(held) == count {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d checks did not reach their hold", count)
		}
	}
	g.passLater(t)
	return checks
}

func caseCommands(m *qa.AcceptanceManifest, command string) {
	for i := range m.Cases {
		m.Cases[i].Operations = []qa.Operation{{Kind: qa.OperationShell, Command: command}}
	}
}

// loggedScripts add an entry of their own to the directory log each time they
// execute, because the cases of a QA execution run at the same time.
func loggedScripts(log string) (posix, powershell string) {
	return "mkdir -p '" + log + "'; mktemp -d '" + log + "/XXXXXX' >&2; printf ok",
		"[void][IO.Directory]::CreateDirectory('" + log + "/' + [guid]::NewGuid()); [Console]::Write('ok')"
}

func executions(t *testing.T, log string) int {
	t.Helper()
	entries, err := os.ReadDir(log)
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func promotionCount(t *testing.T, s *workflow.State) int {
	t.Helper()
	count := 0
	for id := range s.HostActionReceipts {
		intent, _ := s.HostIntent(id)
		if intent.Adapter == nil || intent.Adapter.Operation != "op.candidate" {
			continue
		}
		var p workflow.CandidateParameters
		if err := decodeNativeParams(intent, &p); err != nil {
			t.Fatal(err)
		}
		if p.Stage == "PROMOTION" {
			count++
		}
	}
	return count
}

// carryRequirement confirms a requirement revision that keeps all work.
func carryRequirement(t *testing.T, d *validationDriver) {
	t.Helper()
	var err error
	if d.run, err = d.f.project(nil); err != nil {
		t.Fatal(err)
	}
	plan := driverState(t, d).ReadinessProposal()
	confirmValidationWork(d, "")
	refreshValidationPlan(d, plan)
}

func passExecution(d *validationDriver, id string, in workflow.ValidationInput) {
	d.t.Helper()
	report := executionFor(in)
	d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report}))
}

func bothCases(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) == 2 }

// driveWhileRunning drives a run whose replaced checks still run. It requires
// the given number of promotions, and the checks to stay observed.
func driveWhileRunning(t *testing.T, d *validationDriver, running []workflow.HostActionIntent, promotions int) *workflow.State {
	t.Helper()
	drive := func() *workflow.State {
		run, err := d.f.Drive()
		if err != nil {
			t.Fatal(err)
		}
		d.run = run
		return driverState(t, d)
	}
	s := drive()
	for deadline := time.Now().Add(time.Minute); !s.DeliveryComplete(d.f.definition) && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		s = drive()
	}
	// A delivery that ends the run ends it on a later drive.
	for range 4 {
		s = drive()
	}
	for _, check := range running {
		if _, pending := s.PendingHostActions[check.ActionID]; !pending {
			t.Fatalf("running check %s was given up", check.ActionID)
		}
	}
	if !s.DeliveryComplete(d.f.definition) || promotionCount(t, s) != promotions {
		t.Fatalf("delivery with a replaced check running: complete=%t promotions=%d", s.DeliveryComplete(d.f.definition), promotionCount(t, s))
	}
	return s
}

// requireComplete drives a delivered run to its end.
func requireComplete(t *testing.T, d *validationDriver) *workflow.State {
	t.Helper()
	d.drive()
	s := driverState(t, d)
	if d.run.Status != "COMPLETE" || len(s.PendingHostActions) != 0 || promotionCount(t, s) != 1 {
		t.Fatalf("run did not finish with one delivery: status=%s promotions=%d pending=%+v", d.run.Status, promotionCount(t, s), s.PendingHostActions)
	}
	return s
}

func requireRecorded(t *testing.T, s *workflow.State, checks []workflow.HostActionIntent) {
	t.Helper()
	for _, check := range checks {
		if receipt := s.HostActionReceipts[check.ActionID]; receipt.Status != workflow.HostActionStatusExecuted {
			t.Fatalf("ended check %s lost its receipt: %+v", check.ActionID, receipt)
		}
	}
}

// A carried QA verdict needs no further execution while a gate is still open.
func TestCarriedVerdictDoesNotExecuteCasesAgain(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	log := filepath.ToSlash(filepath.Join(t.TempDir(), "executions"))
	d, manifest := nativeQACheckDriverAt(t, t.TempDir(), func(m *qa.AcceptanceManifest) { caseCommands(m, commandfixture.Shell(loggedScripts(log))) }, "quality")
	id, in := awaitQAInput(t, d, bothCases)
	carryRequirement(t, d)
	passExecution(d, id, in)
	d.drive()
	for id, intent := range driverState(t, d).PendingHostActions {
		if intent.Adapter != nil && intent.Adapter.Operation == "op.check" {
			t.Fatalf("carried verdict left check %s to run", id)
		}
	}
	gate, input := d.gateAction("quality")
	d.business(gate, workflow.ValidationResult{Binding: input.Binding, Status: "PASS"})
	requireComplete(t, d)
	if got := executions(t, log); got != len(manifest.Cases) {
		t.Fatalf("approved cases executed %d times, want %d", got, len(manifest.Cases))
	}
}

// The delivery of the current content does not wait for checks of replaced
// content, and the run ends after them.
func TestDeliveryDoesNotWaitForReplacedChecks(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	hold := newCheckGate(t)
	d, _ := nativeQACheckDriverAt(t, t.TempDir(), func(m *qa.AcceptanceManifest) { caseCommands(m, hold.command()) })
	running := hold.holdChecks(t, d, 2)
	carryRequirement(t, d)
	id, in := awaitQAInput(t, d, bothCases)
	passExecution(d, id, in)
	if s := driveWhileRunning(t, d, running, 1); s.ResourcesCleaned() || d.run.Status == "COMPLETE" {
		t.Fatal("run ended while its checks still run")
	}
	endChecks(t, d.f, hold.release, running)
	requireRecorded(t, requireComplete(t, d), running)
}

// A check that runs while its requirement is confirmed again and its work is
// kept answers the dispatch that waits for it.
func TestRunningCheckAnswersCarriedExecution(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	dir := filepath.ToSlash(t.TempDir())
	log, release := dir+"/executions", dir+"/release"
	d, manifest := nativeQACheckDriverAt(t, t.TempDir(), func(m *qa.AcceptanceManifest) {
		posix, powershell := loggedScripts(log)
		caseCommands(m, commandfixture.Shell(posix, powershell))
		m.Cases[1].Operations[0].Command = heldCommand(release, posix, powershell)
	})
	id := ""
	for deadline := time.Now().Add(2 * time.Minute); id == ""; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the finished case waited for the running one")
		}
		run, err := d.f.Drive()
		if err != nil {
			t.Fatal(err)
		}
		for action, input := range run.ValidationInputs {
			if input.Handler == definition.HandlerQAExecution && len(input.ExecutionFacts) == 1 {
				id = action
			}
		}
	}
	running := startedChecks(t, d, 1, waitsFor(release))
	carryRequirement(t, d)
	endChecks(t, d.f, release, running)
	current, in := awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) != 0 })
	if current != id {
		t.Fatal("carried execution was dispatched again")
	}
	passExecution(d, id, in)
	if len(in.ExecutionFacts) == 1 {
		id, in = awaitQAInput(t, d, func(in workflow.ValidationInput) bool { return len(in.ExecutionFacts) != 0 })
		passExecution(d, id, in)
	}
	requireRecorded(t, requireComplete(t, d), running)
	if got := executions(t, log); got != len(manifest.Cases) {
		t.Fatalf("approved cases executed %d times, want %d", got, len(manifest.Cases))
	}
}

// A check that still waits for the shared preparation is withdrawn when its
// content is replaced, and the current content executes the case.
func TestReplacedWaitingCheckIsWithdrawn(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	release := filepath.ToSlash(filepath.Join(t.TempDir(), "release"))
	d, _ := nativeQACheckDriverAt(t, t.TempDir(), func(m *qa.AcceptanceManifest) {
		m.SharedSteps = []qa.SharedStep{{ID: "prepare-input", Procedure: "Write the documented public input", Operations: []qa.Operation{{Kind: qa.OperationShell, Command: heldCommand(release, "printf ready", "[Console]::Write('ready')")}}}}
		caseCommands(m, commandfixture.Shell("printf ok", "[Console]::Write('ok')"))
		for i := range m.Cases {
			m.Cases[i].SharedSteps = []string{"prepare-input"}
		}
	})
	var waiting string
	for deadline := time.Now().Add(2 * time.Minute); waiting == ""; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no case waited for the running shared preparation")
		}
		if _, err := d.f.Drive(); err != nil {
			t.Fatal(err)
		}
		preparing, unstarted := false, ""
		for id, intent := range driverState(t, d).PendingHostActions {
			if intent.Adapter == nil || intent.Adapter.Operation != "op.check" || checkParametersOf(t, intent).QA == nil {
				continue
			}
			claimed, err := proofcodec.JobClaimed(d.f.checkDirectory(id))
			if err != nil {
				t.Fatal(err)
			}
			if claimed {
				preparing = true
			} else {
				unstarted = id
			}
		}
		if preparing {
			waiting = unstarted
		}
	}
	carryRequirement(t, d)
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	id, in := awaitQAInput(t, d, bothCases)
	passExecution(d, id, in)
	s := requireComplete(t, d)
	if effect := s.ReconciledEffects[waiting]; effect.Status != "SUPERSEDED" || s.HostActionReceipts[waiting].ActionID != "" {
		t.Fatalf("replaced waiting check was not withdrawn: %+v", effect)
	}
}

// developSlice delivers the file of a slice for the named version and leaves
// its checks running.
func developSlice(t *testing.T, r *answeredRun, slice string) *answeredRun {
	t.Helper()
	child := r.child(slice)
	id, in := planBatchAction(child.validationDriver, slice)
	child.write(in, in.Development.Batch.Artifacts[0], developedFile(r.version, slice))
	child.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: batchEvidence(in)})
	return child
}

// A slice reaches its checkpoint only after the checks of its replaced
// development have ended.
func TestSliceCheckpointWaitsForReplacedCheck(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	hold := newCheckGate(t)
	hold.passLater(t)
	plan := slicePlan("parser", "command", "tooling")
	plan.Batches[0].Checks[0].Command = hold.command()
	master, _ := mainlineReady(t, "", false, plan)
	master.drive()
	r := &answeredRun{validationDriver: master, plan: plan, version: "second"}
	if err := os.Remove(hold.later); err != nil {
		t.Fatal(err)
	}
	r.change()
	child := developSlice(t, r, "parser")
	delivered := promotionCount(t, child.state())
	running := hold.holdChecks(t, child.validationDriver, 1)
	r.version = "third"
	r.change()
	child = r.child("parser")
	child.settle()
	if s := driveWhileRunning(t, child.validationDriver, running, delivered+1); s.Phase == workflow.PhaseSliceReady {
		t.Fatal("slice was checkpointed while its replaced check still runs")
	}
	endChecks(t, child.f, hold.release, running)
	child.drive()
	s := child.state()
	if s.Phase != workflow.PhaseSliceReady || s.SliceReceipt == nil {
		t.Fatalf("slice did not deliver after its replaced check ended: %+v", child.run.Next)
	}
	requireRecorded(t, s, running)
}

// The main run starts to clean its slices only after its own replaced checks
// have ended.
func TestSliceCleanupWaitsForReplacedCheckOfMainRun(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	hold := newCheckGate(t)
	plan := slicePlan("parser", "command", "tooling")
	master, _ := mainlineWithCases(t, "", false, func(in workflow.ValidationInput) qa.AcceptanceManifest {
		m := simpleManifest(in)
		caseCommands(&m, hold.command())
		return m
	}, plan)
	running := hold.holdChecks(t, master, 2)
	r := &answeredRun{validationDriver: master, plan: plan, version: "second"}
	r.change()
	r.settle()
	r.deliver()
	r.settle()
	driveWhileRunning(t, master, running, 1)
	for slice, id := range r.state().SliceChildren {
		child, err := testDependencies().Open(master.f.root, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, intent := range driverStateOf(t, child).PendingHostActions {
			if intent.Adapter != nil && intent.Adapter.Operation == "op.cleanup" {
				t.Fatalf("slice %s is cleaned while a check of the main run still runs", slice)
			}
		}
		if driverStateOf(t, child).ResourcesCleaned() {
			t.Fatalf("slice %s was cleaned while a check of the main run still runs", slice)
		}
	}
	endChecks(t, master.f, hold.release, running)
	requireRecorded(t, requireComplete(t, master), running)
}
