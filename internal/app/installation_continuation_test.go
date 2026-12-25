package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/persistence"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
)

func TestHostedRunSubscriptionEndsWhenItsInstallationIsRebound(t *testing.T) {
	d := startValidationDriver(t, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ready := make(chan error, 1)
	finished := make(chan error, 1)
	go func() {
		_, err := d.f.AdmitAndAdvance(ctx, Session{ObserveOnly: true, Subscribe: true, Respond: func(_ AdvanceResult, err error) {
			ready <- err
		}})
		finished <- err
	}()
	select {
	case err := <-ready:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("the original subscription did not reach its first boundary")
	}
	state := filepath.Join(d.f.stateDir, "state.json")
	before, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	updated := advanceInstallation(t, d.f.admission)
	files, _, err := InstallationRebinding(InstallationRun{Root: d.f.root, RunID: d.f.runID}, []Admission{updated})
	if err != nil {
		t.Fatal(err)
	}
	for path, content := range files {
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := <-finished; !errors.Is(err, errStaleFencingToken) {
		t.Fatalf("the original consumer remained subscribed after replacement: %v", err)
	}
	if after, err := os.ReadFile(state); err != nil || !bytes.Equal(before, after) {
		t.Fatal("retiring the old consumer changed the original run", err)
	}
}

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
				snapshot.State.Tasks[workflow.TaskKey{Node: "entry", Step: "unavailable.step"}] = workflow.Task{Status: workflow.TaskQueued}
			case "adapter":
				snapshot.State.PendingHostActions["original-adapter"] = workflow.HostActionIntent{ActionID: "original-adapter", Operation: workflow.HostActionExecuteAdapterOperation, Adapter: &workflow.AdapterHostAction{Operation: "op.workspace", Schema: "schema.workspace", Params: map[string]any{"unknownControlFact": true}}}
			}
			fingerprint, _ := (workflow.Facts{}).Digest()
			if _, err := d.f.store.Save(persistence.Transaction{ExpectedRevision: snapshot.Revision, ExpectedFingerprint: fingerprint, CollectFingerprint: (workflow.Facts{}).Digest, Content: content}); err != nil {
				t.Fatal(err)
			}
			before := installationFiles(t, d.f.stateDir)
			if _, err := testDependencies().Open(d.f.root, d.f.runID); err == nil {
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
	dependencies, _, _ := continuationInstallation(t, d.f.admission)
	first, err := dependencies.Open(d.f.root, d.f.runID)
	if err != nil {
		t.Fatal(err)
	}
	second, err := dependencies.Open(d.f.root, d.f.runID)
	if err != nil {
		t.Fatal(err)
	}
	action := ""
	for id := range d.run.PendingActions {
		action = id
		break
	}
	operation, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	event := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", "shared-original-registration")
	type result struct {
		acceptance workflow.Acceptance
		err        error
	}
	results := make(chan result, 2)
	var group sync.WaitGroup
	for _, f := range []*Application{first, second} {
		group.Add(1)
		go func(f *Application) {
			defer group.Done()
			accepted, _, err := f.Submit(event)
			results <- result{accepted, err}
		}(f)
	}
	group.Wait()
	close(results)
	var accepted *workflow.Acceptance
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
	for index, f := range []*Application{first, second} {
		group.Add(1)
		go func(index int, f *Application) {
			defer group.Done()
			state, err := f.engine.Load()
			if err != nil {
				errorsOut <- err
				return
			}
			cap := int64(index + 100)
			state.State.TokenCapMaxTokens = &cap
			fingerprint, _ := (workflow.Facts{}).Digest()
			_, err = f.store.Save(persistence.Transaction{ExpectedRevision: snapshot.Revision, ExpectedFingerprint: fingerprint, CollectFingerprint: (workflow.Facts{}).Digest, Content: state.State})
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
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	master := nativeMasterAt(t, root, base, nil, &workflow.FlowSelection{Disabled: []string{"qa"}})
	route := routeDecisionForGates([]string{"quality"})
	master.configureRoute(&route)
	development := splitCommandPlan()
	for i := range development.Batches {
		batch := &development.Batches[i]
		if batch.Owner != "master-merge" {
			batch.Artifacts = []string{batch.Owner + ".go"}
		}
	}
	passPreDevelopmentReviews(t, master, development)
	adoptPlanBeforeChildren(t, master)
	initial, err := master.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := master.f.prepareChildCreation(initial)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.State.ChildCreation.Children) != 2 {
		t.Fatal("expected two planned child sources")
	}
	first, second := snapshot.State.ChildCreation.Children[0], snapshot.State.ChildCreation.Children[1]
	old, err := master.f.prepareChild(snapshot.State, first, OwnerBinding{})
	if err != nil {
		t.Fatal(err)
	}
	requestPath := filepath.Join(old.stateDir, "request.json")
	originalRequest, err := os.ReadFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	if established, err := runDirectoryEstablished(filepath.Join(root, EngineNamespace, second.RunID)); err != nil || established {
		t.Fatal("second child was already created before reopening the installation", err)
	}
	originalEnvelope := master.f.envelope
	originalDefinition := master.f.definitionPayload
	dependencies, current, _ := continuationInstallation(t, master.f.admission)
	master.f.dependencies = dependencies
	master.reopen()
	master.drive()
	parent := driverState(t, master)
	if len(parent.SliceChildren) != 2 || parent.SliceChildren[first.SliceID] != first.RunID || parent.SliceChildren[second.SliceID] != second.RunID {
		t.Fatal("mixed source children did not join")
	}
	if reopened, err := os.ReadFile(requestPath); err != nil || !bytes.Equal(reopened, originalRequest) {
		t.Fatal("reopening replaced the first child's original request", err)
	}
	type childSource struct {
		run     *Application
		request []byte
		receipt workflow.SliceReceipt
	}
	children := map[string]childSource{}
	for _, plan := range parent.ChildCreation.Children {
		child, err := dependencies.Open(master.f.root, plan.RunID)
		if err != nil {
			t.Fatal(err)
		}
		if child.admission != master.f.admission || child.envelope != master.f.envelope {
			t.Fatal("child lost common adopted graph/current authority")
		}
		expected := current.PackageDigest
		if child.runID == old.runID {
			expected = originalEnvelope.PackageDigest
		}
		if child.envelope.PackageDigest != expected || !bytes.Equal(child.definitionPayload, originalDefinition) {
			t.Fatal("child creation replaced its source or original graph")
		}
		request, err := os.ReadFile(filepath.Join(child.stateDir, "request.json"))
		if err != nil {
			t.Fatal(err)
		}
		run, err := child.Show()
		if err != nil {
			t.Fatal(err)
		}
		driver := &validationDriver{t: t, f: child, run: run, revision: master.revision, git: child.vcs}
		driver.drive()
		batch := driverState(t, driver).InheritedDevelopmentPlan().Batches[0]
		id, input := planBatchAction(driver, batch.ID)
		if err := os.WriteFile(filepath.Join(input.Workspace.Path, batch.Artifacts[0]), []byte("package main\n// "+plan.SliceID+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		driver.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
		driver.drive()
		completeSliceGates(t, driver)
		driver.drive()
		receipt := readSliceReceipt(t, driver)
		if receipt.Receipt.Status != workflow.PhaseSliceReady || receipt.Receipt.ChildRunID != plan.RunID || receipt.Receipt.SliceID != plan.SliceID || receipt.Receipt.MasterRunID != parent.RunID || receipt.Receipt.Snapshot == "" {
			t.Fatalf("child did not publish its original checkpoint: %+v", receipt.Receipt)
		}
		children[plan.RunID] = childSource{run: child, request: request, receipt: receipt}
	}
	if children[first.RunID].receipt.Receipt.Snapshot == children[second.RunID].receipt.Receipt.Snapshot {
		t.Fatal("two distinct children published the same snapshot")
	}
	master.drive()

	// Interrupt after the real terminal intent is frozen and before either child store is retired.
	interrupted := errors.New("terminal intent frozen")
	observer := &mergeInterruption{Runner: vcs.ExecRunner{}, root: root}
	observer.observeCleanup = func() {
		summary, err := master.f.readTerminalIntent()
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		if err != nil {
			panic(err)
		}
		if master.f.terminalEvidenceComplete(summary) {
			panic(interrupted)
		}
	}
	master.f.vcs = vcs.New(root, observer)
	func() {
		defer func() {
			observer.observeCleanup = nil
			if stopped := recover(); stopped != interrupted {
				t.Fatalf("did not interrupt terminal publication: %v", stopped)
			}
		}()
		passMainlineTargets(t, master)
		master.drive()
	}()
	summary, err := master.f.readTerminalIntent()
	if err != nil || summary.Status != "COMPLETE" || summary.Termination == nil || len(summary.Termination.SliceReceipts) != len(children) {
		t.Fatal("terminal intent lacks the parent's accepted checkpoints", err)
	}
	for id, child := range children {
		checkpoint, err := child.run.engine.Load()
		if err != nil || !checkpoint.State.ResourcesCleaned() || !reflect.DeepEqual(summary.Termination.SliceReceipts[id], child.receipt) {
			t.Fatal("terminal intent did not preserve a cleaned, accepted checkpoint", id, err)
		}
	}
	engineDir := filepath.Join(root, EngineNamespace)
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
		before := installationFiles(t, engineDir)
		err := master.f.cleanupCheckpoints(summary)
		if err == nil || (field == "package" && !strings.Contains(err.Error(), "packageDigest")) || (field == "token" && !errors.Is(err, errStaleFencingToken)) {
			t.Fatalf("child cleanup did not reject a different %s: %v", field, err)
		}
		if after := installationFiles(t, engineDir); !reflect.DeepEqual(before, after) {
			t.Fatalf("rejected child cleanup changed %s evidence", field)
		}
		if err := os.WriteFile(requestPath, originalRequest, 0600); err != nil {
			t.Fatal(err)
		}
	}
	master.reopen()
	master.drive()
	if master.run.Status != "COMPLETE" {
		t.Fatalf("reopened parent did not complete: %s", master.run.Status)
	}
	for id, child := range children {
		for _, active := range []string{"state.json", "slice-receipt.json"} {
			if _, err := os.Stat(filepath.Join(child.run.stateDir, active)); !os.IsNotExist(err) {
				t.Fatal("child source cleanup left an active file", active, err)
			}
		}
		retained, err := child.run.readSummary()
		if err != nil || retained.Status != "SLICE_READY" || retained.Termination == nil || !reflect.DeepEqual(retained.Termination.SliceReceipt, &child.receipt) {
			t.Fatal("child cleanup lost the original checkpoint", id, err)
		}
		for name, original := range map[string][]byte{"request.json": child.request, "workflow.json": originalDefinition} {
			if retained, err := os.ReadFile(filepath.Join(child.run.stateDir, name)); err != nil || !bytes.Equal(retained, original) {
				t.Fatal("child cleanup changed the original source", id, name, err)
			}
		}
	}
	before := installationFiles(t, engineDir)
	if err := master.f.cleanupCheckpoints(summary); err != nil {
		t.Fatal("cleanup replay", err)
	}
	if after := installationFiles(t, engineDir); !reflect.DeepEqual(before, after) {
		t.Fatal("cleanup replay changed the retained original evidence")
	}
}

func TestSameInstallationObservesExecutedPromotionWithoutRepeatingItsEffect(t *testing.T) {
	requireEndToEnd(t)
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	identities := snapshotRepoCommits(t, root, "application", "reviewed changes")
	d := completePromotionPipeline(t, nil, root, identities[0])
	source := d.run.Validation.Candidate.Identity
	if err := d.f.engine.OpenPromotion(promotionInputForTest(t, d, source, "organized delivery"), runstate.Observation{}); err != nil {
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
	dependencies, _, _ := continuationInstallation(t, d.f.admission)
	opened, err := dependencies.Open(root, d.f.runID)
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
	if receipt.PayloadDigest != intent.PayloadDigest || receipt.Status != workflow.HostActionStatusExecuted {
		t.Fatal("promotion recovery lost original intent/receipt")
	}
}

func TestDifferentDefinitionVersionIsRejectedBeforeWriting(t *testing.T) {
	for _, retainPayload := range []bool{true, false} {
		t.Run(fmt.Sprintf("payload=%t", retainPayload), func(t *testing.T) {
			root := t.TempDir()
			verifiedStartFixture(t, root)
			cd, err := definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
			if err != nil {
				t.Fatal(err)
			}
			cd.Version = "original-rule-label"
			for i := range cd.Steps {
				cd.Steps[i].Header.DefinitionVersion = cd.Version
			}
			payload, err := definition.Encode(cd)
			if err != nil {
				t.Fatal(err)
			}
			f, original, err := startWithSelectedIntake(t, StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), Definition: cd, Admission: testAdmission(t, root, "candidate", "sha256:package", fixtureProvider), Request: StartRequest{RunID: "original-definition", BaseSnapshot: testkit.FrozenSnapshot, DefinitionDigest: definition.Digest(payload), IntakeConfirmationReceipt: testReceipt()}})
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
			if _, err := testDependencies().Open(root, f.runID); err == nil || !strings.Contains(err.Error(), "UNSUPPORTED_RUN_VERSION") {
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
	original := testAdmission(t, root, "candidate", "sha256:package", fixtureProvider)
	cd, err := definition.Compile(definition.Workflow(), definition.WorkflowRegistry())
	if err != nil {
		t.Fatal(err)
	}
	cd.Version = "original-start-rule-label"
	for i := range cd.Steps {
		cd.Steps[i].Header.DefinitionVersion = cd.Version
	}
	payload, err := definition.Encode(cd)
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
	if err := writeJSONAtomic(startIntentPath(root, id), startIntent{RunID: id, Admission: *original, DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.Digest(payload), DefinitionVersion: string(cd.Version)}); err != nil {
		t.Fatal(err)
	}
	dependencies, current, _ := continuationInstallation(t, *original)
	*current = replaceContinuationPackage(t, *current)
	before := installationFiles(t, filepath.Join(root, EngineNamespace))
	if _, _, err := startWithSelectedIntake(t, StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), Admission: current, Request: StartRequest{RunID: id, BaseSnapshot: testkit.FrozenSnapshot, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: receipt}}, dependencies); err == nil || !strings.Contains(err.Error(), "UNSUPPORTED_RUN_VERSION") {
		t.Fatal("start retry accepted different definition", err)
	}
	if after := installationFiles(t, filepath.Join(root, EngineNamespace)); !reflect.DeepEqual(before, after) {
		t.Fatal("rejected start changed original evidence")
	}
}

// Installation fixtures keep registry contents and resolver input identities
// aligned. Production assembly is exercised by the installed CLI tests.
func continuationInstallation(t *testing.T, original Admission) (Dependencies, *Admission, *vcs.RuntimeFiles) {
	dependencies := testDependencies()
	t.Helper()
	current, files := original, vcs.RuntimeFiles{}
	dependencies.ResolveInstallation = func(input Admission) (Admission, vcs.RuntimeFiles, error) {
		if !sameInstallationBinding(original, input) {
			return Admission{}, vcs.RuntimeFiles{}, fmt.Errorf("unexpected installation resolver input")
		}
		return current, files, nil
	}
	return dependencies, &current, &files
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
	dependencies, current, _ := continuationInstallation(t, original.admission)
	action := ""
	for id := range d.run.PendingActions {
		action = id
		break
	}
	operation, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	event := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", "original-registration")
	before := installationFiles(t, d.f.stateDir)
	*current = replaceContinuationPackage(t, original.admission)
	if _, err := dependencies.Open(d.f.root, d.f.runID); err == nil || !strings.Contains(err.Error(), "UNSUPPORTED_RUN_VERSION") {
		t.Fatal("reinstalled package accepted active run", err)
	}
	if _, _, err := original.Submit(event); !errors.Is(err, errStaleFencingToken) {
		t.Fatal("old instance adopted current token", err)
	}
	if after := installationFiles(t, d.f.stateDir); !reflect.DeepEqual(before, after) {
		t.Fatal("rejected installation changed original evidence")
	}
}

func TestReinstalledPackageRejectsOriginalWorkerInvocation(t *testing.T) {
	requireEndToEnd(t)
	f, _, material := hostWorkerFacade(t, messageParent)
	dependencies, current, _ := continuationInstallation(t, f.admission)
	operation, err := fixtureExecution(t, f, material.ActionID)
	if err != nil {
		t.Fatal(err)
	}
	recordedHostWorker(t, f, operation, codexWorkerSource(t, operation, messageChild, messageTurn))
	request, directory := fixtureNativeRequest(t, operation), operation.Directory
	access, err := dependencies.AdmitWorkspaceExecution(directory, request)
	if err != nil {
		t.Fatal("original package did not admit its claimed invocation", err)
	}
	access.Release()
	path := filepath.Join(directory, "native-request.json")
	originalRequest := readWorkerFile(t, path)
	*current = replaceContinuationPackage(t, *current)
	access, err = dependencies.AdmitWorkspaceExecution(directory, request)
	if err == nil {
		if access.Release != nil {
			access.Release()
		}
		t.Fatal("reinstalled package admitted original worker invocation")
	}
	if !strings.Contains(err.Error(), "UNSUPPORTED_RUN_VERSION") {
		t.Fatal("original invocation was not rejected by the changed package binding", err)
	}
	if !bytes.Equal(originalRequest, readWorkerFile(t, path)) {
		t.Fatal("upgrade rewrote original invocation")
	}
}

func TestInstallationRejectsSemanticAndBindingChangesBeforeWriting(t *testing.T) {
	d := startValidationDriver(t, nil)
	dependencies, current, _ := continuationInstallation(t, d.f.admission)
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
			if _, err := dependencies.Open(d.f.root, d.f.runID); err == nil {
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
			if _, err := dependencies.Open(d.f.root, d.f.runID); err == nil {
				t.Fatal("different installation binding was accepted")
			}
			if !reflect.DeepEqual(before, installationFiles(t, d.f.stateDir)) {
				t.Fatal("rejected binding changed run")
			}
		})
	}
}

func TestSameInstallationRecoversOriginalStoreIntent(t *testing.T) {
	for _, point := range []persistence.FaultPoint{persistence.FaultExecuteBefore, persistence.FaultExecuteAfter} {
		t.Run(string(point), func(t *testing.T) {
			d := startValidationDriver(t, nil)
			dependencies, _, _ := continuationInstallation(t, d.f.admission)
			snapshot, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			cap := int64(321)
			snapshot.State.TokenCapMaxTokens = &cap
			store, err := persistence.NewStore(d.f.stateDir, runPersistenceConfig(persistence.Config{PackageDigest: d.f.envelope.PackageDigest, DefinitionSource: d.f.envelope.DefinitionSource, InstalledTargetIdentity: d.f.envelope.InstalledTargetIdentity, AcquireAdmission: d.f.admission.acquire, FaultInjector: func(at persistence.FaultPoint) error {
				if at == point {
					return &persistence.InjectedCrashError{Point: at}
				}
				return nil
			}}))
			if err != nil {
				t.Fatal(err)
			}
			fingerprint, _ := (workflow.Facts{}).Digest()
			_, err = store.Save(persistence.Transaction{ExpectedRevision: snapshot.Revision, ExpectedFingerprint: fingerprint, CollectFingerprint: (workflow.Facts{}).Digest, Content: snapshot.State})
			if !errors.Is(err, persistence.ErrInjectedCrash) {
				t.Fatal(err)
			}
			opened, err := dependencies.Open(d.f.root, d.f.runID)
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
		original := testAdmission(t, root, "candidate", "sha256:package", fixtureProvider)
		dependencies, current, _ := continuationInstallation(t, *original)
		id := "interrupted-start"
		if err := writeJSONAtomic(startIntentPath(root, id), startIntent{RunID: id, Admission: *original, DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, DefinitionVersion: definition.WorkflowDefinitionVersion}); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, EngineNamespace, id), 0700); err != nil {
			t.Fatal(err)
		}
		f, _, err := startWithSelectedIntake(t, StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), Admission: current, Request: StartRequest{RunID: id, BaseSnapshot: testkit.FrozenSnapshot, IntakeConfirmationReceipt: testReceipt()}}, dependencies)
		if err != nil || f.envelope.PackageDigest != current.PackageDigest {
			t.Fatal("half-start did not reuse normal bootstrap", err)
		}
		if _, err := os.Stat(startIntentPath(root, id)); !os.IsNotExist(err) {
			t.Fatal("start intent not settled", err)
		}
	})
	t.Run("terminal", func(t *testing.T) {
		d := startValidationDriver(t, nil)
		request := testkit.RequestEvent(d.eventID(), workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Abort"})
		d.submit(request)
		token := ""
		for _, ask := range d.run.PendingAsks {
			if ask.RequestID == string(request.ID) {
				token = ask.Token
			}
		}
		decide, err := workflow.NewDecideEvent(d.eventID(), workflow.RequestID(request.ID), token, "abort")
		if err != nil {
			t.Fatal(err)
		}
		d.submit(decide)
		d.drive()
		if d.run.Status != "ABORTED" {
			t.Fatalf("terminal premise: %s", d.run.Status)
		}
		dependencies, _, _ := continuationInstallation(t, d.f.admission)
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
		opened, err := dependencies.Open(d.f.root, d.f.runID)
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
			dependencies, current, _ := continuationInstallation(t, d.f.admission)
			snapshot, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			cap := int64(321)
			snapshot.State.TokenCapMaxTokens = &cap
			store, err := persistence.NewStore(d.f.stateDir, runPersistenceConfig(persistence.Config{PackageDigest: d.f.envelope.PackageDigest, DefinitionSource: d.f.envelope.DefinitionSource, InstalledTargetIdentity: d.f.envelope.InstalledTargetIdentity, AcquireAdmission: d.f.admission.acquire, FaultInjector: func(at persistence.FaultPoint) error {
				if at == persistence.FaultExecuteBefore {
					return &persistence.InjectedCrashError{Point: at}
				}
				return nil
			}}))
			if err != nil {
				t.Fatal(err)
			}
			fingerprint, _ := (workflow.Facts{}).Digest()
			_, err = store.Save(persistence.Transaction{ExpectedRevision: snapshot.Revision, ExpectedFingerprint: fingerprint, CollectFingerprint: (workflow.Facts{}).Digest, Content: snapshot.State})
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
			if _, err := dependencies.Open(d.f.root, d.f.runID); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("reinstalled identity opened active state or returned wrong code: %v", err)
			}
			related := &Application{dependencies: dependencies, root: d.f.root, admission: *current}
			if _, _, err := related.openRelated(d.f.runID); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("a run of the new installation adopted active state or returned wrong code: %v", err)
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
	original := testAdmission(t, root, "candidate", "sha256:package", fixtureProvider)
	dependencies, current, _ := continuationInstallation(t, *original)
	id := "interrupted-start"
	if err := writeJSONAtomic(startIntentPath(root, id), startIntent{RunID: id, Admission: *original, DefinitionSource: DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, DefinitionVersion: definition.WorkflowDefinitionVersion}); err != nil {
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
	if _, err := dependencies.recoverStartIntent(root, id, testReceipt()); err == nil {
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
			request := testkit.RequestEvent(d.eventID(), workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Abort"})
			d.submit(request)
			token := ""
			for _, ask := range d.run.PendingAsks {
				if ask.RequestID == string(request.ID) {
					token = ask.Token
				}
			}
			decisionEvent, err := workflow.NewDecideEvent(d.eventID(), workflow.RequestID(request.ID), token, "abort")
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
			dependencies, current, _ := continuationInstallation(t, d.f.admission)
			*current = replaceContinuationPackage(t, *current)
			opened, err := dependencies.Open(d.f.root, d.f.runID)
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
				if err != nil || next.Kind != workflow.KindComplete {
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
