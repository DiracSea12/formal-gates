package app

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

// Route confirmation retains the native creation responsibility; normal
// completion and a lost response admit the same original workspace proof.
func TestQueuedDevelopmentWorkspaceSurvivesRouteSelection(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, lostResponse := range []bool{false, true} {
		t.Run(fmt.Sprintf("lost-response=%t", lostResponse), func(t *testing.T) {
			root := t.TempDir()
			base := snapshotRepoCommits(t, root)[0]
			d := nativeMasterAt(t, root, base, nil)
			passPreDevelopmentReviews(t, d, commandPlan())

			catalog, err := prompts.PackageRouteCandidates(d.f.admission.Target)
			if err != nil || len(catalog) < 2 {
				t.Fatal("fixture needs two installed ordinary gates", catalog, err)
			}
			route := routeDecisionForGates([]string{catalog[0]})
			d.configureRoute(&route)
			// The process stops after the accepted route adoption, before the
			// consumer executes the native workspace creation it queues.
			adoption, pending := d.planAdoption()
			if !pending {
				t.Fatal("fixture requires a route adoption")
			}
			admitControlBeforeAdvance(t, d.f, adoption)
			state := driverState(t, d)
			if len(state.PendingHostActions) != 1 || len(state.PendingActions()) != 0 {
				t.Fatal("fixture requires an unobserved workspace before development")
			}
			var original workflow.HostActionIntent
			for _, intent := range state.PendingHostActions {
				original = intent
			}
			var parameters workflow.WorkspaceParameters
			if err := decodeNativeParams(original, &parameters); err != nil || parameters.Task == nil || parameters.Resource.Role != "development" {
				t.Fatal("fixture has no original development workspace", err)
			}
			var executed nativeResult
			if lostResponse {
				var complete bool
				executed, complete, err = d.f.nativeEvidence(state, original, true)
				if err != nil || !complete || executed.Workspace == nil {
					t.Fatal("native execution did not establish its actual effect", complete, err)
				}
				unknown, err := workflow.NewAdapterHostActionReceiptEvent(d.eventID(), original.ActionID, "op.workspace", d.host(), original.Correlation, original.PayloadDigest, workflow.HostActionStatusUnknown, "", "", map[string]any{})
				if err != nil {
					t.Fatal(err)
				}
				// Admission alone records the lost response for the original intent.
				d.admit(unknown)
			}
			configuration := plan.RouteDecision{Selected: catalog[1:2]}
			d.configureRoute(&configuration)
			if !reflect.DeepEqual(d.run.Review.SelectedGates, catalog[1:2]) {
				t.Fatal("queued workspace blocked a saved library change")
			}
			d.reopen()
			state = driverState(t, d)
			if len(state.PendingHostActions) != 1 || !reflect.DeepEqual(state.PendingHostActions[original.ActionID], original) || state.NativeResources[parameters.Resource.ID] != parameters.Resource || !state.NativeActionCurrent(original, d.f.definition) || state.NativeActionWritable(original, d.f.definition) == lostResponse {
				t.Fatalf("workspace after library change: count=%d original=%t resource=%t current=%t writable=%t lost=%t", len(state.PendingHostActions), reflect.DeepEqual(state.PendingHostActions[original.ActionID], original), state.NativeResources[parameters.Resource.ID] == parameters.Resource, state.NativeActionCurrent(original, d.f.definition), state.NativeActionWritable(original, d.f.definition), lostResponse)
			}
			if progress, err := d.f.completeNativeIntent(state, original, !lostResponse); err != nil || !progress {
				t.Fatal("original completion did not reach typed receipt admission", progress, err)
			}
			state = driverState(t, d)
			receipt := state.HostActionReceipts[original.ActionID]
			if receipt.AdapterEvidence == nil {
				t.Fatal("original completion lacks typed workspace evidence")
			}
			var proof workflow.WorkspaceEvidence
			raw, err := json.Marshal(receipt.AdapterEvidence.Values)
			if err != nil || json.Unmarshal(raw, &proof) != nil {
				t.Fatal("original receipt lacks typed resource proof", err)
			}
			expected := parameters.Resource
			expected.Status, expected.Identity = "READY", expected.Source
			digest, err := d.f.vcs.TreeDigest(base)
			if err != nil || proof.Resource != expected || proof.ParametersDigest != original.PayloadDigest || proof.Digest != digest || proof.SourceDigest != digest || receipt.Status != workflow.HostActionStatusExecuted || receipt.Correlation != original.Correlation || receipt.PayloadDigest != original.PayloadDigest {
				t.Fatal("original receipt differs from its actual registered source", proof, err)
			}
			if lostResponse && !reflect.DeepEqual(proof, *executed.Workspace) {
				t.Fatal("observation changed the lost-response proof")
			}
			if effect := state.ReconciledEffects[original.ActionID]; effect.Intent == nil || !reflect.DeepEqual(*effect.Intent, original) || lostResponse && effect.UnknownReceipt == nil {
				t.Fatal("receipt settlement discarded the original intent or UNKNOWN evidence")
			}
			body, err := os.ReadFile(filepath.Join(expected.Path, "requirements.md"))
			if err != nil || string(body) != validationDocument {
				t.Fatal("workspace material differs from its confirmed source", err)
			}
			before := state
			event, err := workflow.NewAdapterHostActionReceiptEvent(workflow.EventID("native:"+receipt.ActionID), receipt.ActionID, receipt.AdapterOperation, receipt.Provider, receipt.Correlation, receipt.PayloadDigest, receipt.Status, receipt.FailureClass, receipt.Reason, receipt.AdapterEvidence.Values)
			if err != nil {
				t.Fatal(err)
			}
			if accepted := d.submit(event); !reflect.DeepEqual(accepted, before.Events[string(event.ID)].Acceptance) {
				t.Fatal("original receipt event replay changed acceptance", accepted)
			}
			d.reopen()
			if progress, err := d.f.completeNativeIntent(driverState(t, d), original, false); err != nil || progress || !reflect.DeepEqual(before, driverState(t, d)) {
				t.Fatal("reopen or duplicate receipt repeated the workspace effect", progress, err)
			}
		})
	}
}

func TestCarriedPendingWorkspaceKeepsItsOriginalReceipt(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	pendingWorkspaceRequirementChange(t, false)
}

func TestReplacedPendingWorkspaceUsesItsNewTask(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	pendingWorkspaceRequirementChange(t, true)
}

// pendingWorkspaceRequirementChange revises the requirement while the workspace
// of a repair is ordered but not yet made. The whitebox tests joined the reviewed
// candidate, so the development workspace has to move there before the repair.
func pendingWorkspaceRequirementChange(t *testing.T, redo bool) {
	t.Helper()
	for _, choice := range []workflow.AskOptionID{"proceed"} {
		t.Run(string(choice), func(t *testing.T) {
			root := t.TempDir()
			base := snapshotRepoCommits(t, root)[0]
			d := nativeMasterAt(t, root, base, nil)
			d.reviewPass(commandPlan())

			d.confirmRoute(routeDecisionForGates([]string{"blackbox", "whitebox", "quality"}))
			d.drive()
			nativeWhiteboxCandidate(t, d)
			passNativeWork(t, d, definition.HandlerQAExecution)
			gate, gi := d.action("engine.gate.v3")
			d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "FAIL", Findings: []review.Finding{{Severity: "P2", Message: "Output ordering needs correction"}}})
			wave := d.run.Validation.Waves[0]
			var findingID string
			for id := range d.run.Validation.Findings {
				findingID = id
			}
			resolution := workflow.FindingResolution{FindingID: findingID, Decision: "NEW", RootCause: "ordering", Severity: "P2", Reason: "verified"}
			adjudicate := workflow.Event{ID: d.eventID(), Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave.ID, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{resolution}}}}
			accepted, _, _, err := d.f.submit(d.bindAdjudication(adjudicate), "", false)
			if err != nil || accepted.Status != "ACCEPTED" {
				t.Fatal("adjudication did not reach admission", accepted, err)
			}
			issued := driverState(t, d)
			if len(issued.PendingHostActions) != 1 {
				t.Fatal("adjudication did not sign exactly one native action", issued.PendingHostActions)
			}
			var original workflow.HostActionIntent
			for _, intent := range issued.PendingHostActions {
				original = intent
			}
			if original.Adapter == nil || original.Adapter.Operation != "op.workspace" {
				t.Fatal("adjudication did not sign a workspace action", original)
			}
			var originalInput workflow.WorkspaceParameters
			if err := decodeNativeParams(original, &originalInput); err != nil ||
				originalInput.Task == nil || originalInput.Task.Step != "development.repair" || originalInput.Start == "" || !issued.NativeActionWritable(original, d.f.definition) {
				t.Fatal("adjudication did not sign an executable workspace for the original repair", original.ActionID, err)
			}
			request := workflow.Event{ID: d.eventID(), Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: workflow.ControlValidation, Options: []workflow.AskOption{{ID: "approve", Label: "Choose remedy"}}, Validation: &workflow.ValidationRequest{Kind: "VALIDATION_DETAIL_DISPOSITION", Target: wave.ID, Remedies: []string{"REPAIR", "REQUEST_REQUIREMENT_CHANGE"}}}}
			accepted, d.run, err = submitDirectUser(t, d.f, request)
			if err != nil || accepted.Status != "ACCEPTED" {
				t.Fatal("remedy request was not accepted", accepted, err)
			}
			var selected bool
			for _, ask := range d.run.PendingAsks {
				if ask.Validation != nil && ask.Validation.Kind == "VALIDATION_DETAIL_DISPOSITION" {
					decide := workflow.Event{ID: d.eventID(), Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "approve", Validation: &workflow.ValidationDecision{Reason: "Clarify the required ordering before further repair", Digest: ask.Validation.Digest, StateRevision: d.run.Revision, Remedy: "REQUEST_REQUIREMENT_CHANGE"}}}
					accepted, d.run, err = submitDirectUser(t, d.f, decide)
					if err != nil || accepted.Status != "ACCEPTED" || accepted.RequestID != ask.RequestID {
						t.Fatal("original remedy decision was not accepted", accepted, err)
					}
					selected = true
					break
				}
			}
			if !selected || d.run.PendingRequirementAsk == nil {
				t.Fatal("remedy did not create the requirement barrier")
			}
			ask := *d.run.PendingRequirementAsk
			held := driverState(t, d)
			if !held.RequirementBarrierActive() || !reflect.DeepEqual(held.PendingHostActions[original.ActionID], original) || held.NativeActionWritable(original, d.f.definition) {
				t.Fatal("requirement barrier did not hold the original unexecuted repair workspace")
			}
			d.drive()
			before := driverState(t, d)
			if d.run.Next.Kind != workflow.KindAsk || d.run.PendingRequirementAsk == nil || d.run.PendingRequirementAsk.RequestID != ask.RequestID ||
				!reflect.DeepEqual(before.PendingHostActions, held.PendingHostActions) || !reflect.DeepEqual(before.PendingActions(), held.PendingActions()) ||
				!reflect.DeepEqual(before.Attempts, held.Attempts) || !reflect.DeepEqual(before.HostActionReceipts, held.HostActionReceipts) {
				t.Fatal("requirement barrier changed the original Ask, work, or execution identities")
			}
			originalParams, err := json.Marshal(original.Adapter.Params)
			if err != nil {
				t.Fatal(err)
			}
			document := validationDocument + "\n"
			revision := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(document)))
			work := []workflow.RequirementWorkDecision{}
			for _, w := range d.run.RequirementWork {
				disposition := workflow.RequirementWorkCarry
				if redo && w.Task == *originalInput.Task {
					disposition = workflow.RequirementWorkRedo
				}
				work = append(work, workflow.RequirementWorkDecision{Work: w, Disposition: disposition, Reason: "confirmed disposition of original work"})
			}
			intakeReceipt := driverState(t, d).CurrentIntakeConfirmation()
			if err := os.WriteFile(filepath.Join(d.f.root, intakeReceipt.RequirementSource), []byte(document), 0600); err != nil {
				t.Fatal(err)
			}
			intake, err := intakeFiles{}.prepareConfirmed(d.f.root, intakeReceipt, true)
			if err != nil {
				t.Fatal(err)
			}
			priorPlan := before.ReadinessProposal()
			pkg := workflow.RequirementDecisionPackage{Intake: &intake.IntakeCandidate, CandidateRevision: revision, DeltaDigest: "sha256:editorial", ImpactDigest: "sha256:unchanged-work", Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved, Impact: &workflow.RequirementImpact{ChangedItems: []string{"document formatting"}, CarryReasons: []string{"original ordering obligation and workspace inputs remain applicable"}}, RedoStartReadiness: true, RedoRoute: true, WorkDecisions: work}
			d.submit(workflow.Event{Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: workflow.ControlRequestRequirementChange, Request: workflow.RequestID(ask.RequestID), Token: d.run.PendingRequirementAsk.Token, Package: &pkg}})
			if d.run.PendingRequirementAsk.RequestID != ask.RequestID || d.run.PendingRequirementAsk.Package == nil {
				t.Fatal("package update replaced or failed to bind the existing Ask")
			}
			t.Logf("package bound to same ask=%s", ask.RequestID)
			decision := &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: d.run.PendingRequirementAsk.Token, Choice: choice}
			if choice == "proceed" {
				decision.Requirement = &workflow.RequirementDecisionPayload{RequirementDecisionPackage: workflow.RequirementDecisionPackage{Intake: pkg.Intake, CandidateRevision: revision, DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: pkg.Classification, Impact: pkg.Impact, RedoStartReadiness: pkg.RedoStartReadiness, RedoRoute: pkg.RedoRoute, WorkDecisions: work}, BaseRevision: d.revision, Reason: "Confirmed unchanged ordering requirement"}
			}
			confirmation := workflow.Event{Kind: workflow.KindDecide, Decide: decision}
			if choice == "proceed" {
				confirmation = confirmation.WithRequirementDocument(document)
			}
			d.submit(confirmation)
			if d.run.PendingRequirementAsk != nil {
				t.Fatal("resolved Ask retained the requirement barrier")
			}
			expected := d.revision
			if choice == "proceed" {
				expected = revision
			}
			if d.run.Review.RequirementRevision != expected {
				t.Fatalf("requirement=%s want %s", d.run.Review.RequirementRevision, expected)
			}
			refreshValidationPlan(d, priorPlan)
			if redo {
				state := driverState(t, d)
				if state.NativeActionCurrent(original, d.f.definition) || state.NativeActionWritable(original, d.f.definition) {
					t.Fatal("REDO retained execution authority for the original task")
				}
				d.drive()
				state = driverState(t, d)
				effect := state.ReconciledEffects[original.ActionID]
				if effect.Status != "SUPERSEDED" || effect.Intent == nil || effect.Intent.PayloadDigest != original.PayloadDigest {
					t.Fatal("replacement completion did not retain and retire the original responsibility")
				}
				if _, executed := state.HostActionReceipts[original.ActionID]; executed {
					t.Fatal("REDO executed the obsolete workspace")
				}
				_, repair := d.action("engine.repair.v7")
				// A single repair continues the run development workspace (dogfood 27).
				if repair.Binding.Task == *originalInput.Task || repair.Binding.WorkspaceID != originalInput.Resource.ID {
					t.Fatal("replacement borrowed the original task or left the run development workspace")
				}
				var replacementReceipt workflow.HostActionReceipt
				for id, receipt := range state.HostActionReceipts {
					intent := state.ReconciledEffects[id].Intent
					if intent == nil || intent.Adapter == nil || intent.Adapter.Operation != "op.workspace" {
						continue
					}
					params, err := json.Marshal(intent.Adapter.Params)
					if err != nil {
						t.Fatal(err)
					}
					var input workflow.WorkspaceParameters
					if err := json.Unmarshal(params, &input); err != nil {
						t.Fatal(err)
					}
					if input.Task != nil && *input.Task == repair.Binding.Task && input.Resource.ID == repair.Binding.WorkspaceID {
						replacementReceipt = receipt
					}
				}
				if replacementReceipt.Status != workflow.HostActionStatusExecuted || effect.ObservationDigest != replacementReceipt.Digest {
					t.Fatal("obsolete responsibility was not discharged by the actual replacement receipt")
				}
				d.reopen()
				d.drive()
				after := driverState(t, d)
				if after.ReconciledEffects[original.ActionID].ObservationDigest != replacementReceipt.Digest || len(after.HostActionReceipts) != len(state.HostActionReceipts) {
					t.Fatal("reopen changed replacement evidence or executed another workspace")
				}
				return
			}
			d.drive()
			beforeExecution := driverState(t, d)
			receipt, exists := beforeExecution.HostActionReceipts[original.ActionID]
			if !exists || receipt.Status != workflow.HostActionStatusExecuted || receipt.PayloadDigest != original.PayloadDigest {
				t.Fatal("carry did not complete the original signed responsibility")
			}
			effect := beforeExecution.ReconciledEffects[original.ActionID]
			if effect.Intent == nil {
				t.Fatal("original intent was not retained in reconciliation evidence")
			}
			retainedParams, err := json.Marshal(effect.Intent.Adapter.Params)
			if err != nil {
				t.Fatal(err)
			}
			if string(retainedParams) != string(originalParams) {
				t.Fatal("carry rewrote original parameters")
			}
			event, err := workflow.NewAdapterHostActionReceiptEvent(d.eventID(), receipt.ActionID, receipt.AdapterOperation, receipt.Provider, receipt.Correlation, receipt.PayloadDigest, receipt.Status, receipt.FailureClass, receipt.Reason, receipt.AdapterEvidence.Values)
			if err != nil {
				t.Fatal(err)
			}
			if accepted := d.submit(event); accepted.Status != "DUPLICATE" {
				t.Fatalf("original receipt was not idempotent: %+v", accepted)
			}
			d.reopen()
			d.drive()
			after := driverState(t, d)
			if after.HostActionReceipts[original.ActionID].Digest != receipt.Digest || len(after.HostActionReceipts) != len(beforeExecution.HostActionReceipts) {
				t.Fatal("reopen reexecuted the original workspace")
			}
			_, repair := d.action("engine.repair.v7")
			if repair.Binding.RequirementRevision != expected {
				t.Fatal("repair resumed against the wrong confirmed requirement")
			}
			t.Logf("resolved %s; current requirement=%s; repair resumed", choice, expected)
		})
	}
}

// A review copy ordered before a route addition stays the same responsibility:
// it is finished once and the review runs in it with the current cases.
func TestPendingReviewCopySurvivesRouteAddition(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for name, made := range map[string]bool{"ordered": false, "made before the record": true} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			base := snapshotRepoCommits(t, root)[0]
			d := nativeMasterAt(t, root, base, nil)
			passPreDevelopmentReviews(t, d, commandPlan())
			catalog, err := prompts.PackageRouteCandidates(d.f.admission.Target)
			if err != nil || len(catalog) < 2 {
				t.Fatal("fixture needs two installed ordinary gates", catalog, err)
			}
			d.confirmRoute(routeDecisionForGates([]string{settings.BlackboxQAID, catalog[0]}))
			d.drive()
			design, input := d.action("engine.qa.design.v6")
			manifest := simpleManifest(input)
			d.recordBusinessResult(design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
			state := driverState(t, d)
			var original workflow.HostActionIntent
			var parameters workflow.WorkspaceParameters
			for _, intent := range state.PendingHostActions {
				var p workflow.WorkspaceParameters
				if intent.Adapter != nil && intent.Adapter.Operation == "op.workspace" && decodeNativeParams(intent, &p) == nil && p.Resource.Role == "blackbox-review" {
					original, parameters = intent, p
				}
			}
			if original.ActionID == "" || parameters.Resource.ID == input.Binding.WorkspaceID {
				t.Fatal("the finished design did not order a separate review copy")
			}
			if made {
				if executed, complete, err := d.f.nativeEvidence(state, original, true); err != nil || !complete || executed.Workspace == nil {
					t.Fatal("the review copy was not made", complete, err)
				}
			}
			d.configureRoute(&plan.RouteDecision{Selected: []string{settings.BlackboxQAID, catalog[0], catalog[1]}})
			d.reopen()
			d.drive()
			state = driverState(t, d)
			effect := state.ReconciledEffects[original.ActionID]
			if _, pending := state.PendingHostActions[original.ActionID]; pending || effect.Status != "FULFILLED" || !reflect.DeepEqual(*effect.Intent, original) {
				t.Fatal("the ordered review copy was not finished as ordered", effect.Status)
			}
			_, review := d.action("engine.qa.review.rationale.v2")
			if review.Binding.WorkspaceID != parameters.Resource.ID || !reflect.DeepEqual(review.Manifest, state.Validation.Sets[qa.ReviewBlackbox].Manifest) {
				t.Fatal("the review does not run in its own copy with the current cases")
			}
			d.reopen()
			d.drive()
			after := driverState(t, d)
			if !reflect.DeepEqual(state.NativeResources, after.NativeResources) || !reflect.DeepEqual(state.HostActionReceipts, after.HostActionReceipts) {
				t.Fatal("reopening made the review copy again")
			}
		})
	}
}

// A batch commit executed while a requirement change was open leaves the
// workspace at that commit. Ordering the batch again starts from there.
func TestRedoneBatchStartsFromTheCommitMadeDuringRequirementChange(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := nativeMasterDriver(t)
	passPreDevelopmentReviews(t, d, commandPlan())
	d.confirmRoute(routeDecisionForGates([]string{"quality"}))
	d.drive()
	original, input := planBatchAction(d, "command")
	artifact := filepath.Join(input.Workspace.Path, input.Development.Batch.Artifacts[0])
	if err := os.WriteFile(artifact, []byte("package main\n\n// changed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d.recordBusinessResult(original, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
	state := driverState(t, d)
	var commit workflow.HostActionIntent
	for _, intent := range state.PendingHostActions {
		commit = intent
	}
	if len(state.PendingHostActions) != 1 || commit.Adapter == nil || commit.Adapter.Operation != "op.candidate" {
		t.Fatal("the finished batch did not sign exactly its commit", state.PendingHostActions)
	}
	if _, complete, err := d.f.nativeEvidence(state, commit, true); err != nil || !complete {
		t.Fatal("the batch commit did not execute", complete, err)
	}
	head, err := d.f.resourceWorkspace(state, state.NativeResources[input.Workspace.ID]).Resolve()
	if err != nil || head == state.NativeResources[input.Workspace.ID].Identity {
		t.Fatal("the batch commit did not move its workspace", head, err)
	}

	plan := state.ReadinessProposal()
	confirmValidationDocument(d, original, nil, validationDocument+"\n\n", false)
	if registered := driverState(t, d).NativeResources[input.Workspace.ID].Identity; registered != head {
		t.Fatalf("workspace stands at %s but is registered at %s", head, registered)
	}
	refreshValidationPlan(d, plan)
	d.drive()
	if replacement, _ := planBatchAction(d, "command"); replacement == original {
		t.Fatal("the redone batch did not receive its new dispatch")
	}
}
