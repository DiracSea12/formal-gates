package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/settings"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
)

func TestClaimedWorkerProcess(t *testing.T) {
	if os.Getenv("FORMAL_GATES_CLAIMED_PROCESS") == "1" {
		time.Sleep(time.Minute)
	}
}

func TestWorkerExecutionUsesCurrentSingleMaterial(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	f, root := workerMaterialFacade(t)
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	if len(run.WorkerMaterials) == 0 {
		t.Fatal("drive did not publish any worker material")
	}
	for _, ref := range run.WorkerMaterials {
		before := readWorkerFile(t, ref.Path)
		operation, err := fixtureExecution(t, f, ref.ActionID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.AdmitAndAdvance(context.Background(), Session{ObserveOnly: true}, fixtureExecutionFact(t, f, operation, workflow.ExecutionStarted, "", "original-worker-start")); err != nil {
			t.Fatal(err)
		}
		reopened, err := f.dependencies.Open(root, f.runID)
		if err != nil {
			t.Fatal(err)
		}
		for _, owner := range []*Application{f, reopened} {
			current, err := owner.Show()
			if err != nil {
				t.Fatal(err)
			}
			if selected := current.WorkerMaterials[ref.ActionID]; selected != ref {
				t.Fatalf("published material differs from original reference: got %+v, want %+v", selected, ref)
			}
			request := fixtureNativeRequest(t, operation)
			access, err := owner.dependencies.AdmitWorkspaceExecution(operation.Directory, request)
			if err != nil {
				t.Fatal("original request lost execution admission", err)
			}
			access.Release()
			request["prompt"] = "different material"
			if access, err := owner.dependencies.AdmitWorkspaceExecution(operation.Directory, request); err == nil {
				access.Release()
				t.Fatal("different prompt passed original material admission")
			}
			if !bytes.Equal(before, readWorkerFile(t, ref.Path)) {
				t.Fatal("single material observation changed immutable bytes")
			}
		}
	}
}

func workerMaterialFacade(t *testing.T) (*Application, string) {
	return workerMaterialHostFacade(t, host.Claude, OwnerBinding{})
}

func workerMaterialHostFacade(t *testing.T, provider string, owner OwnerBinding) (*Application, string) {
	t.Helper()
	root := t.TempDir()
	testkit.ConfigureNativePaths(t, root, provider)
	write := func(path string, body []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, path), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("requirements.md", []byte(validationDocument))
	write("app.go", []byte("package main\nfunc main() {}\n"))
	run := func(args ...string) string {
		t.Helper()
		out, err := (vcs.ExecRunner{}).RunRaw(root, "git", nil, args...)
		if err != nil {
			t.Fatalf("git: %v %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	run("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "add", ".")
	run("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "Initial command")
	sum := sha256.Sum256([]byte(validationDocument))
	revision := hex.EncodeToString(sum[:])
	receipt := testReceipt()
	receipt.RequirementRevision = revision
	receipt.Artifacts[0].Revision = revision
	receipt.SolutionRevision = revision
	receipt.SolutionDigest = "sha256:" + revision
	admission := testAdmission(t, root, "worker-target", "sha256:worker-package", provider)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.SaveConfiguration(root, home, "project", "工作", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(root, home, "project", "工作", nil); err != nil {
		t.Fatal(err)
	}
	run("add", "--", ".gates/config.json")
	run("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "Configured execution")
	base := run("rev-parse", "HEAD")
	f, _, err := startWithSelectedIntake(t, StartOptions{Root: root, Owner: owner, Request: StartRequest{RunID: "worker-material", Provider: provider, VCS: "git", BaseSnapshot: base, DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: receipt}, Admission: admission, Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	return f, root
}

func TestWorkerMaterialDriveAndReadOnlyRecovery(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	f, root := workerMaterialFacade(t)
	first, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	if len(first.WorkerMaterials) != 1 || first.Validation == nil || first.Validation.Document.Content != validationDocument {
		t.Fatal("first drive lost confirmed document or issued material")
	}
	var ref workflow.WorkerMaterial
	for _, value := range first.WorkerMaterials {
		ref = value
	}
	if filepath.Dir(ref.Path) != filepath.Join(f.stateDir, "materials") || filepath.Base(ref.Path) != strings.TrimPrefix(ref.Digest, "sha256:")+".json" {
		t.Fatal("material path differs from its existing content identity")
	}
	body, err := os.ReadFile(ref.Path)
	if err != nil {
		t.Fatal(err)
	}
	var material worker.Material
	if err := json.Unmarshal(body, &material); err != nil {
		t.Fatal(err)
	}
	if material.Input.Pending.ActionID != ref.ActionID || material.Input.Pending.AttemptID != ref.AttemptID || material.Input.Review.Action != review.ProductReview || material.Input.Review.RequirementRevision != first.Review.RequirementRevision || !strings.Contains(material.Prompt, "[公共审查契约]") || !strings.Contains(material.Prompt, "独立审查者契约") {
		t.Fatal("material lost actual binding or shared source contract")
	}
	state := readWorkerFile(t, filepath.Join(f.stateDir, "state.json"))
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if attempt, ok := snapshot.State.AttemptForAction(ref.ActionID); !ok || attempt.Material != nil {
		t.Fatal("prepared material must still belong to an unclaimed action")
	}
	if show, err := f.Show(); err != nil || show.WorkerMaterials[ref.ActionID] != ref {
		t.Fatalf("read-only discovery did not recover the issued material: %+v, %v", show.WorkerMaterials, err)
	}
	if _, err := f.Show(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Next(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(state, readWorkerFile(t, filepath.Join(f.stateDir, "state.json"))) {
		t.Fatal("read-only entry wrote state")
	}
	second, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	if second.Revision != first.Revision || len(second.WorkerMaterials) != 1 || !bytes.Equal(body, readWorkerFile(t, ref.Path)) {
		t.Fatal("repeated drive changed requirement fact/material")
	}
	reopened, err := testDependencies().Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	again, err := reopened.Drive()
	if err != nil {
		t.Fatal(err)
	}
	if again.Revision != first.Revision || !bytes.Equal(body, readWorkerFile(t, ref.Path)) {
		t.Fatal("reopened drive changed issued context")
	}
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(validationDocument+"\nchanged on disk"), 0600); err != nil {
		t.Fatal(err)
	}
	again, err = reopened.Drive()
	if err != nil {
		t.Fatal(err)
	}
	if again.Validation.Document.Content != validationDocument || !bytes.Equal(body, readWorkerFile(t, ref.Path)) {
		t.Fatal("later disk content replaced confirmed material")
	}
}

func TestWorkerMaterialRejectsUnconfirmedFirstDriveContent(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	f, root := workerMaterialFacade(t)
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(validationDocument+"\nchanged before drive"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Drive(); err == nil {
		t.Fatal("different file bytes became confirmed requirement")
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.State.Validation != nil {
		t.Fatal("failed registration froze different document")
	}
}

func readWorkerFile(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestWorkerNativeResultUsesOriginalDigestAndReplay(t *testing.T) {
	requireEndToEnd(t)
	for _, boundary := range []string{"normal", "reopen", "replacement"} {
		t.Run(boundary, func(t *testing.T) {
			f, root, material := hostWorkerFacade(t, messageParent)
			operation, err := fixtureExecution(t, f, material.ActionID)
			if err != nil {
				t.Fatal(err)
			}
			reference := codexWorkerSource(t, operation, messageChild, messageTurn)
			recordedHostWorker(t, f, operation, reference)
			services := hostWorkerServices(f)
			services.Observed = nil
			if _, err := workertest.Tool(operation.Directory, "submit", reference.Session, json.RawMessage(`{"findings":[]}`), services); err != nil {
				t.Fatal(err)
			}
			kind, cause := "task_complete", workflow.ExecutionCompleted
			if boundary == "replacement" {
				kind, cause = "turn_aborted", workflow.ExecutionInterrupted
			}
			appendHostWorkerRecord(t, reference.Transcript, "event_msg", map[string]any{"type": kind, "turn_id": messageTurn})
			source, err := harness.HostWorkerResultSource(operation.Directory, services)
			if err != nil {
				t.Fatal(err)
			}
			verified, err := harness.NativeWorkerResultEvidence(operation.Provider, operation.Directory, source, services)
			if err != nil {
				t.Fatal(err)
			}
			ended := fixtureExecutionFact(t, f, operation, workflow.ExecutionEnded, cause, "original-ended")
			if boundary == "replacement" {
				if _, err := f.engine.Submit(ended, runstate.Observation{}); err != nil {
					t.Fatal(err)
				}
				next, err := fixtureExecution(t, f, material.ActionID)
				if err != nil || next.Ref == operation.Ref || next.Ref.AttemptID != operation.Ref.AttemptID {
					t.Fatal("replacement did not retain original duty", err)
				}
			}
			if boundary == "reopen" {
				f, err = f.dependencies.Open(root, f.runID)
				if err != nil {
					t.Fatal(err)
				}
			}
			verify := func(provider, directory string, value map[string]any) (worker.ResultSource, error) {
				return harness.NativeWorkerResultEvidence(provider, directory, value, hostWorkerServices(f))
			}
			accepted, run, err := f.SubmitWorkerResult("original-native-result", material, operation.Directory, source, verify)
			if err != nil {
				t.Fatal(err)
			}
			if boundary != "replacement" {
				run = recordedHostWorker(t, f, operation, reference).Run
			}
			snapshot, err := f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			original, exists := snapshot.State.WorkerSubmission(operation.Ref, verified.Digest, verified.SourceResult)
			if !exists || original.PayloadDigest != verified.Digest || original.Execution != operation.Ref {
				t.Fatal("original native payload or exact execution identity was rewritten")
			}
			if boundary == "replacement" {
				if len(snapshot.State.ObsoleteResults[material.ActionID]) != 1 || len(run.ReviewVerifications) != 0 {
					t.Fatal("retired result acquired current review authority", accepted)
				}
			} else if len(run.ReviewVerifications) != 1 || len(snapshot.State.ReviewSeries.ProductReview.RawCandidates) != 0 {
				t.Fatal("native completion bypassed independent verification")
			}
			before := readWorkerFile(t, filepath.Join(f.stateDir, "state.json"))
			for range 2 {
				f, err = f.dependencies.Open(root, f.runID)
				if err != nil {
					t.Fatal(err)
				}
				replay, _, err := f.SubmitWorkerResult("original-native-result", material, operation.Directory, source, verify)
				if err != nil || !reflect.DeepEqual(replay, accepted) || !bytes.Equal(before, readWorkerFile(t, filepath.Join(f.stateDir, "state.json"))) {
					t.Fatal("original result replay changed acceptance or state", err)
				}
			}
			if boundary == "replacement" {
				return
			}
			duplicate, _, err := f.SubmitWorkerResult("same-native-payload", material, operation.Directory, source, verify)
			if err != nil || duplicate.Status != "DUPLICATE" {
				t.Fatal("same original payload was not idempotent", duplicate, err)
			}
			duplicateBytes := readWorkerFile(t, filepath.Join(f.stateDir, "state.json"))
			replay, _, err := f.SubmitWorkerResult("same-native-payload", material, operation.Directory, source, verify)
			if err != nil || !reflect.DeepEqual(replay, duplicate) || !bytes.Equal(duplicateBytes, readWorkerFile(t, filepath.Join(f.stateDir, "state.json"))) {
				t.Fatal("duplicate event replay changed its receipt", err)
			}
			var evidence []string
			for _, check := range review.RequiredVerificationChecks() {
				evidence = append(evidence, "Independently checked "+check+" against the fixture's original material, requirement and native call proof")
			}
			candidate, err := f.PrepareControl(ControlInput{ReviewVerification: &ReviewVerificationInput{Digest: run.ReviewVerifications[0].Digest, Verification: evidence}})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := submitControlWithHost(t, f, candidate); err != nil {
				t.Fatal(err)
			}
			snapshot, err = f.engine.Load()
			if err != nil || snapshot.State.Results[material.ActionID].PayloadDigest != verified.Digest || len(snapshot.State.ReviewSeries.ProductReview.RawCandidates) != 1 {
				t.Fatal("independent verification lost the original result or duplicated its candidate", err)
			}
		})
	}
}

func TestWorkerIntakeWaitsForResetConfirmation(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	f, _ := workerMaterialFacade(t)
	event := testkit.RequestEvent("request-reset", workflow.ControlReset, workflow.AskOption{ID: "proceed", Label: "Reset with preview"})
	_, run, err := submitDirectUser(t, f, event)
	if err != nil {
		t.Fatal(err)
	}
	ask := run.PendingAsks[0]
	snap, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	pending := snap.State.PendingAsks[ask.RequestID]
	token, err := f.Freshness(ask.RequestID)
	if err != nil {
		t.Fatal(err)
	}
	decide := workflow.Event{ID: "decide-reset", Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: token, Choice: "proceed", Reset: &workflow.ResetDecision{PreviewDigest: pending.Reset.Digest, Reason: "reset before first drive"}}}
	if _, _, err := submitDirectUser(t, f, decide); err != nil {
		t.Fatal(err)
	}
	shown, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if shown.Next.Kind != "ASK" {
		t.Fatal("reset confirmation ask was not projected")
	}
	first, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first.Next, shown.Next) || len(first.WorkerMaterials) != 0 || first.Validation != nil {
		t.Fatal("automatic intake crossed the reset confirmation boundary")
	}
	before := readWorkerFile(t, filepath.Join(f.stateDir, "state.json"))
	if _, err := f.Drive(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, readWorkerFile(t, filepath.Join(f.stateDir, "state.json"))) {
		t.Fatal("waiting drive created a second confirmation fact")
	}
	reopened, err := testDependencies().Open(f.root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Drive(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, readWorkerFile(t, filepath.Join(f.stateDir, "state.json"))) {
		t.Fatal("reopened intake crossed pending reset confirmation")
	}
}

func TestRequirementChangeBeforeFirstDrivePreservesConfirmationBarrier(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	f, root := workerMaterialFacade(t)
	document := validationDocument + "\n"
	sum := sha256.Sum256([]byte(document))
	pkg := workflow.RequirementDecisionPackage{CandidateRevision: hex.EncodeToString(sum[:]), DeltaDigest: "sha256:document-formatting", ImpactDigest: "sha256:unchanged-command", Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved}
	event, err := workflow.NewRequirementRequestEvent("document-confirmation", pkg, workflow.AskOption{ID: "proceed", Label: "Confirm complete document"}, workflow.AskOption{ID: "abort", Label: "Keep requirement"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := submitDirectUser(t, f, event); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	if run.PendingRequirementAsk == nil || run.PendingRequirementAsk.RequestID != string(event.ID) || run.Next.Kind != "ASK" {
		t.Fatalf("unconfirmed document lost its human boundary: %+v", run.Next)
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !snapshot.State.RequirementBarrierActive() || snapshot.State.Validation != nil || len(snapshot.State.PendingActions()) != 0 {
		t.Fatal("unconfirmed document acquired inventory or dispatch authority")
	}
	for _, record := range snapshot.State.Events {
		if record.Acceptance.Kind == string(workflow.KindOperatorObservation) {
			t.Fatal("automatic requirement observation crossed the confirmation barrier")
		}
	}
}

func TestStartWorkerMaterialCarriesActualCommittedBaseline(t *testing.T) {
	f, root := workerMaterialFacade(t)
	run, err := f.Drive()
	if err != nil || run.BaseSnapshot == "" || len(run.WorkerMaterials) == 0 {
		t.Fatalf("issued baseline material = %v, %v", run, err)
	}
	original := map[string][]byte{}
	for _, ref := range run.WorkerMaterials {
		body, err := os.ReadFile(ref.Path)
		if err != nil {
			t.Fatal(err)
		}
		var material worker.Material
		if err := json.Unmarshal(body, &material); err != nil {
			t.Fatal(err)
		}
		if material.Input.BaseSnapshot != run.BaseSnapshot || !strings.Contains(material.Prompt, run.BaseSnapshot) || !strings.Contains(material.Prompt, "基准不含未提交改动") {
			t.Fatalf("material lost the actual baseline: input=%q prompt=%s", material.Input.BaseSnapshot, material.Prompt)
		}
		original[ref.Path] = body
	}
	reopened, err := testDependencies().Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Drive(); err != nil {
		t.Fatal(err)
	}
	for path, before := range original {
		if after := readWorkerFile(t, path); !bytes.Equal(before, after) {
			t.Fatal("recovery changed the issued baseline material")
		}
	}
}

func TestWorkerMaterialProjectionUsesVerifiedAttemptReference(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	action, _ := d.action("engine.qa.design.v6")
	operation, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	ref := operation.Material
	state := driverState(t, d)
	attempt, ok := state.AttemptForAction(action)
	if !ok || attempt.Material == nil || *attempt.Material != ref {
		t.Fatal("attempt lacks its original material reference")
	}
	originals, err := d.f.originalWorkerMaterials()
	if err != nil {
		t.Fatal(err)
	}
	if _, known := originals[ref]; !known {
		t.Fatal("original material was not verified")
	}
	inputs := state.WorkerInputs(d.f.definition)
	wrong := ref
	wrong.ReadOnly = !ref.ReadOnly
	attempt.Material = &wrong
	state.Attempts[attempt.ID] = attempt
	if _, err := d.f.workerMaterialsFrom(state, inputs, false, originals); err == nil || !strings.Contains(err.Error(), "worker material identity differs from its issued reference") {
		t.Fatalf("material with a different reference identity was admitted: %v", err)
	}
	attempt.Material = &ref
	state.Attempts[attempt.ID] = attempt

	if err := os.Remove(ref.Path); err != nil {
		t.Fatal(err)
	}
	projected, err := d.f.workerMaterialsFrom(state, inputs, false, originals)
	if err != nil || projected[action] != ref {
		t.Errorf("projection lost its already verified original: %v", err)
	}
	if _, err := d.f.Show(); !os.IsNotExist(err) {
		t.Fatalf("a new projection did not reject the missing original: %v", err)
	}
	changed := []byte("changed material")
	if err := os.WriteFile(ref.Path, changed, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.f.Show(); err == nil || !strings.Contains(err.Error(), "worker material proof differs") {
		t.Fatalf("a new projection did not reject the changed original: %v", err)
	}
	input, current := state.WorkerInput(action, d.f.definition)
	if !current {
		t.Fatal("attempt has no original worker input")
	}
	if rendered, err := d.f.workerMaterialFrom(state, input, false, originals); err != nil || rendered != ref {
		t.Fatalf("publication no longer generates the verified reference: %+v, %v", rendered, err)
	}
	if published, err := d.f.workerMaterialFrom(state, input, true, originals); err != nil || published != ref {
		t.Fatalf("publication did not reuse the verified reference: %v", err)
	}
	if body := readWorkerFile(t, ref.Path); !bytes.Equal(body, changed) {
		t.Fatal("using a verified original rewrote the material file")
	}
}

func TestFrozenWorkerPromptsSurviveCurrentRoleEdits(t *testing.T) {
	for _, operation := range []string{"refresh", "claim", "fresh"} {
		t.Run(operation, func(t *testing.T) {
			f, root := workerMaterialFacade(t)
			role := filepath.Join(f.admission.Target, "prompts", "actions", "product-review.md")
			var original workflow.WorkerMaterial
			var issued worker.Material
			var raw []byte
			if operation != "fresh" {
				run, err := f.Drive()
				if err != nil || len(run.WorkerMaterials) != 1 {
					t.Fatalf("initial material: %v, %v", run.WorkerMaterials, err)
				}
				for _, ref := range run.WorkerMaterials {
					original = ref
				}
				raw = readWorkerFile(t, original.Path)
				issued, err = readWorkerMaterial(original)
				if err != nil {
					t.Fatal(err)
				}
				snapshot, err := f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				if attempt, ok := snapshot.State.AttemptForAction(original.ActionID); !ok || attempt.Material != nil {
					t.Fatal("fixture requires a prepared and unclaimed original")
				}
			}
			if err := os.WriteFile(role, []byte("---\ndescription: [invalid\n---\nEdited role\n"), 0600); err != nil {
				t.Fatal(err)
			}
			switch operation {
			case "refresh":
				home, err := os.UserHomeDir()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := settings.EditConfiguration(root, home, "project", "工作", nil, func(value *settings.Configuration) error {
					value.Execution = map[string]settings.ExecutionChoice{"product-review": {Model: "updated-model"}}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				run, err := f.Drive()
				if err != nil {
					t.Fatal("refresh read the edited role instead of the same attempt's original", err)
				}
				ref := run.WorkerMaterials[original.ActionID]
				current, err := readWorkerMaterial(ref)
				if err != nil || ref.AttemptID != original.AttemptID || ref.Digest == original.Digest || current.Input.Execution.Model != "updated-model" || current.Prompt != issued.Prompt {
					t.Fatalf("refresh lost the original role or the updated current input: %+v, %v", ref, err)
				}
			case "claim":
				claimed, err := fixtureExecution(t, f, original.ActionID)
				if err != nil || claimed.Material != original {
					t.Fatalf("claim did not reuse the exact original material: %+v, %v", claimed.Material, err)
				}
			case "fresh":
				if _, err := f.Drive(); err == nil || !strings.Contains(err.Error(), filepath.Base(role)+": frontmatter") {
					t.Fatalf("new attempt skipped its current role source: %v", err)
				}
				const currentRole = "Newly issued product review role"
				if err := os.WriteFile(role, []byte(currentRole), 0600); err != nil {
					t.Fatal(err)
				}
				run, err := f.Drive()
				if err != nil || len(run.WorkerMaterials) != 1 {
					t.Fatalf("new material: %v, %v", run.WorkerMaterials, err)
				}
				for _, ref := range run.WorkerMaterials {
					material, err := readWorkerMaterial(ref)
					if err != nil || !strings.Contains(material.Prompt, currentRole) {
						t.Fatal("new material lacked the current valid role", err)
					}
				}
			}
			if raw != nil && !bytes.Equal(raw, readWorkerFile(t, original.Path)) {
				t.Fatal("resolving the current input changed the original material bytes")
			}
		})
	}
}

func TestWorkerMaterialProjectionSkipsUnneededHistory(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	design, _ := d.action("engine.qa.design.v6")
	inputs := driverState(t, d).WorkerInputs(d.f.definition)
	want := map[string]workflow.WorkerMaterial{}
	for _, action := range workerActionOrder(inputs) {
		operation, err := fixtureExecution(t, d.f, action)
		if err != nil {
			t.Fatal(err)
		}
		want[action] = operation.Material
	}
	state := driverState(t, d)
	if len(want) == 0 || len(want) != len(state.WorkerInputs(d.f.definition)) {
		t.Fatal("fixture lost its current worker inputs")
	}
	for action, ref := range want {
		if attempt, ok := state.AttemptForAction(action); !ok || attempt.Material == nil || *attempt.Material != ref {
			t.Fatal("fixture did not bind the exact current material")
		}
	}
	originals, err := d.f.originalWorkerMaterials()
	if err != nil {
		t.Fatal(err)
	}
	var prior workflow.WorkerMaterial
	for ref := range originals {
		if _, needed := want[ref.ActionID]; !needed {
			prior = ref
			break
		}
	}
	if prior == (workflow.WorkerMaterial{}) {
		t.Fatal("fixture has no original material from an earlier action")
	}
	markRead := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("proof fails if an unrelated package is read"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	markRead(prior.Path)
	t.Run("bound", func(t *testing.T) {
		for _, entry := range []func() (Run, error){d.f.Show, d.f.Drive} {
			run, err := entry()
			if err != nil || !reflect.DeepEqual(run.WorkerMaterials, want) {
				t.Errorf("bound action did not project its exact original: %+v, %v", run.WorkerMaterials, err)
			}
		}
		path := want[design].Path
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if _, err := d.f.Show(); !os.IsNotExist(err) {
			t.Fatalf("missing current package did not fail projection: %v", err)
		}
		markRead(path)
		if _, err := d.f.Show(); err == nil || !strings.Contains(err.Error(), "worker material proof differs") {
			t.Fatalf("damaged current package did not fail projection: %v", err)
		}
	})
	t.Run("no pending input", func(t *testing.T) {
		f, _ := workerMaterialFacade(t)
		idle, err := f.engine.Load()
		if err != nil || len(idle.State.WorkerInputs(f.definition)) != 0 {
			t.Fatalf("fixture not waiting before issuance: %v", err)
		}
		markRead(filepath.Join(f.stateDir, "materials", filepath.Base(prior.Path)))
		if run, err := f.Show(); err != nil || len(run.WorkerMaterials) != 0 {
			t.Fatalf("idle view inspected an unused package: %+v, %v", run.WorkerMaterials, err)
		}
	})
}
