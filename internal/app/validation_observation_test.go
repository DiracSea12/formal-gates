package app

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func originalGateJudgment(t *testing.T, d *validationDriver, finding, waveID string) workflow.Event {
	t.Helper()
	original := d.run.Adjudication
	if original == nil || original.WaveID != waveID {
		t.Fatal("the gate finding was not offered for adjudication")
	}
	return workflow.Event{
		ID:   d.eventID(),
		Kind: workflow.KindOperatorObservation,
		Observation: &workflow.OperatorObservationPayload{
			Subject: waveID,
			Validation: &workflow.ValidationObservation{
				Kind:        "ADJUDICATE",
				InputDigest: original.Digest,
				Findings:    []workflow.FindingResolution{gateFindingResolution(finding)},
			},
		},
	}
}

func requireGateJudgmentRejected(t *testing.T, d *validationDriver, judgment workflow.Event) {
	t.Helper()
	if d.run.Adjudication != nil || slices.ContainsFunc(d.run.WorkItems(), func(item WorkItem) bool { return item.Kind == WorkJudge }) {
		t.Fatal("unavailable gate judgment was offered")
	}
	var rejected *workflow.RejectedError
	if _, _, err := d.f.Submit(judgment); !errors.As(err, &rejected) || rejected.Code != workflow.CodeValidationEvidenceRejected {
		t.Fatal("the original adjudication was not rejected", err)
	}
}

func TestFindingFactsResumeOnceAfterAllRequirementAsksResolve(t *testing.T) {
	t.Parallel()
	d, finding, waveID := validationWithGateFinding(t)
	original := d.run.Adjudication
	judgment := originalGateJudgment(t, d, finding, waveID)
	event := testkit.RequestEvent(d.eventID(), workflow.ControlRequestRequirementChange, workflow.AskOption{ID: "proceed", Label: "Revise requirement"}, workflow.AskOption{ID: "abort", Label: "Keep requirement"})
	d.submit(event)
	restoreRequirementAsk(t, d, event)
	for i := 0; i < 2; i++ {
		d.reopen()
		d.drive()
		requireGateJudgmentRejected(t, d, judgment)
		held := d.run.Validation.Waves[0]
		if held.Status != "ADJUDICATING" || held.Counted || held.Repair != nil {
			t.Fatal("unresolved requirement change advanced the wave")
		}
		if len(d.run.Validation.Findings[finding].History) != 0 {
			t.Fatal("a pending requirement change allowed adjudication")
		}
		for _, input := range d.run.ValidationInputs {
			if input.Handler == "engine.repair.v7" {
				t.Fatal("requirement barrier issued repair")
			}
		}
		ask := d.run.PendingRequirementAsk
		d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "abort"}})
	}
	d.reopen()
	d.drive()
	if !reflect.DeepEqual(d.run.Adjudication, original) {
		t.Fatal("the original findings were not returned for adjudication")
	}
	d.submit(judgment)
	d.drive()
	resumed := d.run.Validation.Waves[0]
	if d.run.Adjudication != nil || len(d.run.Validation.Findings[finding].History) != 1 {
		t.Fatal("the original finding was not adjudicated exactly once")
	}
	if resumed.Status != "REPAIR" || !resumed.Counted || resumed.Repair == nil || len(resumed.Repair.Problems) != 1 {
		t.Fatal("held finding did not produce one repair obligation")
	}
	count := 0
	for _, input := range d.run.ValidationInputs {
		if input.Handler == "engine.repair.v7" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("repair dispatch count=%d", count)
	}
	revision := d.run.Revision
	d.drive()
	d.reopen()
	if d.run.Revision != revision {
		t.Fatal("unchanged drive repeated adjudication settlement")
	}
}

func TestConfirmedInventoryRebindsOnlyAfterRequirementBarrier(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	priorPlan := driverState(t, d).ReadinessProposal()
	id, input := d.action("engine.qa.design.v6")
	manifest := simpleManifest(input)
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
	d.drive()
	id, input = d.action("engine.qa.review.rationale.v2")
	approved := approvedReview(manifest)
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Review: &approved})
	document := validationDocument + "\n"
	revision := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(document)))
	work := []workflow.RequirementWorkDecision{}
	for _, item := range d.run.RequirementWork {
		work = append(work, workflow.RequirementWorkDecision{Work: item, Disposition: workflow.RequirementWorkCarry, Reason: "same execution obligations"})
	}
	receipt := driverState(t, d).CurrentIntakeConfirmation()
	if err := os.WriteFile(filepath.Join(d.f.root, receipt.RequirementSource), []byte(document), 0600); err != nil {
		t.Fatal(err)
	}
	intake, err := intakeFiles{}.prepareConfirmed(d.f.root, receipt, true)
	if err != nil {
		t.Fatal(err)
	}
	pkg := workflow.RequirementDecisionPackage{Intake: &intake.IntakeCandidate, CandidateRevision: revision, DeltaDigest: "sha256:editorial", ImpactDigest: "sha256:unchanged-work", Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationPreserved, Impact: &workflow.RequirementImpact{ChangedItems: []string{"document formatting"}, CarryReasons: []string{"same inventory and execution obligations"}}, RedoStartReadiness: true, RedoRoute: true, WorkDecisions: work}
	request, err := workflow.NewRequirementRequestEvent(d.eventID(), pkg, workflow.AskOption{ID: "proceed", Label: "Confirm"}, workflow.AskOption{ID: "abort", Label: "Keep requirement"})
	if err != nil {
		t.Fatal(err)
	}
	d.submit(request)
	ask := d.run.PendingRequirementAsk
	d.reopen()
	d.drive()
	held := d.run.Validation.Sets[qa.ReviewBlackbox]
	if held.Status != "FROZEN" || held.Manifest.Binding.RequirementRevision != d.revision || held.Review.Binding.RequirementRevision != d.revision {
		t.Fatal("inventory observation rebound cases during barrier")
	}
	d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "proceed", Requirement: &workflow.RequirementDecisionPayload{RequirementDecisionPackage: workflow.RequirementDecisionPackage{Intake: pkg.Intake, CandidateRevision: revision, DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: pkg.Classification, Impact: pkg.Impact, RedoStartReadiness: pkg.RedoStartReadiness, RedoRoute: pkg.RedoRoute, WorkDecisions: work}, BaseRevision: d.revision, Reason: "confirmed editorial change"}}}.WithRequirementDocument(document))
	d.reopen()
	d.drive()
	carried := d.run.Validation.Sets[qa.ReviewBlackbox]
	if carried.Status != "FROZEN" || carried.Manifest.Binding.RequirementRevision != revision || carried.Review.Binding.RequirementRevision != revision {
		t.Fatal("confirmed inventory did not rebind after barrier")
	}
	if carried.ReviewHistory[0].Manifest.Binding.RequirementRevision != d.revision {
		t.Fatal("rebind changed original review evidence")
	}
	refreshValidationPlan(d, priorPlan)
	current := d.run.Revision
	d.drive()
	d.reopen()
	if d.run.Revision != current {
		t.Fatal("unchanged drive repeated inventory rebind")
	}
}

func TestRequirementRedoDiscardsPendingWaveSettlement(t *testing.T) {
	t.Parallel()
	d, finding, waveID := validationWithGateFinding(t)
	original := d.run.Validation.Findings[finding]
	target := d.run.Validation.Waves[0].Targets[original.Target]
	judgment := originalGateJudgment(t, d, finding, waveID)
	beginValidationRequirementChange(d)
	d.reopen()
	requireGateJudgmentRejected(t, d, judgment)
	confirmValidationWork(d, target.ResultAction)
	d.reopen()
	d.drive()
	revisions := driverState(t, d).RequirementRevisions
	if !slices.ContainsFunc(revisions[len(revisions)-1].WorkDecisions, func(choice workflow.RequirementWorkDecision) bool {
		return choice.Work.Task == target.Task && choice.Work.ActionID == target.ResultAction && choice.Disposition == workflow.RequirementWorkRedo
	}) {
		t.Fatal("the original gate result was not selected for redo")
	}
	requireGateJudgmentRejected(t, d, judgment)
	d.reopen()
	old := d.run.Validation.Waves[0]
	if old.Status != "INVALIDATED" || old.Counted || old.Repair != nil {
		t.Fatal("superseded wave consumed a repair or wave allowance")
	}
	retained := d.run.Validation.Findings[finding]
	if !reflect.DeepEqual(retained, original) || len(retained.History) != 0 {
		t.Fatal("requirement redo changed the original finding or recorded a rejected judgment")
	}
	for _, input := range d.run.ValidationInputs {
		if input.Handler == "engine.repair.v7" {
			t.Fatal("held finding issued repair after its gate was redone")
		}
	}
}
