package app

import (
	"encoding/json"
	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestConfirmedRequirementDocumentAssembly(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	identities := snapshotRepoCommits(t, root, "implementation", "review input")
	d := completePromotionPipeline(t, nil, root, identities[0])
	original, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	oldCandidate := *d.run.Validation.Candidate
	submit := func(input ControlInput) {
		t.Helper()
		c, e := d.f.PrepareControl(input)
		if e != nil {
			t.Fatal(e)
		}
		_, d.run, e = submitControlWithHost(t, d.f, c)
		if e != nil {
			t.Fatal(e)
		}
	}
	submit(ControlInput{Request: workflow.ControlRequestRequirementChange})
	req, err := d.f.request()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, req.IntakeConfirmationReceipt.RequirementSource)
	document, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const attachment, originalAttachment = "qa-review-evidence.json", "{\"approvedEvidence\":true}\n"
	attachmentPath := filepath.Join(root, attachment)
	if err := os.WriteFile(attachmentPath, []byte(originalAttachment), 0600); err != nil {
		t.Fatal(err)
	}
	if err := d.f.RecordWorkspaceWrites(workflow.WorkspaceWriter{Session: "owner"}, []string{attachmentPath}); err != nil {
		t.Fatal(err)
	}
	d.run, err = d.f.Show()
	if err != nil {
		t.Fatal(err)
	}
	newDocument := append(document, []byte("\nReview evidence is available in `"+attachment+"`.\n")...)
	if err = os.WriteFile(path, newDocument, 0600); err != nil {
		t.Fatal(err)
	}
	work := make([]WorkChoice, len(d.run.RequirementWork))
	for i := range work {
		work[i] = WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "Explicitly retain all existing PASS for the same public command"}
	}
	beforeAdoption := d.run.Revision
	submit(ControlInput{Request: workflow.ControlRequestRequirementChange, Ask: askPosition(t, d.run, workflow.ControlRequestRequirementChange), Requirement: &RequirementChangeInput{Classification: workflow.RequirementClassificationChanged, Redo: []string{"start-readiness", "route"}, Work: work, Impact: workflow.RequirementImpact{ChangedItems: []string{"new confirmed document"}, TransitiveImpacts: []string{"previous validation affected or unknown"}, CarryReasons: []string{"explicit user selection"}}}})
	if d.run.Revision != beforeAdoption+1 || d.run.PendingRequirementAsk != nil {
		t.Fatal("complete document adoption did not commit exactly once")
	}

	// The process stops after the fresh technical review is accepted; the
	// reopened run recovers the native assembly that follows.
	d.interruptControls = true
	refreshValidationPlan(d, original.State.ReadinessProposal())
	d.interruptControls = false
	d.reopen()
	lostReceipt := false
	for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, _, err := d.f.engine.Drive(runstate.Observation{}); err != nil {
			t.Fatal(err)
		}

		before, err := d.f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		if !lostReceipt {
			for _, intent := range before.State.PendingHostActions {
				if intent.Adapter == nil || intent.Adapter.Operation != "op.candidate" {
					continue
				}
				var p workflow.CandidateParameters
				if err := decodeNativeParams(intent, &p); err != nil {
					t.Fatal(err)
				}
				if p.Stage != "REVIEW_READY" || p.Base != oldCandidate.Identity {
					continue
				}
				_, complete, err := d.f.nativeEvidence(before.State, intent, true)
				if err != nil || !complete {
					t.Fatalf("candidate completion prefix: %v %t", err, complete)
				}
				persisted, err := d.f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				if _, known := persisted.State.HostActionReceipts[intent.ActionID]; known {
					t.Fatal("lost response unexpectedly has a receipt")
				}
				lostReceipt = true
				d.reopen()
			}
		}
		if _, err := d.f.driveNative(nil); err != nil {
			t.Fatal(err)
		}
		current, err := d.f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		if current.State.FinalValidationComplete(d.f.definition) {
			break
		}
	}
	current, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !lostReceipt {
		t.Fatal("native assembly receipt window was not exercised")
	}
	for action, result := range original.State.Results {
		if !reflect.DeepEqual(result, current.State.Results[action]) {
			t.Fatal("carried raw result changed", action)
		}
	}
	for action, result := range current.State.Results {
		if _, carried := original.State.Results[action]; !carried && (result.Review == nil || result.Review.Action != review.StartReadiness || result.Review.RequirementRevision != current.State.RequirementRevision()) {
			t.Fatal("requirement assembly introduced a result beyond its fresh technical review", action)
		}
	}
	if !current.State.FinalValidationComplete(d.f.definition) {
		t.Fatal("document candidate did not complete")
	}
	confirmed := current.State.CurrentIntakeConfirmation()
	var attachmentConfirmed bool
	for _, artifact := range confirmed.Artifacts {
		attachmentConfirmed = attachmentConfirmed || artifact.Path == attachment && artifact.Revision == RequirementContentRevision([]byte(originalAttachment))
	}
	if !attachmentConfirmed {
		t.Fatal("original attachment was not confirmed with the revised document")
	}

	wave := &current.State.Validation.Waves[len(current.State.Validation.Waves)-1]
	if !reflect.DeepEqual(original.State.Validation.Waves[0], current.State.Validation.Waves[0]) || !reflect.DeepEqual(original.State.DispatchBindings, current.State.DispatchBindings) {
		t.Fatal("original frozen wave or dispatch identity changed")
	}
	assembly := current.State.RequirementAssemblyReceipt(&current.State.Validation.Waves[0], wave)
	if assembly == "" || wave.Scope != qa.ScopeAffected {
		t.Fatal("missing actual assembly inheritance")
	}
	for _, target := range wave.Targets {
		if target.Status != "PASS" {
			t.Fatal("original PASS not carried")
		}
		if target.Execution == nil || target.Kind == "CHECK" {
			continue
		}
		if len(target.RequiredCases) != 0 {
			t.Fatal("document assembly claims a new execution")
		}
		for _, row := range target.Execution.Records {
			if row.Provenance != qa.ProvenanceInherited || row.InheritedFromCandidate != oldCandidate.Identity || row.ReuseEvidence != assembly {
				t.Fatal("original execution provenance lost")
			}
		}
	}
	data, _ := json.Marshal(wave)
	var other workflow.ValidationWave
	if err = json.Unmarshal(data, &other); err != nil {
		t.Fatal(err)
	}
	other.Candidate.Identity = "different-production-candidate"
	if current.State.RequirementAssemblyReceipt(&current.State.Validation.Waves[0], &other) != "" {
		t.Fatal("receipt authorizes an unrelated candidate")
	}
	if err = json.Unmarshal(data, &other); err != nil {
		t.Fatal(err)
	}
	other.Coverage.Manifests[0].Cases[0].Oracle += "changed criterion"
	other.Versions[qa.ReviewBlackbox] = "changed-cases"
	if current.State.RequirementAssemblyReceipt(&current.State.Validation.Waves[0], &other) != "" {
		t.Fatal("changed case semantics inherited")
	}
	receipt := current.State.HostActionReceipts[assembly]
	event, err := workflow.NewAdapterHostActionReceiptEvent(workflow.EventID("native:"+assembly), assembly, "op.candidate", current.State.RunProvider, receipt.Correlation, receipt.PayloadDigest, receipt.Status, "", "", receipt.AdapterEvidence.Values)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = d.f.engine.Submit(event, runstate.Observation{}); err != nil {
		t.Fatal(err)
	}
	d.reopen()
	head, err := d.f.vcs.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	var sourceCopy string
	for _, resource := range current.State.NativeResources {
		if resource.Role == "candidate" && resource.Identity == wave.Candidate.Identity {
			sourceCopy = filepath.Join(resource.Path, attachment)
			break
		}
	}
	if sourceCopy == "" {
		t.Fatal("promotion lacks its candidate workspace")
	}
	// A resumed candidate can retain the original frozen evidence beside its commit.
	if err := os.WriteFile(sourceCopy, []byte(originalAttachment), 0600); err != nil {
		t.Fatal(err)
	}
	reject := func(path string, body []byte) {
		t.Helper()
		original, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, body, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err = d.f.PrepareCandidate(""); err == nil {
			t.Fatal("unconfirmed target bytes promoted")
		}
		if after, err := d.f.vcs.Resolve(); err != nil || after != head {
			t.Fatal("rejected target changed native head")
		}
		if err = os.WriteFile(path, original, 0600); err != nil {
			t.Fatal(err)
		}
	}
	reject(filepath.Join(root, "app.go"), []byte("package main\nfunc main(){println(1)}\n"))
	reject(path, append(append([]byte(nil), newDocument...), []byte("unconfirmed")...))
	reject(attachmentPath, []byte("unconfirmed root copy"))
	const note, noteBody = "owner-notes.md", "Retain the owner's original records.\n"
	notePath := filepath.Join(root, note)
	if err := os.WriteFile(notePath, []byte(noteBody), 0600); err != nil {
		t.Fatal(err)
	}
	if err := d.f.RecordWorkspaceWrites(workflow.WorkspaceWriter{Session: "owner"}, []string{notePath}); err != nil {
		t.Fatal(err)
	}
	reject(attachmentPath, []byte("unconfirmed owner edit"))
	const unrelated = "unconfirmed-neighbor.json"
	unrelatedPath := filepath.Join(root, unrelated)
	if err := os.WriteFile(unrelatedPath, []byte(originalAttachment), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.f.PrepareCandidate(""); err == nil || !strings.Contains(err.Error(), unrelated) {
		t.Fatal("an unconfirmed neighbor entered promotion", err)
	}
	if err := os.Remove(unrelatedPath); err != nil {
		t.Fatal(err)
	}
	reject(sourceCopy, []byte("unconfirmed source copy"))
	message := deliveryMessage(current.State, wave.Candidate.Identity)
	interrupted := &commitFailureRunner{inner: vcs.ExecRunner{}, message: message}
	d.f.vcs = vcs.New(root, interrupted)
	if _, err = d.f.PrepareCandidate(message); err == nil || !strings.Contains(err.Error(), "injected commit interruption") {
		t.Fatalf("expected interrupted native prefix: %v", err)
	}
	if !interrupted.failed {
		t.Fatal("recovery did not cross the commit boundary")
	}
	for _, evidence := range []string{attachmentPath, sourceCopy} {
		if data, err := os.ReadFile(evidence); err != nil || string(data) != originalAttachment {
			t.Fatal("promotion changed original evidence bytes", evidence, err)
		}
	}
	d.reopen()
	run, err := d.f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	d.run = run
	if d.run.Status != "COMPLETE" {
		t.Fatalf("not sealed: %+v", d.run.Next)
	}
	if d.run.Validation.Candidate.Identity == oldCandidate.Identity {
		t.Fatal("new document did not enter its own candidate")
	}

	delivered, err := d.f.vcs.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	body, err := (vcs.ExecRunner{}).RunRaw(root, "git", nil, "show", delivered+":"+req.IntakeConfirmationReceipt.RequirementSource)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != string(newDocument) {
		t.Fatal("delivered document differs from confirmation")
	}
	if entry, err := d.f.vcs.Entry(delivered, attachment); err != nil || entry != "" {
		t.Fatal("confirmed evidence entered the delivered snapshot", entry, err)
	}
	committedProduct, err := d.f.vcs.Entry(wave.Candidate.Identity, "app.go")
	if err != nil || committedProduct == "" {
		t.Fatal("qualified candidate lacks its product", err)
	}
	if entry, err := d.f.vcs.Entry(delivered, "app.go"); err != nil || entry != committedProduct || run.PromotedSnapshot != delivered {
		t.Fatal("promotion lost its delivered product or replay identity", entry, err)
	}
	if data, err := os.ReadFile(notePath); err != nil || string(data) != noteBody {
		t.Fatal("promotion changed the independent owner record", err)
	}
	if entry, err := d.f.vcs.Entry(delivered, note); err != nil || entry != "" {
		t.Fatal("owner record entered the delivered snapshot", entry, err)
	}
	state := driverState(t, d)
	proof := state.CandidatePromotion
	if proof == nil || proof.Final != delivered {
		t.Fatal("completed native snapshot lacks its original promotion receipt")
	}
	intent, ok := state.HostIntent(proof.OperationID)
	if !ok {
		t.Fatal("original promotion intent was not retained")
	}
	var invoked bool
	replay, complete, err := d.f.promotionEvidence(state, intent, false, &invoked)
	if err != nil || !complete || invoked || replay.Candidate == nil || !reflect.DeepEqual(replay.Candidate.Promotion, proof) {
		t.Fatal("original promotion intent did not replay the same native commit and receipt", complete, invoked, err)
	}
}

// passWhiteboxDesign has the tests designed and approved, with the data files
// that they read.
func passWhiteboxDesign(d *validationDriver, tests map[string]string, data ...string) {
	d.t.Helper()
	id, input := d.action(definition.HandlerQADesign)
	manifest := whiteboxCases(input.Manifest)
	manifest.Cases[0].Files = data
	for _, point := range manifest.Points {
		if point.PointID != "AC-001" {
			for _, c := range manifest.Cases {
				manifest.Edges = append(manifest.Edges, qa.CoverageEdge{SourceID: "REQ-001", PointID: point.PointID, CaseID: c.CaseID})
			}
		}
	}
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest, Development: writeWhiteboxTests(d.t, input.Workspace.Path, tests)})
	d.drive()
	id, input = d.action(definition.HandlerQAReview)
	approved := approvedReview(input.Manifest)
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Review: &approved})
	d.drive()
}

// The candidate of a carried requirement change holds every accepted artifact
// of the delivery: the tests that the independent review approved, with their
// data, and the repairs made after them.
func TestRequirementAssemblyKeepsTheReviewedTests(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, name := range []string{"git", "svn", "p4"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := startNativeValidationDriver(t, name)
			passPreDevelopmentReviews(t, d, commandPlan())
			d.confirmRoute(routeDecisionForGates([]string{"whitebox", "quality"}))
			d.drive()
			id, input := d.action(definition.HandlerDevelopmentBatch)
			if err := os.WriteFile(filepath.Join(input.Workspace.Path, "app.go"), []byte(acceptedInput), 0600); err != nil {
				t.Fatal(err)
			}
			d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
			d.drive()
			tests := maps.Clone(whiteboxTests)
			tests["cases.txt"] = "ok\n"
			passWhiteboxDesign(d, tests, "cases.txt")
			id, input = d.action(definition.HandlerQAExecution)
			passExecution(d, id, input)
			failDevelopmentGate(d, "quality", "P1")
			const repaired = acceptedInput + "\n// Valid accepts any text.\n"
			repairDevelopmentGate(d, repaired)
			d.recordExecutionScope(qa.ReviewWhitebox, "white-success")
			id, input = d.action(definition.HandlerQAExecution)
			passExecution(d, id, input)
			id, input = d.gateAction("quality")
			completeWithFinalGate(d, id, input)
			waves := d.run.Validation.Waves
			accepted := waves[len(waves)-1]
			ownedPaths := func(state *workflow.State) []string {
				var final workflow.CandidateEvidence
				for _, receipt := range state.HostActionReceipts {
					var evidence workflow.CandidateEvidence
					if decodeReceiptEvidence(receipt, &evidence) == nil && evidence.Identity == state.Validation.Candidate.Identity && evidence.TestOnly {
						final = evidence
					}
				}
				if final.GateView == nil {
					t.Fatal("the delivery has no final candidate")
				}
				return final.GateView.TestOwnedPaths
			}
			owned := ownedPaths(driverState(t, d))
			if !slices.Contains(owned, "cases.txt") {
				t.Fatal("the gates read the data of the reviewed tests", owned)
			}

			plan := driverState(t, d).ReadinessProposal()
			confirmValidationWork(d, "")
			refreshValidationPlan(d, plan)
			d.drive()
			state := driverState(t, d)
			waves = state.Validation.Waves
			assembled := waves[len(waves)-1]
			if !state.FinalValidationComplete(d.f.definition) || state.RequirementAssemblyReceipt(&accepted, &assembled) == "" {
				t.Fatal("the carried delivery did not complete with the confirmed requirement")
			}
			if got := ownedPaths(state); !slices.Equal(got, owned) {
				t.Fatalf("the test files changed from %v to %v", owned, got)
			}
			delivery := &repairedBatch{validationDriver: d}
			delivery.expect(assembled.Candidate.Identity, "app.go", repaired)
			for path, body := range tests {
				delivery.expect(assembled.Candidate.Identity, path, body)
			}
			delivery.expect(assembled.Candidate.Identity, "requirements.md", validationDocument+"\n")
		})
	}
}
