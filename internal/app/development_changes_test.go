package app

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestSameHostHandoffPreservesWorkAndDoesNotConsumeFailureBudget(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, status := range []string{"registered", "registration-after-uncertain-start"} {
		t.Run(status, func(t *testing.T) {
			root := t.TempDir()
			base := snapshotRepoCommits(t, root)[0]
			d := plannedValidationDriverAtVCS(t, root, fixtureProvider, nil, base, nil, commandPlan(), "blackbox")
			action, _ := d.action("engine.development.batch.v6")
			operation, err := fixtureExecution(t, d.f, action)
			if err != nil {
				t.Fatal(err)
			}
			if status == "registration-after-uncertain-start" {
				uncertain := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID()))
				uncertain.Execution.Kind = workflow.ExecutionStartUncertain
				uncertain.Execution.Reference = workflow.NativeHandle{}
				uncertain.Execution.Reason = "native creation response was not received"
				d.submit(uncertain)
			}
			d.receipt(action)
			d.reopen()
			before, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			pending := before.State.PendingActions()[action]
			original := before.State.ActiveAttempts()[pending.Task]
			reason := "user requests another developer for unfinished work"
			worker := workerNumberForAction(d.run, action)
			run, err := d.f.RequestWorkerHandoff(host.Call{}, worker, reason)
			if err != nil {
				t.Fatal(err)
			}
			d.run = run
			requested, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			var record workflow.EventRecord
			for id, candidate := range requested.State.Events {
				if _, existed := before.State.Events[id]; !existed {
					if record.Acceptance.EventID != "" {
						t.Fatal("handoff created more than one event")
					}
					record = candidate
				}
			}
			event := workflow.Event{ID: workflow.EventID(record.Acceptance.EventID), Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{
				Control: workflow.ControlRecovery, Handoff: &workflow.DevelopmentHandoffRequest{ActionID: action, Reason: reason},
			}}
			digest, err := event.Digest()
			if err != nil {
				t.Fatal(err)
			}
			requestID := record.Acceptance.RequestID
			token, err := d.f.Freshness(requestID)
			if err != nil {
				t.Fatal(err)
			}
			wantAcceptance := workflow.Acceptance{EventID: string(event.ID), Kind: string(event.Kind), Status: "ACCEPTED", Revision: before.Revision + 1, RequestID: requestID, FreshnessToken: token, ActionID: action}
			if record.Digest != digest || requestID == "" || !reflect.DeepEqual(record.Acceptance, wantAcceptance) || requested.Revision != before.Revision+1 {
				t.Fatalf("handoff event record=%+v want=%+v digest=%s", record, wantAcceptance, digest)
			}
			if !reflect.DeepEqual(requested.State.Cost, before.State.Cost) || !reflect.DeepEqual(requested.State.PendingActions(), before.State.PendingActions()) || !reflect.DeepEqual(requested.State.Attempts, before.State.Attempts) {
				t.Fatal("handoff changed original execution, work or cost")
			}
			wantAsk := workflow.PendingAsk{RequestID: requestID, Control: workflow.ControlRecovery, Execution: &operation.Ref, Handoff: event.Request.Handoff, Options: []workflow.AskOption{{ID: "fresh", Label: "由同一宿主的新开发者接手未完成工作", Default: true}, {ID: "abort", Label: "终止流程"}}}
			if !reflect.DeepEqual(requested.State.PendingAsks[requestID], wantAsk) {
				t.Fatalf("handoff offer=%+v", requested.State.PendingAsks[requestID])
			}
			currentWorkers := workerActionOrder(requested.State.WorkerInputs(d.f.definition))
			if worker < 1 || worker > len(currentWorkers) || currentWorkers[worker-1] != action {
				t.Fatal("handoff changed the selected current worker")
			}
			d.reopen()
			if d.run, err = d.f.RequestWorkerHandoff(host.Call{}, worker, reason); err != nil {
				t.Fatal(err)
			}
			replayed, _, err := d.f.Submit(event)
			if err != nil || !reflect.DeepEqual(replayed, record.Acceptance) {
				t.Fatalf("handoff replay=%+v err=%v", replayed, err)
			}
			conflict := event
			conflict.Request = &workflow.RequestPayload{Control: workflow.ControlRecovery, Handoff: &workflow.DevelopmentHandoffRequest{ActionID: action, Reason: "a changed reason under the original event ID"}}
			_, _, err = d.f.Submit(conflict)
			var rejected *workflow.RejectedError
			if !errors.As(err, &rejected) || rejected.Code != workflow.CodeDuplicateEventMismatch {
				t.Fatalf("handoff conflict=%v", err)
			}
			unchanged, err := d.f.engine.Load()
			if err != nil || !reflect.DeepEqual(requested, unchanged) {
				t.Fatalf("handoff replay, reopen or rejected payload changed state: %v", err)
			}
			if d.run, err = d.f.RequestWorkerHandoff(host.Call{}, worker, "another user reason for the same unfinished work"); err != nil {
				t.Fatal(err)
			}
			repeated, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if repeated.Revision != requested.Revision+1 || len(repeated.State.Events) != len(requested.State.Events)+1 || !reflect.DeepEqual(repeated.State.PendingAsks, requested.State.PendingAsks) || !reflect.DeepEqual(repeated.State.RecoveryRecords, requested.State.RecoveryRecords) {
				t.Fatal("new request for the same execution did not bind its event to the original recovery")
			}
			ask := askPosition(t, d.run, workflow.ControlRecovery)
			candidate, err := d.f.PrepareControl(ControlInput{Ask: ask, Choice: "fresh", Reason: "confirm same-host transfer"})
			if err != nil {
				t.Fatal(err)
			}
			_, d.run, err = submitControlWithHost(t, d.f, candidate)
			if err != nil {
				t.Fatal(err)
			}
			if len(d.run.AdapterIntents) == 0 {
				t.Fatal("handoff bypassed native termination")
			}
			terminating, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if d.run, err = d.f.RequestWorkerHandoff(host.Call{}, worker, "repeat transfer while the original termination is pending"); err != nil {
				t.Fatal(err)
			}
			waiting, err := d.f.engine.Load()
			if err != nil || !reflect.DeepEqual(waiting.State.PendingHostActions, terminating.State.PendingHostActions) || !reflect.DeepEqual(waiting.State.PendingAsks, terminating.State.PendingAsks) || !reflect.DeepEqual(waiting.State.Attempts, terminating.State.Attempts) || !reflect.DeepEqual(waiting.State.Cost, terminating.State.Cost) {
				t.Fatalf("repeated handoff replaced its pending native control: %v", err)
			}
			d.reopen()
			d.drive()
			var stop workflow.HostActionIntent
			for _, intent := range d.run.AdapterIntents {
				if intent.Terminate != nil && intent.Terminate.Execution == operation.Ref {
					stop = intent
					if intent.Terminate.Execution != operation.Ref || intent.Terminate.Execution.AttemptID != pending.AttemptID {
						t.Fatalf("termination differs from original observed execution: %+v", intent.Terminate)
					}
				}
			}
			if stop.Terminate == nil {
				t.Fatal("handoff did not request termination of the original native execution")
			}
			for _, kind := range []workflow.ExecutionObservationKind{workflow.ExecutionStopAccepted, workflow.ExecutionUnobservable, workflow.ExecutionOperationError} {
				fact := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID()))
				fact.Execution.Kind, fact.Execution.ControlRequestID = kind, stop.ActionID
				fact.Execution.Reason = "the original writer has no proved termination"
				if kind == workflow.ExecutionOperationError {
					fact.Execution.Operation = workflow.ExecutionStop
				}
				accepted := d.submit(fact)
				if repeated := d.submit(fact); !reflect.DeepEqual(accepted, repeated) {
					t.Fatal("repeated nonterminal stop fact changed acceptance")
				}
				d.reopen()
				d.drive()
				state := driverState(t, d)
				attempt, execution, err := state.Execution(operation.Ref)
				if err != nil || execution.Termination() != nil || attempt.ID != original.ID || !reflect.DeepEqual(state.PendingHostActions[stop.ActionID], stop) {
					t.Fatal("unproved stop cleared the original control or replaced its writer", kind, err)
				}
			}
			d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted, string(d.eventID())))
			for _, intent := range d.run.AdapterIntents {
				if intent.Terminate != nil && intent.Terminate.Execution == operation.Ref {
					t.Fatal("true native termination left its original stop pending")
				}
			}
			d.drive()
			after, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			next, exists := after.State.ActiveAttempts()[pending.Task]
			if !exists || next.ActionID == action || next.PreviousAction != action || next.BusinessFailures != original.BusinessFailures || next.MaxAttempts != original.MaxAttempts || !reflect.DeepEqual(next.Work, original.Work) {
				t.Fatalf("handoff changed work/budget: original=%+v next=%+v", original, next)
			}
			if after.State.RunProvider != before.State.RunProvider || after.State.Guard.UsedRetries != before.State.Guard.UsedRetries || len(after.State.RejectedResults) != len(before.State.RejectedResults) {
				t.Fatal("handoff fabricated failure, host change or retry use")
			}
			if before.State.Cost != nil {
				if after.State.Cost == nil {
					t.Fatal("handoff discarded historical costs")
				}
				for id, entry := range before.State.Cost.Dispatches {
					if actual, exists := after.State.Cost.Dispatches[id]; !exists || !reflect.DeepEqual(actual, entry) {
						t.Fatalf("handoff replaced historical dispatch cost %s: %+v", id, actual)
					}
				}
			}
			replayed, _, err = d.f.Submit(event)
			if err != nil || !reflect.DeepEqual(replayed, record.Acceptance) {
				t.Fatalf("accepted handoff could not replay after replacement: %+v %v", replayed, err)
			}
			unchanged, err = d.f.engine.Load()
			if err != nil || !reflect.DeepEqual(after, unchanged) {
				t.Fatalf("late handoff replay changed state: %v", err)
			}
			for index, record := range before.State.RecoveryRecords {
				if !reflect.DeepEqual(after.State.RecoveryRecords[index], record) {
					t.Fatal("handoff changed original reconciliation evidence")
				}
			}
			for id, worker := range before.State.PendingActions() {
				if id != action && (after.State.PendingActions()[id] != worker || !reflect.DeepEqual(after.State.ActiveAttempts()[worker.Task], before.State.ActiveAttempts()[worker.Task])) {
					t.Fatal("handoff changed an independent unfinished worker")
				}
			}
			for _, record := range after.State.RecoveryRecords[len(before.State.RecoveryRecords):] {
				if record.ActionID == action && record.Class != "" {
					t.Fatalf("handoff fabricated failure class: %+v", record)
				}
			}
		})
	}
}

func TestReplanRequiresUnchangedSourceAndExactCarryRedoThenUsesOriginalConfirmation(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	before, err := d.f.Show()
	if err != nil {
		t.Fatal(err)
	}
	choices := make([]WorkChoice, len(before.RequirementWork))
	for i := range choices {
		choices[i] = WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "existing unfinished obligation remains valid"}
	}
	candidate, err := d.f.PrepareReplan(RequirementChangeInput{Work: choices, Impact: workflow.RequirementImpact{ChangedItems: []string{"implementation plan"}, CarryReasons: []string{"confirmed product requirement remains identical"}}})
	if err != nil {
		t.Fatal(err)
	}
	pkg := candidate.Event.Request.Package
	// A replan with changes is re-planned by the technical review.
	if strings.TrimPrefix(pkg.CandidateRevision, "sha256:") != strings.TrimPrefix(before.Review.RequirementRevision, "sha256:") || pkg.RedoProductReview || pkg.RedoTopology || !pkg.RedoStartReadiness || !pkg.RedoRoute {
		t.Fatalf("replan scope=%+v", pkg)
	}
	request := *candidate.Event.Request
	rejectedPackage := *request.Package
	rejectedPackage.RedoStartReadiness = false
	request.Package = &rejectedPackage
	event := candidate.Event
	event.Request = &request
	beforeState, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := submitFixtureEvent(t, d.f, event); err == nil || !strings.Contains(err.Error(), "must also redo start-readiness") {
		t.Fatalf("changed plan bypassed its enabled technical review: %v", err)
	}
	afterState, err := d.f.engine.Load()
	if err != nil || !reflect.DeepEqual(beforeState, afterState) {
		t.Fatal("rejected plan refresh changed persisted state", err)
	}
	_, d.run, err = submitControlWithHost(t, d.f, candidate)
	if err != nil {
		t.Fatal(err)
	}
	if d.run.Revision != candidate.Run.Revision+1 || d.run.PendingRequirementAsk != nil {
		t.Fatal("complete replan did not commit exactly once")
	}
	d.drive()
	if d.run.Review.RequirementRevision != before.Review.RequirementRevision || !reflect.DeepEqual(d.run.Review.Topology, before.Review.Topology) || !reflect.DeepEqual(d.run.Review.Actions[0], before.Review.Actions[0]) {
		t.Fatal("replan changed product review, source or topology")
	}
}

func TestReplanWithDisabledReadinessPreservesSelectionAndRenewsPreparation(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, development := range []bool{true, false} {
		name := "development-disabled"
		if development {
			name = "development-enabled"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			base := snapshotRepoCommits(t, root)[0]
			disabled := []string{"start-readiness", "qa", "gate", "repair"}
			if development {
				disabled = append(disabled, "product-review")
			}
			if !development {
				disabled = append(disabled, "development")
			}
			intake, err := prepareIdentifiedIntake(t, root, "requirements.md", "", nil, true)
			if err != nil {
				t.Fatal(err)
			}
			configureFlowNodes(t, root, disabled...)
			f, run, err := startWithSelectedIntake(t, StartOptions{Root: root, ArtifactRoot: root, Request: StartRequest{
				RunID: "selected-replan", BaseSnapshot: base,
				IntakeConfirmationReceipt: intake.IntakeCandidate,
			}, Admission: testAdmission(t, root, "target-1", "sha256:package", fixtureProvider)})
			if err != nil {
				t.Fatal(err)
			}
			d := &validationDriver{t: t, f: f, run: run, revision: intake.Revision}
			d.drive()
			var oldAction string
			var oldBinding workflow.WorkBinding
			if development {
				action, input := d.action("engine.development.plan.v1")
				oldAction, oldBinding = action, input.Binding
				d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", GranularityReview: commandPlan()})
			}
			confirmPlan := func() {
				t.Helper()
				run, err := d.f.Show()
				if err != nil {
					t.Fatal(err)
				}
				var inputs []ControlInput
				for index, ask := range run.PendingAsks {
					if ask.Control == workflow.ControlReviewFindingDecision {
						inputs = append(inputs, ControlInput{Ask: index + 1, Choice: "CONFIRM"})
					}
				}
				candidate, err := d.f.prepareReviewDecisions(inputs)
				if err != nil {
					t.Fatal(err)
				}
				_, d.run, err = submitControlWithHost(t, d.f, candidate)
				if err != nil {
					t.Fatal(err)
				}
			}
			inspectConfiguredRoute := func() {
				t.Helper()
				state := driverState(t, d)
				if !state.RouteConfirmed || state.Topology == nil || state.Topology.Decision != "no-split" || state.AcceptedPlan != nil {
					t.Fatal("disabled development did not use the bound configuration", state.Topology, state.PendingAsks)
				}
				for _, ask := range d.run.PendingAsks {
					if ask.Control == "CONFIRM_TOPOLOGY" || ask.Control == workflow.ControlSelectRoute {
						t.Fatal("automatic configuration issued an unnecessary decision", ask.RequestID)
					}
				}
				for _, decision := range state.Decisions {
					if decision.Control == "CONFIRM_TOPOLOGY" || decision.Control == workflow.ControlSelectRoute {
						t.Fatal("automatic configuration created a user decision", decision.RequestID)
					}
				}
			}
			if development {
				confirmPlan()
				if d.run.Review.ReadinessProposal == nil || driverState(t, d).Results[oldAction].Validation == nil {
					t.Fatal("original confirmation did not bind the prepared proposal")
				}
			} else {
				obsolete, err := workflow.NewRouteRequestEvent("unneeded-route", []string{"quality"}, workflow.AskOption{ID: "approve", Label: "Approve"})
				if err != nil {
					t.Fatal(err)
				}
				before := driverState(t, d)
				if _, _, err := d.f.Submit(obsolete); err == nil || !reflect.DeepEqual(before, driverState(t, d)) {
					t.Fatal("fixed route request changed a main run without development", err)
				}
			}
			before := d.run
			choices := make([]WorkChoice, len(before.RequirementWork))
			for i := range choices {
				choices[i] = WorkChoice{Disposition: workflow.RequirementWorkCarry, Reason: "existing unfinished obligation remains valid"}
				if development && before.RequirementWork[i].Task.Node == "development" {
					choices[i] = WorkChoice{Disposition: workflow.RequirementWorkRedo, Reason: "the changed batch contract requires fresh execution"}
				}
			}
			request, err := d.f.PrepareReplan(RequirementChangeInput{Work: choices, Impact: workflow.RequirementImpact{ChangedItems: []string{"implementation plan"}, CarryReasons: []string{"confirmed product requirement remains identical"}}})
			if err != nil {
				t.Fatal(err)
			}
			pkg := request.Event.Request.Package
			if pkg.RedoProductReview || pkg.RedoStartReadiness || pkg.RedoTopology || !pkg.RedoRoute {
				t.Fatal("replan enabled an unselected review or changed topology", pkg)
			}
			acceptance, confirmed, err := submitControlWithHost(t, d.f, request)
			if err != nil {
				t.Fatal(err)
			}
			d.run = confirmed
			d.reopen()
			if d.run.Review.RequirementRevision != before.Review.RequirementRevision || !reflect.DeepEqual(d.run.Review.Topology, before.Review.Topology) || !reflect.DeepEqual(d.run.Review.Actions, before.Review.Actions) || !reflect.DeepEqual(d.run.FlowSelection, before.FlowSelection) || d.run.Review.RouteConfirmed || d.run.Review.ReadinessProposal != nil {
				t.Fatal("replan changed source/selection/reviews/topology or reused an expired proposal")
			}
			if replay, replayed, err := submitControlWithHost(t, d.f, request); err != nil || !reflect.DeepEqual(replay, acceptance) || !reflect.DeepEqual(replayed, d.run) {
				t.Fatal("replayed confirmation changed its original facts", err)
			}
			d.drive()
			var freshAction string
			if development {
				action, input := d.action("engine.development.plan.v1")
				freshAction = action
				if action == oldAction || input.Binding.Task == oldBinding.Task || input.Binding.Generation <= oldBinding.Generation || input.Binding.RequirementRevision != oldBinding.RequirementRevision {
					t.Fatal("same requirement did not receive a new preparation identity", input.Binding)
				}
				state := driverState(t, d)
				source := state.Results[oldAction]
				if source.Validation == nil {
					history := state.ObsoleteResults[oldAction]
					if len(history) != 1 {
						t.Fatal("replan lost the original proposal evidence")
					}
					source = history[0]
				}
				if source.Validation == nil || source.Validation.Binding != oldBinding {
					t.Fatal("replan changed the original proposal evidence")
				}
				plan := commandPlan()
				plan.Batches[0].Deliverable = "Command with specific invalid-input diagnostic"
				plan.Batches[0].DoD = append(plan.Batches[0].DoD, developmentplan.DevelopmentCriterion{ID: "diagnostic", Description: "Invalid input reports its specific diagnostic"})
				plan.Notes = append(plan.Notes, developmentplan.PlanNote{Batch: plan.Batches[0].ID, Reason: "The revised batch contract requires a specific diagnostic for invalid input"})
				d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", GranularityReview: plan})
			}
			if development {
				confirmPlan()
				if d.run.Review.ReadinessProposal == nil || driverState(t, d).Results[freshAction].Validation == nil || len(d.run.Review.ReadinessProposal.Batches[0].DoD) != 2 || d.run.Review.ReadinessProposal.Batches[0].Deliverable != "Command with specific invalid-input diagnostic" {
					t.Fatal("route reconfirmation did not bind the new prepared plan")
				}
				d.reopen()
				flow := d.run.FlowProgress
				if !flow.PlanConfirmed || len(flow.DevelopmentBatches) != 1 || flow.DevelopmentBatches[0].Deliverable != "Command with specific invalid-input diagnostic" {
					t.Fatal("reopened status retained the superseded deliverable", flow)
				}
			} else {
				passPreDevelopmentReviews(t, d, commandPlan(), review.ProductReview)
				d.reopen()
				inspectConfiguredRoute()
				if d.run.Review.ReadinessProposal != nil {
					t.Fatal("disabled development manufactured a plan or worker")
				}
				for _, action := range d.run.PendingActions {
					if action.Task.Node == "development" {
						t.Fatal("disabled development manufactured a worker", action.ActionID)
					}
				}
			}
		})
	}
}

func TestHandoffRejectsCurrentNonDeveloperAndUnstartedExecution(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	developer, _ := d.action("engine.development.batch.v6")
	qa, _ := d.action("engine.qa.design.v6")
	d.receipt(qa)
	run, err := d.f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	for _, request := range []struct{ action, reason string }{
		{qa, "selected the QA worker by mistake"},
		{developer, "developer has not started"},
	} {
		worker := workerNumberForAction(run, request.action)
		before, current, err := d.f.currentWorker(worker)
		if err != nil || current != request.action {
			t.Fatalf("public worker %d resolved to %q, want %q: %v", worker, current, request.action, err)
		}
		pending := before.State.PendingActions()[current]
		ref, started := before.State.ExecutionRef(pending.Task)
		if started != (current == qa) {
			t.Fatalf("worker %q has unexpected execution: %v", current, started)
		}
		if started {
			if _, err := before.State.WorkerExecutionIdentity(ref, d.f.definition); err != nil {
				t.Fatalf("QA worker lacks its registered execution: %v", err)
			}
		}
		if _, err := d.f.RequestWorkerHandoff(host.Call{}, worker, request.reason); err == nil || !strings.Contains(err.Error(), "HANDOFF_BINDING") {
			t.Fatalf("invalid current handoff accepted: %+v %v", request, err)
		}
		after, err := d.f.engine.Load()
		if err != nil || !reflect.DeepEqual(before, after) {
			t.Fatalf("rejected handoff changed state: %v", err)
		}
	}
	d.receipt(developer)
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.f.RequestWorkerHandoff(host.Call{}, workerNumberForAction(d.run, developer), " "); err == nil || !strings.Contains(err.Error(), "HANDOFF_BINDING") {
		t.Fatalf("handoff without actual user reason=%v", err)
	}
	barrier := testkit.RequestEvent(d.eventID(), workflow.ControlRequestRequirementChange, workflow.AskOption{ID: "proceed", Label: "Confirm the complete changed requirement"})
	unchanged, err := d.f.engine.Load()
	if err != nil || !reflect.DeepEqual(before, unchanged) {
		t.Fatalf("missing reason changed state: %v", err)
	}
	d.submit(barrier)
	frozen, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	event := workflow.Event{ID: d.eventID(), Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{
		Control: workflow.ControlRecovery, Handoff: &workflow.DevelopmentHandoffRequest{ActionID: developer, Reason: "transfer while the requirement is being clarified"},
	}}
	if _, _, err := d.f.Submit(event); err == nil || !strings.Contains(err.Error(), "HANDOFF_BINDING") {
		t.Fatalf("requirement barrier admitted handoff: %v", err)
	}
	after, err := d.f.engine.Load()
	if err != nil || !reflect.DeepEqual(frozen, after) {
		t.Fatalf("barrier rejection changed state: %v", err)
	}
}

func TestHandoffWaitsForUnknownExecutionIdentity(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	action, _ := d.action("engine.development.batch.v6")
	operation, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	unknown := fixtureExecutionFact(t, d.f, operation, workflow.ExecutionStarted, "", string(d.eventID()))
	unknown.Execution.Kind = workflow.ExecutionStartUncertain
	unknown.Execution.Reference = workflow.NativeHandle{}
	unknown.Execution.Reason = "native creation response was not received"
	d.submit(unknown)
	worker := workerNumberForAction(d.run, action)
	before, current, err := d.f.currentWorker(worker)
	if err != nil || current != action {
		t.Fatalf("public worker %d resolved to %q, want %q: %v", worker, current, action, err)
	}
	_, execution, err := before.State.Execution(operation.Ref)
	if err != nil || execution.Reference.Provider != "" || execution.Observed == nil || execution.Observed.Kind != workflow.ExecutionStartUncertain {
		t.Fatal("unknown creation was silently registered", err)
	}
	if _, err := d.f.RequestWorkerHandoff(host.Call{}, worker, "transfer a developer whose native identity is unknown"); err == nil || !strings.Contains(err.Error(), "HANDOFF_BINDING: worker execution has no current registered writing qualification") {
		t.Fatalf("unknown native identity admitted handoff: %v", err)
	}
	after, err := d.f.engine.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("handoff bypassed unknown creation reconciliation: %v", err)
	}
}
