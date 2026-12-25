package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

func TestWorkerGateUsesExactClaimsFromTheProvidedState(t *testing.T) {
	t.Parallel()
	input := workflow.WorkerInput{RunID: "run", Handler: definition.HandlerGate, Pending: workflow.PendingAction{Task: workflow.TaskKey{Node: "validation", Step: "gate", Scope: "quality"}}, Validation: &workflow.ValidationInput{Gate: &workflow.GateInput{Gate: "quality"}}}
	first := workflow.WorkerMaterial{AttemptID: "first", Path: "claimed"}
	preview := workflow.WorkerMaterial{AttemptID: "second", Path: "preview"}
	claimed := workflow.WorkerMaterial{AttemptID: "second", Path: "different-original"}
	state := &workflow.State{Attempts: map[string]workflow.Attempt{"first": {Material: &first}, "second": {Material: &claimed}}}
	material := func(body string) worker.Material {
		return worker.Material{Input: input, Prompts: prompts.PromptCatalog{Gates: []prompts.PromptDefinition{{ID: "quality", Content: body}}}}
	}
	materials := map[workflow.WorkerMaterial]worker.Material{first: material("entered body"), preview: material("preview body")}
	currentFailure := errors.New("current gate directory cannot be read")
	readCatalog := func() (prompts.PromptCatalog, error) { return prompts.PromptCatalog{}, currentFailure }
	source, err := selectWorkerGate(state, input, materials, readCatalog)
	if err != nil || source.Content != "entered body" {
		t.Fatal("an unclaimed preview replaced the exact claimed gate source", source, err)
	}
	materials[claimed] = material("conflicting body")
	if _, err := selectWorkerGate(state, input, materials, readCatalog); err == nil || !strings.Contains(err.Error(), "conflicting claimed gate sources") {
		t.Fatal("conflicting claims in the same state were not reported", err)
	}
	if _, err := selectWorkerGate(&workflow.State{}, input, materials, readCatalog); !errors.Is(err, currentFailure) {
		t.Fatal("an unclaimed gate did not require the current directory", err)
	}
}

func TestGateAdmissionSerializesSourcePublicationThroughClaim(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	d := gateWorkerDriver(t)
	action, _ := d.gateAction("quality")
	user, project := settings.GateDirs(d.f.root, home)
	writeGateBody(t, project, "quality", "body at entry")
	entered := make(chan struct{})
	resume := make(chan struct{})
	installGateClaimFault(t, d, func(point persistence.FaultPoint) error {
		if point != persistence.FaultIntentBefore {
			return nil
		}
		snapshot, err := d.f.engine.Load()
		if err != nil {
			return err
		}
		attempt, ok := snapshot.State.AttemptForAction(action)
		if !ok {
			return nil
		}
		ref, ok := snapshot.State.ExecutionRef(attempt.Task)
		if !ok {
			return nil
		}
		if _, err := os.Stat(filepath.Join(ExecutionDirectory(d.run.WorkerMaterials[action], ref), "native-request.json")); os.IsNotExist(err) {
			return nil
		} else if err != nil {
			return err
		}
		close(entered)
		<-resume
		return nil
	})
	type claimResult struct {
		operation *workflow.ExecutionOperation
		err       error
	}
	claimed := make(chan claimResult, 1)
	go func() {
		operation, err := d.f.prepareExecution(t.Context(), action, Session{Provider: d.host(), Parent: "fixture-controller", ReceiveOperations: func() bool { return true }})
		claimed <- claimResult{operation, err}
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("claim did not reach original Store publication")
	}
	packageLock, err := prompts.PackageGateLockPath(d.f.admission.Target)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{packageLock, filepath.Join(user, ".edit.lock"), filepath.Join(project, ".edit.lock")} {
		unlock, err := coordination.AcquirePath(path, "gate publication check")
		if err == nil {
			unlock()
			t.Errorf("claim does not hold source lock: %s", path)
		} else {
			var held *coordination.LockHeldError
			if !errors.As(err, &held) {
				t.Error(err)
			}
		}
	}
	started := make(chan struct{})
	published := make(chan error, 1)
	go func() {
		close(started)
		unlock, err := prompts.LockGateFiles(d.f.admission.Target, d.f.root, home)
		if err == nil {
			err = writeFileAtomic(filepath.Join(project, "quality.md"), []byte("body saved after entry"), 0600)
			unlock()
		}
		published <- err
	}()
	<-started
	select {
	case err := <-published:
		t.Errorf("source publication crossed original claim window: %v", err)
	default:
	}
	close(resume)
	result := <-claimed
	if result.err != nil || result.operation == nil {
		t.Fatal("original claim failed", result.err)
	}
	select {
	case err := <-published:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("source writer did not finish after claim")
	}
	d.reopen()
	value, err := readWorkerMaterial(result.operation.Material)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := gateCatalog(d.f.admission.Target, d.f.root)
	if err != nil {
		t.Fatal(err)
	}
	state := driverState(t, d)
	current, ok := state.WorkerInput(action, d.f.definition)
	if !ok {
		t.Fatal("original claimed input was lost")
	}
	materials, err := d.f.originalWorkerMaterials()
	if err != nil {
		t.Fatal(err)
	}
	gate, err := selectWorkerGate(state, current, materials, func() (prompts.PromptCatalog, error) {
		return catalog, nil
	})
	latest, _ := catalog.Gate("quality")
	if err != nil || !reflect.DeepEqual(gate, materialGate(value)) || gate.Content != "body at entry" || latest.Content != "body saved after entry" {
		t.Fatal("claim or later source publication lost original body", gate, latest, err)
	}
}

func TestGateAdmissionRejectsSupersededUnclaimedMaterial(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	d := gateWorkerDriver(t)
	action, _ := d.gateAction("quality")
	preview := d.run.WorkerMaterials[action]
	original := readWorkerFile(t, preview.Path)
	_, project := settings.GateDirs(d.f.root, home)
	binding := d.f.dependencies.NativeExecutionBinding
	published := false
	incomplete := true
	d.f.dependencies.NativeExecutionBinding = func(provider string, values settings.Values) (map[string]any, error) {
		if !published {
			unlock, err := prompts.LockGateFiles(d.f.admission.Target, d.f.root, home)
			if err != nil {
				return nil, err
			}
			body := []byte("body saved before admission")
			if incomplete {
				body = nil
			}
			err = writeFileAtomic(filepath.Join(project, "quality.md"), body, 0600)
			unlock()
			if err != nil {
				return nil, err
			}
			published = true
		}
		if binding != nil {
			return binding(provider, values)
		}
		return nil, nil
	}
	if _, err := fixtureExecution(t, d.f, action); !published || err == nil || !strings.Contains(err.Error(), "content is empty") {
		t.Fatal("first claim accepted an unreadable gate body saved after preview", err)
	}
	state := driverState(t, d)
	attempt, ok := state.AttemptForAction(action)
	if !ok || attempt.Material != nil {
		t.Fatal("rejected claim bound its unclaimed preview", attempt.Material)
	}
	view, err := d.f.Show()
	if _, projected := view.WorkerMaterials[action]; err != nil || projected {
		t.Fatal("reading the run either failed or exposed its superseded preview", err)
	}
	if err := os.Remove(filepath.Join(project, "quality.md")); err != nil {
		t.Fatal(err)
	}
	incomplete, published = false, false
	claimed := claimGateWorker(t, d, preview)
	value, err := readWorkerMaterial(claimed)
	if !published || err != nil || claimed == preview || materialGate(value).Content != "body saved before admission" {
		t.Fatal("claim used superseded unclaimed source", err)
	}
	if !bytes.Equal(original, readWorkerFile(t, preview.Path)) {
		t.Fatal("claim rewrote original preview evidence")
	}
}

func installGateClaimFault(t *testing.T, d *validationDriver, inject func(persistence.FaultPoint) error) {
	t.Helper()
	f := d.f
	store, err := persistence.NewStore(f.stateDir, runPersistenceConfig(persistence.Config{PackageDigest: f.envelope.PackageDigest, DefinitionSource: f.envelope.DefinitionSource, InstalledTargetIdentity: f.envelope.InstalledTargetIdentity, AcquireAdmission: f.admission.acquire, FaultInjector: inject}))
	if err != nil {
		t.Fatal(err)
	}
	configuration := workflow.Config{}
	configuration.Definition, configuration.Registry = f.definition, definition.WorkflowRegistry()
	configuration.NativeRoot, configuration.Capacity = f.root, storedRunCapacity(t, f)
	engine, err := runstate.New(store, configuration, f.dependencies.runSources(f.root, f.admission, f.runtimeFiles))
	if err != nil {
		t.Fatal(err)
	}
	f.store, f.engine = store, engine
}

func writeGateBody(t *testing.T, directory, id, body string) {
	t.Helper()
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, id+".md"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func claimGateWorker(t *testing.T, d *validationDriver, material workflow.WorkerMaterial) workflow.WorkerMaterial {
	t.Helper()
	operation, err := fixtureExecution(t, d.f, material.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	invocation, err := d.f.readNativeWorkerInvocation(operation.Directory)
	if err != nil || *invocation.binding.WorkerMaterial != operation.Material || !bytes.Equal(readWorkerFile(t, filepath.Join(operation.Directory, "native-request.json")), operation.Request) {
		t.Fatal("claim changed its original material or signed request", err)
	}
	d.receipt(material.ActionID)
	return operation.Material
}

func submitGatePass(t *testing.T, d *validationDriver, ref workflow.WorkerMaterial) {
	t.Helper()
	value, err := readWorkerMaterial(ref)
	if err != nil {
		t.Fatal(err)
	}
	answer := worker.Gate{Findings: []worker.Finding{}}
	for range value.Input.RequirementPoints {
		answer.Requirements = append(answer.Requirements, worker.RequirementDecision{Status: "PASS", Evidence: "Inspected the confirmed candidate against this node's original gate body"})
	}
	body, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + digestOf(string(body))
	operation, err := fixtureExecution(t, d.f, ref.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	directory := operation.Directory
	invocation, err := d.f.readNativeWorkerInvocation(directory)
	if err != nil || *invocation.binding.WorkerMaterial != ref {
		t.Fatal("native answer is not bound to the claimed material", err)
	}
	source := map[string]any{"identity": ref.ActionID, "digest": digest}
	verify := func(provider, path string, actual map[string]any) (worker.ResultSource, error) {
		if provider != invocation.provider || path != directory || !reflect.DeepEqual(actual, source) {
			t.Fatal("native verifier received another invocation or source")
		}
		return worker.ResultSource{Answer: body, Digest: digest, Identity: ref.ActionID}, nil
	}
	eventID := d.eventID()
	ended := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID()))
	accepted, run, _, err := d.f.submitWorkerResult(eventID, ref, directory, source, verify, *ended.Execution)
	if err != nil || accepted.Status != "ACCEPTED" {
		t.Fatal("native gate result was not accepted", accepted, err)
	}
	d.run = run
	result := driverState(t, d).Results[ref.ActionID]
	if result.Validation == nil || result.Validation.Binding != value.Input.Validation.Binding || result.PayloadDigest != digest {
		t.Fatal("gate result lost its actual material binding or source bytes")
	}
	d.reopen()
	before := readWorkerFile(t, filepath.Join(d.f.stateDir, "state.json"))
	replayed, run, err := d.f.SubmitWorkerResult(eventID, ref, directory, source, verify)
	if err != nil || !reflect.DeepEqual(replayed, accepted) || !bytes.Equal(before, readWorkerFile(t, filepath.Join(d.f.stateDir, "state.json"))) {
		t.Fatal("native gate replay changed acceptance or authoritative state", err)
	}
	d.run = run
}

func TestGateNodeRetryRetainsBodyAndCurrentFeedback(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, layer := range []string{"package", "user", "project"} {
		for _, outcome := range []string{"runtime-error", "invalid-result"} {
			t.Run(layer+"/"+outcome, func(t *testing.T) {
				home := t.TempDir()
				t.Setenv("HOME", home)
				t.Setenv("USERPROFILE", home)
				d := gateWorkerDriver(t)
				action, input := d.gateAction("quality")
				userDir, projectDir := settings.GateDirs(d.f.root, home)
				directory := filepath.Join(d.f.admission.Target, "gates")
				if layer == "user" {
					directory = userDir
				} else if layer == "project" {
					directory = projectDir
				}
				body := "# Gate 原文\n\n  exact spaces  \n[门职责]\nnot a delimiter"
				writeGateBody(t, directory, "quality", body)
				original := claimGateWorker(t, d, d.run.WorkerMaterials[action])
				originalBytes := readWorkerFile(t, original.Path)
				value, err := readWorkerMaterial(original)
				if err != nil || !strings.Contains(value.Prompt, "[门职责]\n"+body) {
					t.Fatal("fixture did not enter the node with the saved exact body", err)
				}
				if materialGate(value) == nil || materialGate(value).Content != body || materialGate(value).Layer != layer || materialGate(value).Path != filepath.Join(directory, "quality.md") {
					t.Fatal("immutable material lost the exact gate body/source", materialGate(value))
				}
				writeGateBody(t, directory, "quality", "# Gate\n\nFUTURE-BODY\n")
				if layer != "project" {
					writeGateBody(t, projectDir, "quality", "# Gate\n\nHIGHER-PRIORITY-FUTURE-BODY\n")
				}
				feedback := "gate tool failed while inspecting the current candidate"
				var failure workflow.Event
				if outcome == "runtime-error" {
					failure = workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: action, Provider: d.host(), Outcome: workflow.OutcomeRuntimeError, FailureClass: "TRANSIENT_ENGINE_ERROR", PayloadDigest: "failed-gate", InterruptionReason: feedback}}
				} else {
					failure, err = worker.InvalidResult(value.Input, d.eventID(), "invalid-gate", feedback)
					if err != nil {
						t.Fatal(err)
					}
				}
				accepted := d.submit(failure)
				before := readWorkerFile(t, filepath.Join(d.f.stateDir, "state.json"))
				if replayed := d.submit(failure); !reflect.DeepEqual(replayed, accepted) || !bytes.Equal(before, readWorkerFile(t, filepath.Join(d.f.stateDir, "state.json"))) {
					t.Fatal("duplicate failure changed the node or retry accounting")
				}
				if outcome == "invalid-result" {
					d.reopen()
				}
				d.drive()
				retry, next := d.gateAction("quality")
				if retry == action || next.Binding != input.Binding || next.Interruption == nil || !strings.Contains(next.Interruption.Detail, feedback) && next.Interruption.InterruptionReason != feedback {
					t.Fatal("fixture did not retry the same node with current feedback", next)
				}
				if _, err := fixtureExecution(t, d.f, original.ActionID); err == nil {
					t.Fatal("retaining the node's body admitted its ended action/attempt")
				}
				invocationRef, err := fixtureExecution(t, d.f, d.run.WorkerMaterials[retry].ActionID)
				ref := invocationRef.Material
				if err != nil {
					t.Fatal(err)
				}
				current, err := readWorkerMaterial(ref)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(current.Prompt, "[门职责]\n"+body) || strings.Contains(current.Prompt, "FUTURE-BODY") || !reflect.DeepEqual(materialGate(current), materialGate(value)) {
					t.Fatalf("same entered node changed its gate body on retry:\n%s", current.Prompt)
				}
				sections, err := worker.ContextSections(current.Input)
				if err != nil {
					t.Fatal(err)
				}
				feedbackJSON, err := json.Marshal(sections["recovery"])
				if err != nil || !strings.Contains(string(feedbackJSON), feedback) || current.Input.Pending.ActionID != retry || current.Input.Pending.AttemptID == original.AttemptID || current.Input.Validation.Binding != input.Binding {
					t.Fatalf("retry context or identity differs: recovery=%s, err=%v", feedbackJSON, err)
				}
				d.reopen()
				invocationRepeated, err := fixtureExecution(t, d.f, ref.ActionID)
				repeated := invocationRepeated.Material
				if err != nil || repeated != ref || !bytes.Equal(originalBytes, readWorkerFile(t, original.Path)) {
					t.Fatal("reopening or repeating changed immutable node materials", err)
				}
				claimed := claimGateWorker(t, d, ref)
				if claimed != ref {
					t.Fatal("retry prelaunch admission changed the current material")
				}
				writeGateBody(t, projectDir, "quality", "edited again before submitting the retry")
				submitGatePass(t, d, ref)
			})
		}
	}
}

func TestGateNodesEnterIndependentlyOfMaterialPreviews(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	d := gateDriver(t, "quality", "security")
	dev, input := d.action("engine.development.batch.v6")
	d.business(dev, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implement command"}})
	d.materialize()
	d.materialize()
	d.drive()
	quality, _ := d.gateAction("quality")
	security, _ := d.gateAction("security")
	_, directory := settings.GateDirs(d.f.root, home)
	writeGateBody(t, directory, "quality", "quality preview")
	writeGateBody(t, directory, "security", "security preview")
	refs, _, err := d.f.workerMaterials(driverState(t, d), true)
	if err != nil {
		t.Fatal(err)
	}
	previewRef := refs[quality]
	preview := readWorkerFile(t, previewRef.Path)
	state := readWorkerFile(t, filepath.Join(d.f.stateDir, "state.json"))
	entries, err := os.ReadDir(filepath.Join(d.f.stateDir, "materials"))
	if err != nil {
		t.Fatal(err)
	}
	writeGateBody(t, directory, "quality", "quality at entry")
	shown, err := d.f.Show()
	after, readErr := os.ReadDir(filepath.Join(d.f.stateDir, "materials"))
	if err != nil || readErr != nil || !reflect.DeepEqual(entries, after) || !bytes.Equal(state, readWorkerFile(t, filepath.Join(d.f.stateDir, "state.json"))) || shown.WorkerMaterials[quality].Path != "" {
		t.Fatal("Show wrote or pinned an unclaimed preview", err, readErr)
	}
	unclaimed := refs[quality]
	before := driverState(t, d).ActiveAttempts()[driverState(t, d).PendingActions()[quality].Task]
	if before.Material != nil {
		t.Fatal("preview claimed the gate material")
	}
	writeGateBody(t, directory, "quality", "quality at real entry")
	qref := claimGateWorker(t, d, unclaimed)
	qvalue, err := readWorkerMaterial(qref)
	if err != nil || qref == unclaimed || materialGate(qvalue).Content != "quality at real entry" {
		t.Fatal("unclaimed request prematurely entered the node", err)
	}
	writeGateBody(t, directory, "quality", "future quality")
	writeGateBody(t, directory, "security", "security at real entry")
	d.reopen()
	sref := claimGateWorker(t, d, refs[security])
	svalue, err := readWorkerMaterial(sref)
	if err != nil || materialGate(svalue).Content != "security at real entry" {
		t.Fatal("entering quality froze the independent security node", err)
	}
	writeGateBody(t, directory, "security", "future security")
	d.reopen()
	refs, _, err = d.f.workerMaterials(driverState(t, d), true)
	if err != nil {
		t.Fatal(err)
	}
	for action, want := range map[string]*prompts.PromptDefinition{quality: materialGate(qvalue), security: materialGate(svalue)} {
		value, err := readWorkerMaterial(refs[action])
		if err != nil || !reflect.DeepEqual(materialGate(value), want) || !strings.Contains(value.Prompt, "[门职责]\n"+want.Content) {
			t.Fatal("parallel entered nodes shared or replaced their gate snapshots", action, err)
		}
	}
	if !bytes.Equal(preview, readWorkerFile(t, previewRef.Path)) {
		t.Fatal("entering a node rewrote its preview bytes")
	}
}

func TestGateBodyChangesAtNewValidationWave(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, authorization := range []string{"requirement-redo", "node-continue"} {
		t.Run(authorization, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			d := gateDriver(t, "blackbox", "quality")
			d.reviewReady()
			action, input := d.gateAction("quality")
			_, directory := settings.GateDirs(d.f.root, home)
			writeGateBody(t, directory, "quality", "original wave quality")
			original := claimGateWorker(t, d, d.run.WorkerMaterials[action])
			originalBytes := readWorkerFile(t, original.Path)
			submitGatePass(t, d, original)
			writeGateBody(t, directory, "quality", "new wave quality")
			if authorization == "requirement-redo" {
				priorPlan := driverState(t, d).ReadinessProposal()
				confirmValidationWork(d, action)
				refreshValidationPlan(d, priorPlan)
			} else {
				continueBusinessNode(d, "gate:quality")
				d.completeWorkerTerminations()
			}
			d.drive()
			d.reopen()
			d.drive()
			action, next := d.gateAction("quality")
			if next.Binding.Task == input.Binding.Task || next.Binding.WaveID == input.Binding.WaveID || len(d.run.Validation.Waves) < 2 {
				t.Fatal("fixture did not create a distinct gate instance in the same run")
			}
			ref := claimGateWorker(t, d, d.run.WorkerMaterials[action])
			value, err := readWorkerMaterial(ref)
			if err != nil || materialGate(value).Content != "new wave quality" || !strings.Contains(value.Prompt, "[门职责]\nnew wave quality") || value.Input.Validation.Binding != next.Binding {
				t.Fatal("new gate instance reused the previous wave's body or binding", err)
			}
			if !bytes.Equal(originalBytes, readWorkerFile(t, original.Path)) {
				t.Fatal("new wave changed the original entered node's evidence")
			}
		})
	}
}

func materialGate(m worker.Material) *prompts.PromptDefinition {
	if len(m.Prompts.Gates) != 1 {
		return nil
	}
	return &m.Prompts.Gates[0]
}

func gateWorkerDriver(t *testing.T) *validationDriver {
	t.Helper()
	d := gateDriver(t, "quality")
	dev, input := d.action("engine.development.batch.v6")
	d.business(dev, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implement command"}})
	d.materialize()
	d.materialize()
	d.drive()
	return d
}

func gateDriver(t *testing.T, gates ...string) *validationDriver {
	t.Helper()
	requireEndToEnd(t)
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	return plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), gates...)
}
