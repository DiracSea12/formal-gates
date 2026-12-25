package app

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

// 本文件验证 run 的终态完成机制：终态收口以「终 wave COMPLETE＋候选
// 晋升绑定（内容与已验证最终候选相等）」为共同事实，验证收集期晋升被意图准
// 入拒绝（零 Git 副作用）；两事实齐备后 Drive 核验交付并相变到终态；终态后的
// 重入 Drive 只读。

// concludePromoted 把 run 推进到 COMPLETE：验证收集期晋升被拒（wave
// 未 COMPLETE——准入在先，零 Git 副作用、无意图落账），补齐 gate 结果使 wave
// COMPLETE 后晋升收敛，最终 Drive 核验交付到达终态。返回到达终态的驱动。
func concludePromoted(t *testing.T) *validationDriver {
	t.Helper()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root, "implementation", "reviewed changes")[0]
	d := plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), "blackbox", "quality")
	d.reviewReady()
	if _, err := d.f.PrepareCandidate(""); err == nil || !strings.Contains(err.Error(), "final validation wave to be COMPLETE") {
		t.Fatalf("promotion during collection: %v", err)
	}
	snap, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if pendingPromotionSource(snap.State) != "" {
		t.Fatalf("rejected promotion left an intent behind: %q", pendingPromotionSource(snap.State))
	}
	qa, qi := d.action("engine.qa.execution.v4")
	gate, gi := d.action("engine.gate.v3")
	report := executionFor(qi)
	tool, environment := workflow.ExecutionIdentities(qi.ExecutionFacts)
	d.business(qa, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Execution: &report, Tool: tool, Environment: environment})
	d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
	wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
	if wave.Status != "COMPLETE" {
		t.Fatalf("wave status = %s, want COMPLETE after the final gate result", wave.Status)
	}
	promoted := d.run.PromotedSnapshot
	if promoted == testkit.FrozenSnapshot {
		t.Fatalf("multi-commit promotion kept the base identity: %s", promoted)
	}
	d.drive()
	if d.run.Status != "COMPLETE" {
		t.Fatalf("run status = %s, want COMPLETE (next = %+v)", d.run.Status, d.run.Next)
	}
	if d.run.PromotedSnapshot != promoted {
		t.Fatalf("promoted snapshot = %s, want %s", d.run.PromotedSnapshot, promoted)
	}
	return d
}

// TestTerminalCompletionConvergesAfterWaveConclusionAndPromotion：收集期晋升被
// 拒后，wave 完成与晋升绑定两个事实齐备时，Drive 把 run 收口到 COMPLETE 且引
// 擎 phase 进入 TERMINAL。
func TestTerminalCompletionConvergesAfterWaveConclusionAndPromotion(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := concludePromoted(t)
	summary, err := d.f.readSummary()
	if err != nil {
		t.Fatal(err)
	}
	if summary.Termination == nil || summary.Termination.Phase != workflow.PhaseTerminal {
		t.Fatalf("engine phase = %s, want TERMINAL", summary.Termination.Phase)
	}
}

// TestTerminalCompletionRequiresWaveConclusionAndPromotion：收口的两个事实各
// 缺其一都不达终态——wave 未完成时晋升被拒（不得出现「先绑定后收集」的交
// 错）；wave 完成而未晋升时晋升等待 Operator fact 仍在。
func TestTerminalCompletionRequiresWaveConclusionAndPromotion(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	t.Run("promotion rejected before wave conclusion", func(t *testing.T) {
		root := testkit.ShortRoot(t)
		base := snapshotRepoCommits(t, root, "implementation", "reviewed changes")[0]
		d := plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), "blackbox", "quality")
		d.reviewReady()
		if _, err := d.f.PrepareCandidate(""); err == nil || !strings.Contains(err.Error(), "final validation wave to be COMPLETE") {
			t.Fatalf("promotion with the wave unresolved: %v", err)
		}
		d.drive()
		if d.run.Status == "COMPLETE" {
			t.Fatal("terminal reached with the wave unresolved")
		}
		wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
		if wave.Status == "COMPLETE" {
			t.Fatal("premise lost: the wave already concluded")
		}
		snap, err := d.f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		if snap.State.Phase == workflow.PhaseTerminal {
			t.Fatal("engine phase reached TERMINAL with the wave unresolved")
		}
		if snap.State.PromotedSnapshot() != "" || pendingPromotionSource(snap.State) != "" {
			t.Fatalf("rejected promotion bound state: promoted=%q pending=%q", snap.State.PromotedSnapshot(), pendingPromotionSource(snap.State))
		}
	})
	t.Run("wave conclusion without promotion", func(t *testing.T) {
		root := testkit.ShortRoot(t)
		base := snapshotRepoCommits(t, root, "implementation", "reviewed changes")[0]
		d := plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), "blackbox", "quality")
		d.reviewReady()
		qa, qi := d.action("engine.qa.execution.v4")
		gate, gi := d.action("engine.gate.v3")
		report := executionFor(qi)
		tool, environment := workflow.ExecutionIdentities(qi.ExecutionFacts)
		d.business(qa, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Execution: &report, Tool: tool, Environment: environment})
		d.recordBusinessResult(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
		shown, err := d.f.Show()
		d.run = shown
		if err != nil {
			t.Fatal(err)
		}
		if d.run.Status == "COMPLETE" {
			t.Fatal("terminal reached without candidate promotion")
		}
		promotionWait := false
		if d.run.Next.Operator != nil {
			for _, fact := range d.run.Next.Operator.Facts {
				if fact.Key == "validation" && strings.Contains(fact.Value, "candidate promotion") {
					promotionWait = true
				}
			}
		}
		if !promotionWait {
			t.Fatalf("terminal boundary = %+v, want promotion wait", d.run.Next)
		}
	})
}

// TestTerminalDriveReplayIsReadOnly：终态后的重入 Drive 只读——不 bump
// revision、不改写权威状态字节，也不改写已落盘的终态摘要字节。
func TestTerminalDriveReplayIsReadOnly(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := concludePromoted(t)
	revision := d.run.Revision
	statePath := filepath.Join(d.f.stateDir, "state.json")
	summaryPath := filepath.Join(d.f.stateDir, "terminal-summary.json")
	stateBefore, err := os.ReadFile(statePath)
	if !os.IsNotExist(err) {
		t.Fatalf("terminal active state: %v", err)
	}
	summaryBefore, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatal(err)
	}
	d.drive()
	if d.run.Status != "COMPLETE" {
		t.Fatalf("terminal replay status = %s, want COMPLETE", d.run.Status)
	}
	if d.run.Revision != revision {
		t.Fatalf("terminal replay bumped revision %d -> %d", revision, d.run.Revision)
	}
	d.f.dependencies.NativeConfigRoot = func(string, settings.Values) (string, error) {
		t.Fatal("completed evidence requires no live controller permission")
		return "", nil
	}
	shell := host.Call{Provider: host.Codex, Session: codexShellThread, Shell: true}
	if run, err := d.f.DriveAs(shell); err != nil || run.Status != "COMPLETE" || run.Revision != revision {
		t.Fatal("terminal shell replay lost the completed run", run.Status, run.Revision, err)
	}
	stateAfter, err := os.ReadFile(statePath)
	if !os.IsNotExist(err) {
		t.Fatalf("replayed active state: %v", err)
	}
	if !bytes.Equal(stateBefore, stateAfter) {
		t.Fatal("terminal replay rewrote the authoritative state bytes")
	}
	summaryAfter, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(summaryBefore, summaryAfter) {
		t.Fatal("terminal replay rewrote the immutable terminal summary bytes")
	}
}

func TestTerminalDeliveryRetainsRetiredRecovery(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := testkit.ShortRoot(t)
	base := snapshotRepoCommits(t, root, "implementation")[0]
	d := plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), "blackbox", "quality")
	d.reviewReady()
	old, _ := d.action("engine.qa.execution.v4")
	d.receipt(old)
	operation, err := fixtureExecution(t, d.f, old)
	if err != nil {
		t.Fatal(err)
	}
	failed := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionFailed, string(d.eventID()))
	accepted := d.submit(failed)
	offer := d.run.PendingAsks[askPosition(t, d.run, workflow.ControlRecovery)-1]
	initial := driverState(t, d)
	ask := initial.PendingAsks[offer.RequestID]
	if ask.Execution == nil || *ask.Execution != operation.Ref || offer.Token == "" || len(initial.RecoverableResults[old]) == 0 {
		t.Fatal("native failure did not expose the original recovery request")
	}
	stale, err := testkit.NewDecideEvent(d.eventID(), workflow.RequestID(ask.RequestID), offer.Token, "fresh")
	if err != nil {
		t.Fatal(err)
	}

	continueBusinessNode(d, "qa-execution:BLACKBOX")
	d.drive()
	retired := driverState(t, d)
	if !reflect.DeepEqual(retired.PendingAsks[ask.RequestID], ask) || retired.PendingAskCurrent(ask, d.f.definition) {
		t.Fatal("QA continuation did not retain the retired recovery request")
	}
	var rejection *workflow.RejectedError
	if _, _, err := submitDirectUser(t, d.f, stale); !errors.As(err, &rejection) || rejection.Code != workflow.CodeEventNotCurrent {
		t.Fatal("retired recovery did not reject its original choice as stale", err)
	}
	qa, qi := d.action("engine.qa.execution.v4")
	if qa == old {
		t.Fatal("QA continuation reused the retired action")
	}
	report := executionFor(qi)
	d.business(qa, nativeExecutionResult(qi, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Execution: &report}))
	gate, gi := d.gateAction("quality")
	d.recordBusinessResult(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
	beforeCleanup := driverState(t, d)
	if beforeCleanup.ResourcesCleaned() || beforeCleanup.CandidatePromotion != nil {
		t.Fatal("final result did not establish the boundary before promotion and cleanup")
	}
	request := testkit.RequestEvent(d.eventID(), workflow.ControlAbort, workflow.AskOption{ID: "cancel", Label: "Keep running"}, workflow.AskOption{ID: "abort", Label: "Abort"})
	requested, _, err := submitDirectUser(t, d.f, request)
	if err != nil {
		t.Fatal(err)
	}
	pending := driverState(t, d)
	if current := pending.PendingAsks[string(request.ID)]; current.RequestID != string(request.ID) || !pending.PendingAskCurrent(current, d.f.definition) {
		t.Fatal("abort request did not create a current choice")
	}
	cancel, err := testkit.NewDecideEvent(d.eventID(), workflow.RequestID(request.ID), requested.FreshnessToken, "cancel")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := submitDirectUser(t, d.f, cancel); err != nil {
		t.Fatal(err)
	}
	d.drive()
	if d.run.Status != "COMPLETE" || d.run.Termination == nil || !d.run.Termination.DeliveryComplete(d.f.definition) || !d.run.Termination.ResourcesCleaned() {
		t.Fatal("original delivery and cleanup did not complete")
	}
	summary, err := d.f.readSummary()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(summary.Termination.PendingAsks[ask.RequestID], ask) || !reflect.DeepEqual(summary.Termination.RecoverableResults[old], initial.RecoverableResults[old]) {
		t.Fatal("terminal summary lost the original recovery or failure evidence")
	}
	for _, check := range []struct {
		name   string
		change func(*workflow.State)
	}{
		{"current choice", func(s *workflow.State) {
			s.PendingAsks, s.Decisions = pending.PendingAsks, pending.Decisions
		}},
		{"unclean resources", func(s *workflow.State) { s.NativeResources = beforeCleanup.NativeResources }},
		{"missing promotion", func(s *workflow.State) { s.CandidatePromotion = beforeCleanup.CandidatePromotion }},
	} {
		t.Run(check.name, func(t *testing.T) {
			state := *summary.Termination
			check.change(&state)
			incomplete := summary
			incomplete.Termination = &state
			if d.f.terminalEvidenceComplete(incomplete) {
				t.Fatal("incomplete evidence passed terminal verification")
			}
		})
	}

	summaryPath := terminalSummaryPath(d.f.stateDir)
	before, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatal(err)
	}
	intentPath := terminalIntentPath(d.f.stateDir)
	// Restore the durable intent at the seam between retiring state and removing the intent.
	if err := os.WriteFile(intentPath, before, 0600); err != nil {
		t.Fatal(err)
	}
	d.reopen()
	if _, ok, err := d.f.RetiredTerminal(); err != nil || ok {
		t.Fatal("pending cleanup was treated as fully retired", err)
	}
	d.drive()
	if _, err := os.Stat(intentPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("terminal recovery left the original intent", err)
	}
	if run, ok, err := d.f.RetiredTerminal(); err != nil || !ok || run.Revision != summary.Revision || run.Status != "COMPLETE" {
		t.Fatal("recovered run did not retain its terminal identity", err)
	}
	if replay, _, err := d.f.Submit(failed); err != nil || !reflect.DeepEqual(replay, accepted) {
		t.Fatal("replaying the original failure changed its receipt", err)
	}
	after, err := os.ReadFile(summaryPath)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("terminal recovery or replay changed the immutable summary", err)
	}
}
