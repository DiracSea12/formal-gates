package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"

	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	"formal-gates/internal/harness/workertest"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestReopenedChildOwnerCostAndReceipt(t *testing.T) {
	requireEndToEnd(t)
	if testkit.RunNativePackageTest(t) {
		return
	}
	for _, scenario := range []struct{ otherController, partialTranscript bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
		t.Run(fmt.Sprintf("other-controller-%t_partial-%t", scenario.otherController, scenario.partialTranscript), func(t *testing.T) {
			otherController, partialTranscript := scenario.otherController, scenario.partialTranscript
			root := t.TempDir()
			userHome := t.TempDir()
			t.Setenv("HOME", userHome)
			t.Setenv("USERPROFILE", userHome)
			testkit.ConfigureNativePaths(t, root, "codex")
			const original = "11111111-1111-4111-8111-111111111111"
			const current = "22222222-2222-4222-8222-222222222222"
			// The original Codex conversation starts the master and issues every
			// dispatch of the master and its child under its own permissions.
			master := ownerCostCodexMaster(t, root, snapshotRepoCommits(t, root)[0], original)
			master.f.dependencies.NativeConfigRoot = harness.NativeConfigRoot
			master.f.dependencies.NativeExecutionBinding = harness.NativeBinding
			parentPath, originalSession := ownerCostController(t, master.f, original, "original-turn")
			master.session = originalSession
			saveVerificationRoute(t, master, "blackbox", "quality", "security")
			meterReceiptDispatches(master, 3, 9, 4)
			passPreDevelopmentReviews(t, master, splitCommandPlan())
			var planDecisions []ControlInput
			for index, ask := range master.run.PendingAsks {
				if ask.Control != workflow.ControlReviewFindingDecision {
					t.Fatal("fixture expected original plan differences", ask)
				}
				planDecisions = append(planDecisions, ControlInput{Ask: index + 1, Choice: "CONFIRM"})
			}
			adoption, err := master.f.prepareReviewDecisions(planDecisions)
			if err != nil {
				t.Fatal(err)
			}
			// Bind this child's original meter at bootstrap, before automatic creation.
			if _, master.run, err = submitDirectUser(t, master.f, adoption.Event); err != nil {
				t.Fatal(err)
			}

			appendOwnerUsage := func(input, cached, output int) {
				t.Helper()
				appendHostWorkerRecord(t, parentPath, "event_msg", map[string]any{"type": "token_count", "info": map[string]any{"total_token_usage": map[string]int{"input_tokens": input, "cached_input_tokens": cached, "output_tokens": output}}})
			}
			appendOwnerUsage(100, 20, 10)
			if _, _, err := createdSliceFacade(t, master.f, "lane-core", OwnerBinding{Session: original, Transcript: parentPath, Provider: host.Codex}); err != nil {
				t.Fatal(err)
			}
			master.drive()
			child := receiptChild(t, master, "core", "lane-core")
			appendOwnerUsage(117, 22, 18)
			if partialTranscript {
				appendOwnerFragment(t, parentPath, `{"type":"event_msg","payload":{"type":"notice"`)
			}
			promoteReceiptChild(t, child)
			ready := publishReceiptChild(t, child)
			if partialTranscript {
				appendOwnerFragment(t, parentPath, "}}\n")
			}
			child.drive()
			master.drive()
			firstOwner := workflow.OwnerCost{Source: workflow.CostTranscript, TotalInputTokens: 17, InputCacheHitTokens: 2, InputCacheMissTokens: 15, OutputTokens: 8}
			if partialTranscript {
				firstOwner = workflow.OwnerCost{Source: workflow.CostUnavailable, Reason: "owner transcript has no complete trailing record", RecheckTranscript: true}
			}
			if ready.Receipt.Cost == nil || ready.Receipt.Cost.Owner == nil || *ready.Receipt.Cost.Owner != firstOwner {
				body, _ := json.Marshal(ready.Receipt.Cost)
				t.Fatalf("first checkpoint lost the original measured owner interval: %s", body)
			}
			frozenReceipt, err := json.Marshal(ready)
			if err != nil {
				t.Fatal(err)
			}

			home, err := os.UserHomeDir()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := settings.EditConfiguration(root, home, "project", driverState(t, master).ConfigurationName(), nil, func(c *settings.Configuration) error {
				if c.Execution == nil {
					c.Execution = map[string]settings.ExecutionChoice{}
				}
				c.Execution["gate"] = settings.ExecutionChoice{Provider: "codex", Model: "worker-model", ReasoningEffort: "high"}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			plan := driverState(t, master).ReadinessProposal()
			document := validationDocument + "\n"
			if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(document), 0600); err != nil {
				t.Fatal(err)
			}
			revision := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(document)))
			children := requirementChildChoices(t, master)
			for i := range children {
				if children[i].ChildRunID != child.f.runID {
					continue
				}
				children[i].ReceiptDisposition, children[i].CandidateDisposition = workflow.RequirementWorkRedo, workflow.RequirementWorkRedo
				for j := range children[i].WorkDecisions {
					if children[i].WorkDecisions[j].Work.Task.Step == "validation.gate" {
						children[i].WorkDecisions[j].Disposition = workflow.RequirementWorkRedo
					}
				}
			}
			intake, err := intakeFiles{}.prepareConfirmed(root, master.run.IntakeConfirmationReceipt, true)
			if err != nil {
				t.Fatal(err)
			}
			pkg := workflow.RequirementDecisionPackage{Intake: &intake.IntakeCandidate, CandidateRevision: revision, DeltaDigest: "sha256:confirmed-document", ImpactDigest: "sha256:child-revalidation", Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved, RedoTopology: true, RedoStartReadiness: driverState(t, master).FlowNodeEnabled(string(review.StartReadiness)), Children: children, Impact: &workflow.RequirementImpact{ChangedItems: []string{"confirmed document"}, TransitiveImpacts: []string{"fresh child gates"}, CarryReasons: []string{"development and route remain unchanged"}}}
			for _, work := range master.run.RequirementWork {
				pkg.WorkDecisions = append(pkg.WorkDecisions, workflow.RequirementWorkDecision{Work: work, Disposition: workflow.RequirementWorkCarry, Reason: "unchanged master inputs"})
			}
			request, err := testkit.NewRequirementRequestEvent(master.eventID(), pkg, workflow.AskOption{ID: "proceed", Label: "Confirm child revalidation"})
			if err != nil {
				t.Fatal(err)
			}
			master.submit(request)
			ask := master.run.PendingRequirementAsk
			master.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "proceed", Requirement: &workflow.RequirementDecisionPayload{RequirementDecisionPackage: workflow.RequirementDecisionPackage{Intake: pkg.Intake, CandidateRevision: revision, DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: pkg.Classification, RedoTopology: pkg.RedoTopology, RedoStartReadiness: pkg.RedoStartReadiness, WorkDecisions: pkg.WorkDecisions, Children: children, Impact: pkg.Impact}, BaseRevision: ask.BaseRevision, Reason: "confirm the complete changed and carried inventory"}}}.WithRequirementDocument(document))
			if state := driverState(t, child); state.SliceReceipt != nil || state.Cost == nil || state.Cost.Owner == nil || *state.Cost.Owner != firstOwner {
				t.Fatal("child reopening lost its original checkpoint cost", state.Cost)
			}
			refreshValidationPlan(master, plan)
			parentCostBefore := *driverState(t, master).Cost
			child.reopen()
			child.drive()
			ids := make([]string, 0, len(child.run.WorkerMaterials))
			for id := range child.run.WorkerMaterials {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			if len(ids) != 2 {
				t.Fatal("reopened child did not issue its two gate workers", ids)
			}
			first := child.run.WorkerMaterials[ids[0]]
			originalSource := child.f.dependencies.NativeUsageSource
			originalDirectories := map[string]bool{}
			for _, attempt := range driverState(t, child).Attempts {
				for _, execution := range attempt.Executions {
					originalDirectories[execution.Directory] = true
				}
			}
			bindHostWorkerDependencies(child.f)
			nativeSource := child.f.dependencies.NativeUsageSource
			child.f.dependencies.NativeUsageSource = func(provider, directory string, handle workflow.NativeHandle, request []byte) (string, error) {
				if originalDirectories[directory] {
					return originalSource(provider, directory, handle, request)
				}
				return nativeSource(provider, directory, handle, request)
			}
			reserved, err := child.f.prepareExecution(t.Context(), first.ActionID, originalSession)
			if err != nil || reserved.Kind != workflow.ExecutionStart {
				t.Fatal("original controller did not reserve its gate", err)
			}
			nativeHome := child.run.Settings.Values.Native["codexConfigRoot"]
			firstChild := "33333333-3333-4333-8333-333333333333"
			firstReference := ownerCostNativeGate(t, nativeHome, parentPath, firstChild, "first-gate-turn", *reserved)
			recordedHostWorker(t, child.f, *reserved, firstReference)
			beforeController, err := os.ReadFile(filepath.Join(child.f.stateDir, "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			for _, session := range []Session{originalSession, {Caller: host.Call{Provider: host.Codex, Session: firstChild, Turn: "first-gate-turn"}}} {
				if _, err := observeOwnerCostController(child.f, reserved.Ref, session); err != nil {
					t.Fatal("original controller or native child observation failed", err)
				}
			}
			afterController, err := os.ReadFile(filepath.Join(child.f.stateDir, "state.json"))
			if err != nil || !bytes.Equal(beforeController, afterController) {
				t.Fatal("original controller or native child observation changed owner cost or workflow state", err)
			}
			if otherController {
				_, session := ownerCostController(t, child.f, current, "current-turn")
				observed, err := observeOwnerCostController(child.f, reserved.Ref, session)
				if err != nil || observed.Kind != workflow.ExecutionObserve || observed.Ref != reserved.Ref || observed.Parent != original {
					t.Fatal("verified new controller did not observe the original child", observed, err)
				}
				state := driverState(t, child)
				if state.OwnerSession != original || state.OwnerTranscript != parentPath || state.Cost == nil || state.Cost.Owner == nil || state.Cost.Owner.Source != workflow.CostUnavailable || state.Cost.Owner.Reason != unmeteredControllerReason || state.Cost.Owner.UnmeteredSession != current || state.Cost.Owner.TotalInputTokens != firstOwner.TotalInputTokens || state.Cost.Owner.OutputTokens != firstOwner.OutputTokens {
					body, _ := json.Marshal(state.Cost.Owner)
					t.Fatalf("new controller %s observing original parent %s lost the measured prefix or unavailable source: %s", session.Parent, reserved.Parent, body)
				}
				before, err := os.ReadFile(filepath.Join(child.f.stateDir, "state.json"))
				if err != nil {
					t.Fatal(err)
				}
				child.reopen()
				if observed, err := observeOwnerCostController(child.f, reserved.Ref, session); err != nil || observed.Ref != reserved.Ref || observed.Kind != workflow.ExecutionObserve || observed.Parent != original {
					t.Fatal("reentry did not retain the original child", observed, err)
				}
				after, err := os.ReadFile(filepath.Join(child.f.stateDir, "state.json"))
				if err != nil || !bytes.Equal(before, after) {
					t.Fatal("repeated observation duplicated cost or business state", err)
				}
				const later = "55555555-5555-4555-8555-555555555555"
				_, laterSession := ownerCostController(t, child.f, later, "later-turn")
				if observed, err := observeOwnerCostController(child.f, reserved.Ref, laterSession); err != nil || observed.Ref != reserved.Ref || observed.Kind != workflow.ExecutionObserve || observed.Parent != original {
					t.Fatal("another verified controller could not observe the original child", observed, err)
				}
				if state := driverState(t, child); state.Cost.Owner.UnmeteredSession != current {
					t.Fatal("a later controller replaced the existing unavailable source witness", state.Cost.Owner)
				}
			}
			appendOwnerUsage(134, 23, 24)
			for i, id := range ids {
				operation, reference := *reserved, firstReference
				turn := "first-gate-turn"
				if i != 0 {
					prepared, err := child.f.prepareExecution(t.Context(), id, originalSession)
					if err != nil || prepared.Kind != workflow.ExecutionStart {
						t.Fatal("original controller did not claim the other gate", err)
					}
					operation, turn = *prepared, "second-gate-turn"
					reference = ownerCostNativeGate(t, nativeHome, parentPath, "44444444-4444-4444-8444-444444444444", turn, operation)
					recordedHostWorker(t, child.f, operation, reference)
				}
				completeOwnerCostNativeGate(t, child, operation, reference, turn)
			}
			child.drive()
			parent := driverState(t, master)
			receipt := parent.SliceReceipts[child.f.runID]
			want := workflow.OwnerCost{Source: workflow.CostTranscript, TotalInputTokens: 34, InputCacheHitTokens: 3, InputCacheMissTokens: 31, OutputTokens: 14}
			if otherController {
				want = firstOwner
				want.Source, want.Reason = workflow.CostUnavailable, unmeteredControllerReason
				want.UnmeteredSession = current
				want.RecheckTranscript = false
			}
			if receipt.Receipt.Cost == nil || receipt.Receipt.Cost.Owner == nil || *receipt.Receipt.Cost.Owner != want {
				t.Fatal("replacement receipt lost cumulative owner cost or source", receipt.Receipt.Cost)
			}
			if receipt.Digest == ready.Digest || receipt.Receipt.RequirementRevision != revision || !parent.SliceReceiptCurrent(receipt) || len(parent.SliceReceiptHistory) != 1 || !reflect.DeepEqual(parent.SliceReceiptHistory[0], ready) {
				t.Fatal("replacement rewrote the original frozen receipt")
			}
			historyReceipt, err := json.Marshal(parent.SliceReceiptHistory[0])
			if err != nil || !bytes.Equal(frozenReceipt, historyReceipt) {
				t.Fatal("replacement changed the original serialized receipt", err)
			}
			oldCost, newCost := ready.Receipt.Cost, receipt.Receipt.Cost
			if parent.Cost.TotalInputTokens-parentCostBefore.TotalInputTokens != newCost.TotalInputTokens-oldCost.TotalInputTokens || parent.Cost.InputCacheHitTokens-parentCostBefore.InputCacheHitTokens != newCost.InputCacheHitTokens-oldCost.InputCacheHitTokens || parent.Cost.InputCacheMissTokens-parentCostBefore.InputCacheMissTokens != newCost.InputCacheMissTokens-oldCost.InputCacheMissTokens || parent.Cost.OutputTokens-parentCostBefore.OutputTokens != newCost.OutputTokens-oldCost.OutputTokens {
				t.Fatal("replacement receipt did not add only its cumulative cost difference")
			}
			before, err := os.ReadFile(filepath.Join(master.f.stateDir, "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			child.reopen()
			child.drive()
			master.reopen()
			master.drive()
			after, err := os.ReadFile(filepath.Join(master.f.stateDir, "state.json"))
			if err != nil || !bytes.Equal(before, after) {
				t.Fatal("recovery repeated receipt acceptance or costs", err)
			}
		})
	}
}

func appendOwnerFragment(t *testing.T, path, text string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(text); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestTerminalOwnerCostRemainsFrozenDuringCleanup(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "owner.jsonl")
	writeTranscript(t, path, []string{intervalBaseLine})
	f := startIntervalRun(t, root, "terminal-owner", path)
	writeTranscript(t, path, []string{intervalBaseLine, intervalDuringLine})
	cancellation, err := f.PrepareControl(ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	receipt, _, err := f.SubmitConversationControl(host.Call{}, cancellation)
	if err != nil || receipt.EventID != string(cancellation.Event.ID) || receipt.Status != "ACCEPTED" {
		t.Fatalf("original cancellation was not accepted: %+v, %v", receipt, err)
	}
	state, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.freezeCleanupSummary(state.State); err != nil {
		t.Fatal(err)
	}
	first, err := f.readTerminalIntent()
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	writeTranscript(t, path, []string{intervalBaseLine, intervalDuringLine, intervalLaterLine})
	f, err = testDependencies().Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.freezeCleanupSummary(state.State); err != nil {
		t.Fatal(err)
	}
	second, err := f.readTerminalIntent()
	if err != nil {
		t.Fatal(err)
	}
	retained, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if frozen.State.Cost == nil || frozen.State.Cost.Owner == nil || !reflect.DeepEqual(frozen.State.Cost, retained.State.Cost) || first.OwnerStartedAt != second.OwnerStartedAt || first.OwnerEndedAt != second.OwnerEndedAt {
		t.Fatal("terminal cleanup changed the frozen owner interval")
	}
}

// ownerCostCodexMaster starts a Codex master controlled by the given
// conversation. The master binds the session alone, so the conversation's
// transcript is metered only by the child bound to it.
func ownerCostCodexMaster(t *testing.T, root, base, controller string) *validationDriver {
	t.Helper()
	revision := fmt.Sprintf("%x", sha256.Sum256([]byte(validationDocument)))
	receipt := testReceipt()
	receipt.RequirementRevision, receipt.Artifacts[0].Revision = revision, revision
	if err := CompleteIntakeClarification(&receipt); err != nil {
		t.Fatal(err)
	}
	admission := testAdmission(t, root, "candidate", "sha256:package", "codex")
	ensureEditableConfiguration(t, root)
	f, run, err := startWithSelectedIntake(t, StartOptions{Root: root, Owner: OwnerBinding{Session: controller}, Admission: admission, Request: StartRequest{RunID: "validation", Provider: "codex", BaseSnapshot: base, IntakeConfirmationReceipt: receipt}})
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{t: t, f: f, run: run, revision: revision, provider: f.admission.Provider, git: f.vcs}
	retainNativeEvidence(t, f)
	d.drive()
	return d
}

func ownerCostController(t *testing.T, f *Application, session, turn string) (string, Session) {
	t.Helper()
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(run.Settings.Values.Native["codexConfigRoot"], "sessions", "2026", "10", "25", "rollout-controller-"+session+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	record, err := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": session, "source": "vscode", "cwd": f.root}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(record, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "task_started", "turn_id": turn})
	appendHostWorkerRecord(t, path, "turn_context", map[string]any{"turn_id": turn, "model": "controller-model", "effort": "high", "approval_policy": "never", "permission_profile": json.RawMessage(codexFullAccess)})
	thread, err := host.ReadCodexThread(path)
	if err != nil || thread.ValidateIdentity(session, "") != nil || thread.SourceSubagent || len(thread.Turns) != 1 || thread.Turns[0].ID != turn {
		t.Fatal("original controller rollout has no matching root conversation and turn", err)
	}
	metadata, err := json.Marshal(map[string]any{"x-codex-turn-metadata": map[string]string{"thread_id": session, "turn_id": turn}})
	if err != nil {
		t.Fatal(err)
	}
	caller, err := host.ReadCall(metadata, nil)
	if err != nil || caller.Provider != host.Codex || caller.Session != session || caller.Turn != turn {
		t.Fatal("original controller metadata lost its caller identity", err)
	}
	return path, Session{Caller: caller, Provider: caller.Provider, Parent: caller.Session, ReceiveOperations: func() bool { return true }}
}

func observeOwnerCostController(f *Application, ref workflow.ExecutionRef, session Session) (workflow.ExecutionOperation, error) {
	session.ObserveOnly = true
	if _, err := f.AdmitAndAdvance(context.Background(), session); err != nil {
		return workflow.ExecutionOperation{}, err
	}
	return f.ExecutionOperation(ref)
}

func ownerCostNativeGate(t *testing.T, nativeHome, parentPath, child, turn string, operation workflow.ExecutionOperation) host.Invocation {
	t.Helper()
	path := writeHostWorkerRollout(t, nativeHome, child, operation.Parent, turn, operation.Choice.Model, operation.Choice.ReasoningEffort, operation.Locator)
	appendHostWorkerRecord(t, parentPath, "event_msg", map[string]any{"type": "item_completed", "thread_id": operation.Parent, "turn_id": "original-turn", "item": map[string]any{"type": "SubAgentActivity", "agent_thread_id": child, "agent_path": "/root/" + operation.Locator}})
	return host.Invocation{Provider: host.Codex, Parent: operation.Parent, Session: child, Transcript: path, AgentPath: "/root/" + operation.Locator}
}

func completeOwnerCostNativeGate(t *testing.T, child *validationDriver, operation workflow.ExecutionOperation, reference host.Invocation, turn string) {
	t.Helper()
	issued, ok := driverState(t, child).WorkerInput(operation.Material.ActionID, child.f.definition)
	if !ok {
		t.Fatal("original native gate input is unavailable")
	}
	decisions := make([]map[string]any, len(issued.RequirementPoints))
	for i := range decisions {
		decisions[i] = map[string]any{"status": "PASS", "evidence": "The documented requirement was verified"}
	}
	answer, err := json.Marshal(map[string]any{"findings": []any{}, "requirements": decisions})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := workertest.Tool(operation.Directory, "submit", reference.Session, answer, hostWorkerServices(child.f)); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, reference.Transcript, "event_msg", map[string]any{"type": "task_complete", "turn_id": turn})
	result := recordedHostWorker(t, child.f, operation, reference)
	child.run = result.Run
	accepted := driverState(t, child).Results[operation.Material.ActionID]
	if accepted.Execution != operation.Ref || accepted.Outcome != workflow.OutcomePass {
		t.Fatal("original native gate was not accepted", accepted)
	}
}
