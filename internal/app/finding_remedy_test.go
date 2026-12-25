package app

// Finding corrections preserve the distinction between disposition and a
// requirement-confirmed remedy through submission, recovery, and replay.

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
)

func TestFindingSeverityCorrectionKeepsConfirmedRemedy(t *testing.T) {
	t.Parallel()
	d := startValidationDriver(t, nil)
	var id string
	for key, pending := range d.run.PendingActions {
		if pending.ReviewSeries == review.ProductReview {
			id = key
		}
	}
	if id == "" {
		t.Fatal("product review missing")
	}
	d.receipt(id)
	raw, err := testkit.NewReviewWorkerResultEvent(d.eventID(), id, d.host(), "original-source", workflow.ReviewResultEvidence{
		Action: review.ProductReview, DispatchID: id, RequirementRevision: d.revision, Status: "PASS",
		Findings: []review.Finding{{Severity: "P2", Title: "命令标题缺少输入行为", Message: "Clarify the requirement title to identify its input command behavior", NormalPath: "Read the confirmed command requirement", ActualError: "The title does not identify the command behavior"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	d.submit(raw)
	verifyReviewFixture(t, d, raw)
	candidate, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, workflow.ControlReviewFindingDecision), Choice: "confirm", Reason: "Confirm the bounded title clarification"})
	if err != nil {
		t.Fatal(err)
	}
	if _, d.run, err = submitControlWithHost(t, d.f, candidate); err != nil {
		t.Fatal(err)
	}
	if d.run.Review.Actions[0].Candidates[0].Findings[0].Revised {
		t.Fatal("finding confirmation alone completed its remedy")
	}
	path := filepath.Join(d.f.root, "requirements.md")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(data), "### REQ-001：命令", "### REQ-001：命令输入行为", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	unchanged := false
	change, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Ask: askPosition(t, d.run, workflow.ControlRequestRequirementChange), Requirement: &RequirementChangeInput{
		Revisions: []RevisionStatement{{Change: "REQ-001 的标题写明输入行为", MeaningChanged: &unchanged}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, d.run, err = submitControlWithHost(t, d.f, change); err != nil {
		t.Fatal(err)
	}
	if d.run.Revision != change.Run.Revision+1 || d.run.PendingRequirementAsk != nil {
		t.Fatal("complete title remedy did not commit exactly once")
	}
	if !d.run.Review.Actions[0].Candidates[0].Findings[0].Revised {
		t.Fatal("confirmed original remedy not complete")
	}
	before := d.run.Review.Actions[0].Completed
	correction := ControlInput{Request: workflow.ControlReviewFindingDecision, Review: 1, Candidate: 1, Finding: 1, Choice: "reseveritize", Severity: "P3", SeverityRationale: "The title clarification is editorial and has no effect on normal execution", Reason: "Correct severity only; retain the original finding and remedy"}
	request, err := d.f.PrepareControl(correction)
	if err != nil {
		t.Fatal(err)
	}
	accepted, updated, err := submitControlWithHost(t, d.f, request)
	if err != nil {
		t.Fatal(err)
	}
	d.run = updated
	wantNext := d.run.Next.Kind
	finding := d.run.Review.Actions[0].Candidates[0].Findings[0]
	if before != 1 || d.run.Review.Actions[0].Completed != before || d.run.Review.Actions[0].EffectiveStatus != "PASS" || finding.Severity != "P3" || !finding.Revised || len(d.run.ReviewCorrections) != 0 {
		t.Fatalf("advisory disposition lost its original completion or retained pending work: completed=%d status=%s finding=%+v next=%+v", d.run.Review.Actions[0].Completed, d.run.Review.Actions[0].EffectiveStatus, finding, d.run.Next)
	}
	d.reopen()
	replay, run, err := submitControlWithHost(t, d.f, request)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(replay, accepted) || run.Review.Actions[0].Completed != before || !run.Review.Actions[0].Candidates[0].Findings[0].Revised || run.Next.Kind != wantNext || len(run.ReviewCorrections) != 0 {
		t.Fatalf("recovery or replay changed the remedy obligation: replay=%+v review=%+v next=%+v", replay, run.Review, run.Next)
	}
	state := driverState(t, d)
	source := state.ReviewSeries.ProductReview.RawCandidates[0]
	other := raw.Result.Review.Findings[0]
	other.Message = "Clarify the command's output description"
	other.ActualError = "The output description does not identify its result format"
	set, _, err := review.RecordCandidate(review.NewSetWithLimits(settings.DefaultRoundLimit, settings.DefaultRoundLimit, 0), state.RunID, review.ProductReview,
		review.Dispatch{ID: source.DispatchID, RequirementRevision: source.RequirementRevision},
		review.Result{Status: "PASS", Findings: []review.Finding{other}},
		review.OperatorVerification{Checks: source.OperatorVerification.Checks, Evidence: "The distinct output-description finding differs from the input-title finding in message and observed error; the title delta cannot establish its remedy"})
	if err != nil {
		t.Fatal(err)
	}
	otherFinding := set.ProductReview.RawCandidates[0].Findings[0]
	if otherFinding.Digest == finding.Digest || state.ReviewFindingRevised(otherFinding) {
		t.Fatalf("original remedy covered a distinct finding: %+v", otherFinding)
	}
}
