package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func materialFindingDriver(t *testing.T, severity string) *validationDriver {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "solution.md"), []byte("# 方案\n原一\n共同\n原二"), 0600); err != nil {
		t.Fatal(err)
	}
	d := startValidationDriverAtVCS(t, root, fixtureProvider, testkit.NewFrozenGitRepo(), testkit.FrozenSnapshot, nil, "solution.md")
	id := ""
	for key, p := range d.run.PendingActions {
		if p.ReviewSeries == review.ProductReview {
			id = key
		}
	}
	if id == "" {
		t.Fatal("missing original product review")
	}
	d.receipt(id)
	event, err := workflow.NewReviewWorkerResultEvent(d.eventID(), id, d.host(), "actual-review-evidence", workflow.ReviewResultEvidence{
		Action: review.ProductReview, DispatchID: id, RequirementRevision: d.revision, Status: "PASS",
		Findings: []review.Finding{{Severity: severity, Title: "方案说明不完整", Message: "已确认文档的说明需要修订", Requirement: "REQ-001", NormalPath: "阅读需求与独立方案", ActualError: "说明文本不完整", Locations: []string{"solution.md:2"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	d.submit(event)
	verifyReviewFixture(t, d, event)
	request, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlReviewFindingDecision, Review: 1, Candidate: 1, Finding: 1, Choice: "CONFIRM", Reason: "用户确认问题与唯一完整修法"})
	if err != nil {
		t.Fatal(err)
	}
	_, d.run, err = submitControlWithHost(t, d.f, request)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// findingRevision answers every pending correction in order, without changing
// the development plan.
func findingRevision(run Run, meaningChanged bool) *RequirementChangeInput {
	input := &RequirementChangeInput{}
	for _, correction := range run.ReviewCorrections {
		statement := RevisionStatement{Change: "说明文本改写完整"}
		if !correction.Blocking() {
			statement.MeaningChanged = &meaningChanged
			if meaningChanged {
				statement.Meaning, statement.Points = "补充了命令的产品说明", []string{"AC-001"}
			}
		}
		input.Revisions = append(input.Revisions, statement)
	}
	if run.Review.PlanRevision != nil {
		planChanged := false
		input.Revisions = append(input.Revisions, RevisionStatement{PlanChanged: &planChanged})
	}
	return input
}

func writeRevisionMaterials(t *testing.T, d *validationDriver, document, solution string) {
	t.Helper()
	for path, content := range map[string]string{"requirements.md": document, "solution.md": solution} {
		if err := os.WriteFile(filepath.Join(d.f.root, path), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func prepareMaterialRevision(t *testing.T, d *validationDriver, document, solution string, input *RequirementChangeInput) ControlCandidate {
	t.Helper()
	writeRevisionMaterials(t, d, document, solution)
	candidate, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Ask: askPosition(t, d.run, workflow.ControlRequestRequirementChange), Requirement: input})
	if err != nil {
		t.Fatal(err)
	}
	if candidate.Event.Request.Adoption == nil || !reflect.DeepEqual(candidate.Event.Request.Package.Intake, &candidate.Intake.IntakeCandidate) {
		t.Fatal("complete revision lost its original material binding")
	}
	return candidate
}

func TestReviewFindingMaterialDeltaRetainsLatestSolutionWithoutFreshWorker(t *testing.T) {
	t.Parallel()
	d := materialFindingDriver(t, "P2")
	original, err := d.f.confirmedIntake(d.run)
	if err != nil {
		t.Fatal(err)
	}
	if len(original.Materials) != 2 || original.Materials[1].Content != "# 方案\n原一\n共同\n原二" {
		t.Fatalf("missing original full solution: %#v", original.Materials)
	}
	completed := d.run.Review.Actions[0].Completed
	firstDoc := validationDocument + "\n说明一。\n"
	firstSolution := "# 方案\n新一🙂\n共同\n新二\n"
	first := prepareMaterialRevision(t, d, firstDoc, firstSolution, findingRevision(d.run, false))
	if first.Event.Request.Package.Source != workflow.RequirementSourceReviewFindingP2 || len(first.ReviewDelta) != 2 || len(first.ReviewDelta[1].Hunks) != 2 {
		t.Fatalf("missing real source or exhaustive multi-file delta: %#v", first)
	}
	raw, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	var restored ControlCandidate
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	accepted, run, err := submitControlWithHost(t, d.f, restored)
	if err != nil {
		t.Fatal(err)
	}
	d.run = run
	if d.run.Revision != first.Run.Revision+1 || d.run.PendingRequirementAsk != nil {
		t.Fatal("complete material revision did not commit exactly once")
	}
	if d.run.Review.Actions[0].Completed != completed {
		t.Fatal("P2 material confirmation forced a fresh review")
	}
	f, err := testDependencies().Open(d.f.root, d.run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	d.f = f
	stored, err := d.f.confirmedIntake(d.run)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Materials[1].Content != firstSolution || stored.Content != firstDoc {
		t.Fatal("reopen lost actual latest confirmed full texts")
	}
	freeze, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	if _, d.run, err = submitControlWithHost(t, d.f, freeze); err != nil {
		t.Fatal(err)
	}
	second := prepareMaterialRevision(t, d, firstDoc, firstSolution+"继续说明", &RequirementChangeInput{Classification: workflow.RequirementClassificationPreserved})
	if len(second.ReviewDelta) != 1 || second.ReviewDelta[0].Path != "solution.md" || second.ReviewDelta[0].BaseRevision != stored.Materials[1].Revision {
		t.Fatal("next revision used an old worker solution")
	}
	if _, d.run, err = submitControlWithHost(t, d.f, second); err != nil {
		t.Fatal(err)
	}
	d.drive()
	seen := false
	for id, pending := range d.run.PendingActions {
		if pending.ReviewSeries != review.StartReadiness {
			continue
		}
		material, err := readWorkerMaterial(d.run.WorkerMaterials[id])
		if err != nil {
			t.Fatal(err)
		}
		input := material.Input
		if input.RequirementDocument.Content != firstDoc || input.Review.RequirementRevision != second.Intake.Revision || !reflect.DeepEqual(input.Intake, &second.Intake.IntakeCandidate) || !reflect.DeepEqual(input.Materials, second.Intake.Materials) {
			t.Fatal("subsequent review did not receive the latest preserved full material and matching revision")
		}
		if _, err := fixtureExecution(t, d.f, d.run.WorkerMaterials[id].ActionID); err != nil {
			t.Fatal("native request lost the preserved material binding", err)
		}
		seen = true
	}
	if !seen {
		t.Fatal("missing subsequent technical review")
	}
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	replay, _, err := submitControlWithHost(t, d.f, restored)
	if err != nil || !reflect.DeepEqual(replay, accepted) {
		t.Fatal("late exact original confirmation lost stable acceptance", err)
	}
	after, err := d.f.engine.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("late original replay changed current state", err)
	}
}

func TestReviewFindingMaterialDeltaIsRefusedAfterCancellationWithoutStateChange(t *testing.T) {
	t.Parallel()
	d := materialFindingDriver(t, "P2")
	confirm := prepareMaterialRevision(t, d, validationDocument+"\n完整说明。\n", "# 方案\n完整说明。", findingRevision(d.run, false))
	request, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	_, d.run, err = submitControlWithHost(t, d.f, request)
	if err != nil {
		t.Fatal(err)
	}
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = submitControlWithHost(t, d.f, confirm); err == nil {
		t.Fatal("a cancelled run accepted the prepared revision")
	}
	after, err := d.f.engine.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("the refused revision changed authority", err)
	}
}

func TestReviewFindingBlockingMaterialPackageUsesOriginalPublicProducer(t *testing.T) {
	t.Parallel()
	d := materialFindingDriver(t, "P1")
	confirm := prepareMaterialRevision(t, d, validationDocument+"\n改变产品说明。\n", "# 方案\n同步完整方案。", findingRevision(d.run, true))
	if confirm.Event.Request.Package.Source != workflow.RequirementSourceReviewFindingP1 || !confirm.Event.Request.Package.RedoProductReview {
		t.Fatal("public producer lost confirmed blocking source")
	}
	if _, _, err := submitControlWithHost(t, d.f, confirm); err != nil {
		t.Fatal(err)
	}
}

func TestReviewFindingUnchangedMaterialsDoNotCreateConfirmation(t *testing.T) {
	t.Parallel()
	d := materialFindingDriver(t, "P2")
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Ask: askPosition(t, d.run, workflow.ControlRequestRequirementChange), Requirement: findingRevision(d.run, false)}); err == nil {
		t.Fatal("unchanged material package became a new confirmation")
	}
	after, err := d.f.engine.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("unchanged material rejection changed authority", err)
	}
}

func TestOrdinaryMaterialsRetainSolutionRevision(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for path, content := range map[string]string{"notes.txt": validationDocument, "design.txt": "原完整方案。\n"} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	preview, err := prepareIdentifiedIntake(t, root, "notes.txt", "design.txt", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	verifiedStartFixture(t, root)
	f, run, err := startWithSelectedIntake(t, StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), ArtifactRoot: root, Request: StartRequest{RunID: "ordinary-material-change", BaseSnapshot: testkit.FrozenSnapshot, IntakeConfirmationReceipt: preview.IntakeCandidate}, Admission: testAdmission(t, root, "ordinary-intake", "sha256:package", fixtureProvider)})
	if err != nil {
		t.Fatal(err)
	}
	request, err := f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange})
	if err != nil {
		t.Fatal(err)
	}
	_, run, err = submitControlWithHost(t, f, request)
	if err != nil {
		t.Fatal(err)
	}
	run, err = f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "design.txt"), []byte("新完整方案🙂"), 0600); err != nil {
		t.Fatal(err)
	}
	candidate, err := f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange, Ask: askPosition(t, run, workflow.ControlRequestRequirementChange), Requirement: &RequirementChangeInput{Classification: workflow.RequirementClassificationPreserved, Impact: workflow.RequirementImpact{ChangedItems: []string{"方案说明"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(candidate.ReviewDelta) != 1 || candidate.ReviewDelta[0].Path != "design.txt" || candidate.Intake.Revision != preview.Revision {
		t.Fatal("ordinary material change lost its actual solution-only difference")
	}
	confirm := candidate
	accepted, run, err := submitControlWithHost(t, f, confirm)
	if err != nil {
		t.Fatal(err)
	}
	if run.Revision != candidate.Run.Revision+1 || run.PendingRequirementAsk != nil {
		t.Fatal("solution-only revision did not commit exactly once")
	}
	reopened, err := testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := reopened.confirmedIntake(run)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Materials[0].Content != "新完整方案🙂" || stored.Materials[1].Content != preview.Content {
		t.Fatal("ordinary latest full material lost after reopen")
	}
	replay, _, err := submitControlWithHost(t, reopened, confirm)
	if err != nil || !reflect.DeepEqual(replay, accepted) {
		t.Fatal("ordinary exact confirmation replay changed acceptance", err)
	}
}
