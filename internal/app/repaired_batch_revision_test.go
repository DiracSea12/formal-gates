package app

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

const (
	correctedCommand = "package main\nfunc main() { println(\"corrected\") }\n"
	rejectBody       = "package main\nvar rejectReady = true\n"
)

// repairedBatch is a plan whose first batch answers for AC-001 and passed its
// gate through the repair of its finding, while the later batches answer for
// AC-002. The last batch depends on the first.
type repairedBatch struct {
	*validationDriver
	document string
	plan     *developmentplan.GranularityReview
}

func repairedBatchDriver(t *testing.T, severity string, later ...string) *repairedBatch {
	t.Helper()
	return repairedBatchAt(startNativeValidationDriver(t, "git"), severity, later...)
}

// startNativeValidationDriver starts the same run in a repository of the
// version control system.
func startNativeValidationDriver(t *testing.T, name string) *validationDriver {
	t.Helper()
	if name == "git" {
		root := t.TempDir()
		return startValidationDriverAtVCS(t, root, fixtureProvider, nil, snapshotRepoCommits(t, root)[0], nil)
	}
	root, _, runner := nativeProviderFixture(t, name)
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(validationDocument), 0600); err != nil {
		t.Fatal(err)
	}
	source := vcs.NewNative(root, name, runner)
	if err := source.Track([]string{"requirements.md"}); err != nil {
		t.Fatal(err)
	}
	if err := source.Commit("requirement", "HEAD"); err != nil {
		t.Fatal(err)
	}
	base, err := source.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	ensureEditableConfiguration(t, root)
	preview, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	receipt := preview.IntakeCandidate
	f, run, err := startWithSelectedIntake(t, StartOptions{Root: testkit.WithVCSRunner(root, runner), ArtifactRoot: root, Capacity: 16, Admission: testAdmission(t, root, "candidate", "sha256:package", fixtureProvider), Request: StartRequest{VCS: name, RunID: "validation", Provider: fixtureProvider, BaseSnapshot: base, IntakeConfirmationReceipt: receipt}})
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{t: t, f: f, run: run, revision: receipt.RequirementRevision, git: f.vcs}
	d.drive()
	return d
}

func repairedBatchAt(start *validationDriver, severity string, later ...string) *repairedBatch {
	t := start.t
	t.Helper()
	d := &repairedBatch{validationDriver: start}
	d.document = strings.Replace(validationDocument, "- AC-001：正常输入成功，错误输入拒绝。", "- AC-001：正常输入成功。\n- AC-002：错误输入拒绝。", 1)
	d.change(d.document)
	d.drive()
	d.plan = commandPlan()
	d.plan.Batches[0].RequirementPoints = []string{"AC-001"}
	for _, id := range later {
		batch := commandPlan().Batches[0]
		batch.ID, batch.RequirementPoints, batch.Artifacts = id, []string{"AC-002"}, []string{id + ".go"}
		batch.Subtasks = []developmentplan.DevelopmentSubtask{{ID: id + "-body", Description: "Implement " + id}}
		d.plan.Batches = append(d.plan.Batches, batch)
	}
	d.plan.Batches[len(later)].DependsOn = []string{"command"}
	passPreDevelopmentReviews(t, d.validationDriver, d.plan)
	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	d.develop("command", "package main\nfunc main() { println(\"incorrect\") }\n")
	failDevelopmentGate(d.validationDriver, "quality", severity)
	repairDevelopmentGate(d.validationDriver, correctedCommand)
	if severity == "P1" {
		passDevelopmentBatchGates(d.validationDriver)
	}
	return d
}

func (d *repairedBatch) develop(batch, body string) {
	d.t.Helper()
	id, input := planBatchAction(d.validationDriver, batch)
	if err := os.WriteFile(filepath.Join(input.Workspace.Path, input.Development.Batch.Artifacts[0]), []byte(body), 0600); err != nil {
		d.t.Fatal(err)
	}
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
	d.drive()
}

// change adopts the edited requirement. P4 keeps submitted files read-only.
func (d *repairedBatch) change(document string) {
	d.t.Helper()
	if err := os.Chmod(filepath.Join(d.f.root, "requirements.md"), 0600); err != nil {
		d.t.Fatal(err)
	}
	reviseRequirement(d.t, d.validationDriver, document, workflow.RequirementClassificationChanged)
	d.completeWorkerTerminations()
}

// revise changes one point, selects the gates when given, and passes the
// technical review of the plan revised for that point.
func (d *repairedBatch) revise(before, after, changed string, gates ...string) {
	d.t.Helper()
	d.document = strings.Replace(d.document, before, after, 1)
	d.change(d.document)
	if len(gates) != 0 {
		route := routeDecisionForGates(gates)
		d.configureRoute(&route)
	}
	d.drive()
	revised := *d.plan
	revised.Batches = slices.Clone(d.plan.Batches)
	for i := range revised.Batches {
		if slices.Contains(revised.Batches[i].RequirementPoints, changed) {
			revised.Batches[i].Deliverable += "; " + after
			revised.Notes = append(revised.Notes, developmentplan.PlanNote{Batch: revised.Batches[i].ID, Reason: "The requirement now states " + after})
		}
	}
	d.plan = &revised
	passPreDevelopmentReviews(d.t, d.validationDriver, d.plan, review.StartReadiness)
	d.adoptPlan()
	d.drive()
}

// openGates lists the candidate of every open batch gate by gate and batch.
func (d *repairedBatch) openGates() map[string]string {
	open := map[string]string{}
	for _, input := range d.run.ValidationInputs {
		if input.Gate != nil && input.Binding.BatchID != "" {
			open[input.Gate.Gate+"/"+input.Binding.BatchID] = input.Gate.Candidate.Identity
		}
	}
	return open
}

// expect requires the content of a file that the run changed in a snapshot; no
// content means no file.
func (d *repairedBatch) expect(identity, path, want string) {
	d.t.Helper()
	entry, err := d.f.vcs.Entry(identity, path)
	if err != nil {
		d.t.Fatal(err)
	}
	changes, err := d.f.vcs.CompareSnapshots(driverState(d.t, d.validationDriver).BaseSnapshot, identity)
	if err != nil {
		d.t.Fatal(err)
	}
	var body []byte
	for _, change := range changes {
		if change.Path == path {
			body = change.Content
		}
	}
	if (entry == "") != (want == "") || string(body) != want {
		d.t.Fatalf("%s of %s is %q, want %q", path, identity, body, want)
	}
}

// A requirement change of another batch leaves the repaired batch as it is: its
// gate stands and the next batch continues from the repaired content.
func TestRequirementChangeKeepsTheRepairedBatchGate(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, severity := range []string{"P1", "P2"} {
		t.Run(severity, func(t *testing.T) {
			t.Parallel()
			d := repairedBatchDriver(t, severity, "reject")
			planBatchAction(d.validationDriver, "reject")
			waves := len(d.run.Validation.Waves)
			d.revise("错误输入拒绝。", "错误输入退出码为 2。", "AC-002")
			if len(d.openGates()) != 0 || len(d.run.Validation.Waves) != waves {
				t.Fatal("the gate of the carried batch was ordered again", d.openGates())
			}
			if gate := d.run.FlowProgress.DevelopmentBatches[0].Gate; gate.Status != "PASS" {
				t.Fatal("the carried batch lost its gate", gate.Status)
			}
			_, input := planBatchAction(d.validationDriver, "reject")
			d.expect(input.Workspace.Identity, "app.go", correctedCommand)
			d.reopen()
			d.drive()
			planBatchAction(d.validationDriver, "reject")
		})
	}
}

// A requirement change of the repaired batch redoes its development, and its
// gate judges the new version.
func TestRequirementChangeOfTheRepairedBatchRunsItsGate(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := repairedBatchDriver(t, "P2", "reject", "report")
	d.revise("正常输入成功。", "正常输入输出 ready。", "AC-001")
	d.develop("reject", rejectBody)
	passDevelopmentBatchGates(d.validationDriver)
	const ready = "package main\nfunc main() { println(\"ready\") }\n"
	d.develop("command", ready)
	gates := d.openGates()
	if len(gates) != 1 || gates["quality/command"] == "" {
		t.Fatal("the redone batch did not run its gate", gates)
	}
	d.expect(gates["quality/command"], "app.go", ready)
}

// A gate selected with the requirement change judges the repaired version. The
// gate that already passed on it stands, and a finding of the new gate is
// repaired without asking the user or running a gate again.
func TestGateSelectedWithARequirementChangeJudgesTheRepairedBatch(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := repairedBatchDriver(t, "P1", "reject", "report")
	d.develop("reject", rejectBody)
	passDevelopmentBatchGates(d.validationDriver)
	d.revise("错误输入拒绝。", "错误输入退出码为 2。", "AC-002", "quality", "security")
	gates := d.openGates()
	if len(gates) != 1 || gates["security/command"] == "" {
		t.Fatal("only the newly selected gate has something to judge", gates)
	}
	d.expect(gates["security/command"], "app.go", correctedCommand)
	failDevelopmentGate(d.validationDriver, "security", "P2")
	if len(d.run.PendingAsks) != 0 {
		t.Fatal("a repairable finding asked the user", d.run.PendingAsks)
	}
	const secured = "package main\nfunc main() { println(\"secured\") }\n"
	repairDevelopmentGate(d.validationDriver, secured)
	if gates := d.openGates(); len(gates) != 0 {
		t.Fatal("the repair of a P2 finding ran gates again", gates)
	}
	wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave.ID, Validation: &workflow.ValidationObservation{Kind: "GATE_IMPACT", Gate: "quality", Decision: "INHERIT", Reason: "The output repair leaves the checked structure unchanged"}}})
	d.drive()
	_, input := planBatchAction(d.validationDriver, "reject")
	d.expect(input.Workspace.Identity, "app.go", secured)
}

// A gate selected after later batches were delivered judges the content that
// holds them all, and development continues from that content.
func TestSelectedGateJudgesTheCurrentDeliveryOfEveryBatch(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := repairedBatchDriver(t, "P2", "reject", "report")
	d.develop("reject", rejectBody)
	passDevelopmentBatchGates(d.validationDriver)
	route := routeDecisionForGates([]string{"quality", "security"})
	d.configureRoute(&route)
	d.drive()
	for range 2 {
		for _, candidate := range d.openGates() {
			d.expect(candidate, "app.go", correctedCommand)
			d.expect(candidate, "reject.go", rejectBody)
		}
		if len(d.openGates()) == 0 {
			break
		}
		passDevelopmentBatchGates(d.validationDriver)
	}
	if len(d.openGates()) != 0 {
		t.Fatal("the delivered batches still owe gates", d.openGates())
	}
	_, input := planBatchAction(d.validationDriver, "report")
	d.expect(input.Workspace.Identity, "app.go", correctedCommand)
	d.expect(input.Workspace.Identity, "reject.go", rejectBody)
}

// A redone batch leaves only its own content. The files in its workspace, its
// start and the next candidate keep every carried repair, whether the repair
// belongs to an earlier batch or was made on the whole delivery.
func TestRedoneBatchKeepsTheCarriedRepairs(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, name := range []string{"git", "svn", "p4"} {
		for _, final := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/final=%t", name, final), func(t *testing.T) {
				t.Parallel()
				d := repairedBatchAt(startNativeValidationDriver(t, name), "P2", "reject")
				d.develop("reject", rejectBody)
				command, reject := correctedCommand, ""
				if final {
					command, reject = "package main\nfunc main() { println(\"final\") }\n", rejectBody
					failDevelopmentGate(d.validationDriver, "quality", "P1")
					repairDevelopmentGate(d.validationDriver, command)
				}
				d.revise("错误输入拒绝。", "错误输入退出码为 2。", "AC-002")
				id, input := planBatchAction(d.validationDriver, "reject")
				// The developer reads that the earlier version of the batch is
				// still there when the carried repair was made on it.
				if retained := strings.Contains(issuedContext(d.validationDriver, id), "工作区里仍有本批被重做前的实现"); retained != final || final && !slices.Equal(input.Development.Retained, []string{"reject.go"}) {
					t.Fatalf("the material names %v as the earlier version of the batch", input.Development.Retained)
				}
				d.expect(input.Workspace.Identity, "app.go", command)
				d.expect(input.Workspace.Identity, "reject.go", reject)
				if body, err := os.ReadFile(filepath.Join(input.Workspace.Path, "app.go")); err != nil || string(body) != command {
					t.Fatalf("the workspace file lost the repair: %q, %v", body, err)
				}
				const redone = "package main\nvar rejectReady = 2\n"
				d.develop("reject", redone)
				candidate := d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Candidate.Identity
				d.expect(candidate, "app.go", command)
				d.expect(candidate, "reject.go", redone)
			})
		}
	}
}

// A batch redone twice lies on the version under the carried repair. The version
// between them left with the second redo and is not named.
func TestBatchRedoneTwiceNamesTheVersionStillThere(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, name := range []string{"git", "svn", "p4"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := repairedBatchAt(startNativeValidationDriver(t, name), "P2", "reject")
			d.develop("reject", rejectBody)
			const final = "package main\nfunc main() { println(\"final\") }\n"
			failDevelopmentGate(d.validationDriver, "quality", "P1")
			repairDevelopmentGate(d.validationDriver, final)
			d.plan.Batches[1].Artifacts = []string{"reject.go", "code.go"}
			d.revise("错误输入拒绝。", "错误输入退出码为 2。", "AC-002")
			_, input := planBatchAction(d.validationDriver, "reject")
			if err := os.WriteFile(filepath.Join(input.Workspace.Path, "code.go"), []byte("package main\n"), 0600); err != nil {
				t.Fatal(err)
			}
			d.develop("reject", "package main\nvar rejectReady = 2\n")
			d.revise("错误输入退出码为 2。", "错误输入退出码为 3。", "AC-002")
			_, input = planBatchAction(d.validationDriver, "reject")
			if !slices.Equal(input.Development.Retained, []string{"reject.go"}) {
				t.Fatalf("the material names %v as the earlier version of the batch", input.Development.Retained)
			}
			d.expect(input.Workspace.Identity, "app.go", final)
			d.expect(input.Workspace.Identity, "reject.go", rejectBody)
			d.expect(input.Workspace.Identity, "code.go", "")
		})
	}
}

// The gate of a redone batch judges its repair while the tests designed for the
// earlier delivery wait to be revised.
func TestBatchRepairPrecedesTheRevisedTests(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := repairedBatchDriver(t, "P2", "reject", "report")
	route := routeDecisionForGates([]string{"quality", "whitebox"})
	d.configureRoute(&route)
	d.drive()
	d.develop("reject", rejectBody)
	passDevelopmentBatchGates(d.validationDriver)
	d.develop("report", "package main\n")
	passWhiteboxDesign(d.validationDriver, map[string]string{
		"app_test.go":    "package main\nimport \"testing\"\nfunc TestValid(t *testing.T) {}\n",
		"misuse_test.go": "package main\nimport \"testing\"\nfunc TestInvalid(t *testing.T) {}\n",
	})
	id, input := d.action(definition.HandlerQAExecution)
	passExecution(d.validationDriver, id, input)
	d.revise("错误输入拒绝。", "错误输入退出码为 2。", "AC-002")
	d.develop("reject", "package main\nvar rejectReady = 2\n")
	failDevelopmentGate(d.validationDriver, "quality", "P1")
	const repaired = "package main\nfunc main() { println(\"repaired\") }\n"
	repairDevelopmentGate(d.validationDriver, repaired)
	d.expect(d.openGates()["quality/reject"], "app.go", repaired)
	passDevelopmentBatchGates(d.validationDriver)
	if _, input := planBatchAction(d.validationDriver, "report"); len(input.Development.Retained) != 0 {
		t.Fatal("the withdrawn version of the batch is named as still there", input.Development.Retained)
	}
}
