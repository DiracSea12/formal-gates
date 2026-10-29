package facade

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/engine/compiler"
	"formal-gates/internal/engine/decision"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/encoder"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/runtime"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
)

func TestStateReaderRejectsUnknownFieldsVariantsAndPendingContracts(t *testing.T) {
	for _, kind := range []string{"field", "phase", "task", "adapter"} {
		t.Run(kind, func(t *testing.T) {
			d := startValidationDriver(t, nil)
			snapshot, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			var content any = snapshot.State
			switch kind {
			case "field":
				raw, _ := json.Marshal(snapshot.State)
				var value map[string]any
				_ = json.Unmarshal(raw, &value)
				value["unknownControlFact"] = true
				content = value
			case "phase":
				snapshot.State.Phase = "UNSUPPORTED_PHASE"
			case "task":
				snapshot.State.Tasks[runtime.TaskKey{Node: "entry", Step: "unavailable.step"}] = runtime.TaskQueued
			case "adapter":
				snapshot.State.PendingHostActions["original-adapter"] = protocol.HostActionIntent{ActionID: "original-adapter", Operation: protocol.HostActionExecuteAdapterOperation, Adapter: &protocol.AdapterHostAction{Operation: "op.workspace", Schema: "schema.workspace", Params: map[string]any{"unknownControlFact": true}}}
			}
			fingerprint, _ := (decision.Observation{}).Digest()
			if _, err := d.f.store.Save(persistence.Transaction{ExpectedRevision: snapshot.Revision, ExpectedFingerprint: fingerprint, CollectFingerprint: (decision.Observation{}).Digest, Content: content}); err != nil {
				t.Fatal(err)
			}
			before := installationFiles(t, d.f.stateDir)
			if _, err := Open(d.f.root, d.f.runID); err == nil {
				t.Fatal("unsupported state interpretation accepted")
			}
			if !reflect.DeepEqual(before, installationFiles(t, d.f.stateDir)) {
				t.Fatal("unsupported state changed authority")
			}
		})
	}
}

func TestSameInstallationPreservesConcurrentReplayAndCAS(t *testing.T) {
	d := startValidationDriver(t, nil)
	continuationInstallation(t, d.f.admission)
	first, err := Open(d.f.root, d.f.runID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Open(d.f.root, d.f.runID)
	if err != nil {
		t.Fatal(err)
	}
	action := ""
	for id := range d.run.PendingActions {
		action = id
		break
	}
	event, err := protocol.NewSpawnReceiptEvent("shared-original-spawn", action, d.host(), action, protocol.SpawnStatusSpawned)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		acceptance protocol.Acceptance
		err        error
	}
	results := make(chan result, 2)
	var group sync.WaitGroup
	for _, f := range []*Facade{first, second} {
		group.Add(1)
		go func(f *Facade) {
			defer group.Done()
			accepted, _, err := f.Submit(event)
			results <- result{accepted, err}
		}(f)
	}
	group.Wait()
	close(results)
	var accepted *protocol.Acceptance
	for result := range results {
		if result.err != nil {
			t.Fatal(result.err)
		}
		if accepted != nil && !reflect.DeepEqual(*accepted, result.acceptance) {
			t.Fatal("concurrent replay changed acceptance")
		}
		value := result.acceptance
		accepted = &value
	}
	snapshot, err := first.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	errorsOut := make(chan error, 2)
	for index, f := range []*Facade{first, second} {
		group.Add(1)
		go func(index int, f *Facade) {
			defer group.Done()
			state, err := f.engine.Load()
			if err != nil {
				errorsOut <- err
				return
			}
			cap := int64(index + 100)
			state.State.TokenCapMaxTokens = &cap
			fingerprint, _ := (decision.Observation{}).Digest()
			_, err = f.store.Save(persistence.Transaction{ExpectedRevision: snapshot.Revision, ExpectedFingerprint: fingerprint, CollectFingerprint: (decision.Observation{}).Digest, Content: state.State})
			errorsOut <- err
		}(index, f)
	}
	group.Wait()
	close(errorsOut)
	commits, conflicts := 0, 0
	for err := range errorsOut {
		var conflict *persistence.RevisionConflictError
		if err == nil {
			commits++
		} else if errors.As(err, &conflict) {
			conflicts++
		} else {
			t.Fatal(err)
		}
	}
	if commits != 1 || conflicts != 1 {
		t.Fatal("current writers bypassed CAS", commits, conflicts)
	}
}

func TestSameInstallationPreservesChildSourcesThroughJoinAndCleanup(t *testing.T) {
	requireEndToEnd(t)
	master := nativeMasterDriver(t)
	passPreDevelopmentReviews(t, master, splitCommandPlan())
	master.control(protocol.ControlConfirmTopology, "split", protocol.ReviewDecisionPayload{Topology: splitTopologyDecision(protocol.ACOwner{AC: "AC-001", Owner: "lane-core"})})
	snapshot, err := master.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	tree, err := master.f.vcs.TreeDigest(snapshot.State.AcceptedNativeSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	if err := master.f.engine.PrepareChildren(tree, protocol.Observation{}); err != nil {
		t.Fatal(err)
	}
	snapshot, err = master.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	old, err := master.f.prepareChild(snapshot.State, snapshot.State.ChildCreation.Children[0], OwnerBinding{})
	if err != nil {
		t.Fatal(err)
	}
	originalEnvelope := master.f.envelope
	current, _ := continuationInstallation(t, master.f.admission)
	master.reopen()
	master.drive()
	parent := driverState(t, master)
	if len(parent.SliceChildren) != 2 {
		t.Fatal("mixed source children did not join")
	}
	for _, plan := range parent.ChildCreation.Children {
		child, err := Open(master.f.root, plan.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if child.admission != master.f.admission || !compatibleEnvelopes(child.envelope, master.f.envelope) {
			t.Fatal("child lost common adopted graph/current authority")
		}
		expected := current.PackageDigest
		if child.runID == old.runID {
			expected = originalEnvelope.PackageDigest
		}
		if child.envelope.PackageDigest != expected || !bytes.Equal(child.definitionPayload, master.f.definitionPayload) {
			t.Fatal("child creation replaced its source or original graph")
		}
	}
	firstChild := parent.ChildCreation.Children[0]
	childDir := filepath.Join(master.f.root, EngineNamespace, firstChild.RunID)
	requestPath := filepath.Join(childDir, "request.json")
	originalRequest, err := os.ReadFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"package", "token"} {
		var request StartRequest
		if err := json.Unmarshal(originalRequest, &request); err != nil {
			t.Fatal(err)
		}
		if field == "package" {
			request.PackageDigest = "sha256:other-package"
		} else {
			request.AdmissionToken += "-other"
		}
		if err := writeJSONAtomic(requestPath, request); err != nil {
			t.Fatal(err)
		}
		before := installationFiles(t, childDir)
		if err := master.f.cleanupCheckpoints(TerminalSummary{Status: "COMPLETE", Termination: parent}); err == nil {
			t.Fatalf("child cleanup accepted different %s", field)
		}
		if after := installationFiles(t, childDir); !reflect.DeepEqual(before, after) {
			t.Fatalf("rejected child cleanup changed %s evidence", field)
		}
		if err := os.WriteFile(requestPath, originalRequest, 0600); err != nil {
			t.Fatal(err)
		}
	}
	// The terminal cleanup owner receives the frozen child preparation from
	// its completed parent. Exercise that boundary against both real stores.
	if err := master.f.cleanupCheckpoints(TerminalSummary{Status: "COMPLETE", Termination: parent}); err != nil {
		t.Fatal(err)
	}
	if err := master.f.cleanupCheckpoints(TerminalSummary{Status: "COMPLETE", Termination: parent}); err != nil {
		t.Fatal("cleanup replay", err)
	}
	for _, plan := range parent.ChildCreation.Children {
		if _, err := os.Stat(filepath.Join(master.f.root, EngineNamespace, plan.RunID, "state.json")); !os.IsNotExist(err) {
			t.Fatal("child source cleanup left active state", err)
		}
	}
}

func TestSameInstallationObservesExecutedPromotionWithoutRepeatingItsEffect(t *testing.T) {
	requireEndToEnd(t)
	root := t.TempDir()
	identities := snapshotRepoCommits(t, root, "application", "reviewed changes")
	d := completePromotionPipeline(t, nil, root, identities[0])
	source := d.run.Validation.Candidate.Identity
	if err := d.f.engine.OpenPromotion(promotionInputForTest(t, d, source, "organized delivery"), protocol.Observation{}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	intent, found := snapshot.State.PromotionIntent()
	if !found {
		t.Fatal("promotion intent not persisted")
	}
	unlock, err := d.f.acquireNativeWindow()
	if err != nil {
		t.Fatal(err)
	}
	_, complete, err := d.f.nativeEvidence(snapshot.State, intent, true)
	unlock()
	if err != nil || !complete {
		t.Fatal("actual promotion effect", err)
	}
	head, err := d.f.vcs.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	continuationInstallation(t, d.f.admission)
	opened, err := Open(root, d.f.runID)
	if err != nil {
		t.Fatal(err)
	}
	promoted, err := opened.PrepareCandidate("organized delivery")
	if err != nil {
		t.Fatal(err)
	}
	after, err := opened.vcs.Resolve()
	if err != nil || after != head || promoted != head {
		t.Fatal("recovery repeated the native promotion", err)
	}
	accepted, err := opened.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	receipt := accepted.State.HostActionReceipts[intent.ActionID]
	if receipt.PayloadDigest != intent.PayloadDigest || receipt.Status != protocol.HostActionStatusExecuted {
		t.Fatal("promotion recovery lost original intent/receipt")
	}
}

func TestDifferentDefinitionVersionIsRejectedBeforeWriting(t *testing.T) {
	for _, retainPayload := range []bool{true, false} {
		t.Run(fmt.Sprintf("payload=%t", retainPayload), func(t *testing.T) {
			root := t.TempDir()
			verifiedStartFixture(t, root)
			cd, err := compiler.Compile(definition.Workflow(), definition.Registry())
			if err != nil {
				t.Fatal(err)
			}
			cd.Version = "original-rule-label"
			for i := range cd.Steps {
				cd.Steps[i].Header.DefinitionVersion = cd.Version
			}
			payload, err := encoder.Encode(cd)
			if err != nil {
				t.Fatal(err)
			}
			f, original, err := startWithSelectedIntake(t, StartOptions{Root: root, VCSRunner: testkit.NewFrozenGitRepo(), Definition: cd, Admission: testAdmission(t, root, "candidate", "sha256:package", DefaultProvider), Request: StartRequest{RunID: "original-definition", BaseSnapshot: testkit.FrozenSnapshot, DefinitionDigest: encoder.Digest(payload), IntakeConfirmationReceipt: testReceipt()}})
			if err != nil {
				t.Fatal(err)
			}
			if original.Envelope.WorkflowDefinitionVersion != string(cd.Version) {
				t.Fatal("start replaced the selected graph version")
			}
			if !retainPayload {
				if err := os.Remove(filepath.Join(f.stateDir, "workflow.json")); err != nil {
					t.Fatal(err)
				}
			}
			before := installationFiles(t, f.stateDir)
			if _, err := Open(root, f.runID); err == nil || !strings.Contains(err.Error(), "UNSUPPORTED_RUN_VERSION") {
				t.Fatal("different definition version was accepted", err)
			}
			if !reflect.DeepEqual(before, installationFiles(t, f.stateDir)) {
				t.Fatal("Open/Show wrote definition payload or state")
			}
		})
	}
}

func TestInterruptedStartRejectsDifferentDefinitionAndPreservesEvidence(t *testing.T) {
	root := t.TempDir()
	verifiedStartFixture(t, root)
	original := testAdmission(t, root, "candidate", "sha256:package", DefaultProvider)
	cd, err := compiler.Compile(definition.Workflow(), definition.Registry())
	if err != nil {
		t.Fatal(err)
	}
	cd.Version = "original-start-rule-label"
	for i := range cd.Steps {
		cd.Steps[i].Header.DefinitionVersion = cd.Version
	}
	payload, err := encoder.Encode(cd)
	if err != nil {
		t.Fatal(err)
	}
	id := "original-start"
	directory := filepath.Join(root, EngineNamespace, id)
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(filepath.Join(directory, "workflow.json"), payload, 0600); err != nil {
		t.Fatal(err)
	}
	receipt := canonicalizeIntakeReceipt(testReceipt())
	receipt.Digest, err = IntakeDigest(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(filepath.Join(directory, "request.json"), StartRequest{RunID: id, IntakeConfirmationReceipt: receipt}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(startIntentPath(root, id), startIntent{RunID: id, Admission: *original, DefinitionSource: DefaultDefinitionSource, DefinitionDigest: encoder.Digest(payload), DefinitionVersion: string(cd.Version)}); err != nil {
		t.Fatal(err)
	}
	current, _ := continuationInstallation(t, *original)
	*current = replaceContinuationPackage(t, *current)
	before := installationFiles(t, filepath.Join(root, EngineNamespace))
	if _, _, err := startWithSelectedIntake(t, StartOptions{Root: root, VCSRunner: testkit.NewFrozenGitRepo(), Admission: current, Request: StartRequest{RunID: id, BaseSnapshot: testkit.FrozenSnapshot, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: receipt}}); err == nil || !strings.Contains(err.Error(), "UNSUPPORTED_RUN_VERSION") {
		t.Fatal("start retry accepted different definition", err)
	}
	if after := installationFiles(t, filepath.Join(root, EngineNamespace)); !reflect.DeepEqual(before, after) {
		t.Fatal("rejected start changed original evidence")
	}
}

// Installation fixtures keep registry contents and resolver input identities
// aligned. Production assembly is exercised by the installed CLI tests.
func continuationInstallation(t *testing.T, original Admission) (*Admission, *vcs.RuntimeFiles) {
	t.Helper()
	current, files := original, vcs.RuntimeFiles{}
	prior := ResolveInstallation
	ResolveInstallation = func(input Admission) (Admission, vcs.RuntimeFiles, error) {
		if !sameInstallationBinding(original, input) {
			return Admission{}, vcs.RuntimeFiles{}, fmt.Errorf("unexpected installation resolver input")
		}
		return current, files, nil
	}
	t.Cleanup(func() { ResolveInstallation = prior })
	return &current, &files
}

func replaceContinuationPackage(t *testing.T, original Admission) Admission {
	t.Helper()
	current := advanceInstallation(t, original)
	current.PackageDigest = fmt.Sprintf("sha256:installed-package-%d", current.Generation)
	body, err := os.ReadFile(current.RegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(body, &document); err != nil {
		t.Fatal(err)
	}
	for _, value := range document["records"].([]any) {
		record := value.(map[string]any)
		if record["id"] == current.InstalledTargetIdentity {
			record["packageDigest"] = current.PackageDigest
		}
	}
	if err := writeJSONAtomic(current.RegistryPath, document); err != nil {
		t.Fatal(err)
	}
	return current
}

func TestReinstalledPackageRejectsActiveRunBeforeWriting(t *testing.T) {
	d := startValidationDriver(t, nil)
	passPreDevelopmentReviews(t, d, commandPlan(), review.ProductReview)
	original := d.f
	current, _ := continuationInstallation(t, original.admission)
	before := installationFiles(t, d.f.stateDir)
	*current = replaceContinuationPackage(t, original.admission)
	if _, err := Open(d.f.root, d.f.runID); err == nil || !strings.Contains(err.Error(), "UNSUPPORTED_RUN_VERSION") {
		t.Fatal("reinstalled package accepted active run", err)
	}
	action := ""
	for id := range d.run.PendingActions {
		action = id
		break
	}
	event, err := protocol.NewSpawnReceiptEvent("original-spawn", action, d.host(), action, protocol.SpawnStatusSpawned)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := original.Submit(event); !errors.Is(err, errStaleFencingToken) {
		t.Fatal("old instance adopted current token", err)
	}
	if after := installationFiles(t, d.f.stateDir); !reflect.DeepEqual(before, after) {
		t.Fatal("rejected installation changed original evidence")
	}
}

func TestReinstalledPackageRejectsOriginalWorkerInvocation(t *testing.T) {
	d := startValidationDriver(t, nil)
	current, _ := continuationInstallation(t, d.f.admission)
	var material WorkerMaterial
	for _, ref := range d.run.WorkerMaterials {
		material = ref
		break
	}
	request, _, directory, _, err := d.f.WorkerExecutionRequest(material, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONAtomic(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "owner"), []byte("original process"), 0600); err != nil {
		t.Fatal(err)
	}
	originalRequest, _ := os.ReadFile(filepath.Join(directory, "native-request.json"))
	*current = replaceContinuationPackage(t, *current)
	if _, _, err := OpenWorkerMaterial(material.Path); err == nil {
		t.Fatal("reinstalled package opened original worker material")
	}
	if _, release, err := AdmitWorkspaceExecution(directory, request); err == nil {
		if release != nil {
			release()
		}
		t.Fatal("reinstalled package admitted original worker invocation")
	}
	after, _ := os.ReadFile(filepath.Join(directory, "native-request.json"))
	if !bytes.Equal(originalRequest, after) {
		t.Fatal("upgrade rewrote original invocation")
	}
}

func TestInstallationRejectsSemanticAndBindingChangesBeforeWriting(t *testing.T) {
	d := startValidationDriver(t, nil)
	current, _ := continuationInstallation(t, d.f.admission)
	for _, field := range []string{"writer", "stateSchemaVersion", "workflowDefinitionVersion", "definitionSource", "definitionDigest", "packageDigest", "installedTargetIdentity"} {
		t.Run(field, func(t *testing.T) {
			path := filepath.Join(d.f.stateDir, "state.json")
			original, _ := os.ReadFile(path)
			var document map[string]any
			if err := json.Unmarshal(original, &document); err != nil {
				t.Fatal(err)
			}
			document[field] = "unsupported-value"
			if err := writeJSONAtomic(path, document); err != nil {
				t.Fatal(err)
			}
			before := installationFiles(t, d.f.stateDir)
			if _, err := Open(d.f.root, d.f.runID); err == nil {
				t.Fatal("unsupported envelope was accepted")
			}
			if !reflect.DeepEqual(before, installationFiles(t, d.f.stateDir)) {
				t.Fatal("rejected envelope changed run")
			}
			if err := os.WriteFile(path, original, 0600); err != nil {
				t.Fatal(err)
			}
		})
	}
	valid := *current
	for _, field := range []string{"registry", "record", "target", "root", "provider"} {
		t.Run(field, func(t *testing.T) {
			*current = valid
			switch field {
			case "registry":
				current.RegistryPath += ".other"
			case "record":
				current.InstalledTargetIdentity += "-other"
			case "target":
				current.Target += "-other"
			case "root":
				current.Root += "-other"
			case "provider":
				current.Provider = "codex"
			}
			before := installationFiles(t, d.f.stateDir)
			if _, err := Open(d.f.root, d.f.runID); err == nil {
				t.Fatal("different installation binding was accepted")
			}
			if !reflect.DeepEqual(before, installationFiles(t, d.f.stateDir)) {
				t.Fatal("rejected binding changed run")
			}
		})
	}
}

func TestSameInstallationRecoversOriginalStoreIntent(t *testing.T) {
	for _, point := range []persistence.FaultPoint{persistence.FaultReplaceBefore, persistence.FaultReplaceAfter} {
		t.Run(string(point), func(t *testing.T) {
			d := startValidationDriver(t, nil)
			continuationInstallation(t, d.f.admission)
			snapshot, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			cap := int64(321)
			snapshot.State.TokenCapMaxTokens = &cap
			store, err := persistence.NewStore(d.f.stateDir, persistence.Config{PackageDigest: d.f.envelope.PackageDigest, DefinitionSource: d.f.envelope.DefinitionSource, InstalledTargetIdentity: d.f.envelope.InstalledTargetIdentity, AcquireAdmission: d.f.admission.acquire, FaultInjector: func(at persistence.FaultPoint) error {
				if at == point {
					return &persistence.InjectedCrashError{Point: at}
				}
				return nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			fingerprint, _ := (decision.Observation{}).Digest()
			_, err = store.Save(persistence.Transaction{ExpectedRevision: snapshot.Revision, ExpectedFingerprint: fingerprint, CollectFingerprint: (decision.Observation{}).Digest, Content: snapshot.State})
			if !errors.Is(err, persistence.ErrInjectedCrash) {
				t.Fatal(err)
			}
			opened, err := Open(d.f.root, d.f.runID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := opened.store.Recover(); err != nil {
				t.Fatal(err)
			}
			recovered, err := opened.engine.Load()
			if err != nil || recovered.Revision != snapshot.Revision+1 || recovered.State.TokenCapMaxTokens == nil || *recovered.State.TokenCapMaxTokens != cap || opened.envelope != d.f.envelope {
				t.Fatal("recovery lost original state/source", err)
			}
		})
	}
}

func TestSameInstallationRecoversOriginalStartAndTerminalIntents(t *testing.T) {
	t.Run("start", func(t *testing.T) {
		root := t.TempDir()
		verifiedStartFixture(t, root)
		original := testAdmission(t, root, "candidate", "sha256:package", DefaultProvider)
		current, _ := continuationInstallation(t, *original)
		id := "interrupted-start"
		if err := writeJSONAtomic(startIntentPath(root, id), startIntent{RunID: id, Admission: *original, DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest}); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, EngineNamespace, id), 0700); err != nil {
			t.Fatal(err)
		}
		f, _, err := startWithSelectedIntake(t, StartOptions{Root: root, VCSRunner: testkit.NewFrozenGitRepo(), Admission: current, Request: StartRequest{RunID: id, BaseSnapshot: testkit.FrozenSnapshot, IntakeConfirmationReceipt: testReceipt()}})
		if err != nil || f.envelope.PackageDigest != current.PackageDigest {
			t.Fatal("half-start did not reuse normal bootstrap", err)
		}
		if _, err := os.Stat(startIntentPath(root, id)); !os.IsNotExist(err) {
			t.Fatal("start intent not settled", err)
		}
	})
	t.Run("terminal", func(t *testing.T) {
		d := startValidationDriver(t, nil)
		request, err := protocol.NewRequestEvent(d.eventID(), protocol.ControlAbort, protocol.AskOption{ID: "abort", Label: "Abort"})
		if err != nil {
			t.Fatal(err)
		}
		d.submit(request)
		token := ""
		for _, ask := range d.run.PendingAsks {
			if ask.RequestID == string(request.ID) {
				token = ask.Token
			}
		}
		decide, err := protocol.NewDecideEvent(d.eventID(), protocol.RequestID(request.ID), token, "abort")
		if err != nil {
			t.Fatal(err)
		}
		d.submit(decide)
		d.drive()
		if d.run.Status != "ABORTED" {
			t.Fatalf("terminal premise: %s", d.run.Status)
		}
		continuationInstallation(t, d.f.admission)
		summary := summaryForRun(d.run, ownerInterval{})
		if err := writeJSONAtomic(terminalIntentPath(d.f.stateDir), summary); err != nil {
			t.Fatal(err)
		}
		originalIntent, err := os.ReadFile(terminalIntentPath(d.f.stateDir))
		if err != nil {
			t.Fatal(err)
		}
		if err := d.f.store.CleanupTerminal(); err != nil {
			t.Fatal(err)
		}
		opened, err := Open(d.f.root, d.f.runID)
		if err != nil {
			t.Fatal(err)
		}
		completed, err := opened.Drive()
		if err != nil || completed.Status != "ABORTED" || completed.Envelope != summary.Envelope {
			t.Fatal("terminal recovery changed source", err)
		}
		actual, err := os.ReadFile(terminalSummaryPath(opened.stateDir))
		if err != nil || !bytes.Equal(actual, originalIntent) {
			t.Fatal("terminal recovery replaced original evidence", err)
		}
	})
}

func TestReinstalledIdentityRejectsActiveRunAndPendingStoreRecovery(t *testing.T) {
	for _, changed := range []string{"credentials", "package"} {
		t.Run(changed, func(t *testing.T) {
			d := startValidationDriver(t, nil)
			current, _ := continuationInstallation(t, d.f.admission)
			snapshot, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			cap := int64(321)
			snapshot.State.TokenCapMaxTokens = &cap
			store, err := persistence.NewStore(d.f.stateDir, persistence.Config{PackageDigest: d.f.envelope.PackageDigest, DefinitionSource: d.f.envelope.DefinitionSource, InstalledTargetIdentity: d.f.envelope.InstalledTargetIdentity, AcquireAdmission: d.f.admission.acquire, FaultInjector: func(at persistence.FaultPoint) error {
				if at == persistence.FaultReplaceBefore {
					return &persistence.InjectedCrashError{Point: at}
				}
				return nil
			}})
			if err != nil {
				t.Fatal(err)
			}
			fingerprint, _ := (decision.Observation{}).Digest()
			_, err = store.Save(persistence.Transaction{ExpectedRevision: snapshot.Revision, ExpectedFingerprint: fingerprint, CollectFingerprint: (decision.Observation{}).Digest, Content: snapshot.State})
			if !errors.Is(err, persistence.ErrInjectedCrash) {
				t.Fatal(err)
			}
			before := installationFiles(t, d.f.stateDir)
			if changed == "credentials" {
				*current = advanceInstallation(t, *current)
			} else {
				*current = replaceContinuationPackage(t, *current)
			}
			want := "UNREGISTERED_INSTALL"
			if changed == "package" {
				want = "UNSUPPORTED_RUN_VERSION"
			}
			if _, err := Open(d.f.root, d.f.runID); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("reinstalled identity opened active state or returned wrong code: %v", err)
			}
			if _, err := OpenWithInstallation(d.f.root, d.f.runID, *current, vcs.RuntimeFiles{}); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("launcher admission adopted active state or returned wrong code: %v", err)
			}
			if _, err := store.Recover(); !errors.Is(err, errStaleFencingToken) {
				t.Fatal("old store was not fenced", err)
			}
			if after := installationFiles(t, d.f.stateDir); !reflect.DeepEqual(before, after) {
				t.Fatal("rejected recovery changed original state or intent")
			}
		})
	}
}

func TestReinstalledIdentityRejectsInterruptedStart(t *testing.T) {
	root := t.TempDir()
	verifiedStartFixture(t, root)
	original := testAdmission(t, root, "candidate", "sha256:package", DefaultProvider)
	current, _ := continuationInstallation(t, *original)
	id := "interrupted-start"
	if err := writeJSONAtomic(startIntentPath(root, id), startIntent{RunID: id, Admission: *original, DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest}); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, EngineNamespace, id)
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "original-evidence"), []byte("pending"), 0600); err != nil {
		t.Fatal(err)
	}
	before := installationFiles(t, filepath.Join(root, EngineNamespace))
	*current = replaceContinuationPackage(t, *current)
	if _, err := recoverStartIntent(root, id, testReceipt()); err == nil {
		t.Fatal("reinstalled identity recovered interrupted start")
	}
	if after := installationFiles(t, filepath.Join(root, EngineNamespace)); !reflect.DeepEqual(before, after) {
		t.Fatal("rejected start changed original evidence")
	}
}

func TestReinstalledIdentityOnlyReadsFullyRetiredTerminal(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprintf("pending=%t", pending), func(t *testing.T) {
			d := startValidationDriver(t, nil)
			request, err := protocol.NewRequestEvent(d.eventID(), protocol.ControlAbort, protocol.AskOption{ID: "abort", Label: "Abort"})
			if err != nil {
				t.Fatal(err)
			}
			d.submit(request)
			token := ""
			for _, ask := range d.run.PendingAsks {
				if ask.RequestID == string(request.ID) {
					token = ask.Token
				}
			}
			decisionEvent, err := protocol.NewDecideEvent(d.eventID(), protocol.RequestID(request.ID), token, "abort")
			if err != nil {
				t.Fatal(err)
			}
			d.submit(decisionEvent)
			d.drive()
			if d.run.Status != "ABORTED" {
				t.Fatalf("terminal premise: %s", d.run.Status)
			}
			if _, err := d.f.Drive(); err != nil {
				t.Fatal("finalize terminal", err)
			}
			if pending {
				data, err := os.ReadFile(terminalSummaryPath(d.f.stateDir))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(terminalIntentPath(d.f.stateDir), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			before := installationFiles(t, d.f.stateDir)
			current, _ := continuationInstallation(t, d.f.admission)
			*current = replaceContinuationPackage(t, *current)
			opened, err := Open(d.f.root, d.f.runID)
			if pending {
				if err == nil {
					t.Fatal("reinstalled identity opened unfinished cleanup")
				}
			} else {
				if err != nil {
					t.Fatal("retired terminal read", err)
				}
				status, err := opened.Show()
				if err != nil || status.Status != "ABORTED" {
					t.Fatal("retired terminal evidence lost", err)
				}
				next, err := opened.Next()
				if err != nil || next.Kind != decision.KindComplete {
					t.Fatal("retired terminal next", err)
				}
				if _, replay, err := opened.Submit(decisionEvent); err != nil || replay.Status != "ABORTED" {
					t.Fatal("retired terminal event replay", err)
				}
			}
			if after := installationFiles(t, d.f.stateDir); !reflect.DeepEqual(before, after) {
				t.Fatal("terminal read changed original evidence")
			}
		})
	}
}
