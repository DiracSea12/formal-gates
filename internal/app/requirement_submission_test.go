package app

import (
	"encoding/json"
	"formal-gates/internal/host"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func TestRejectedRequirementRevisionLeavesOriginalState(t *testing.T) {
	d := startValidationDriver(t, nil)
	var work []WorkChoice
	for range d.run.RequirementWork {
		work = append(work, WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "The original work remains valid."})
	}
	candidate, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &RequirementChangeInput{Classification: workflow.RequirementClassificationPreserved, Work: work}})
	if err != nil {
		t.Fatal(err)
	}
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.f.SubmitConversationControl(host.Call{}, candidate); err == nil {
		t.Fatal("identical materials were accepted as a revision")
	}
	after, err := d.f.engine.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("rejected complete revision left a pending Ask or changed the original state", err)
	}
	if paths, err := OriginalPayloadPaths(d.f.controlPayloadDirectory(d.run)); err != nil || len(paths) != 0 {
		t.Fatal("rejected complete revision retained an unaccepted control payload", paths, err)
	}
}

func TestRequirementRevisionReusesPendingAskWithoutExplicitPosition(t *testing.T) {
	d := startValidationDriver(t, nil)
	barrier, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err := d.f.SubmitConversationControl(host.Call{}, barrier)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d.f.root, "requirements.md"), []byte(validationDocument+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var work []WorkChoice
	for range run.RequirementWork {
		work = append(work, WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "Formatting preserves the original duties."})
	}
	candidate, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &RequirementChangeInput{Classification: workflow.RequirementClassificationPreserved, Work: work, Impact: workflow.RequirementImpact{ChangedItems: []string{"wording"}, CarryReasons: []string{"The documented behavior is unchanged."}}}})
	if err != nil {
		t.Fatal(err)
	}
	if string(candidate.Event.Request.Request) != run.PendingRequirementAsk.RequestID {
		t.Fatalf("revision did not bind original Ask: %+v", candidate.Event.Request)
	}
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = d.f.SubmitConversationControl(host.Call{}, candidate)
	if err != nil {
		t.Fatal(err)
	}
	after, err := d.f.engine.Load()
	if err != nil || after.Revision != before.Revision+1 || len(after.State.Events) != len(before.State.Events)+1 || len(after.State.PendingAsks) != len(before.State.PendingAsks) || run.PendingRequirementAsk != nil {
		t.Fatal("complete revision was not adopted once on the original Ask", err)
	}
}

func TestRepeatedRequirementBarrierNamesOriginalAsk(t *testing.T) {
	d := startValidationDriver(t, nil)
	request, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err := d.f.SubmitConversationControl(host.Call{}, request)
	if err != nil {
		t.Fatal(err)
	}
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange}); err == nil || !strings.Contains(err.Error(), run.PendingRequirementAsk.RequestID) || !strings.Contains(err.Error(), "请用 drive 处理它交回的对应工作项") {
		t.Fatal("duplicate barrier did not name the real pending request", err)
	}
	duplicate := testkit.RequestEvent("duplicate-barrier", workflow.ControlRequestRequirementChange, workflow.AskOption{ID: "proceed", Label: "Revise"}, workflow.AskOption{ID: "abort", Label: "Keep"})
	if _, err := d.f.engine.Submit(duplicate, runstate.Observation{UserConfirmed: true}); err == nil || !strings.Contains(err.Error(), run.PendingRequirementAsk.RequestID) {
		t.Fatal("raw duplicate barrier did not name the real pending request", err)
	}
	after, err := d.f.engine.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("duplicate requirement barrier changed authoritative state", err)
	}
}

func TestRequirementRevisionConcurrentCandidatesCommitOneCompleteDecision(t *testing.T) {
	d := startValidationDriver(t, nil)
	if err := os.WriteFile(filepath.Join(d.f.root, "requirements.md"), []byte(validationDocument+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	input := ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &RequirementChangeInput{Classification: workflow.RequirementClassificationPreserved, Impact: workflow.RequirementImpact{ChangedItems: []string{"wording"}, CarryReasons: []string{"The behavior stays unchanged."}}}}
	for range d.run.RequirementWork {
		input.Requirement.Work = append(input.Requirement.Work, WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "The original duty remains valid."})
	}
	first, err := d.f.PrepareControl(input)
	if err != nil {
		t.Fatal(err)
	}
	input.Reason = "Adopt the same complete revision."
	second, err := d.f.PrepareControl(input)
	if err != nil {
		t.Fatal(err)
	}
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	candidates := []ControlCandidate{first, second}
	accepted := make([]workflow.Acceptance, 2)
	errors := make([]error, 2)
	var wait sync.WaitGroup
	for i := range candidates {
		wait.Add(1)
		go func(i int) {
			defer wait.Done()
			accepted[i], _, errors[i] = d.f.SubmitConversationControl(host.Call{}, candidates[i])
		}(i)
	}
	wait.Wait()
	winner := -1
	for i, err := range errors {
		if err == nil {
			if winner != -1 {
				t.Fatal("two distinct candidates committed")
			}
			winner = i
		}
	}
	if winner == -1 {
		t.Fatal("neither complete revision was accepted", errors)
	}
	paths, err := OriginalPayloadPaths(d.f.controlPayloadDirectory(d.run))
	if err != nil || len(paths) != 1 {
		t.Fatal("concurrent candidates retained an unaccepted control payload", paths, err)
	}
	body, err := os.ReadFile(paths[0])
	var retained ControlCandidate
	if err != nil || json.Unmarshal(body, &retained) != nil || retained.Event.ID != candidates[winner].Event.ID {
		t.Fatal("the retained payload does not belong to the accepted candidate", err)
	}
	after, err := d.f.engine.Load()
	if err != nil || after.Revision != before.Revision+1 || len(after.State.Events) != len(before.State.Events)+1 || len(after.State.RequirementRevisions) != len(before.State.RequirementRevisions)+1 {
		t.Fatal("concurrent candidates left a partial request or duplicate revision", errors, err)
	}
	for _, ask := range after.State.PendingAsks {
		if ask.Control == workflow.ControlRequestRequirementChange && !ask.Resolved {
			t.Fatal("concurrent candidate left a requirement Ask")
		}
	}
	reopened, err := testDependencies().Open(d.f.root, d.run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if replay, _, err := reopened.SubmitConversationControl(host.Call{}, candidates[winner]); err != nil || !reflect.DeepEqual(accepted[winner], replay) {
		t.Fatal("reopened revision lost its exact acceptance", replay, err)
	}
	if _, _, err := reopened.SubmitConversationControl(host.Call{}, candidates[1-winner]); err == nil {
		t.Fatal("a rejected concurrent candidate was accepted on replay")
	}
	unchanged, err := reopened.engine.Load()
	if err != nil || !reflect.DeepEqual(after, unchanged) {
		t.Fatal("replay or stale candidate changed the committed state", err)
	}
}

func TestRequirementScopeChangeRequiresRouteReconfirmationAtSubmission(t *testing.T) {
	for _, entry := range []string{"request", "adoption"} {
		t.Run(entry, func(t *testing.T) {
			d := newValidationDriver(t, "quality")
			planBatchAction(d, "command")
			if !d.run.Review.RouteConfirmed {
				t.Fatal("fixture lacks confirmed route")
			}
			barrier, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange})
			if err != nil {
				t.Fatal(err)
			}
			_, run, err := d.f.SubmitConversationControl(host.Call{}, barrier)
			if err != nil {
				t.Fatal(err)
			}
			d.run = run
			if err := os.WriteFile(filepath.Join(d.f.root, "requirements.md"), []byte(strings.ReplaceAll(validationDocument, "命令验证输入。", "命令验证输入并输出诊断。")), 0600); err != nil {
				t.Fatal(err)
			}
			change := &RequirementChangeInput{Classification: workflow.RequirementClassificationChanged, Redo: []string{"start-readiness", "route"}, Impact: workflow.RequirementImpact{ChangedItems: []string{"the unit deliverable includes a diagnostic"}}}
			for range run.RequirementWork {
				change.Work = append(change.Work, WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "The original inputs are carried pending the new plan."})
			}
			candidate, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: change})
			if err != nil {
				t.Fatal(err)
			}
			candidate.Event.Request.Adoption = nil
			pkg := *candidate.Event.Request.Package
			var event workflow.Event
			if entry == "request" {
				candidate.Event.Request.Package.RedoRoute = false
				event = candidate.Event
			} else {
				_, run, err = submitFixtureEvent(t, d.f, candidate.Event)
				if err != nil {
					t.Fatal(err)
				}
				ask := run.PendingRequirementAsk
				event = workflow.Event{ID: d.eventID(), Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "proceed", Requirement: &workflow.RequirementDecisionPayload{RequirementDecisionPackage: workflow.RequirementDecisionPackage{Intake: pkg.Intake, CandidateRevision: pkg.CandidateRevision, DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: pkg.Classification, RedoStartReadiness: pkg.RedoStartReadiness, Impact: pkg.Impact, WorkDecisions: pkg.WorkDecisions}, BaseRevision: ask.BaseRevision}}}.WithRequirementDocument(strings.ReplaceAll(validationDocument, "命令验证输入。", "命令验证输入并输出诊断。"))
			}
			before, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := submitFixtureEvent(t, d.f, event); err == nil || !strings.Contains(err.Error(), "must also redo route") {
				t.Fatal("changed scope bypassed route reconfirmation", err)
			}
			after, err := d.f.engine.Load()
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatal("rejected scope changed authoritative state", err)
			}
		})
	}
}

// The program prepares a revision completely: a meaning-preserving edit keeps
// the confirmed route and carries the work, and a changed meaning includes
// every redo it requires without the operator naming any item.
func TestRequirementPreparationDerivesRedoAndWork(t *testing.T) {
	d := newValidationDriver(t, "quality")
	planBatchAction(d, "command")
	before := driverState(t, d)
	if !before.ReviewSeries.ProductReview.FirstPass || !before.ReviewSeries.StartReadiness.FirstPass {
		t.Fatal("fixture lacks applicable review passes")
	}
	if err := os.WriteFile(filepath.Join(d.f.root, "requirements.md"), []byte(validationDocument+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	changed, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &RequirementChangeInput{Classification: workflow.RequirementClassificationChanged}})
	if err != nil {
		t.Fatal(err)
	}
	readiness := driverState(t, d).FlowNodeEnabled("start-readiness")
	if pkg := changed.Event.Request.Package; !pkg.RedoRoute || pkg.RedoStartReadiness != readiness {
		t.Fatalf("changed meaning omitted its required redo: %+v", pkg)
	}
	preserved, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Requirement: &RequirementChangeInput{Impact: workflow.RequirementImpact{ChangedItems: []string{"document formatting"}, CarryReasons: []string{"all requirement and plan meanings are unchanged"}}}})
	if err != nil {
		t.Fatal(err)
	}
	pkg := preserved.Event.Request.Package
	if pkg.Classification != workflow.RequirementClassificationPreserved || pkg.RedoRoute || pkg.RedoTopology || pkg.RedoStartReadiness || pkg.RedoProductReview || len(pkg.WorkDecisions) != len(d.run.RequirementWork) {
		t.Fatalf("meaning-preserving revision was not prepared as a carry: %+v", pkg)
	}
	for _, choice := range pkg.WorkDecisions {
		if choice.Disposition != workflow.RequirementWorkCarry {
			t.Fatalf("meaning-preserving revision redid work: %+v", choice)
		}
	}
	_, run, err := d.f.SubmitConversationControl(host.Call{}, preserved)
	if err != nil {
		t.Fatal(err)
	}
	if !run.Review.RouteConfirmed || run.PendingRequirementAsk != nil {
		t.Fatal("meaning-preserving revision reopened the confirmed route")
	}
	after := driverState(t, &validationDriver{t: t, f: d.f})
	if !after.ReviewSeries.ProductReview.FirstPass || !after.ReviewSeries.StartReadiness.FirstPass || !reflect.DeepEqual(before.Topology, after.Topology) || !reflect.DeepEqual(before.DispatchBindings, after.DispatchBindings) {
		t.Fatal("formatting inventory discarded applicable review passes, topology or work identity")
	}
}
