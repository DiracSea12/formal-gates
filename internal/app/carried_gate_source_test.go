package app

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/workflow"
)

// A requirement revision that carries an issued gate while redoing the
// development it reviews keeps that gate's issued identity and source, and
// admits its result. Final, batch and repair gates follow the same rule.
func TestCarriedGateKeepsItsIssuedSource(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	issuedGate := func(d *validationDriver, batch string) (string, workflow.ValidationInput) {
		for id, input := range d.run.ValidationInputs {
			if input.Gate != nil && input.Binding.BatchID == batch {
				return id, input
			}
		}
		d.t.Fatalf("missing issued gate for batch %q", batch)
		return "", workflow.ValidationInput{}
	}
	scenarios := map[string]func(t *testing.T) (d *validationDriver, plan *developmentplan.GranularityReview, development, gateBatch string){
		"final": func(t *testing.T) (*validationDriver, *developmentplan.GranularityReview, string, string) {
			d := nativeMasterDriver(t)
			p := commandPlan()
			passPreDevelopmentReviews(t, d, p)
			d.confirmRoute(routeDecisionForGates([]string{"quality"}))
			d.drive()
			id, in := planBatchAction(d, p.Batches[0].ID)
			if err := os.WriteFile(filepath.Join(in.Workspace.Path, "app.go"), []byte("package main\nfunc main() { println(\"ready\") }\n"), 0600); err != nil {
				t.Fatal(err)
			}
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: batchEvidence(in)})
			d.drive()
			return d, p, id, ""
		},
		"batch": func(t *testing.T) (*validationDriver, *developmentplan.GranularityReview, string, string) {
			d := nativeMasterDriver(t)
			p := commandPlan()
			consumer := commandPlan().Batches[0]
			consumer.ID = "consumer"
			consumer.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "consumer-body", Description: "Consume the predecessor command contract"}}
			consumer.DependsOn = []string{p.Batches[0].ID}
			consumer.Artifacts = []string{"consumer.go"}
			p.Batches = append(p.Batches, consumer)
			passPreDevelopmentReviews(t, d, p)
			d.confirmRoute(routeDecisionForGates([]string{"quality"}))
			d.drive()
			id, in := planBatchAction(d, p.Batches[0].ID)
			if err := os.WriteFile(filepath.Join(in.Workspace.Path, "app.go"), []byte("package main\nfunc main() { println(\"ready\") }\n"), 0600); err != nil {
				t.Fatal(err)
			}
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: batchEvidence(in)})
			d.drive()
			return d, p, id, p.Batches[0].ID
		},
		"repair": func(t *testing.T) (*validationDriver, *developmentplan.GranularityReview, string, string) {
			d, parser := multiMemberRepairAtGateReview(t)
			return d, commandPlan(), parser, "parser"
		},
	}
	for name, prepare := range scenarios {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d, plan, development, batch := prepare(t)
			gate, issued := issuedGate(d, batch)
			if issued.Gate.Candidate.Identity == "" {
				t.Fatalf("gate was issued without its frozen source: %+v", issued.Gate)
			}
			confirmValidationWork(d, development)
			d.reopen()
			refreshValidationPlan(d, plan)
			d.drive()
			carried, current := issuedGate(d, batch)
			if carried != gate || current.Binding != issued.Binding || !reflect.DeepEqual(current.Gate, issued.Gate) {
				t.Fatalf("carried gate lost its issued identity or source: %s %+v, issued %s %+v", carried, current.Gate, gate, issued.Gate)
			}
			d.business(gate, workflow.ValidationResult{Binding: issued.Binding, Status: "PASS"})
			if result := driverState(t, d).Results[gate]; result.Validation == nil || result.Validation.Status != "PASS" {
				t.Fatal("carried gate result was not admitted")
			}
		})
	}
}

// multiMemberRepairAtGateReview drives a quality finding into a two-member
// repair whose members completed development and wait at their gate review.
// It returns the driver and the parser member's development action.
func multiMemberRepairAtGateReview(t *testing.T) (*validationDriver, string) {
	d, initial, id := nativeRepairReady(t, "P1")
	p := repairBatchPlan("FINAL")
	p.Batches = p.Batches[:2]
	d.business(id, workflow.ValidationResult{Binding: initial.Binding, Status: "PASS", GranularityReview: p})
	d.drive()
	parser, pi := planBatchAction(d, "parser")
	logging, li := planBatchAction(d, "logging")
	nativeMemberCompletion(t, d, logging, li)
	nativeMemberCompletion(t, d, parser, pi)
	return d, parser
}

// A requirement revision that redoes a repair member's gate review while
// carrying the completed repair members reissues that gate for the member's
// original repair source.
func TestRedoneRepairGateKeepsRepairSource(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d, _ := multiMemberRepairAtGateReview(t)
	issuedGate := func() (string, workflow.ValidationInput) {
		for id, input := range d.run.ValidationInputs {
			if input.Gate != nil && input.Binding.BatchID == "parser" {
				return id, input
			}
		}
		d.t.Fatalf("missing issued repair gate: %+v", d.run.Next)
		return "", workflow.ValidationInput{}
	}
	gate, original := issuedGate()
	if original.Gate.Candidate.Identity == "" || original.Gate.Candidate.Digest == "" {
		t.Fatalf("repair gate was issued without its repair source: %+v", original.Gate)
	}
	confirmValidationWork(d, gate)
	d.reopen()
	refreshValidationPlan(d, commandPlan())
	d.drive()
	redone, current := issuedGate()
	if redone == gate {
		t.Fatal("redo reused the original gate action")
	}
	if material := d.issuedMaterial(redone); material.Path == "" {
		t.Fatal("redone repair gate has no worker material")
	}
	if !reflect.DeepEqual(current.Gate, original.Gate) {
		t.Fatalf("redone repair gate lost its repair source: %+v, original %+v", current.Gate, original.Gate)
	}
}
