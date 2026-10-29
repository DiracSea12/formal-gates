package facade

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

	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

func TestGateAdmissionSerializesSourcePublicationThroughOwner(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	d := gateWorkerDriver(t)
	action, _ := d.gateAction("quality")
	user, project := settings.GateDirs(d.f.root, home)
	writeGateBody(t, project, "quality", "body at entry")
	request, _, directory, ref, err := d.f.WorkerExecutionRequest(d.run.WorkerMaterials[action], "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	release, err := AdmitExecution(directory, request)
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{filepath.Join(d.f.admission.Target, ".gates", "gate-edit.lock"), filepath.Join(user, ".edit.lock"), filepath.Join(project, ".edit.lock")}
	for _, path := range paths {
		unlock, err := coordination.AcquirePath(path, "gate publication check")
		if err == nil {
			unlock()
			t.Errorf("gate admission does not hold source lock through owner publication: %s", path)
		} else {
			var held *coordination.LockHeldError
			if !errors.As(err, &held) {
				release()
				t.Fatal(err)
			}
		}
	}
	started := make(chan struct{})
	published := make(chan error, 1)
	go func() {
		close(started)
		unlock, err := prompts.LockGateFiles(d.f.admission.Target, d.f.root, home)
		if err != nil {
			published <- err
			return
		}
		err = writeFileAtomic(filepath.Join(project, "quality.md"), []byte("body saved after entry"), 0600)
		unlock()
		published <- err
	}()
	<-started
	select {
	case err := <-published:
		release()
		t.Fatalf("source publication completed inside native entry window: %v", err)
	default:
	}
	owner, err := os.OpenFile(filepath.Join(directory, "owner"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		err = owner.Close()
	}
	release()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-published:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("source writer did not finish after owner publication released its window")
	}
	d.reopen()
	value, err := readWorkerMaterial(ref)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := gateCatalog(d.f.admission.Target, d.f.root)
	if err != nil {
		t.Fatal(err)
	}
	current, _, err := driverState(t, d).WorkerExecutionIdentity(ref.ActionID, ref.AttemptID, "", d.f.definition)
	if err != nil {
		t.Fatal(err)
	}
	materials, err := d.f.originalWorkerMaterials()
	if err != nil {
		t.Fatal(err)
	}
	gate, err := d.f.workerGate(current, catalog, materials)
	latest, _ := catalog.Gate("quality")
	if err != nil || !reflect.DeepEqual(gate, *materialGate(value)) || gate.Content != "body at entry" || latest.Content != "body saved after entry" {
		t.Fatal("entered body or subsequent published source was lost", gate, latest, err)
	}
}

func TestGateAdmissionRejectsSupersededUnclaimedMaterial(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	d := gateWorkerDriver(t)
	action, _ := d.gateAction("quality")
	request, _, directory, ref, err := d.f.WorkerExecutionRequest(d.run.WorkerMaterials[action], "")
	if err != nil {
		t.Fatal(err)
	}
	_, project := settings.GateDirs(d.f.root, home)
	func() {
		unlock, err := prompts.LockGateFiles(d.f.admission.Target, d.f.root, home)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		writeGateBody(t, project, "quality", "body saved before admission")
	}()
	if release, err := AdmitExecution(directory, request); err == nil {
		release()
		t.Fatal("unclaimed obsolete material was admitted")
	}
	claimed := claimGateWorker(t, d, ref)
	value, err := readWorkerMaterial(claimed)
	if err != nil || materialGate(value).Content != "body saved before admission" {
		t.Fatal("entry did not refresh to the previously published source", err)
	}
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

func claimGateWorker(t *testing.T, d *validationDriver, material WorkerMaterial) WorkerMaterial {
	t.Helper()
	request, _, directory, ref, err := d.f.WorkerExecutionRequest(material, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	release, err := AdmitExecution(directory, request)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := os.OpenFile(filepath.Join(directory, "owner"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		err = owner.Close()
	}
	release()
	if err != nil {
		t.Fatal(err)
	}
	invocation, err := readNativeWorkerInvocation(d.f.root, d.f.runID, directory)
	if err != nil || *invocation.binding.WorkerMaterial != ref || !jsonValuesEqual(invocation.request, request) {
		t.Fatal("claim did not preserve the admitted material and request", err)
	}
	d.receipt(ref.ActionID)
	start, err := protocol.NewLifecycleEventEvent(d.eventID(), d.host(), ref.ActionID, protocol.LifecycleStart)
	if err != nil {
		t.Fatal(err)
	}
	d.submit(start)
	return ref
}

func submitGatePass(t *testing.T, d *validationDriver, ref WorkerMaterial) {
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
	directory := WorkerExecutionDirectory(ref, "")
	invocation, err := readNativeWorkerInvocation(d.f.root, d.f.runID, directory)
	if err != nil || *invocation.binding.WorkerMaterial != ref {
		t.Fatal("native answer is not bound to the claimed material", err)
	}
	source := map[string]any{"identity": ref.ActionID, "digest": digest}
	verify := func(provider, path string, actual map[string]any) (worker.ResultSource, error) {
		if provider != invocation.request["provider"] || path != directory || !reflect.DeepEqual(actual, source) {
			t.Fatal("native verifier received another invocation or source")
		}
		return worker.ResultSource{Answer: body, Digest: digest, Identity: ref.ActionID}, nil
	}
	eventID := WorkerResultEventID(ref, "")
	accepted, run, err := d.f.SubmitWorkerResult(eventID, ref, directory, source, verify)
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
				var failure protocol.Event
				if outcome == "runtime-error" {
					failure = protocol.Event{ID: d.eventID(), Kind: protocol.KindWorkerResult, Result: &protocol.WorkerResultPayload{ActionID: action, Provider: d.host(), Outcome: protocol.OutcomeRuntimeError, FailureClass: "TRANSIENT_ENGINE_ERROR", PayloadDigest: "failed-gate", InterruptionReason: feedback}}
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
				if _, _, _, _, err := d.f.WorkerExecutionRequest(original, ""); err == nil {
					t.Fatal("retaining the node's body admitted its ended action/attempt")
				}
				_, _, _, ref, err := d.f.WorkerExecutionRequest(d.run.WorkerMaterials[retry], "")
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
				_, _, _, repeated, err := d.f.WorkerExecutionRequest(ref, "")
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
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	d := gateDriver(t, "quality", "security")
	dev, input := d.action("engine.development.batch.v6")
	d.business(dev, protocol.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &protocol.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implement command"}})
	d.materialize()
	d.materialize()
	d.drive()
	quality, _ := d.gateAction("quality")
	security, _ := d.gateAction("security")
	_, directory := settings.GateDirs(d.f.root, home)
	writeGateBody(t, directory, "quality", "quality preview")
	writeGateBody(t, directory, "security", "security preview")
	refs, err := d.f.workerMaterials(driverState(t, d), true)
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
	_, _, _, unclaimed, err := d.f.WorkerExecutionRequest(refs[quality], "")
	if err != nil {
		t.Fatal(err)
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
	refs, err = d.f.workerMaterials(driverState(t, d), true)
	if err != nil {
		t.Fatal(err)
	}
	for action, want := range map[string]*prompts.Gate{quality: materialGate(qvalue), security: materialGate(svalue)} {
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
				confirmValidationWork(d, action)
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

func materialGate(m worker.Material) *prompts.Gate {
	if len(m.Prompts.Gates) != 1 {
		return nil
	}
	return &m.Prompts.Gates[0]
}

func gateWorkerDriver(t *testing.T) *validationDriver {
	t.Helper()
	d := gateDriver(t, "quality")
	dev, input := d.action("engine.development.batch.v6")
	d.business(dev, protocol.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &protocol.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implement command"}})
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
	return plannedValidationDriverAtVCS(t, root, DefaultProvider, nil, base, nil, commandPlan(), gates...)
}
