package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestConfirmedDevelopmentOutputUsesOriginalReferencedMaterial(t *testing.T) {
	requireEndToEnd(t)
	root := testkit.ShortRoot(t)
	snapshotRepoCommits(t, root)
	plan := commandPlan()
	plan.Batches[0].Artifacts = []string{"app.go", "selected.md"}
	for name, contents := range map[string]string{
		"requirements.md": validationDocument + "\nUpdate app.go. Read [reference](reference.md) and [selected input](selected.md).\n",
		"reference.md":    "Automatically referenced input.\n",
		"selected.md":     "Explicitly selected input.\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"add", "--all"}, {"commit", "-m", "Reference the development output and its inputs"}} {
		if _, err := (vcs.ExecRunner{}).Run(root, "git", args...); err != nil {
			t.Fatal(err)
		}
	}
	base, err := vcs.New(root, nil).Resolve()
	if err != nil {
		t.Fatal(err)
	}
	intake, err := prepareIdentifiedIntake(t, root, "requirements.md", "", []string{"selected.md"}, true)
	if err != nil {
		t.Fatal(err)
	}
	deps := testDependencies()
	f, run, err := startWithSelectedIntake(t, StartOptions{Root: root, ArtifactRoot: root, Capacity: 16, Admission: testAdmission(t, root, "candidate", "sha256:package", fixtureProvider), Request: StartRequest{RunID: "validation", Provider: fixtureProvider, VCS: "git", BaseSnapshot: base, IntakeConfirmationReceipt: intake.IntakeCandidate}}, deps)
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{t: t, f: f, run: run, revision: intake.Revision, provider: f.admission.Provider, git: f.vcs}
	retainNativeEvidence(t, f)
	d.drive()
	passPreDevelopmentReviews(t, d, plan)
	target := filepath.Join(root, "app.go")
	if err := FrozenMaterialWrite(root, target); err == nil || !strings.Contains(err.Error(), "FROZEN_MATERIAL") {
		t.Fatalf("a proposed plan released a confirmed material: %v", err)
	}
	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	action, development := d.action("engine.development.batch.v6")
	editFor := func(action string) (nativeEdit, managedEdit func(string) error) {
		t.Helper()
		op, err := fixtureExecution(t, d.f, action)
		if err != nil {
			t.Fatal(err)
		}
		request := fixtureNativeRequest(t, op)
		d.receipt(action)
		dependencies := deps
		dependencies.NativeStartVerifier = func(provider, directory string, _ workflow.NativeHandle, _ []byte) (string, error) {
			if provider != installProvider(op.Provider) || !vcs.SamePath(directory, op.Directory) {
				return "", fmt.Errorf("different developer execution")
			}
			return op.Ref.ExecutionID, nil
		}
		return func(path string) error {
				return dependencies.RecordWorkerToolWrite(op.Directory, request, map[string]any{"tool_name": "Edit", "cwd": request["workspace"], "tool_input": map[string]any{"file_path": path}})
			}, func(path string) error {
				return dependencies.RecordWorkerWrites(op.Directory, request, []string{path})
			}
	}
	edit, managedEdit := editFor(action)
	for _, name := range []string{"requirements.md", "reference.md", "selected.md"} {
		path := filepath.Join(root, name)
		if err := edit(path); err == nil || !strings.Contains(err.Error(), "FROZEN_MATERIAL: "+name) {
			t.Fatalf("developer released confirmed input %s: %v", name, err)
		}
	}
	if err := FrozenMaterialWrite(root, target); err == nil || !strings.Contains(err.Error(), "FROZEN_MATERIAL") {
		t.Fatalf("ordinary conversation released a development output: %v", err)
	}
	otherIntake, err := prepareIdentifiedIntake(t, root, "requirements.md", "", []string{"app.go"}, true)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := startWithSelectedIntake(t, StartOptions{Root: root, ArtifactRoot: root, Admission: &f.admission, Request: StartRequest{RunID: "input-owner", VCS: "git", BaseSnapshot: base, IntakeConfirmationReceipt: otherIntake.IntakeCandidate}}, deps)
	if err != nil {
		t.Fatal(err)
	}
	var block *workflow.FrozenWrite
	for _, write := range []func(string) error{edit, managedEdit} {
		if err := write(target); !errors.As(err, &block) || block.RunID != "input-owner" || !vcs.SamePath(block.Target, target) {
			t.Fatalf("the developer released another run's explicit input: %v", err)
		}
	}
	original, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	staged, err := workflow.NewWorkerResultEvent(d.eventID(), action, original.Provider, workflow.OutcomeRuntimeError, "original-incomplete-result", definition.FailureAgentRecoverable)
	if err != nil {
		t.Fatal(err)
	}
	staged.Result.Execution = original.Ref
	if result := d.submit(staged); result.Status != "STAGED" {
		t.Fatalf("the original writer has not stopped: %+v", result)
	}
	ended := fixtureExecutionFact(t, d.f, original, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
	ended.Execution.FrozenWrite = block
	d.submit(ended)
	d.reopen()
	for range 2 {
		var stillBlocked *workflow.FrozenWrite
		if _, err := fixtureExecution(t, d.f, action); !errors.As(err, &stillBlocked) || *stillBlocked != *block {
			t.Fatalf("a replacement escaped its still-frozen original target: %v", err)
		}
	}
	current, stopped, err := driverState(t, d).Execution(original.Ref)
	if err != nil || current.BusinessFailures != 0 || len(current.Executions) != 1 || stopped.RetiredReason == "" || stopped.Termination() == nil || stopped.Termination().FrozenWrite == nil || *stopped.Termination().FrozenWrite != *block {
		t.Fatalf("the stopped writer did not retain its original evidence and business allowance: %+v %v", current, err)
	}
	if cancelled, err := abortVerifiedRun(t, other); err != nil || cancelled.Status != "ABORTED" {
		t.Fatalf("other run did not settle its own cancellation: %s %v", cancelled.Status, err)
	}
	recovered, err := fixtureExecution(t, d.f, action)
	if err != nil || recovered.Ref.AttemptID != original.Ref.AttemptID || recovered.Ref.ExecutionID == original.Ref.ExecutionID || recovered.Material != original.Material {
		t.Fatalf("recovery changed the authorized duty or material: %+v %v", recovered, err)
	}
	edit, managedEdit = editFor(action)
	if err := edit(target); err != nil {
		t.Fatal("the signed developer cannot edit its output", err)
	}
	if err := managedEdit(target); err != nil {
		t.Fatal("the same developer cannot edit its output through the managed workspace", err)
	}
	beforeRevision := driverState(t, d)
	change, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	if _, d.run, err = d.f.SubmitConversationControl(host.Call{}, change); err != nil {
		t.Fatal(err)
	}
	for _, write := range []func(string) error{edit, managedEdit} {
		if err := write(target); err == nil || !strings.Contains(err.Error(), string(workflow.CodeChangeBarrierActive)) {
			t.Fatal("an active requirement change let development keep writing", err)
		}
	}
	requirementPath := filepath.Join(root, "requirements.md")
	if err := os.WriteFile(requirementPath, []byte(intake.RequirementDocument.Content+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	change, err = d.f.PrepareControl(ControlInput{
		Request: workflow.ControlRequestRequirementChange,
		Ask:     askPosition(t, d.run, workflow.ControlRequestRequirementChange),
		Requirement: &RequirementChangeInput{Classification: workflow.RequirementClassificationPreserved,
			Impact: workflow.RequirementImpact{ChangedItems: []string{"document formatting"}, CarryReasons: []string{"The confirmed contract and development work remain applicable."}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if accepted, confirmed, err := d.f.SubmitConversationControl(host.Call{}, change); err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal("the preserved requirement revision was not adopted", accepted, err)
	} else {
		d.run = confirmed
	}
	d.reopen()
	d.drive()
	state := driverState(t, d)
	d.revision = state.RequirementRevision()
	if d.revision == beforeRevision.RequirementRevision() || !reflect.DeepEqual(state.AcceptedPlan, beforeRevision.AcceptedPlan) || state.PendingActions()[action] != beforeRevision.PendingActions()[action] {
		t.Fatal("the preserved revision changed the active plan or original developer dispatch")
	}
	for _, write := range []func(string) error{edit, managedEdit} {
		if err := write(target); err != nil {
			t.Fatal("the original developer lost its output after the preserved revision", err)
		}
		for _, name := range []string{"requirements.md", "reference.md", "selected.md"} {
			if err := write(filepath.Join(root, name)); err == nil || !strings.Contains(err.Error(), "FROZEN_MATERIAL: "+name) {
				t.Fatal("the preserved revision released confirmed input", name, err)
			}
		}
	}
	confirmed, err := d.f.confirmedIntake(d.run)
	if err != nil {
		t.Fatal(err)
	}
	edited := []byte("package main\nfunc main() { println(\"updated\") }\n")
	if err := os.WriteFile(target, edited, 0600); err != nil {
		t.Fatal(err)
	}
	d.reopen()
	if err := edit(target); err != nil {
		t.Fatal("reopening lost the confirmed output", err)
	}
	state = driverState(t, d)
	input, ok := state.WorkerInput(action, d.f.definition)
	if !ok {
		t.Fatal("reopening lost the original developer dispatch")
	}
	materials, err := d.f.confirmedWorkerMaterials(state, input)
	if err != nil || !reflect.DeepEqual(materials, confirmed.Materials) {
		t.Fatalf("reopening did not render the original materials: %+v, %v", materials, err)
	}
	d.business(action, workflow.ValidationResult{Binding: development.Binding, Status: "PASS", Development: batchEvidence(development)})
	d.drive()
	snapshot := driverState(t, d).DevelopmentSnapshot()
	if body, err := (vcs.ExecRunner{}).RunRaw(root, "git", nil, "show", snapshot+":app.go"); err != nil || !bytes.Equal(body, edited) {
		t.Fatal("the Git development snapshot lost the rewritten output", err)
	}
	d, repair, action := nativeRepairAfterGate(t, d, "P1")
	repairEdit, repairManagedEdit := editFor(action)
	repairTarget := filepath.Join(repair.Workspace.Path, "app.go")
	if err := repairEdit(repairTarget); err != nil {
		t.Fatal("the issued repair cannot edit the same development output", err)
	}
	if err := repairManagedEdit(repairTarget); err != nil {
		t.Fatal("the issued repair cannot edit the same output through the managed workspace", err)
	}
	if err := repairEdit(filepath.Join(root, "selected.md")); err == nil || !strings.Contains(err.Error(), "FROZEN_MATERIAL: selected.md") {
		t.Fatalf("the issued repair released an explicitly selected material: %v", err)
	}
	material, err := readWorkerMaterial(d.run.WorkerMaterials[action])
	if err != nil || !reflect.DeepEqual(material.Input.Materials, confirmed.Materials) {
		t.Fatal("the original material changed after the production edit and repair dispatch", err)
	}
	operation, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	for i, original := range intake.Materials {
		if original.Path != "app.go" {
			continue
		}
		page := callNativeWorkspace(t, d.f, operation.Directory, map[string]any{"action": "requirement", "material": i + 1})
		encoded, err := json.Marshal(page["lines"])
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		if err := json.Unmarshal(encoded, &lines); err != nil || page["path"] != original.Path || page["contentDigest"] != original.Revision || strings.Join(lines, "") != original.Content {
			t.Fatalf("repair material read differed from the original intake: %+v %v", page, err)
		}
	}
}

func TestNativeAndManagedWritesProtectConfirmedMaterial(t *testing.T) {
	requireEndToEnd(t)
	root := testkit.ShortRoot(t)
	base := snapshotRepoCommits(t, root)[0]
	d := nativeMasterAt(t, root, base, nil)
	passPreDevelopmentReviews(t, d, commandPlan())
	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	action, _ := d.action("engine.development.batch.v6")
	ref := d.run.WorkerMaterials[action]
	invocation, err := fixtureExecution(t, d.f, ref.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	request, directory := fixtureNativeRequest(t, invocation), invocation.Directory
	if request["read_only"] == true {
		t.Fatal("fixture must issue a writable developer")
	}
	d.submit(fixtureExecutionFact(t, d.f, invocation, workflow.ExecutionStarted, "", string(d.eventID())))
	requestPath := filepath.Join(directory, "native-request.json")
	if !bytes.Equal(readWorkerFile(t, requestPath), invocation.Request) {
		t.Fatal("registered developer lost its original signed request")
	}
	dependencies := testDependencies()
	dependencies.NativeStartVerifier = func(provider, job string, _ workflow.NativeHandle, _ []byte) (string, error) {
		if provider != installProvider(invocation.Provider) || !vcs.SamePath(job, directory) {
			return "", fmt.Errorf("native write verifier received a different developer request")
		}
		return invocation.Ref.ExecutionID, nil
	}
	path := filepath.Join(root, "requirements.md")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(root, ".gates", "engine", d.f.runID, "state.json")
	stateBefore, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	binary := publicHookBinary(t)
	payload, _ := json.Marshal(map[string]any{"cwd": root, "tool_name": "Write", "agent_type": "development-worker", "tool_input": map[string]any{"file_path": path}})
	for _, args := range [][]string{{"hook", "decide"}, {"harness", "native-write", directory}} {
		command := exec.Command(binary, args...)
		command.Stdin = bytes.NewReader(payload)
		output, err := command.CombinedOutput()
		t.Logf("%v exit=%v output=%s", args[:2], err, output)
		if err == nil || !bytes.Contains(output, []byte("FROZEN_MATERIAL")) {
			t.Errorf("frozen write admitted: %v %s", err, output)
		}
	}
	for _, call := range []struct {
		command string
		frozen  bool
	}{
		{"node --test", false},
		{"node --test labels.test.mjs", false},
		{"node --test > requirements.md", true},
	} {
		payload, err := json.Marshal(map[string]any{"cwd": root, "tool_name": "Bash", "agent_type": "development-worker", "tool_input": map[string]any{"command": call.command}})
		if err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"hook", "decide"}, {"harness", "native-write", directory}} {
			command := exec.Command(binary, args...)
			command.Stdin = bytes.NewReader(payload)
			output, err := command.CombinedOutput()
			if refused := err != nil && bytes.Contains(output, []byte("FROZEN_MATERIAL")); refused != call.frozen || !refused && err != nil {
				t.Errorf("%v judged %q wrongly: %v %s", args[:2], call.command, err, output)
			}
		}
	}
	other := testkit.ShortRoot(t)
	otherRun := nativeMasterAt(t, other, snapshotRepoCommits(t, other)[0], nil)
	otherMaterial := filepath.Join(other, "requirements.md")
	otherBefore := readWorkerFile(t, otherMaterial)
	otherState := filepath.Join(other, EngineNamespace, otherRun.f.runID, "state.json")
	otherStateBefore := readWorkerFile(t, otherState)
	outside := testkit.ShortRoot(t)
	snapshotRepoCommits(t, outside)
	for _, call := range []struct {
		name, cwd, target, role string
		args                    []string
		frozen                  bool
	}{
		{"from independent repository", outside, path, "", []string{"hook", "decide", "--provider", "claude"}, true},
		{"from another active repository", root, otherMaterial, "", []string{"hook", "decide", "--provider", "claude"}, true},
		{"native edit in another active repository", root, otherMaterial, "development-worker", []string{"harness", "native-write", directory}, true},
		{"outside the active repositories", root, filepath.Join(outside, "app.go"), "product-review", []string{"hook", "decide", "--provider", "claude"}, false},
	} {
		t.Run(call.name, func(t *testing.T) {
			original := string(readWorkerFile(t, call.target))
			payload, err := json.Marshal(map[string]any{
				"cwd": call.cwd, "tool_name": "Edit", "agent_type": call.role,
				"tool_input": map[string]any{"file_path": call.target, "old_string": original, "new_string": original + "\n"},
			})
			if err != nil {
				t.Fatal(err)
			}
			command := exec.Command(binary, call.args...)
			command.Dir, command.Stdin = call.cwd, bytes.NewReader(payload)
			output, err := command.CombinedOutput()
			t.Logf("cwd=%s target=%s exit=%v output=%s", call.cwd, call.target, err, output)
			if call.frozen {
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 2 || !bytes.Contains(output, []byte("FROZEN_MATERIAL")) {
					t.Fatalf("confirmed material was not blocked: %v %s", err, output)
				}
			} else if err != nil || !bytes.Contains(output, []byte(`"permissionDecision":"allow"`)) {
				t.Fatalf("external file was blocked: %v %s", err, output)
			}
		})
	}
	if !bytes.Equal(otherBefore, readWorkerFile(t, otherMaterial)) || !bytes.Equal(otherStateBefore, readWorkerFile(t, otherState)) {
		t.Fatal("rejected cross-project edit changed the target's material or state")
	}
	t.Logf("unchanged target project material sha256=%x state sha256=%x", sha256.Sum256(otherBefore), sha256.Sum256(otherStateBefore))
	for range 2 {
		d.reopen()
		err := dependencies.RecordWorkerWrites(directory, request, []string{path})
		t.Logf("managed write error=%v", err)
		if err == nil || !strings.Contains(err.Error(), "FROZEN_MATERIAL") {
			t.Errorf("managed frozen write admitted: %v", err)
		}
	}
	stateAfter, err := os.ReadFile(statePath)
	if err != nil || !bytes.Equal(stateBefore, stateAfter) {
		t.Fatal("rejected write changed durable state", err)
	}
	t.Logf("unchanged caller project state sha256=%x", sha256.Sum256(stateAfter))
	if err := dependencies.RecordWorkerWrites(directory, request, []string{filepath.Join(root, "app.go")}); err != nil {
		t.Fatal("ordinary developer path blocked", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("protected material bytes changed", err)
	}
	t.Logf("unchanged caller project material sha256=%x", sha256.Sum256(after))
}

// A program that changed confirmed material as it ran is reported by the next
// dispatch, which continues once the stated command has restored the file.
func TestChangedMaterialStopsTheNextDispatchUntilRestored(t *testing.T) {
	requireEndToEnd(t)
	for _, material := range []string{"requirements.md", "reference.md"} {
		t.Run(material, func(t *testing.T) {
			root := testkit.ShortRoot(t)
			d := supportingMaterialDriver(t, root)
			path := filepath.Join(root, material)
			confirmed := readWorkerFile(t, path)
			restore := fmt.Sprintf("git restore -- %q", material)
			stopThenRestore := func(stage string) {
				t.Helper()
				if err := os.WriteFile(path, append(bytes.Clone(confirmed), "Changed by a program.\n"...), 0600); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					_, err := d.f.Drive()
					if err == nil || !strings.Contains(err.Error(), "FROZEN_MATERIAL_CHANGED: 确认材料 "+material) || !strings.Contains(err.Error(), restore) {
						t.Fatalf("%s did not state the changed file and its recovery: %v", stage, err)
					}
				}
				payload, err := json.Marshal(map[string]any{"cwd": root, "session_id": "owner-session", "tool_name": "Bash", "tool_input": map[string]any{"command": restore}})
				if err != nil {
					t.Fatal(err)
				}
				if decision, err := Hook(d.f.dependencies, payload); err != nil || decision.PermissionDecision != "allow" {
					t.Fatalf("%s denied the stated recovery: %+v %v", stage, decision, err)
				}
				if _, err := (vcs.ExecRunner{}).Run(root, "git", "restore", "--", material); err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(readWorkerFile(t, path), confirmed) {
					t.Fatal("the stated recovery did not restore the confirmed version")
				}
				d.drive()
			}
			d.interruptControls = true
			submitPreDevelopmentReview(t, d, commandPlan(), review.ProductReview)
			d.interruptControls = false
			stopThenRestore("technical review")
			submitPreDevelopmentReview(t, d, commandPlan(), review.StartReadiness)
			admitPlanBeforeDevelopment(t, d)
			stopThenRestore("development")
			recordDevelopmentBeforeFreeze(t, d)
			stopThenRestore("quality gate")
			d.gateAction("quality")
		})
	}
}

// The user can cancel instead of restoring; the changed file stays the user's.
func TestCancellationCompletesWhileMaterialDiffers(t *testing.T) {
	requireEndToEnd(t)
	for _, stopped := range []string{"development workspace", "candidate freeze"} {
		t.Run(stopped, func(t *testing.T) {
			root := testkit.ShortRoot(t)
			d := supportingMaterialDriver(t, root)
			passPreDevelopmentReviews(t, d, commandPlan())
			admitPlanBeforeDevelopment(t, d)
			if stopped == "candidate freeze" {
				d.drive()
				recordDevelopmentBeforeFreeze(t, d)
			}
			path, changed := filepath.Join(root, "requirements.md"), []byte(validationDocument+"\nChanged by a program.\n")
			if err := os.WriteFile(path, changed, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := d.f.Drive(); err == nil || !strings.Contains(err.Error(), "FROZEN_MATERIAL_CHANGED") {
				t.Fatal("the changed requirement did not stop the run", err)
			}
			if run, err := abortVerifiedRun(t, d.f); err != nil || run.Status != "ABORTED" {
				t.Fatal("the changed requirement held the cancellation", run.Status, err)
			}
			if !bytes.Equal(readWorkerFile(t, path), changed) {
				t.Fatal("cancellation rewrote the user's file")
			}
		})
	}
}

// The user can also adopt the changed text: a pending revision holds the run
// without judging the file, and the adopted version becomes the confirmed one.
func TestRevisionAdoptsTheMaterialThatStoppedTheRun(t *testing.T) {
	requireEndToEnd(t)
	root := testkit.ShortRoot(t)
	d := supportingMaterialDriver(t, root)
	passPreDevelopmentReviews(t, d, commandPlan())
	admitPlanBeforeDevelopment(t, d)
	d.drive()
	recordDevelopmentBeforeFreeze(t, d)
	path := filepath.Join(root, "requirements.md")
	if err := os.WriteFile(path, []byte(validationDocument+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.f.Drive(); err == nil || !strings.Contains(err.Error(), "FROZEN_MATERIAL_CHANGED") {
		t.Fatal("the changed requirement did not stop the run", err)
	}
	submit := func(input ControlInput) {
		t.Helper()
		input.Request = workflow.ControlRequestRequirementChange
		candidate, err := d.f.PrepareControl(input)
		if err != nil {
			t.Fatal(err)
		}
		accepted, run, err := d.f.SubmitConversationControl(host.Call{}, candidate)
		if err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal("the requirement revision was not accepted", accepted, err)
		}
		d.run = run
	}
	submit(ControlInput{})
	if _, err := d.f.Drive(); err != nil {
		t.Fatal("a pending revision judged the file the user is editing", err)
	}
	submit(ControlInput{Ask: askPosition(t, d.run, workflow.ControlRequestRequirementChange), Requirement: &RequirementChangeInput{
		Classification: workflow.RequirementClassificationPreserved,
		Impact:         workflow.RequirementImpact{ChangedItems: []string{"document formatting"}, CarryReasons: []string{"The confirmed contract and development work remain applicable."}},
	}})
	d.reopen()
	d.drive()
	d.gateAction("quality")
	delivered, err := (vcs.ExecRunner{}).RunRaw(root, "git", nil, "show", "HEAD:requirements.md")
	if err != nil || string(delivered) != validationDocument+"\n" {
		t.Fatal("the candidate does not hold the adopted requirement", err)
	}
}

func supportingMaterialDriver(t *testing.T, root string) *validationDriver {
	t.Helper()
	f, run := supportingMaterialRun(t, root)
	d := &validationDriver{t: t, f: f, run: run, provider: f.admission.Provider, git: f.vcs}
	d.revision = driverState(t, d).RequirementRevision()
	d.drive()
	return d
}

func admitPlanBeforeDevelopment(t *testing.T, d *validationDriver) {
	t.Helper()
	route := routeDecisionForGates([]string{"quality"})
	d.configureRoute(&route)
	adoption, _ := d.planAdoption()
	admitControlBeforeAdvance(t, d.f, adoption)
}

func recordDevelopmentBeforeFreeze(t *testing.T, d *validationDriver) {
	t.Helper()
	action, development := d.action("engine.development.batch.v6")
	if err := os.WriteFile(filepath.Join(d.f.root, "app.go"), []byte("package main\nfunc main() { println(\"updated\") }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.recordBusinessResult(action, workflow.ValidationResult{Binding: development.Binding, Status: "PASS", Development: batchEvidence(development)})
}
