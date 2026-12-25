package app

import (
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"reflect"
	"strings"
	"testing"
)

func TestConfirmedCoveragePreservesEveryRelation(t *testing.T) {
	t.Parallel()
	for _, complete := range []bool{false, true} {
		for _, reopen := range []bool{false, true} {
			name := map[bool]string{false: "missing", true: "complete"}[complete] + "/" + map[bool]string{false: "normal", true: "reopened"}[reopen]
			t.Run(name, func(t *testing.T) {
				inventory := &workflow.CoverageInventory{Sources: []qa.RequiredSource{{SourceID: "SOL-001", Category: qa.SolutionConstraint, Applicability: qa.QAApplicability}, {SourceID: "SOL-002", Category: qa.SolutionConstraint, Applicability: qa.QAApplicability}}, Points: []qa.AcceptancePoint{{PointID: "SP-001", ObservableBehavior: "records outcome", Oracle: "record exists"}}, Links: []workflow.SourcePoint{{SourceID: "SOL-001", PointID: "SP-001"}, {SourceID: "SOL-002", PointID: "AC-001"}, {SourceID: "SOL-002", PointID: "SP-001"}}}
				d := configuredValidationDriver(t, inventory, "blackbox")
				dev, di := d.action("engine.development.batch.v6")
				design, qi := d.action("engine.qa.design.v6")
				m := simpleManifest(qi)
				for _, id := range []string{"normal", "invalid"} {
					m.Edges = append(m.Edges, qa.CoverageEdge{SourceID: "SOL-001", PointID: "SP-001", CaseID: id}, qa.CoverageEdge{SourceID: "SOL-002", PointID: "AC-001", CaseID: id})
					if complete {
						m.Edges = append(m.Edges, qa.CoverageEdge{SourceID: "SOL-002", PointID: "SP-001", CaseID: id})
					}
				}
				d.business(design, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Manifest: &m})
				d.drive()
				reviewID, ri := d.action("engine.qa.review.rationale.v2")
				r := approvedReview(m)
				d.business(reviewID, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Review: &r})
				d.drive()
				d.business(dev, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implement public behavior"}})
				d.drive()
				d.materialize()
				if reopen {
					d.reopen()
					d.drive()
				}
				if !complete {
					for _, intent := range d.run.AdapterIntents {
						if intent.Adapter != nil && intent.Adapter.Operation == "op.candidate" {
							t.Error("candidate for execution issued with a missing confirmed source-point relation")
						}
					}
					for _, in := range d.run.ValidationInputs {
						if in.Handler == "engine.qa.execution.v4" {
							t.Error("execution issued with missing relation")
						}
					}
					return
				}
				d.materialize()
				qa, in := d.action("engine.qa.execution.v4")
				found := false
				for _, e := range in.Whitelist.Entries {
					if e.SourceID == "SOL-002" && e.PointID == "SP-001" {
						found = true
					}
				}
				if !found {
					t.Fatal("complete relation lost from approved whitelist")
				}
				report := executionFor(in)
				d.business(qa, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report}))
				d.drive()
				waves := d.run.Validation.Waves
				if waves[len(waves)-1].Status != "COMPLETE" {
					t.Fatal("complete confirmed graph cannot finish")
				}
			})
		}
	}
}

func relationInventory() *workflow.CoverageInventory {
	return &workflow.CoverageInventory{Sources: []qa.RequiredSource{{SourceID: "SOL-001", Category: qa.SolutionConstraint, Applicability: qa.QAApplicability}, {SourceID: "SOL-002", Category: qa.SolutionConstraint, Applicability: qa.QAApplicability}}, Points: []qa.AcceptancePoint{{PointID: "SP-001", ObservableBehavior: "records outcome", Oracle: "record exists"}}, Links: []workflow.SourcePoint{{SourceID: "SOL-001", PointID: "SP-001"}, {SourceID: "SOL-002", PointID: "AC-001"}}}
}
func relationManifest(in workflow.ValidationInput) qa.AcceptanceManifest {
	m := simpleManifest(in)
	m.Edges = nil
	for _, link := range in.SourcePoints {
		for _, c := range m.Cases {
			m.Edges = append(m.Edges, qa.CoverageEdge{SourceID: link.SourceID, PointID: link.PointID, CaseID: c.CaseID})
		}
	}
	return m
}

func TestConfirmedRelationChangeBlocksCarryUntilDesignIsComplete(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"in-flight", "completed"} {
		t.Run(phase, func(t *testing.T) {
			inventory := relationInventory()
			d := configuredValidationDriver(t, inventory, "blackbox")
			_, in := d.action("engine.qa.design.v6")
			d.reviewReadyWithManifest(relationManifest(in))
			qaDispatch, qi := d.action("engine.qa.execution.v4")
			report := executionFor(qi)
			if phase == "completed" {
				d.business(qaDispatch, nativeExecutionResult(qi, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Execution: &report}))
			}
			inventory.Links = append(inventory.Links, workflow.SourcePoint{SourceID: "SOL-002", PointID: "SP-001"})
			priorPlan := driverState(t, d).ReadinessProposal()
			confirmValidationCoverage(d, "", inventory)
			refreshValidationPlan(d, priorPlan)
			d.reopen()
			d.drive()
			if d.run.Next.Operator == nil || !strings.Contains(d.run.Next.Operator.Facts[0].Value, "SOL-002/SP-001") {
				t.Fatalf("new confirmed relation was not exposed: %+v", d.run.Next)
			}
			if phase == "in-flight" {
				d.business(qaDispatch, nativeExecutionResult(qi, workflow.ValidationResult{Binding: qi.Binding, Status: "PASS", Execution: &report}))
				d.reopen()
				d.drive()
			}
			if d.run.Next.Operator == nil || !strings.Contains(d.run.Next.Operator.Facts[0].Value, "SOL-002/SP-001") {
				t.Fatal("old result erased the new relation obligation")
			}
			snap, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(snap.State.Results[qaDispatch].Validation.Execution, &report) {
				t.Fatal("carried result was rewritten")
			}
			d.chooseValidation(workflow.ValidationRequest{Kind: "THAW", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", AffectedCases: []string{"normal", "invalid"}}, "")
			id, in := d.action("engine.qa.design.v6")
			manifest := relationManifest(in)
			issued, ok := driverState(t, d).WorkerInput(id, d.f.definition)
			if !ok || len(issued.Validation.AffectedCases) != 0 {
				t.Fatal("missing confirmed relation needs a design with editable coverage")
			}
			answer := []byte(`{"cases":[],"coverage":[[1,2],[1,2]]}`)
			event, err := worker.DecodeResultWithFacts(issued, d.eventID(), answer, definition.Digest(answer), nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			edges := event.Result.Validation.Manifest.Edges
			if len(edges) != len(manifest.Edges) || !reflect.DeepEqual(edges[:len(in.Manifest.Edges)], in.Manifest.Edges) {
				t.Fatalf("coverage selection did not retain the issued edges and complete the missing relation: %+v", edges)
			}
			for i, item := range in.Manifest.Cases {
				want := qa.CoverageEdge{ReviewKind: qa.ReviewBlackbox, SourceID: "SOL-002", PointID: "SP-001", CaseID: item.CaseID}
				if edges[len(in.Manifest.Edges)+i] != want {
					t.Fatalf("new relation did not bind the selected case: %+v", edges)
				}
			}
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &manifest})
			d.drive()
			id, in = d.action("engine.qa.review.rationale.v2")
			approved := approvedReview(manifest)
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &approved})
			d.materialize()
			id, in = d.action("engine.qa.execution.v4")
			report = executionFor(in)
			d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report}))
			d.drive()
			if d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Status != "COMPLETE" {
				t.Fatal("repaired coverage did not complete")
			}
		})
	}
}

func TestSelectedModesShareConfirmedRelations(t *testing.T) {
	t.Parallel()
	inventory := relationInventory()
	inventory.Links = append(inventory.Links, workflow.SourcePoint{SourceID: "SOL-002", PointID: "SP-001"})
	d := configuredValidationDriver(t, inventory, "blackbox", "whitebox", "quality")
	dev, di := d.action("engine.development.batch.v6")
	id, in := qaModeAction(d, "engine.qa.design.v6", qa.ReviewBlackbox)
	black := simpleManifest(in)
	black.Sources = []string{"REQ-001", "SOL-001"}
	for _, c := range black.Cases {
		black.Edges = append(black.Edges, qa.CoverageEdge{SourceID: "SOL-001", PointID: "SP-001", CaseID: c.CaseID})
	}
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &black})
	d.drive()
	id, in = qaModeAction(d, "engine.qa.review.rationale.v2", qa.ReviewBlackbox)
	approved := approvedReview(black)
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &approved})
	d.business(dev, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implement inputs and records"}})
	d.materialize()
	d.materialize()
	id, in = qaModeAction(d, "engine.qa.design.v6", qa.ReviewWhitebox)
	white := in.Manifest
	white.Sources = []string{"SOL-002"}
	white.Cases = []qa.AcceptanceCase{{CaseID: "white-normal", Scenario: "SUCCESS", TestRef: "app_test.go::TestValid", Oracle: "valid input succeeds"}, {CaseID: "white-invalid", Scenario: "FAILURE", TestRef: "app_test.go::TestInvalid", Oracle: "invalid input rejected"}}
	for _, c := range white.Cases {
		for _, point := range []string{"AC-001", "SP-001"} {
			white.Edges = append(white.Edges, qa.CoverageEdge{SourceID: "SOL-002", PointID: point, CaseID: c.CaseID})
		}
	}
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &white, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}}})
	d.materialize()
	id, in = qaModeAction(d, "engine.qa.review.rationale.v2", qa.ReviewWhitebox)
	approved = approvedReview(white)
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &approved})
	d.materialize()
	for _, mode := range []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox} {
		id, in = qaModeAction(d, "engine.qa.execution.v4", mode)
		report := executionFor(in)
		for _, edge := range in.Whitelist.Entries {
			if mode == qa.ReviewBlackbox && edge.SourceID == "SOL-002" || mode == qa.ReviewWhitebox && edge.SourceID != "SOL-002" {
				t.Fatal("mode partition changed")
			}
		}
		d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report}))
	}
	id, in = d.gateAction("quality")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "FAIL", Findings: []review.Finding{{Severity: "P2", Message: "normal output order differs"}}})
	wave := d.run.Validation.Waves[0]
	for finding := range d.run.Validation.Findings {
		resolveGateFinding(d, finding, wave.ID)
	}
	id, in = d.action("engine.repair.v7")
	repair := gateRepairResult(in)
	d.business(id, repair)
	d.verifyRepair(repair)
	d.materialize()
	d.materialize()
	unlockRouteByRequirementRedo(d)
	d.confirmRoute(plan.RouteDecision{Gates: []string{"blackbox", "whitebox", "quality", "security"}, Selected: []string{"blackbox", "whitebox", "quality", "security"}})
	d.drive()
	id, in = d.gateAction("security")
	for _, input := range d.run.ValidationInputs {
		if input.Handler == "engine.qa.execution.v4" {
			t.Fatal("QA dispatched without its own host scope")
		}
	}
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS"})
	d.recordExecutionScope(qa.ReviewBlackbox, "normal")
	for _, input := range d.run.ValidationInputs {
		if input.Handler == "engine.qa.execution.v4" && input.Execution != nil && input.Manifest.Binding.ReviewKind == qa.ReviewWhitebox {
			t.Fatal("blackbox scope authorized whitebox")
		}
	}
	id, in = qaModeAction(d, "engine.qa.execution.v4", qa.ReviewBlackbox)
	report := executionFor(in)
	d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report}))
	d.recordExecutionScope(qa.ReviewWhitebox, "white-normal")
	id, in = qaModeAction(d, "engine.qa.execution.v4", qa.ReviewWhitebox)
	report = executionFor(in)
	d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &report}))
	d.drive()
	assembleConfirmedRequirement(d)
	d.assertRequiredValidationComplete(qa.ScopeAffected)
	if d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Status != "COMPLETE" {
		t.Fatal("legal mode union did not complete")
	}
}
