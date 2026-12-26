package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/app/runstate"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/requirement"
	"formal-gates/internal/settings"
)

// commandPlan builds without a version stamp: Go refuses to stamp a build in a
// checkout nested in another one, which is what a run's SVN workspace is.
func commandPlan() *developmentplan.GranularityReview {
	return &developmentplan.GranularityReview{Reason: "The command has one cohesive input-validation contract and no independent deliverables.", VerificationTier: "FINAL", Batches: []developmentplan.DevelopmentBatch{{ID: "command", Subtasks: []developmentplan.DevelopmentSubtask{{ID: "validate-input", Description: "Implement the public command input contract"}}, Deliverable: "Command accepts valid input and rejects invalid input", PublicEntry: "app run", Artifacts: []string{"app.go"}, Interfaces: "Existing command-line parameters", StateBoundary: "No persistent command state", Risk: "Invalid input must not be accepted", DoD: []developmentplan.DevelopmentCriterion{{ID: "input-contract", Description: "Valid and invalid inputs satisfy their specified outcomes"}}, Checks: []developmentplan.DevelopmentCheck{{ID: "project-build", Purpose: developmentplan.CheckFullBuild, Command: "go build -buildvcs=false ./..."}, {ID: "command-regression", Purpose: developmentplan.CheckFullTests, Command: "go test -timeout=0 -count=1 ./..."}}, Rollback: "Revert the command implementation", Recovery: "Re-run the command from a clean project", Handoff: "Record the implementation paths, build and regression outcomes", ContextCost: "One command and its public contract fit the worker context"}}}
}
func commandCompletion() *developmentplan.DevelopmentCompletion {
	return &developmentplan.DevelopmentCompletion{DoD: map[string]string{"input-contract": "Implemented valid and invalid public command outcomes"}, Handoff: "Implementation paths and build/test evidence are attached in this result"}
}

func splitCommandPlan(owners ...string) *developmentplan.GranularityReview {
	if len(owners) == 0 {
		owners = []string{"lane-core", "lane-tooling"}
	}
	plan := commandPlan()
	plan.Batches[0].Owner = owners[0]
	for _, owner := range append(owners[1:], "master-merge") {
		batch := commandPlan().Batches[0]
		batch.Owner, batch.ID = owner, owner
		batch.Subtasks = []developmentplan.DevelopmentSubtask{{ID: owner, Description: "Verify the documented command contract in this ownership scope"}}
		plan.Batches = append(plan.Batches, batch)
	}
	return plan
}
func (d *validationDriver) configureRoute(route *developmentplan.RouteDecision) {
	d.t.Helper()
	snapshot, err := d.f.engine.Load()
	if err != nil {
		d.t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		d.t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(d.f.root, home, "project", snapshot.State.ConfigurationName(), nil, func(value *settings.Configuration) error {
		selection := workflow.ConfigurationSelection{Configuration: *value}
		ordinary := []string{}
		selection.Configuration.QAModes = nil
		for _, gate := range route.Selected {
			if settings.IsOrdinaryGateID(gate) {
				ordinary = append(ordinary, gate)
			} else {
				selection.Configuration.QAModes = append(selection.Configuration.QAModes, gate)
			}
		}
		selection.Configuration.Gates = &ordinary
		value.Gates = selection.Configuration.Gates
		if snapshot.State.SliceChild == nil {
			value.QAModes = selection.Configuration.QAModes
		}
		return nil
	}); err != nil {
		d.t.Fatal(err)
	}
	gates, err := configurationGates(d.f.admission.Target, d.f.root)()
	if err != nil {
		d.t.Fatal(err)
	}
	if snapshot.State.SliceChild != nil {
		gates = slices.DeleteFunc(gates, func(gate string) bool { return slices.Contains(settings.QAModes, gate) })
	}
	route.Gates = gates
	if _, _, err := d.f.engine.Drive(runstate.Observation{}); err != nil {
		d.t.Fatal(err)
	}
	d.run, err = d.f.project(nil)
	if err != nil {
		d.t.Fatal(err)
	}
}

func (d *validationDriver) confirmRoute(route developmentplan.RouteDecision) {
	d.t.Helper()
	snapshot, err := d.f.engine.Load()
	if err != nil {
		d.t.Fatal(err)
	}
	confirmationDue := snapshot.State.RouteConfirmationDue(d.f.definition)
	d.configureRoute(&route)
	if d.run.Review.PlanProposal != nil {
		d.adoptPlan()
		return
	}
	if !confirmationDue {
		return
	}
	preview, err := d.f.engine.ChildPlanPreview(route.Gates)
	if err != nil || preview == nil {
		d.t.Fatal("current slice plan is unavailable", err)
	}
	d.control(workflow.ControlSelectRoute, "approve", workflow.ReviewDecisionPayload{Route: preview})
}

// planDecision answers the proposed plan that awaits the user's decision.
func planDecision(t *testing.T, run Run, choice string) ControlInput {
	t.Helper()
	if run.Review.PlanProposal == nil {
		t.Fatal("no proposed plan awaits a decision")
	}
	for index, ask := range run.PendingAsks {
		if ask.RequestID == run.Review.PlanProposal.Request {
			return ControlInput{Ask: index + 1, Choice: choice}
		}
	}
	t.Fatal("the proposed plan has no pending Ask")
	return ControlInput{}
}

// adoptPlan adopts the proposed plan, which starts development and binds its route.
func (d *validationDriver) adoptPlan() {
	d.t.Helper()
	if candidate, pending := d.planAdoption(); pending {
		d.submit(candidate.Event)
	}
}

// planAdoption prepares the adoption of the proposed plan; it reports false when
// the plan and its route are already adopted.
func (d *validationDriver) planAdoption() (ControlCandidate, bool) {
	d.t.Helper()
	run, err := d.f.Show()
	if err != nil {
		d.t.Fatal(err)
	}
	if run.Review.PlanProposal == nil {
		if !run.Review.RouteConfirmed || run.Review.Topology == nil {
			d.t.Fatal("no proposed plan and no adopted plan")
		}
		d.run = run
		return ControlCandidate{}, false
	}
	candidate, err := d.f.prepareReviewDecisions([]ControlInput{planDecision(d.t, run, "CONFIRM")})
	if err != nil {
		d.t.Fatal(err)
	}
	return candidate, true
}

func batchEvidence(input workflow.ValidationInput) *workflow.DevelopmentEvidence {
	b := input.Development.Batch
	c := &developmentplan.DevelopmentCompletion{DoD: map[string]string{}, Handoff: b.ID + ": completed implementation and verification, ready for its dependent batches"}
	for _, point := range b.RequirementPoints {
		c.RequirementResults = append(c.RequirementResults, requirement.PointResult{PointID: point, Status: "PASS", Evidence: b.ID + ": " + b.Deliverable + " implements " + point})
	}
	for _, d := range b.DoD {
		c.DoD[d.ID] = b.ID + ": " + d.Description + " verified"
	}
	return &workflow.DevelopmentEvidence{Completion: c, Paths: b.Artifacts, Summary: "implemented " + b.Deliverable}
}
func planBatchAction(d *validationDriver, batch string) (string, workflow.ValidationInput) {
	d.t.Helper()
	for id, input := range d.run.ValidationInputs {
		if input.Development != nil && input.Development.Batch.ID == batch {
			return id, input
		}
	}
	d.t.Fatalf("missing batch %s: %+v", batch, d.run.ValidationInputs)
	return "", workflow.ValidationInput{}
}
func TestConfirmedBatchesPreserveDependenciesAndCandidateSources(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	for _, tier := range []string{"FINAL", "CHECKPOINT"} {
		for _, reopen := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reopen=%t", tier, reopen), func(t *testing.T) {
				p := commandPlan()
				base := p.Batches[0]
				p.Batches = nil
				for _, id := range []string{"parser", "command", "independent"} {
					b := base
					b.ID = id
					b.Subtasks = []developmentplan.DevelopmentSubtask{{ID: id + "-body", Description: "implement " + id}}
					b.Artifacts = []string{id + ".go"}
					if id == "command" {
						b.DependsOn = []string{"parser"}
					}
					p.Batches = append(p.Batches, b)
				}
				p.VerificationTier = tier
				if tier == "CHECKPOINT" {
					p.CheckpointGroups = [][]string{{"parser", "independent"}, {"command"}}
					p.CheckpointReason = "The command consumes a separately verifiable parser and independent utility boundary"
				}
				d := nativeMasterDriver(t)
				passPreDevelopmentReviews(t, d, p)

				d.confirmRoute(routeDecisionForGates([]string{"quality"}))
				d.drive()
				// The parser and the independent utility share the run's one
				// development workspace and are delivered serially (dogfood 27).
				contents := map[string]string{}
				delivered := map[string]workflow.ValidationInput{}
				for range 2 {
					var action string
					var input workflow.ValidationInput
					for id, candidate := range d.run.ValidationInputs {
						if candidate.Development == nil {
							continue
						}
						if action != "" || candidate.Development.Batch.ID == "command" {
							t.Fatal("a second writer or the dependent batch was issued before predecessor evidence")
						}
						action, input = id, candidate
					}
					if action == "" {
						t.Fatal("no outstanding predecessor batch was issued")
					}
					for _, path := range input.Development.Batch.Artifacts {
						contents[path] = "package main\n// " + input.Development.Batch.Deliverable + "\n"
						if err := os.WriteFile(filepath.Join(input.Workspace.Path, path), []byte(contents[path]), 0600); err != nil {
							t.Fatal(err)
						}
					}
					if len(delivered) == 0 && len(d.run.RequirementWork) != 3 {
						t.Fatalf("future batch omitted from work: %+v", d.run.RequirementWork)
					}
					d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: batchEvidence(input)})
					delivered[input.Development.Batch.ID] = input
					if len(delivered) == 1 {
						for _, intent := range d.run.AdapterIntents {
							if intent.Adapter != nil && intent.Adapter.Operation == "op.candidate" && intent.Adapter.Params["stage"] == "DEVELOPMENT" {
								t.Fatal("partial group materialized")
							}
						}
					}
					d.drive()
					if reopen {
						d.reopen()
						d.drive()
					}
					passDevelopmentBatchGates(d)
				}
				a, b := delivered["parser"], delivered["independent"]
				if tier == "CHECKPOINT" {
					d.materialize()
					d.materialize()
					gid, gin := d.gateAction("quality")
					d.business(gid, workflow.ValidationResult{Binding: gin.Binding, Status: "PASS"})
					d.drive()
					wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
					if wave.Counted || len(wave.CheckpointTasks) != 2 {
						t.Fatalf("group check changed repair quota: %+v", wave)
					}
				}
				id, in := planBatchAction(d, "command")
				if !reflect.DeepEqual(in.Development.Dependencies["parser"].Validation.Development, batchEvidence(a)) || in.Development.Dependencies["parser"].Validation.Binding != a.Binding {
					t.Fatal("dependency handoff lost original evidence")
				}
				for _, path := range in.Development.Batch.Artifacts {
					contents[path] = "package main\n// " + in.Development.Batch.Deliverable + "\n"
					if err := os.WriteFile(filepath.Join(in.Workspace.Path, path), []byte(contents[path]), 0600); err != nil {
						t.Fatal(err)
					}
				}
				d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: batchEvidence(in)})
				d.drive()
				snapshot := driverState(t, d)
				contents[snapshot.RequirementArtifactPath()] = validationDocument
				paths := make([]string, 0, len(contents))
				for path := range contents {
					paths = append(paths, path)
				}
				slices.Sort(paths)
				candidateWave := snapshot.Validation.Waves[len(snapshot.Validation.Waves)-1]
				if len(candidateWave.SourceTasks) != 3 || !slices.Contains(candidateWave.SourceTasks, a.Binding.Task) || !slices.Contains(candidateWave.SourceTasks, b.Binding.Task) || !slices.Contains(candidateWave.SourceTasks, in.Binding.Task) {
					t.Fatalf("candidate omitted batch sources: %+v", candidateWave.SourceTasks)
				}
				found := false
				for _, receipt := range snapshot.HostActionReceipts {
					if receipt.AdapterOperation != "op.candidate" || receipt.AdapterEvidence == nil {
						continue
					}
					var evidence workflow.CandidateEvidence
					if err := decodeReceiptEvidence(receipt, &evidence); err != nil {
						t.Fatal(err)
					}
					if evidence.Identity == candidateWave.Candidate.Identity && slices.Equal(evidence.Paths, paths) {
						found = true
					}
				}
				if !found {
					t.Fatal("completed plan has no candidate")
				}
				d.materialize()
				d.materialize()
				gid, gin := d.gateAction("quality")
				d.business(gid, workflow.ValidationResult{Binding: gin.Binding, Status: "PASS"})
				d.drive()
				if reopen {
					d.reopen()
				}
				wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
				for path, want := range contents {
					body, err := (vcs.ExecRunner{}).RunRaw(d.f.root, "git", nil, "show", wave.Candidate.Identity+":"+path)
					if err != nil || string(body) != want {
						t.Fatalf("frozen delivery %s = %q, want %q: %v", path, body, want, err)
					}
				}
				if wave.Status != "COMPLETE" || len(wave.CheckpointTasks) != 0 {
					t.Fatal("final complete plan did not receive final validation")
				}
				before := d.run.Revision
				d.drive()
				if before != d.run.Revision {
					t.Fatal("repeat drive added work")
				}
			})
		}
	}
}

func TestChangedBatchContractUsesExplicitDispositionAndRetainsCarriedResult(t *testing.T) {
	t.Parallel()
	for _, reopen := range []bool{false, true} {
		t.Run(fmt.Sprintf("reopen=%t", reopen), func(t *testing.T) {
			p := commandPlan()
			first := p.Batches[0]
			first.ID = "parser"
			first.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "parser-body", Description: "Implement parser"}}
			first.Artifacts = []string{"parser.go"}
			p.Batches[0].DependsOn = []string{"parser"}
			p.Batches = append([]developmentplan.DevelopmentBatch{first}, p.Batches...)
			d := plannedValidationDriver(t, nil, p, "quality")
			parser, pi := planBatchAction(d, "parser")
			d.business(parser, workflow.ValidationResult{Binding: pi.Binding, Status: "PASS", Development: batchEvidence(pi)})
			passDevelopmentBatchGates(d)
			old, ci := planBatchAction(d, "command")
			before, _ := d.f.engine.Load()
			raw, _ := json.Marshal(before.State.Results[parser])
			document := validationDocument + "\nImplementation must retain parser output while adding the command's diagnostic contract.\n"
			receipt := before.State.CurrentIntakeConfirmation()
			if err := os.WriteFile(filepath.Join(d.f.root, receipt.RequirementSource), []byte(document), 0600); err != nil {
				t.Fatal(err)
			}
			intake, err := intakeFiles{}.prepareConfirmed(d.f.root, receipt, true)
			if err != nil {
				t.Fatal(err)
			}
			revision := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(document)))
			var choices []workflow.RequirementWorkDecision
			for _, w := range d.run.RequirementWork {
				disposition := workflow.RequirementWorkCarry
				if w.ActionID == old {
					disposition = workflow.RequirementWorkRedo
				}
				choices = append(choices, workflow.RequirementWorkDecision{Work: w, Disposition: disposition, Reason: "Parser unchanged; command contract explicitly replaced"})
			}
			// 本场景同时勾选重走路线：解除绑定后由下面的重新选择确认新计
			// 划（重选通道常开，直接重选同样可达——见需求侧同名场景）。
			pkg := workflow.RequirementDecisionPackage{Intake: &intake.IntakeCandidate, CandidateRevision: revision, DeltaDigest: "sha256:diagnostic-contract", ImpactDigest: "sha256:command-only", Source: workflow.RequirementSourceUserInitiated, Classification: workflow.RequirementClassificationChanged, Impact: &workflow.RequirementImpact{ChangedItems: []string{"command diagnostic contract"}, CarryReasons: []string{"parser output and its execution obligations remain unchanged"}}, RedoStartReadiness: true, RedoRoute: true, WorkDecisions: choices}
			request, err := testkit.NewRequirementRequestEvent(d.eventID(), pkg, workflow.AskOption{ID: "proceed", Label: "Confirm"})
			if err != nil {
				t.Fatal(err)
			}
			d.submit(request)
			ask := d.run.PendingRequirementAsk
			d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "proceed", Requirement: &workflow.RequirementDecisionPayload{RequirementDecisionPackage: workflow.RequirementDecisionPackage{Intake: pkg.Intake, CandidateRevision: revision, DeltaDigest: pkg.DeltaDigest, ImpactDigest: pkg.ImpactDigest, Source: pkg.Source, Classification: pkg.Classification, Impact: pkg.Impact, RedoStartReadiness: true, RedoRoute: true, WorkDecisions: choices}, BaseRevision: ask.BaseRevision, Reason: "Confirm changed batch contract"}}}.WithRequirementDocument(document))
			if reopen {
				d.reopen()
			}
			d.drive()
			nextPlan := *p
			nextPlan.Batches = append([]developmentplan.DevelopmentBatch(nil), p.Batches...)
			nextPlan.Notes = []developmentplan.PlanNote{{Batch: p.Batches[1].ID, Reason: "The confirmed diagnostic contract adds an observable command acceptance criterion; parser responsibilities remain unchanged."}}
			nextPlan.Batches[1].DoD = append(append([]developmentplan.DevelopmentCriterion(nil), p.Batches[1].DoD...), developmentplan.DevelopmentCriterion{ID: "diagnostic", Description: "Invalid input reports its specific diagnostic"})
			var ready string
			for id, pending := range d.run.PendingActions {
				if pending.ReviewSeries == review.StartReadiness {
					ready = id
				}
			}
			if ready == "" {
				t.Fatal("plan change omitted fresh readiness")
			}
			d.receipt(ready)
			readiness, issued := driverState(t, d).WorkerInput(ready, d.f.definition)
			if !issued {
				t.Fatal("readiness fixture lacks its original issued input")
			}
			// The previous round passed without P0/P1: the fresh round is an
			// incremental redo of its proposal with the confirmed material change.
			if readiness.PlanRedo == nil || readiness.Review.RequirementRevision != revision || readiness.ApprovedPlan == nil || len(readiness.ApprovedPlan.Batches) != len(p.Batches) {
				t.Fatalf("fresh readiness did not continue the previous proposal: %+v", readiness.Review)
			}
			var material worker.Material
			if body, err := os.ReadFile(d.run.WorkerMaterials[ready].Path); err != nil || json.Unmarshal(body, &material) != nil {
				t.Fatal("readiness material is unavailable", err)
			}
			if redo := material.Input.PlanRedo; redo == nil || len(redo.Material) != 1 || !strings.Contains(strings.Join(redo.Material[0].Hunks[0].Added, "\n"), "diagnostic contract") {
				t.Fatalf("incremental redo lacks its material difference: %+v", material.Input.PlanRedo)
			}
			fixturePlanRequirements(&nextPlan, readiness.RequirementPoints)
			ev, err := testkit.NewReviewWorkerResultEvent(d.eventID(), ready, fixtureProvider, "new plan", workflow.ReviewResultEvidence{Action: review.StartReadiness, DispatchID: ready, RequirementRevision: revision, Status: "PASS", GranularityReview: &nextPlan, Findings: []review.Finding{}})
			if err != nil {
				t.Fatal(err)
			}
			d.submit(ev)
			verifyReviewFixture(t, d, ev)
			for _, input := range d.run.ValidationInputs {
				if input.Handler == "engine.development.batch.v6" {
					t.Fatal("new contract executed before plan confirmation")
				}
			}
			// 重走解除了路线绑定：重新选择即新计划的确认通道（绑定→重走
			// 解除→重新选择）。
			d.confirmRoute(developmentplan.RouteDecision{Gates: []string{"quality", "blackbox"}, Selected: []string{"quality"}})
			d.drive()
			id, in := planBatchAction(d, "command")
			if id == old || in.Binding.Task == ci.Binding.Task || len(in.Development.Batch.DoD) != 2 {
				t.Fatal("replacement did not bind new plan")
			}
			for _, input := range d.run.ValidationInputs {
				if input.Binding.Task == pi.Binding.Task {
					t.Fatal("changed overall plan digest reran carried parser")
				}
			}
			if in.Development.Dependencies["parser"].ActionID != parser {
				t.Fatal("carried dependency lost source action")
			}
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: batchEvidence(in)})
			d.materialize()
			d.materialize()
			gate, gi := d.gateAction("quality")
			d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
			d.drive()
			d.reopen()
			after, _ := d.f.engine.Load()
			retained, _ := json.Marshal(after.State.Results[parser])
			if string(raw) != string(retained) {
				t.Fatal("plan replacement rewrote original carried result")
			}
			if d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Status != "COMPLETE" {
				t.Fatal("new plan did not complete")
			}
		})
	}
}

func TestCheckpointRepairsConsumeTheSharedFiniteAllowance(t *testing.T) {
	t.Parallel()
	p := commandPlan()
	second := p.Batches[0]
	second.ID = "dependent"
	second.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "dependent-body", Description: "Consume command contract"}}
	second.DependsOn = []string{"command"}
	second.Artifacts = []string{"consumer.go"}
	p.Batches = append(p.Batches, second)
	p.VerificationTier = "CHECKPOINT"
	p.CheckpointGroups = [][]string{{"command"}, {"dependent"}}
	p.CheckpointReason = "Verify command before a dependent integration"
	d := plannedValidationDriver(t, nil, p, "quality")
	id, in := planBatchAction(d, "command")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: batchEvidence(in)})
	d.drive()
	passDevelopmentBatchGates(d)
	d.materialize()
	d.materialize()
	checkpoint := len(d.run.Validation.Waves) - 1
	problem := ""
	for n := 0; n <= 3; n++ {
		gate, gi := d.gateAction("quality")
		if gi.Binding.BatchID != "" || gi.Gate == nil || len(gi.Gate.Batches) != 1 || gi.Gate.Batches[0].ID != "command" {
			t.Fatal("repair allowance must exercise the confirmed grouped checkpoint", gi.Binding, gi.Gate)
		}
		d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "FAIL", Findings: []review.Finding{{Severity: "P1", SeverityRationale: "Supported success path is unusable", Requirement: "AC-001", NormalPath: "app run valid", ActualError: "valid input exits nonzero", DeferralImpact: "command cannot be used", Locations: []string{"app.go:1"}, Message: fmt.Sprintf("Command still rejects supported input in candidate %d", n)}}})
		wave := d.run.Validation.Waves[len(d.run.Validation.Waves)-1]
		var finding string
		for id, f := range d.run.Validation.Findings {
			if f.WaveID == wave.ID {
				finding = id
			}
		}
		resolution := workflow.FindingResolution{FindingID: finding, Decision: "NEW", RootCause: "valid input rejected", Severity: "P1", Reason: "Reproduced actual public input rejection"}
		if problem != "" {
			resolution.Decision = "SAME_AS"
			resolution.ProblemID = problem
		}
		d.submit(workflow.Event{Kind: workflow.KindOperatorObservation, Observation: &workflow.OperatorObservationPayload{Subject: wave.ID, Validation: &workflow.ValidationObservation{Kind: "ADJUDICATE", Findings: []workflow.FindingResolution{resolution}}}})
		d.drive()
		for key := range d.run.Validation.Problems {
			problem = key
		}
		if n == 3 {
			ask := d.validationAsk("REPAIR")
			if ask.Validation.Target != wave.ID {
				t.Fatal("repair allowance detached from checkpoint obligation")
			}
			for _, input := range d.run.ValidationInputs {
				if input.Handler == "engine.repair.v7" || input.Development != nil {
					t.Fatal("checkpoint bypassed finite repair decision")
				}
			}
			break
		}
		repair, ri := d.action("engine.repair.v7")
		d.business(repair, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "Correct input dispatch branch"}})
		d.materialize()
		d.materialize()
		for _, input := range d.run.ValidationInputs {
			if input.Gate != nil && input.Binding.BatchID != "" {
				passDevelopmentBatchGates(d)
				break
			}
		}
		d.reopen()
	}
	counted := 0
	for _, w := range d.run.Validation.Waves {
		if w.Counted {
			counted++
		}
	}
	if counted != 3 || d.run.Validation.Waves[0].Counted || d.run.Validation.Waves[checkpoint].Counted {
		t.Fatalf("checkpoint altered shared repair count: %d", counted)
	}
	ask := d.validationAsk("REPAIR")
	decideValidation(d, ask, "approve")
	d.reopen()
	d.drive()
	repair, ri := d.action("engine.repair.v7")
	d.business(repair, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: []string{"app.go"}, Summary: "Correct the confirmed command rejection"}})
	d.materialize()
	d.materialize()
	for _, input := range d.run.ValidationInputs {
		if input.Gate != nil && input.Binding.BatchID != "" {
			passDevelopmentBatchGates(d)
			break
		}
	}
	gate, gi := d.gateAction("quality")
	if gi.Binding.BatchID != "" || gi.Gate == nil || len(gi.Gate.Batches) != 1 || gi.Gate.Batches[0].ID != "command" {
		t.Fatal("the confirmed grouped checkpoint was replaced by an individual batch gate")
	}
	d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
	d.drive()
	_, dependent := planBatchAction(d, "dependent")
	if dependent.Development == nil {
		t.Fatal("authorized correction did not unlock the real successor")
	}
}
func TestSpikeConclusionUnlocksDevelopmentWithoutEnteringCandidate(t *testing.T) {
	t.Parallel()
	for _, tier := range []string{"FINAL", "CHECKPOINT"} {
		t.Run(tier, func(t *testing.T) {
			p := commandPlan()
			spike := p.Batches[0]
			spike.ID = "spike"
			spike.Spike = true
			spike.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "probe", Description: "Resolve command boundary uncertainty"}}
			spike.Artifacts = []string{"probe.go"}
			p.Batches[0].DependsOn = []string{"spike"}
			p.Batches = append([]developmentplan.DevelopmentBatch{spike}, p.Batches...)
			parser := p.Batches[1]
			parser.ID = "parser"
			parser.Subtasks = []developmentplan.DevelopmentSubtask{{ID: "parse", Description: "Apply the spike conclusion in a parser"}}
			parser.Artifacts = []string{"parser.go"}
			p.Batches[1].DependsOn = []string{"parser"}
			p.Batches = append(p.Batches[:1], parser, p.Batches[1])
			if tier == "CHECKPOINT" {
				p.VerificationTier = tier
				p.CheckpointGroups = [][]string{{"spike"}, {"parser", "command"}}
				p.CheckpointReason = "Record the investigation before production development"
			}
			d := plannedValidationDriver(t, nil, p, "quality")
			id, in := planBatchAction(d, "spike")
			d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: batchEvidence(in)})
			if len(d.run.AdapterIntents) != 0 {
				t.Fatal("spike code entered a candidate")
			}
			parserID, parserInput := planBatchAction(d, "parser")
			if parserInput.Development.Dependencies["spike"].ActionID != id {
				t.Fatal("spike conclusion was not handed off")
			}
			d.business(parserID, workflow.ValidationResult{Binding: parserInput.Binding, Status: "PASS", Development: batchEvidence(parserInput)})
			passDevelopmentBatchGates(d)
			dev, di := planBatchAction(d, "command")
			if di.Development.Dependencies["parser"].ActionID != parserID {
				t.Fatal("transitive predecessor evidence missing")
			}
			d.business(dev, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Development: batchEvidence(di)})
			for _, intent := range d.run.AdapterIntents {
				if intent.Adapter == nil || intent.Adapter.Operation != "op.candidate" {
					continue
				}
				data, _ := json.Marshal(intent.Adapter.Params)
				var params workflow.CandidateParameters
				_ = json.Unmarshal(data, &params)
				if len(params.SourceTasks) != 2 || !slices.Contains(params.SourceTasks, di.Binding.Task) || !slices.Contains(params.SourceTasks, parserInput.Binding.Task) || slices.Contains(params.Paths, "probe.go") {
					t.Fatalf("spike artifact was delivered: %+v", params)
				}
			}
			d.materialize()
			d.materialize()
			gate, gi := d.gateAction("quality")
			d.business(gate, workflow.ValidationResult{Binding: gi.Binding, Status: "PASS"})
			d.drive()
			if d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Status != "COMPLETE" {
				t.Fatal("spike plan did not finish")
			}
		})
	}
}

func TestPlanAdmissionRequiresCompleteProposalAndExactConfirmation(t *testing.T) {
	t.Parallel()
	finish := func(d *validationDriver, action review.Action, plan *developmentplan.GranularityReview) (string, workflow.Event) {
		d.t.Helper()
		var id string
		for key, p := range d.run.PendingActions {
			if p.ReviewSeries == action {
				id = key
			}
		}
		if id == "" {
			d.t.Fatal("missing review")
		}
		d.receipt(id)
		if action == review.StartReadiness && plan != nil {
			input, ok := driverState(d.t, d).WorkerInput(id, d.f.definition)
			if !ok {
				d.t.Fatal("plan fixture lacks signed input")
			}
			fixturePlanRequirements(plan, input.RequirementPoints)
		}
		event, err := testkit.NewReviewWorkerResultEvent(d.eventID(), id, fixtureProvider, string(d.eventID()), workflow.ReviewResultEvidence{Action: action, DispatchID: id, RequirementRevision: d.revision, Status: "PASS", GranularityReview: plan, Findings: []review.Finding{}})
		if err != nil {
			d.t.Fatal(err)
		}
		return id, event
	}
	for _, kind := range []string{"missing", "duplicate-batch", "cycle", "duplicate-subtask", "missing-check", "missing-full-build", "missing-handoff", "checkpoint-omission"} {
		t.Run(kind, func(t *testing.T) {
			d := startValidationDriver(t, nil)
			_, product := finish(d, review.ProductReview, nil)
			d.submit(product)
			verifyReviewFixture(t, d, product)
			d.drive()
			p := commandPlan()
			switch kind {
			case "missing":
				p = nil
			case "duplicate-batch":
				p.Batches = append(p.Batches, p.Batches[0])
			case "cycle":
				p.Batches[0].DependsOn = []string{p.Batches[0].ID}
			case "duplicate-subtask":
				p.Batches[0].Subtasks = append(p.Batches[0].Subtasks, p.Batches[0].Subtasks[0])
			case "missing-check":
				p.Batches[0].Checks = nil
			case "missing-full-build":
				p.Batches[0].Checks[0].Purpose = ""
			case "missing-handoff":
				p.Batches[0].Handoff = ""
			case "checkpoint-omission":
				p.VerificationTier = "CHECKPOINT"
				p.CheckpointGroups = [][]string{{"command"}, {"unknown"}}
				p.CheckpointReason = "structural grouping"
			}
			id, event := finish(d, review.StartReadiness, p)
			task := d.run.PendingActions[id].Task
			accepted := d.submit(event)
			if accepted.Status != "REJECTED_INVALID_RESULT" {
				t.Fatalf("invalid proposal became effective: %s", kind)
			}
			d.reopen()
			d.drive()
			snap, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			rejected := snap.State.RejectedResults[id]
			if rejected.Status != "REJECTED_INVALID_RESULT" || rejected.Reason == "" || !reflect.DeepEqual(rejected.Payload.Review, event.Result.Review) {
				t.Fatalf("invalid proposal lost original evidence: %+v", rejected)
			}
			if kind == "missing-full-build" && !strings.Contains(rejected.Reason, developmentplan.CheckFullBuild) {
				t.Fatal("missing project-build purpose was rejected for another reason", rejected.Reason)
			}
			if snap.State.ReviewSeries.StartReadiness.Completed() != 0 || snap.State.ReviewSeries.StartReadiness.FirstPass || snap.State.RouteConfirmed || len(snap.State.SliceChildren) != 0 {
				t.Fatal("invalid worker content unlocked route or counted a semantic round")
			}
			var retry string
			for action, pending := range d.run.PendingActions {
				if pending.Task == task {
					retry = action
				}
			}
			if retry == "" || retry == id || snap.State.ActiveAttempts()[task].BusinessFailures != 1 || snap.State.ActiveAttempts()[task].MaxAttempts != attemptLimit {
				t.Fatal("invalid proposal escaped original finite task")
			}
			before, _ := json.Marshal(snap)
			if got := d.submit(event); !reflect.DeepEqual(got, accepted) {
				t.Fatal("repeated event changed acceptance")
			}
			after, _ := d.f.engine.Load()
			raw, _ := json.Marshal(after)
			if string(raw) != string(before) {
				t.Fatal("duplicate invalid event wrote state")
			}
			corrected := commandPlan()
			if p != nil {
				corrected.Notes = []developmentplan.PlanNote{{Batch: corrected.Batches[0].ID, Reason: "Correct the rejected command contract while retaining its original responsibility, following the reported proposal defect."}}
				if kind == "checkpoint-omission" {
					corrected.Reason = "The single command unit uses final validation; the rejected checkpoint grouping referenced an absent unit."
				}
			}
			_, valid := finish(d, review.StartReadiness, corrected)
			d.submit(valid)
			verifyReviewFixture(t, d, valid)
			completed, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			if completed.State.ReviewSeries.StartReadiness.Completed() != 1 {
				t.Fatal("valid replacement did not complete original review")
			}
		})
	}
	t.Run("targeted-regression", func(t *testing.T) {
		d := startValidationDriver(t, nil)
		_, product := finish(d, review.ProductReview, nil)
		d.submit(product)
		verifyReviewFixture(t, d, product)
		d.drive()
		p := commandPlan()
		p.Batches[0].Checks[1].Purpose = ""
		_, event := finish(d, review.StartReadiness, p)
		if accepted := d.submit(event); accepted.Status == "REJECTED_INVALID_RESULT" {
			t.Fatal("a build with targeted regression required a full-test purpose")
		}
		verifyReviewFixture(t, d, event)
		completed, err := d.f.engine.Load()
		if err != nil {
			t.Fatal(err)
		}
		if completed.State.ReviewSeries.StartReadiness.Completed() != 1 {
			t.Fatal("a build with targeted regression did not complete the review")
		}
	})
	d := startValidationDriver(t, nil)
	_, product := finish(d, review.ProductReview, nil)
	d.submit(product)
	verifyReviewFixture(t, d, product)
	d.drive()
	_, ready := finish(d, review.StartReadiness, commandPlan())
	d.submit(ready)
	verifyReviewFixture(t, d, ready)
	d.confirmRoute(routeDecisionForGates([]string{"blackbox", "quality"}))
	d.drive()
	id, in := d.action("engine.development.batch.v6")
	d.receipt(id)
	evidence := batchEvidence(in)
	delete(evidence.Completion.DoD, "input-contract")
	a := d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "missing actual DoD", Validation: &workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: evidence}}})
	if a.Status != "REJECTED_INVALID_RESULT" {
		t.Fatal("partial DoD completed batch")
	}
	retry, ri := d.action("engine.development.batch.v6")
	if ri.Binding.Task != in.Binding.Task || d.run.Attempts[in.Binding.Task].BusinessFailures != 1 {
		t.Fatal("DoD rejection escaped original finite duty")
	}
	d.business(retry, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Development: batchEvidence(ri)})
	snap, _ := d.f.engine.Load()
	if snap.State.Results[retry].Validation.Development.Completion.Handoff == "" || snap.State.RejectedResults[id].Payload.Validation.Development.Completion.DoD["input-contract"] != "" {
		t.Fatal("raw complete/rejected evidence was not retained")
	}
}

func TestSplitPlanDispositionReopensTheOriginalContract(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	d := nativeMasterDriver(t)
	plan := splitCommandPlan()
	passPreDevelopmentReviews(t, d, plan)
	candidateInputs := []ControlInput{}
	for index := range d.run.PendingAsks {
		candidateInputs = append(candidateInputs, ControlInput{Ask: index + 1, Choice: "CONFIRM"})
	}
	candidate, err := d.f.prepareReviewDecisions(candidateInputs)
	if err != nil {
		t.Fatal(err)
	}
	accepted := d.submit(candidate.Event)
	state := driverState(t, d)
	if state.Topology == nil || state.Topology.Decision != "split" || !state.RouteConfirmed || !reflect.DeepEqual(state.ReadinessProposal().Batches, plan.Batches) {
		t.Fatal("disposition lost its generated split plan")
	}
	path := filepath.Join(d.f.stateDir, "state.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	d.reopen()
	if replay := d.submit(candidate.Event); !reflect.DeepEqual(replay, accepted) {
		t.Fatal("reopen changed original acceptance")
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("replay changed generated plan", err)
	}
}

func TestReleasedSlicePlanPreviewUsesConfirmedOwnership(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master := splitMaster(t)
	master.drive()
	parent := driverState(t, master)
	child, err := testDependencies().Open(master.f.root, parent.SliceChildren["lane-core"])
	if err != nil {
		t.Fatal(err)
	}
	run, err := child.Show()
	if err != nil {
		t.Fatal(err)
	}
	driver := &validationDriver{t: t, f: child, run: run, revision: master.revision, provider: master.host(), git: child.vcs}
	driver.drive()
	route := developmentplan.RouteDecision{Selected: []string{"quality"}}
	driver.configureRoute(&route)
	expected, err := parent.SliceDevelopmentPlan("lane-core")
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(child.stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	current, err := child.Show()
	if err != nil || !reflect.DeepEqual(current.Review.ReadinessProposal, expected) {
		t.Fatal("released child did not project its confirmed creator contract", err)
	}
	after, err := os.ReadFile(filepath.Join(child.stateDir, "state.json"))
	if err != nil || string(before) != string(after) {
		t.Fatal("read-only automatic slice preview changed authority", err)
	}
	// The parent topology authorizes its exact child projection (dogfood 42).
	state := driverState(t, driver)
	if !state.RouteConfirmed || !driver.run.FlowProgress.PlanConfirmed || state.InheritedDevelopmentPlan() == nil {
		t.Fatal("released child requested a second confirmation of its inherited contract")
	}
	for _, ask := range driver.run.PendingAsks {
		if ask.Control == workflow.ControlSelectRoute {
			t.Fatal("inherited child plan retained a route confirmation Ask")
		}
	}
	driver.drive()
	driver.reopen()
	id, input := planBatchAction(driver, "command")
	if id == "" || input.Development == nil || !reflect.DeepEqual(input.Development.Batch, expected.Batches[0]) {
		t.Fatal("normal execution and reopen lost the exact automatically projected slice plan")
	}
}

func TestCheckpointChildInheritsFinalProjectionAndReopensOriginalContract(t *testing.T) {
	requireEndToEnd(t)
	t.Parallel()
	master := nativeMasterDriver(t)
	plan := splitCommandPlan()
	plan.VerificationTier = "CHECKPOINT"
	plan.CheckpointReason = "Independent child delivery precedes master integration"
	plan.CheckpointGroups = [][]string{{plan.Batches[0].ID, plan.Batches[1].ID}, {plan.Batches[2].ID}}
	passPreDevelopmentReviews(t, master, plan)
	original, _ := json.Marshal(driverState(t, master).ReadinessProposal())
	master.adoptPlan()
	master.drive()
	parent := driverState(t, master)
	child, err := testDependencies().Open(master.f.root, parent.SliceChildren["lane-core"])
	if err != nil {
		t.Fatal(err)
	}
	run, err := child.Show()
	if err != nil {
		t.Fatal(err)
	}
	driver := &validationDriver{t: t, f: child, run: run, revision: master.revision, provider: master.host(), git: child.vcs}
	driver.drive()
	route := developmentplan.RouteDecision{Selected: []string{"quality"}}
	driver.configureRoute(&route)
	current, err := child.Show()
	if err != nil || current.Review.ReadinessProposal == nil {
		t.Fatal(err)
	}
	projection := current.Review.ReadinessProposal
	if projection.VerificationTier != "FINAL" || projection.CheckpointGroups != nil || projection.CheckpointReason != "" || !reflect.DeepEqual(projection.Batches, []developmentplan.DevelopmentBatch{plan.Batches[0]}) {
		t.Fatal("child preview lost derived tier or original obligations")
	}
	state := driverState(t, driver)
	if !state.RouteConfirmed || state.SliceChild.PlanID != parent.ChildCreation.PlanID || state.SliceChild.PlanID == "" || !reflect.DeepEqual(state.InheritedDevelopmentPlan(), projection) {
		t.Fatal("child did not inherit the original parent plan confirmation")
	}
	for _, ask := range driver.run.PendingAsks {
		if ask.Control == workflow.ControlSelectRoute {
			t.Fatal("unchanged child projection requested another route confirmation")
		}
	}
	driver.drive()
	driver.reopen()
	_, input := planBatchAction(driver, plan.Batches[0].ID)
	if !reflect.DeepEqual(input.Development.Batch, plan.Batches[0]) {
		t.Fatal("confirmed child/reopen changed original FULL checks, interface or DoD")
	}
	source := driverState(t, master).ReadinessProposal()
	after, _ := json.Marshal(source)
	if !bytes.Equal(original, after) {
		t.Fatal("public split projection rewrote master checkpoint plan")
	}
}
