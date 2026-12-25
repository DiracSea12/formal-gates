package workflow

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
)

func TestFlowProgressReportsConfirmedBatches(t *testing.T) {
	t.Parallel()
	s, _, task := developmentCheckState(t)
	cd := compiledCanonicalWorkflow(t)
	progress := s.flowProgress(cd, nil)
	if !progress.PlanConfirmed || len(progress.DevelopmentBatches) != 2 {
		t.Fatalf("confirmed plan projected %d batches, confirmed=%v", len(progress.DevelopmentBatches), progress.PlanConfirmed)
	}
	source, consumer := progress.DevelopmentBatches[0], progress.DevelopmentBatches[1]
	if source.ID != "source" || source.Status != TaskTerminal {
		t.Fatalf("finished batch projected %+v", source)
	}
	if consumer.ID != "consumer" || consumer.Status != TaskQueued || !slices.Equal(consumer.DependsOn, []string{"source"}) {
		t.Fatalf("dependent batch projected %+v", consumer)
	}
	if got := s.flowProgress(cd, nil).DevelopmentBatches[0].Status; got != s.TaskStatusOf(task) {
		t.Fatalf("batch status %q does not match the task ledger %q", got, s.TaskStatusOf(task))
	}
}

func TestFlowProgressMarksPlanPendingBeforeConfirmation(t *testing.T) {
	t.Parallel()
	s := &State{}
	progress := s.flowProgress(compiledCanonicalWorkflow(t), nil)
	if progress.PlanConfirmed || len(progress.DevelopmentBatches) != 0 {
		t.Fatalf("unconfirmed run projected batches: %+v", progress)
	}
}

func TestFlowProgressMarksChildOwnedBatchesWithoutStatusUnderSplitTopology(t *testing.T) {
	t.Parallel()
	s, _, _ := developmentCheckState(t)
	cd := compiledCanonicalWorkflow(t)
	s.Topology = &TopologyBinding{Decision: developmentplan.TopologySplit, SplitCount: 2, Slices: []string{"core", "tools"}}
	_, plan, _ := s.confirmedDevelopmentPlan()
	plan.Batches = append(plan.Batches, developmentplan.DevelopmentBatch{ID: "merged", Owner: developmentplan.MasterMergeOwner, Deliverable: "merged tree", Checks: []developmentplan.DevelopmentCheck{{ID: "contract"}}})
	plan.Batches[0].Owner = "core"
	progress := s.flowProgress(cd, nil)
	if len(progress.DevelopmentBatches) != 3 {
		t.Fatalf("split plan projected %+v", progress.DevelopmentBatches)
	}
	// Child-owned batches stay listed so the owner plan's dependency graph is
	// visible, but carry no master task status; the slice run reports its own.
	if progress.DevelopmentBatches[0].ID != "source" || progress.DevelopmentBatches[0].Owner != "core" ||
		progress.DevelopmentBatches[0].Required || progress.DevelopmentBatches[0].Status != "" {
		t.Fatalf("child-owned batch projected %+v", progress.DevelopmentBatches[0])
	}
	merged := progress.DevelopmentBatches[2]
	if merged.ID != "merged" || merged.Owner != developmentplan.MasterMergeOwner || !merged.Required {
		t.Fatalf("master-merge batch projected %+v", merged)
	}
	// The required flag must survive real JSON marshalling so the panel can
	// tell slice-owned batches apart from master batches over HTTP.
	body, err := json.Marshal(progress)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"required":false`) {
		t.Fatalf("marshal dropped required=false: %s", body)
	}
	if !strings.Contains(string(body), `"required":true`) {
		t.Fatalf("marshal dropped required=true: %s", body)
	}
}

func TestFlowProgressReportsActualMainlineEntry(t *testing.T) {
	t.Parallel()
	s := &State{RunID: "master", SliceChildren: map[string]string{"core": "core-run", "tools": "tools-run"}}
	addCandidate(t, s, 1, CandidateParameters{Stage: candidateStageMergeFinish, Base: "prefix", Integration: &IntegrationParameters{ChildRunID: "core-run", Incoming: "incoming"}}, CandidateEvidence{Identity: "merged"})
	progress := s.flowProgress(compiledCanonicalWorkflow(t), nil)
	if !slices.Equal(progress.EnteredMainlineSlice, []string{"core"}) {
		t.Fatalf("mainline entry projected %v", progress.EnteredMainlineSlice)
	}
	// A completed-looking child without an accepted merge receipt stays out.
	s.SliceChildren["extra"] = "done-run"
	s.HostActionReceipts["done-run"] = HostActionReceipt{Status: HostActionStatusExecuted}
	progress = s.flowProgress(compiledCanonicalWorkflow(t), nil)
	if slices.Contains(progress.EnteredMainlineSlice, "extra") {
		t.Fatalf("unmerged child projected as entered: %v", progress.EnteredMainlineSlice)
	}
}

func TestFlowProgressRetainsUnitContractsAcrossPlanSources(t *testing.T) {
	s, _, _ := developmentCheckState(t)
	cd := compiledCanonicalWorkflow(t)
	_, plan, _ := s.confirmedDevelopmentPlan()
	plan.VerificationTier, plan.CheckpointGroups = "CHECKPOINT", [][]string{{"source"}, {"consumer"}}
	for i := range plan.Batches {
		batch := &plan.Batches[i]
		batch.Deliverable = "Deliver " + batch.ID
		batch.RequirementPoints = []string{"REQ-001/AC-001"}
		batch.Subtasks = []developmentplan.DevelopmentSubtask{{ID: batch.ID + "-task", Description: "Implement " + batch.ID}}
		batch.ContextCost = "Share the command workspace"
	}
	draft := DevelopmentPlanFlow(plan, "draft")
	proposal := DevelopmentPlanFlow(plan, "proposal")
	confirmed := s.flowProgress(cd, nil)
	for _, progress := range []FlowProgress{draft, proposal, confirmed} {
		for i, batch := range plan.Batches {
			actual := progress.DevelopmentBatches[i]
			if actual.ID != batch.ID || actual.Deliverable != batch.Deliverable || actual.ContextCost != batch.ContextCost || !reflect.DeepEqual(actual.RequirementPoints, batch.RequirementPoints) || !reflect.DeepEqual(actual.Subtasks, batch.Subtasks) || !reflect.DeepEqual(actual.DependsOn, batch.DependsOn) || actual.Checkpoint != i+1 {
				t.Fatalf("%s lost a unit's canonical topology fields: %+v", progress.PlanSource, actual)
			}
		}
	}
	if draft.PlanConfirmed || proposal.PlanConfirmed || !confirmed.PlanConfirmed || draft.PlanSource != "draft" || proposal.PlanSource != "proposal" || confirmed.PlanSource != "confirmed" {
		t.Fatal("route source changed its confirmation meaning")
	}
	independent := developmentplan.DevelopmentBatch{ID: "help"}
	plan.Batches = append(plan.Batches, independent)
	plan.CheckpointGroups = append(plan.CheckpointGroups, []string{"help"})
	parallel := DevelopmentPlanFlow(plan, "draft").DevelopmentBatches
	if !slices.Equal(parallel[0].ParallelWith, []string{"help"}) || !slices.Equal(parallel[1].ParallelWith, []string{"help"}) || !slices.Equal(parallel[2].ParallelWith, []string{"source", "consumer"}) {
		t.Fatal("unit independence ignored transitive dependencies", parallel)
	}
}

func TestFlowProgressDistinguishesLiveUnitFromItsDependentAndStoppedCall(t *testing.T) {
	e, state, pending := unfinishedDevelopmentState(t, "engine.development.batch.v6")
	state.setTaskStatus(pending.Task, TaskIssued)
	state.Topology, state.RouteConfirmed = &TopologyBinding{Decision: developmentplan.TopologyNoSplit}, true
	for _, wantRunning := range []bool{true, false} {
		if !wantRunning {
			ref, _ := state.ExecutionRef(pending.Task)
			finishExecutionFixture(t, state, ref, ExecutionInterrupted)
		}
		before, _ := json.Marshal(state)
		running, err := e.runningWorkerTasks(state)
		if err != nil {
			t.Fatal(err)
		}
		nodes, err := e.executionNodeStatesFor(state, state.AppliedConfiguration())
		if err != nil {
			t.Fatal(err)
		}
		flow := state.flowProgress(e.cfg.Definition, running)
		source, dependent := flow.DevelopmentBatches[0], flow.DevelopmentBatches[1]
		if source.Running != wantRunning || dependent.Running || !strings.Contains(dependent.WaitingReason, "consumer 等待 source 完成开发与检查") || executionNodeState(t, nodes, "development").Running != wantRunning {
			t.Fatal("live, stopped or waiting unit disagreed with the native observation", flow)
		}
		body, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		if string(before) != string(body) {
			t.Fatal("projection changed the original execution facts")
		}
		var reopened State
		if err := json.Unmarshal(body, &reopened); err != nil {
			t.Fatal(err)
		}
		if restored := reopened.flowProgress(e.cfg.Definition, running); !reflect.DeepEqual(flow, restored) {
			t.Fatal("reopening lost topology or unit progress", restored)
		}
	}
}
