package app

import (
	"encoding/json"
	"errors"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/lifecycle"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestTerminalControlReplayPreservesAcceptedEvents(t *testing.T) {
	requireEndToEnd(t)
	if testkit.RunNativePackageTest(t) {
		return
	}
	isolatedHome := t.TempDir()
	t.Setenv("HOME", isolatedHome)
	t.Setenv("USERPROFILE", isolatedHome)
	t.Setenv("LOCALAPPDATA", isolatedHome)
	t.Setenv("APPDATA", isolatedHome)
	t.Setenv("XDG_CACHE_HOME", isolatedHome)
	t.Setenv("XDG_CONFIG_HOME", isolatedHome)
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	d := startValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil)
	request, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	request.Event.Request.Adoption = nil
	requestReceipt, run, err := d.f.SubmitConversationControl(host.Call{}, request)
	if err != nil {
		t.Fatal(err)
	}
	d.run = run
	decision, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, run, workflow.ControlAbort), Choice: "abort", Reason: "Fixture user stops this run"})
	if err != nil {
		t.Fatal(err)
	}
	decisionReceipt, run, err := d.f.SubmitConversationControl(host.Call{}, decision)
	if err != nil {
		t.Fatal(err)
	}
	d.run = run
	d.drive()
	if d.run.Status != "ABORTED" {
		t.Fatalf("abort did not complete: %s", d.run.Status)
	}
	f, err := testDependencies().Open(root, d.f.runID)
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(f.stateDir, "state.json")
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("terminal state was not cleaned: %v", err)
	}
	before, err := os.ReadFile(terminalSummaryPath(f.stateDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		candidate ControlCandidate
		receipt   workflow.Acceptance
	}{{request, requestReceipt}, {decision, decisionReceipt}} {
		for i := 0; i < 2; i++ {
			for _, submit := range []func(ControlCandidate) (workflow.Acceptance, Run, error){func(candidate ControlCandidate) (workflow.Acceptance, Run, error) {
				return f.SubmitControl(host.Call{}, candidate, nil)
			}, func(candidate ControlCandidate) (workflow.Acceptance, Run, error) {
				return f.SubmitUserControl(host.Call{}, candidate, func(any) error { t.Fatal("replay requested another decision"); return nil })
			}, func(candidate ControlCandidate) (workflow.Acceptance, Run, error) {
				return f.SubmitConversationControl(host.Call{}, candidate)
			}} {
				receipt, terminal, err := submit(item.candidate)
				if err != nil || !reflect.DeepEqual(receipt, item.receipt) || terminal.Status != "ABORTED" {
					t.Fatalf("accepted control replay: %+v %s %v", receipt, terminal.Status, err)
				}
			}
		}
	}
	changed := decision
	changedDecision := *decision.Event.Decide
	changedDecision.Choice = "different"
	changed.Event.Decide = &changedDecision
	if _, _, err := f.SubmitControl(host.Call{}, changed, nil); err == nil || !strings.Contains(err.Error(), string(workflow.CodeDuplicateEventMismatch)) {
		t.Fatalf("changed event replay: %v", err)
	}
	unknown := decision
	unknown.Event.ID = "never-accepted"
	if _, _, err := f.SubmitControl(host.Call{}, unknown, nil); err == nil || !strings.Contains(err.Error(), string(workflow.CodeNotInitialized)) {
		t.Fatalf("unaccepted terminal event: %v", err)
	}
	foreign := decision
	foreign.Root = t.TempDir()
	if _, _, err := f.SubmitControl(host.Call{}, foreign, nil); err == nil {
		t.Fatal("foreign control candidate was accepted")
	}
	after, err := os.ReadFile(terminalSummaryPath(f.stateDir))
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("control replay changed terminal evidence: %v", err)
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("control replay recreated active state: %v", err)
	}
}

// Terminal reads and accepted-event replay expose retained review facts without
// changing the immutable summary or recreating active state.
func TestTerminalReadsRetainReviewFacts(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	d := startValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil)
	passPreDevelopmentReviews(t, d, commandPlan())
	want := d.run.Review
	want.PlanProposal = nil
	if len(want.Actions) != 2 || want.RequirementRevision != d.revision {
		t.Fatalf("active review precondition: %+v", want)
	}
	for _, action := range want.Actions {
		if action.Completed != 1 || action.BaseLimit != 3 || action.ExtraAuthorized != 0 || action.EffectiveLimit != 3 || action.Remaining != 2 || len(action.Grants) != 0 || action.RawResults != 1 || action.Adjudications != 0 || action.Corrections != 0 || action.EffectiveStatus != "PASS" || len(action.Candidates) != 1 || action.EffectiveSource != action.Candidates[0].ResultDigest {
			t.Fatalf("completed typed PASS facts: %+v", action)
		}
	}
	request := testkit.RequestEvent(d.eventID(), workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Abort"})
	d.submit(request)
	token, err := d.f.Freshness(string(request.ID))
	if err != nil {
		t.Fatal(err)
	}
	decided, err := workflow.NewDecideEvent(d.eventID(), workflow.RequestID(request.ID), token, "abort")
	if err != nil {
		t.Fatal(err)
	}
	accepted := d.submit(decided)
	d.drive()
	if d.run.Status != "ABORTED" {
		t.Fatalf("typed abort did not complete: %s", d.run.Status)
	}
	f, err := testDependencies().Open(root, d.f.runID)
	if err != nil {
		t.Fatal(err)
	}
	summary, err := f.readSummary()
	if err != nil {
		t.Fatal(err)
	}
	if summary.Termination == nil {
		t.Fatal("terminal summary has no retained state")
	}
	for index, series := range []review.Series{summary.Termination.ReviewSeries.ProductReview, summary.Termination.ReviewSeries.StartReadiness} {
		if series.Completed() != want.Actions[index].Completed || series.Effective.Source != want.Actions[index].EffectiveSource {
			t.Fatalf("retained authority changed: %+v", series)
		}
	}
	before, err := os.ReadFile(terminalSummaryPath(f.stateDir))
	if err != nil {
		t.Fatal(err)
	}
	check := func(name string, run Run) {
		t.Helper()
		if run.Status != "ABORTED" || !reflect.DeepEqual(run.Review, want) {
			t.Errorf("%s lost retained review facts: status=%s review=%+v", name, run.Status, run.Review)
		}
	}
	for _, entry := range []struct {
		name string
		read func() (Run, error)
	}{{"Show", f.Show}, {"Drive", f.Drive}} {
		run, err := entry.read()
		if err != nil {
			t.Fatal(err)
		}
		check(entry.name, run)
	}
	next, err := f.Next()
	if err != nil || next.Kind != workflow.KindComplete {
		t.Fatalf("terminal next: %+v %v", next, err)
	}
	again, replayed, err := f.Submit(decided)
	if err != nil || !reflect.DeepEqual(again, accepted) {
		t.Fatalf("accepted terminal event replay: %+v %v", again, err)
	}
	check("Submit replay", replayed)
	after, err := os.ReadFile(terminalSummaryPath(f.stateDir))
	if err != nil || string(before) != string(after) {
		t.Fatalf("terminal reads changed summary bytes: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.stateDir, "state.json")); !os.IsNotExist(err) {
		t.Fatalf("terminal reads recreated active state: %v", err)
	}
}

// Each supported abort control preserves its accepted business identity while
// signed workers finish through their original lifecycle and typed receipts.
func TestTerminalAbortDecisionSurvivesLaterHostFacts(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, control := range []workflow.ControlKind{workflow.ControlAbort, workflow.ControlRecovery} {
		t.Run(string(control), func(t *testing.T) {
			root := t.TempDir()
			base := snapshotRepoCommits(t, root)[0]
			d := plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), "blackbox", "quality")
			type acceptedEvent struct {
				event   workflow.Event
				receipt workflow.Acceptance
			}
			var accepted []acceptedEvent
			submit := func(event workflow.Event) workflow.Acceptance {
				t.Helper()
				receipt := d.submit(event)
				accepted = append(accepted, acceptedEvent{event, receipt})
				return receipt
			}
			qa, _ := d.action("engine.qa.design.v6")
			d.receipt(qa)
			operation, err := fixtureExecution(t, d.f, qa)
			if err != nil {
				t.Fatal(err)
			}
			submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionRunning, "", string(d.eventID())))
			var requestID string
			id, _ := d.action("engine.development.batch.v6")
			d.receipt(id)
			operation, err = fixtureExecution(t, d.f, id)
			if err != nil {
				t.Fatal(err)
			}
			submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionRunning, "", string(d.eventID())))
			if control == workflow.ControlRecovery {
				number := 0
				for index, action := range workerActionOrder(driverState(t, d).WorkerInputs(d.f.definition)) {
					if action == id {
						number = index + 1
					}
				}
				d.run, err = d.f.RequestWorkerHandoff(host.Call{}, number, "The user asks to transfer this unfinished developer")
				if err != nil {
					t.Fatal(err)
				}
				for _, ask := range d.run.PendingAsks {
					if ask.Control == workflow.ControlRecovery {
						requestID = ask.RequestID
					}
				}
				if requestID == "" {
					t.Fatal("original handoff decision was not published")
				}
			} else {
				request := testkit.RequestEvent(d.eventID(), control, workflow.AskOption{ID: "abort", Label: "Abort run"})
				submit(request)
				requestID = string(request.ID)
			}
			token, err := d.f.Freshness(requestID)
			if err != nil {
				t.Fatal(err)
			}
			final := workflow.Event{ID: d.eventID(), Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(requestID), Token: token, Choice: "abort"}}
			original := submit(final)
			d.reopen()
			d.drive()
			if d.run.Status != "ABORTING" {
				t.Fatalf("signed responsibility ended early: %s", d.run.Status)
			}
			for _, path := range []string{terminalIntentPath(d.f.stateDir), terminalSummaryPath(d.f.stateDir)} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("terminal evidence published with signed responsibility pending: %s %v", path, err)
				}
			}
			ended := map[string]string{}
			for _, intent := range d.run.AdapterIntents {
				if intent.Operation != workflow.HostActionTerminateAgent || intent.Terminate == nil {
					t.Fatal("unexpected abort operation", intent)
				}
				operation, err := d.f.ExecutionOperation(intent.Terminate.Execution)
				if err != nil {
					t.Fatal(err)
				}
				event := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCancelled, string(d.eventID()))
				submit(event)
				ended[operation.Ref.ExecutionID] = event.Execution.Source
			}
			snapshot, err := d.f.currentOrTerminalState()
			if err != nil {
				t.Fatal(err)
			}
			authority, ok := snapshot.State.AbortDecision()
			if !ok || authority.Control != control || authority.EventID != string(final.ID) || authority.Revision != original.Revision {
				t.Fatalf("accepted abort authority changed: %+v", authority)
			}
			d.reopen()
			d.drive()
			if d.run.Status != "ABORTED" {
				t.Fatalf("resolved abort did not finish: %s", d.run.Status)
			}
			summary, err := d.f.readSummary()
			if err != nil {
				t.Fatal(err)
			}
			digest, err := final.Digest()
			if err != nil {
				t.Fatal(err)
			}
			if summary.LastEvent == nil || summary.LastEvent.Digest != digest || !reflect.DeepEqual(summary.LastEvent.Acceptance, original) {
				t.Fatalf("original terminal business receipt replaced: %+v", summary.LastEvent)
			}
			if summary.Termination == nil {
				t.Fatal("terminal summary lost the State event ledger")
			}
			for id, original := range snapshot.State.Events {
				if !reflect.DeepEqual(summary.Termination.Events[id], original) {
					t.Fatal("later host facts changed or disappeared from the event ledger")
				}
			}
			for id, record := range summary.Termination.Events {
				if _, existed := snapshot.State.Events[id]; !existed && record.Acceptance.Kind != string(workflow.KindHostActionReceipt) {
					t.Fatalf("cleanup added an unrelated event: %+v", record)
				}
			}
			before, err := os.ReadFile(terminalSummaryPath(d.f.stateDir))
			if err != nil {
				t.Fatal(err)
			}
			for executionID, source := range ended {
				verification, err := VerifyExecutionLifecycle(root, d.run.RunID, executionID)
				if err != nil || verification.Outcome != lifecycle.Verified || verification.ExecutionID != executionID || verification.Source != source || !verification.StopObserved {
					t.Fatalf("archived original execution is unavailable: %+v %v", verification, err)
				}
			}
			for _, item := range accepted {
				again, _, err := d.f.Submit(item.event)
				if err != nil || !reflect.DeepEqual(again, item.receipt) {
					t.Fatalf("original event %s replay changed: %+v %v", item.event.ID, again, err)
				}
			}
			d.reopen()
			d.drive()
			after, err := os.ReadFile(terminalSummaryPath(d.f.stateDir))
			if err != nil || string(before) != string(after) {
				t.Fatalf("terminal bytes changed on replay/reopen: %v", err)
			}
		})
	}
}

// Accepted events retain their original receipts across every terminal cleanup seam.
func TestTerminalEventReceiptSurvivesCleanup(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, seam := range []string{"before-cleanup", "after-cleanup", "intent-before-cleanup", "cleanup-before-summary", "summary-before-intent-removal"} {
		t.Run(seam, func(t *testing.T) {
			d := nativeMasterDriver(t)
			for id := range d.run.PendingActions {
				d.receipt(id)
			}
			request := testkit.RequestEvent(d.eventID(), workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Abort"})
			earlier := d.submit(request)
			token, err := d.f.Freshness(string(request.ID))
			if err != nil {
				t.Fatal(err)
			}
			final := workflow.Event{ID: d.eventID(), Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(request.ID), Token: token, Choice: "abort"}}
			first, run, err := submitDirectUser(t, d.f, final)
			if err != nil {
				t.Fatal(err)
			}
			d.run = run
			settleAbortForPublication(t, d)
			if seam == "after-cleanup" {
				d.drive()
			} else if seam != "before-cleanup" {
				snapshot, err := d.f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				if err := d.f.freezeCleanupSummary(snapshot.State); err != nil {
					t.Fatal(err)
				}
				summary, err := d.f.readTerminalIntent()
				if err != nil {
					t.Fatal(err)
				}
				if seam != "intent-before-cleanup" {
					if err := d.f.store.CleanupTerminal(); err != nil {
						t.Fatal(err)
					}
				}
				if seam == "summary-before-intent-removal" {
					if err := d.f.writeSummaryValue(summary); err != nil {
						t.Fatal(err)
					}
				}
				if seam == "cleanup-before-summary" {
					unreadable := terminalSummaryPath(d.f.stateDir)
					if err := os.Mkdir(unreadable, 0o700); err != nil {
						t.Fatal(err)
					}
					_, err := d.f.dependencies.Open(d.f.root, d.run.RunID)
					var readErr *os.PathError
					if !errors.As(err, &readErr) || readErr.Path != unreadable {
						t.Fatalf("run open bypassed an unreadable published summary: %v", err)
					}
					if err := os.Remove(unreadable); err != nil {
						t.Fatal(err)
					}
				}
			}
			d.reopen()
			summaryBefore, _ := os.ReadFile(terminalSummaryPath(d.f.stateDir))
			intentBefore, _ := os.ReadFile(terminalIntentPath(d.f.stateDir))
			stateBefore, _ := os.ReadFile(filepath.Join(d.f.stateDir, "state.json"))
			again, run, err := d.f.Submit(final)
			if err != nil {
				t.Fatalf("original receipt lost at %s: %v", seam, err)
			}
			expected, _ := json.Marshal(first)
			actual, _ := json.Marshal(again)
			if string(expected) != string(actual) {
				t.Fatalf("stable receipt changed: %s != %s", expected, actual)
			}
			previous, _, err := d.f.Submit(request)
			if err != nil {
				t.Fatalf("earlier accepted event lost at %s: %v", seam, err)
			}
			previousWant, _ := json.Marshal(earlier)
			previousGot, _ := json.Marshal(previous)
			if string(previousWant) != string(previousGot) {
				t.Fatalf("earlier receipt changed: %s != %s", previousWant, previousGot)
			}
			if seam == "after-cleanup" || seam == "summary-before-intent-removal" {
				if run.Status != "ABORTED" {
					t.Fatalf("terminal not published: %s", run.Status)
				}
			} else if run.Status != "FINALIZING_CLEANUP" {
				t.Fatalf("premature terminal publication: %s", run.Status)
			}
			conflict := final
			payload := *final.Decide
			payload.Choice = "different"
			conflict.Decide = &payload
			_, _, err = d.f.Submit(conflict)
			if err == nil {
				t.Fatal("same ID with different digest accepted")
			}
			var rejected *workflow.RejectedError
			if !errors.As(err, &rejected) || rejected.Code != workflow.CodeDuplicateEventMismatch {
				t.Fatalf("wrong replay conflict: %v", err)
			}
			next := final
			next.ID = d.eventID()
			if _, _, err = d.f.Submit(next); err == nil {
				t.Fatal("new terminal event accepted")
			}
			summaryAfter, _ := os.ReadFile(terminalSummaryPath(d.f.stateDir))
			intentAfter, _ := os.ReadFile(terminalIntentPath(d.f.stateDir))
			stateAfter, _ := os.ReadFile(filepath.Join(d.f.stateDir, "state.json"))
			if string(summaryBefore) != string(summaryAfter) || string(intentBefore) != string(intentAfter) || string(stateBefore) != string(stateAfter) {
				t.Fatal("replay/refusal rewrote durable evidence")
			}
			d.drive()
			if d.run.Status != "ABORTED" {
				t.Fatalf("cleanup recovery failed: %s", d.run.Status)
			}
			summary, err := d.f.readSummary()
			if err != nil {
				t.Fatal(err)
			}
			digest, err := final.Digest()
			if err != nil {
				t.Fatal(err)
			}
			if summary.LastEvent == nil || summary.LastEvent.Digest != digest || summary.LastEvent.Acceptance.EventID != string(final.ID) {
				t.Fatalf("summary lost original final identity: %+v", summary.LastEvent)
			}
			raw, _ := json.Marshal(summary.LastEvent.Acceptance)
			if string(raw) != string(expected) {
				t.Fatal("summary lost final stable acceptance content")
			}
			if summary.Termination == nil || summary.Termination.Events[string(final.ID)].Digest != digest {
				t.Fatal("summary lost original termination event evidence")
			}
			if got, _ := json.Marshal(summary.Termination.Events[string(request.ID)].Acceptance); string(got) != string(previousWant) {
				t.Fatal("summary lost earlier event acceptance content")
			}
		})
	}
}
