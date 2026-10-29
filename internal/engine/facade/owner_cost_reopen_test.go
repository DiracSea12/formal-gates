package facade

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"

	"formal-gates/internal/cost"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestReopenedChildOwnerCostAndReceipt(t *testing.T) {
	requireEndToEnd(t)
	for _, scenario := range []struct{ otherController, partialTranscript bool }{{false, false}, {true, false}, {false, true}, {true, true}} {
		t.Run(fmt.Sprintf("other-controller-%t_partial-%t", scenario.otherController, scenario.partialTranscript), func(t *testing.T) {
			otherController, partialTranscript := scenario.otherController, scenario.partialTranscript
			root := t.TempDir()
			t.Setenv("HOME", root)
			t.Setenv("USERPROFILE", root)
			testkit.ConfigureNativePaths(t, root, "codex")
			master := ownerCostCodexMaster(t, root, snapshotRepoCommits(t, root)[0])
			saveVerificationRoute(t, master, "blackbox", "quality", "security")
			meterReceiptDispatches(master, 3, 9, 4)
			passPreDevelopmentReviews(t, master, splitCommandPlan())
			master.control(protocol.ControlConfirmTopology, "split", protocol.ReviewDecisionPayload{Topology: splitTopologyDecision(protocol.ACOwner{AC: "AC-001", Owner: "lane-core"})})

			const original = "11111111-1111-4111-8111-111111111111"
			const current = "22222222-2222-4222-8222-222222222222"
			parentPath, originalMetadata := writeCodexController(t, master.f, original, "original-turn")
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
			promoteReceiptChild(t, child)
			appendOwnerUsage(117, 22, 18)
			if partialTranscript {
				appendOwnerFragment(t, parentPath, `{"type":"event_msg","payload":{"type":"notice"`)
			}
			ready := publishReceiptChild(t, child)
			if partialTranscript {
				appendOwnerFragment(t, parentPath, "}}\n")
			}
			child.drive()
			master.drive()
			firstOwner := cost.OwnerCost{Source: cost.SourceTranscript, TotalInputTokens: 17, InputCacheHitTokens: 2, InputCacheMissTokens: 15, OutputTokens: 8}
			if partialTranscript {
				firstOwner = cost.OwnerCost{Source: cost.SourceUnavailable, Reason: "owner transcript has no complete trailing record", RecheckTranscript: true}
			}
			if ready.Receipt.Cost == nil || ready.Receipt.Cost.Owner == nil || *ready.Receipt.Cost.Owner != firstOwner {
				t.Fatal("first checkpoint lost the original measured owner interval", ready.Receipt.Cost)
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
				children[i].ReceiptDisposition, children[i].CandidateDisposition = protocol.RequirementWorkRedo, protocol.RequirementWorkRedo
				for j := range children[i].WorkDecisions {
					if children[i].WorkDecisions[j].Work.Task.Step == "validation.gate" {
						children[i].WorkDecisions[j].Disposition = protocol.RequirementWorkRedo
					}
				}
			}
			intake, err := prepareConfirmedIntake(root, master.run.IntakeConfirmationReceipt, true)
			if err != nil {
				t.Fatal(err)
			}
			pkg := protocol.RequirementDecisionPackage{Intake: &intake.IntakeCandidate, CandidateRevision: revision, DeltaDigest: "sha256:confirmed-document", ImpactDigest: "sha256:child-revalidation", Source: protocol.RequirementSourceUserInitiated, Classification: protocol.RequirementClassificationPreserved, Children: children, Impact: &protocol.RequirementImpact{ChangedItems: []string{"confirmed document"}, TransitiveImpacts: []string{"fresh child gates"}, CarryReasons: []string{"development and route remain unchanged"}}}
			for _, work := range master.run.RequirementWork {
				pkg.WorkDecisions = append(pkg.WorkDecisions, protocol.RequirementWorkDecision{Work: work, Disposition: protocol.RequirementWorkCarry, Reason: "unchanged master inputs"})
			}
			request, err := protocol.NewRequirementRequestEvent(master.eventID(), pkg, protocol.AskOption{ID: "proceed", Label: "Confirm child revalidation"})
			if err != nil {
				t.Fatal(err)
			}
			master.submit(request)
			ask := master.run.PendingRequirementAsk
			master.submit(protocol.Event{Kind: protocol.KindDecide, Decide: &protocol.DecidePayload{Request: protocol.RequestID(ask.RequestID), Token: ask.Token, Choice: "proceed", Requirement: &protocol.RequirementDecisionPayload{Intake: pkg.Intake, BaseRevision: ask.BaseRevision, CandidateRevision: revision, DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: pkg.Classification, WorkDecisions: pkg.WorkDecisions, Children: children, Impact: pkg.Impact, Reason: "confirm the complete changed and carried inventory"}}}.WithRequirementDocument(document))
			if state := driverState(t, child); state.SliceReceipt != nil || state.Cost == nil || state.Cost.Owner == nil || *state.Cost.Owner != firstOwner {
				t.Fatal("child reopening lost its original checkpoint cost", state.Cost)
			}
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
			reserved, err := child.f.PrepareHostWorker(first, "", original, originalMetadata)
			if err != nil || reserved.Operation != "start" {
				t.Fatal("original controller did not reserve its gate", err)
			}
			nativeHome := child.run.Settings.Values.Native["codexConfigRoot"]
			firstChild := "33333333-3333-4333-8333-333333333333"
			firstPath := ownerCostNativeGate(t, nativeHome, parentPath, original, firstChild, "first-gate-turn", first)
			if otherController {
				_, metadata := writeCodexController(t, child.f, current, "current-turn")
				observed, err := child.f.PrepareHostWorker(first, "", current, metadata)
				if err != nil || observed.Operation != "" || observed.Identity != firstChild {
					t.Fatal("verified new controller did not observe the original child", observed, err)
				}
				state := driverState(t, child)
				if state.OwnerSession != original || state.OwnerTranscript != parentPath || state.Cost == nil || state.Cost.Owner == nil || state.Cost.Owner.Source != cost.SourceUnavailable || state.Cost.Owner.Reason != unmeteredControllerReason || state.Cost.Owner.UnmeteredSession != current || state.Cost.Owner.TotalInputTokens != firstOwner.TotalInputTokens || state.Cost.Owner.OutputTokens != firstOwner.OutputTokens {
					t.Fatal("new controller lost the original measured prefix or unavailable source", state.Cost)
				}
				before, err := os.ReadFile(filepath.Join(child.f.stateDir, "state.json"))
				if err != nil {
					t.Fatal(err)
				}
				child.reopen()
				if observed, err := child.f.PrepareHostWorker(first, "", current, metadata); err != nil || observed.Identity != firstChild || observed.Operation != "" {
					t.Fatal("reentry did not retain the original child", observed, err)
				}
				after, err := os.ReadFile(filepath.Join(child.f.stateDir, "state.json"))
				if err != nil || !bytes.Equal(before, after) {
					t.Fatal("repeated observation duplicated cost or business state", err)
				}
				const later = "55555555-5555-4555-8555-555555555555"
				_, laterMetadata := writeCodexController(t, child.f, later, "later-turn")
				if observed, err := child.f.PrepareHostWorker(first, "", later, laterMetadata); err != nil || observed.Identity != firstChild || observed.Operation != "" {
					t.Fatal("another verified controller could not observe the original child", observed, err)
				}
				if state := driverState(t, child); state.Cost.Owner.UnmeteredSession != current {
					t.Fatal("a later controller replaced the existing unavailable source witness", state.Cost.Owner)
				}
			}
			appendOwnerUsage(134, 23, 24)
			for i, id := range ids {
				material := child.run.WorkerMaterials[id]
				workerID, turn, path, directory := firstChild, "first-gate-turn", firstPath, reserved.Directory
				if i != 0 {
					workerID, turn = "44444444-4444-4444-8444-444444444444", "second-gate-turn"
					prepared, err := child.f.PrepareHostWorker(material, "", original, originalMetadata)
					if err != nil || prepared.Operation != "start" {
						t.Fatal("original controller did not reserve the other gate", err)
					}
					directory = prepared.Directory
					path = ownerCostNativeGate(t, nativeHome, parentPath, original, workerID, turn, material)
				}
				completeOwnerCostNativeGate(t, child, material, nativeHome, workerID, turn, path, directory)
			}
			child.drive()
			parent := driverState(t, master)
			receipt := parent.SliceReceipts[child.f.runID]
			want := cost.OwnerCost{Source: cost.SourceTranscript, TotalInputTokens: 34, InputCacheHitTokens: 3, InputCacheMissTokens: 31, OutputTokens: 14}
			if otherController {
				want = firstOwner
				want.Source, want.Reason = cost.SourceUnavailable, unmeteredControllerReason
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
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	writeTranscript(t, path, []string{intervalBaseLine, intervalDuringLine})
	abortRun(t, &validationDriver{t: t, f: f, run: run})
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
	writeTranscript(t, path, []string{intervalBaseLine, intervalDuringLine, intervalLaterLine})
	f, err = Open(root, f.runID)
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
	if first.Cost == nil || first.Cost.Owner == nil || second.Cost == nil || second.Cost.Owner == nil || *first.Cost.Owner != *second.Cost.Owner || first.OwnerStartedAt != second.OwnerStartedAt || first.OwnerEndedAt != second.OwnerEndedAt {
		t.Fatal("terminal cleanup changed the frozen owner interval")
	}
}

func ownerCostCodexMaster(t *testing.T, root, base string) *validationDriver {
	t.Helper()
	revision := fmt.Sprintf("%x", sha256.Sum256([]byte(validationDocument)))
	receipt := testReceipt()
	receipt.RequirementRevision, receipt.Artifacts[0].Revision = revision, revision
	if err := CompleteIntakeClarification(&receipt); err != nil {
		t.Fatal(err)
	}
	admission := testAdmission(t, root, "candidate", "sha256:package", "codex")
	ensureEditableConfiguration(t, root)
	f, run, err := startWithSelectedIntake(t, StartOptions{Root: root, Capacity: 16, Admission: admission, Request: StartRequest{RunID: "validation", Provider: "codex", BaseSnapshot: base, IntakeConfirmationReceipt: receipt}})
	if err != nil {
		t.Fatal(err)
	}
	d := &validationDriver{t: t, f: f, run: run, revision: revision, provider: f.admission.Provider, git: f.vcs, fullTestConfirmation: confirmTinyProjectFullTests}
	retainNativeEvidence(t, f)
	d.drive()
	return d
}

func ownerCostNativeGate(t *testing.T, nativeHome, parentPath, parent, child, turn string, material WorkerMaterial) string {
	t.Helper()
	path := writeHostWorkerRollout(t, nativeHome, child, parent, turn, "worker-model", "high")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	body = bytes.ReplaceAll(body, []byte("/root/original-worker"), []byte("/root/"+HostWorkerTaskName(material)))
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerTask(t, path, turn, "/root/"+HostWorkerTaskName(material), HostWorkerDispatchPrompt(material, ""))
	appendHostWorkerRecord(t, parentPath, "event_msg", map[string]any{"type": "item_completed", "thread_id": parent, "turn_id": "original-turn", "item": map[string]any{"type": "SubAgentActivity", "agent_thread_id": child, "agent_path": "/root/" + HostWorkerTaskName(material)}})
	return path
}

func completeOwnerCostNativeGate(t *testing.T, child *validationDriver, material WorkerMaterial, nativeHome, workerID, turn, path, directory string) {
	t.Helper()
	if _, err := child.f.ClaimHostWorker(material, "", workerID, nativeHome, turn); err != nil {
		t.Fatal(err)
	}
	issued, ok := driverState(t, child).WorkerInput(material.ActionID, child.f.definition)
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
	if _, err := harness.InvokeHostWorkerTool(directory, "submit", workerID, answer, harness.ExecutionServices{Admit: AdmitExecution}); err != nil {
		t.Fatal(err)
	}
	appendHostWorkerRecord(t, path, "event_msg", map[string]any{"type": "task_complete", "turn_id": turn})
	if err := child.f.ObserveWorkerStart(material, directory, child.f.HostWorkerStartEvidence); err != nil {
		t.Fatal(err)
	}
	source, err := harness.HostWorkerResultSource(directory)
	if err != nil {
		t.Fatal(err)
	}
	accepted, run, err := child.f.SubmitWorkerResult(WorkerResultEventID(material, ""), material, directory, source, harness.NativeWorkerResultEvidence)
	if err != nil || accepted.Status != "ACCEPTED" {
		t.Fatalf("original native gate was not accepted: %+v %v", accepted, err)
	}
	child.run = run
}
