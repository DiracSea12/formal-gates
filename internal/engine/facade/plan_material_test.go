package facade

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/worker"
)

func planDocument(t *testing.T, plan *protocol.GranularityReview) string {
	t.Helper()
	body, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	return validationDocument + "\n## 方案\n\n```formal-gates-plan\n" + string(body) + "\n```\n"
}

func TestUnconfirmedSliceDisplaysOnlyItsReviewedAllocation(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	root := t.TempDir()
	base := snapshotRepoCommits(t, root)[0]
	draft := splitCommandPlan()
	if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(planDocument(t, draft)), 0600); err != nil {
		t.Fatal(err)
	}
	intake, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	ensureEditableConfiguration(t, root)
	f, run, err := startWithSelectedIntake(t, StartOptions{Root: root, ArtifactRoot: root, Capacity: 16, Admission: testAdmission(t, root, "candidate", "sha256:package", DefaultProvider), Request: StartRequest{RunID: "allocated-slices", BaseSnapshot: base, IntakeConfirmationReceipt: intake.IntakeCandidate}})
	if err != nil {
		t.Fatal(err)
	}
	retainNativeEvidence(t, f)
	d := &validationDriver{t: t, f: f, run: run, revision: intake.Revision, provider: f.admission.Provider, git: f.vcs}
	d.drive()
	reviewed := splitCommandPlan()
	reviewed.Batches[0].Deliverable = "Reviewed core command contract"
	extra := commandPlan().Batches[0]
	extra.ID, extra.Owner = "core-extension", "lane-core"
	extra.Subtasks = []protocol.DevelopmentSubtask{{ID: "extend-core", Description: "Extend the reviewed core command contract"}}
	extra.DependsOn = []string{"command"}
	reviewed.Batches = append(reviewed.Batches, extra)
	passPreDevelopmentReviews(t, d, reviewed)
	d.control(protocol.ControlConfirmTopology, "split", protocol.ReviewDecisionPayload{Topology: splitTopologyDecision(protocol.ACOwner{AC: "AC-001", Owner: "lane-core"})})
	child, childRun, err := createdSliceFacade(t, f, "lane-core", OwnerBinding{})
	if err != nil {
		t.Fatal(err)
	}
	childRun, err = child.Drive()
	if err != nil {
		t.Fatal(err)
	}
	allocated, err := driverState(t, d).SliceDevelopmentPlan("lane-core")
	if err != nil || len(allocated.Batches) != 2 {
		t.Fatal("reviewed master did not assign both core batches", err)
	}
	check := func(run Run, confirmed bool) {
		t.Helper()
		flow := run.FlowProgress
		source := "proposal"
		if confirmed {
			source = "confirmed"
		}
		if flow.PlanConfirmed != confirmed || flow.PlanSource != source || len(flow.DevelopmentBatches) != 2 || len(flow.RouteChanges) != 0 {
			t.Fatalf("child flow differs from its allocated scope: %+v", flow)
		}
		for i, batch := range flow.DevelopmentBatches {
			want := allocated.Batches[i]
			if batch.ID != want.ID || batch.Owner != "lane-core" || batch.Deliverable != want.Deliverable || !reflect.DeepEqual(batch.DependsOn, want.DependsOn) || !batch.Required {
				t.Fatalf("child displayed another scope's batch: %+v want %+v", batch, want)
			}
			if !confirmed && (batch.Status != "" || batch.Gate != nil) {
				t.Fatal("preview claimed execution before local confirmation")
			}
		}
		if !confirmed {
			for _, input := range run.ValidationInputs {
				if input.Development != nil {
					t.Fatal("allocated preview authorized local development")
				}
			}
		}
	}
	check(childRun, false)
	before, err := os.ReadFile(filepath.Join(child.stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		child, err = Open(root, child.runID)
		if err != nil {
			t.Fatal(err)
		}
		shown, err := child.Show()
		if err != nil {
			t.Fatal(err)
		}
		check(shown, false)
		if !reflect.DeepEqual(shown.FlowProgress, childRun.FlowProgress) {
			t.Fatal("reopening changed the allocated proposal")
		}
	}
	after, err := os.ReadFile(filepath.Join(child.stateDir, "state.json"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("show or reopen wrote a local plan confirmation", err)
	}
	cd := &validationDriver{t: t, f: child, run: childRun, revision: intake.Revision, provider: f.admission.Provider, git: child.vcs}
	cd.confirmSliceRoute(protocol.RouteDecision{}, allocated)
	confirmed, err := child.Show()
	if err != nil {
		t.Fatal(err)
	}
	check(confirmed, true)
	child, err = Open(root, child.runID)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := child.Show()
	if err != nil {
		t.Fatal(err)
	}
	check(reopened, true)
	if !reflect.DeepEqual(confirmed.FlowProgress, reopened.FlowProgress) {
		t.Fatal("reopening replaced the locally confirmed plan")
	}
}

func TestRequirementPlanTravelsThroughIntakeReviewAndConfirmation(t *testing.T) {
	requireEndToEnd(t)
	for _, technicalReview := range []bool{true, false} {
		t.Run(map[bool]string{true: "reviewed", false: "prepared"}[technicalReview], func(t *testing.T) {
			root := t.TempDir()
			base := snapshotRepoCommits(t, root)[0]
			disabled := []string{"qa", "gate", "repair"}
			if !technicalReview {
				disabled = append(disabled, "product-review", "start-readiness")
			}
			configureFlowNodes(t, root, disabled...)
			draft := commandPlan()
			document := planDocument(t, draft)
			if err := os.WriteFile(filepath.Join(root, "requirements.md"), []byte(document), 0600); err != nil {
				t.Fatal(err)
			}
			intake, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
			if err != nil || intake.Flow.PlanSource != "draft" || intake.Flow.PlanConfirmed || len(intake.Flow.DevelopmentBatches) != 1 || intake.Flow.DevelopmentBatches[0].ID != "command" {
				t.Fatalf("intake did not project the original plan: %+v %v", intake.Flow, err)
			}
			f, run, err := startWithSelectedIntake(t, StartOptions{Root: root, ArtifactRoot: root, Request: StartRequest{RunID: "planned-command", BaseSnapshot: base, IntakeConfirmationReceipt: intake.IntakeCandidate}, Admission: testAdmission(t, root, "target", "sha256:package", DefaultProvider)})
			if err != nil {
				t.Fatal(err)
			}
			d := &validationDriver{t: t, f: f, run: run, revision: intake.Revision}
			d.drive()
			assertUnconfirmed := func(source string, count int) {
				t.Helper()
				if d.run.FlowProgress.PlanSource != source || d.run.FlowProgress.PlanConfirmed || len(d.run.FlowProgress.DevelopmentBatches) != count {
					t.Fatalf("unexpected non-authorizing plan: %+v", d.run.FlowProgress)
				}
				for _, input := range d.run.ValidationInputs {
					if input.Development != nil {
						t.Fatal("displayed proposal issued development before confirmation")
					}
				}
			}
			assertUnconfirmed("draft", 1)
			checkMaterial := func(action review.Action) {
				t.Helper()
				seen := false
				for id, pending := range d.run.PendingActions {
					if pending.ReviewSeries != action {
						continue
					}
					var material worker.Material
					body, err := os.ReadFile(d.run.WorkerMaterials[id].Path)
					if err != nil || json.Unmarshal(body, &material) != nil || material.Input.RequirementDocument.Content != document || material.Input.Intake.RequirementRevision != intake.Revision {
						t.Fatalf("%s did not receive the original bound document: %v", action, err)
					}
					seen = true
				}
				if !seen {
					t.Fatalf("missing %s material", action)
				}
			}
			final := commandPlan()
			second := commandPlan().Batches[0]
			second.ID, second.Subtasks[0].ID = "extension", "extend-command"
			second.DependsOn = []string{"command"}
			final.Batches = append(final.Batches, second)
			if technicalReview {
				checkMaterial(review.ProductReview)
				passPreDevelopmentReviews(t, d, final, review.ProductReview)
				checkMaterial(review.StartReadiness)
				passPreDevelopmentReviews(t, d, final, review.StartReadiness)
			} else {
				action, input := d.action("engine.development.plan.v1")
				d.business(action, protocol.ValidationResult{Binding: input.Binding, Status: "PASS", GranularityReview: final})
				d.drive()
			}
			assertUnconfirmed("proposal", 2)
			if !reflect.DeepEqual(d.run.FlowProgress.RouteChanges, []string{"开发批次由 1 个调整为 2 个"}) || d.run.FlowProgress.PlanRevision == intake.Flow.PlanRevision {
				t.Fatalf("reviewed structure did not report actual change: %+v", d.run.FlowProgress)
			}
			d.control(protocol.ControlConfirmTopology, "no-split", protocol.ReviewDecisionPayload{Topology: &protocol.TopologyDecision{Decision: "no-split", Note: "One command with two dependent batches"}})
			d.confirmRoute(routeDecisionForGates(nil))
			d.drive()
			if !d.run.FlowProgress.PlanConfirmed || d.run.FlowProgress.PlanSource != "confirmed" || len(d.run.FlowProgress.DevelopmentBatches) != 2 || !reflect.DeepEqual(d.run.FlowProgress.DevelopmentBatches[1].DependsOn, []string{"command"}) {
				t.Fatalf("confirmed flow lost the reviewed plan: %+v", d.run.FlowProgress)
			}
			before := d.run.FlowProgress
			reopened, err := Open(root, run.RunID)
			if err != nil {
				t.Fatal(err)
			}
			after, err := reopened.Show()
			if err != nil || !reflect.DeepEqual(before, after.FlowProgress) {
				t.Fatalf("reopening changed current route: %+v %v", after.FlowProgress, err)
			}
			for _, node := range []string{"qa", "gate", "repair"} {
				if driverState(t, d).FlowNodeEnabled(node) {
					t.Fatalf("route adjustment enabled %s", node)
				}
			}
		})
	}
}

func TestRequirementPlanHasOneRevisionBoundSource(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("requirements.md", planDocument(t, commandPlan()))
	write("solution.md", "# Solution\n\nUse the documented command.\n")
	preview, err := prepareIdentifiedIntake(t, root, "requirements.md", "solution.md", nil, true)
	if err != nil || len(preview.Flow.DevelopmentBatches) != 1 {
		t.Fatal("separate solution hid the requirement-owned route", err)
	}
	write("requirements.md", validationDocument)
	if _, err := CheckIntakeCandidate(root, preview.IntakeCandidate, true); err == nil {
		t.Fatal("changed requirement reused the old draft revision")
	}
	fresh, err := prepareIdentifiedIntake(t, root, "requirements.md", "solution.md", nil, true)
	if err != nil || fresh.Flow.PlanRevision != "" || len(fresh.Flow.DevelopmentBatches) != 0 {
		t.Fatal("unplanned material invented or retained a route", err)
	}
	write("solution.md", planDocument(t, commandPlan()))
	if _, err := prepareIdentifiedIntake(t, root, "requirements.md", "solution.md", nil, true); err == nil || !strings.Contains(err.Error(), "belongs in the requirement document") {
		t.Fatal("separate solution became another draft authority", err)
	}
}
