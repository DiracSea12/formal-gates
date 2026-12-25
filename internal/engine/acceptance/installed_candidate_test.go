package acceptance_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/requirement"
	"formal-gates/internal/settings"
	"sync"
)

// candidateRequirement binds the scenario's complete plan in the confirmed route draft.
func candidateRequirement(plan *developmentplan.GranularityReview) string {
	draft, err := json.Marshal(plan)
	if err != nil {
		panic(err)
	}
	return "# Delivery\n\n## 需求点\n\n### REQ-001：Command\n\n#### 要求\nThe command validates its input.\n\n#### 验收条件\n- AC-001：Valid input succeeds and invalid input is rejected.\n\n#### 来源\nUser contract.\n\n```formal-gates-plan\n" + string(draft) + "\n```\n"
}

// candidateDriver supplies simulated host and worker facts through the typed
// app. User controls use the installed MCP service and native effects use
// its CLI; Git calls create project inputs or independently inspect those effects.
type candidateAcceptance struct {
	event        workflow.Event
	receipt      workflow.Acceptance
	confirmation int
	candidate    app.ControlCandidate
}

type candidateDriver struct {
	p                                 installedStartProject
	t                                 *testing.T
	run                               app.Run
	runID                             string
	seq                               int
	mode                              string
	plan                              *developmentplan.GranularityReview
	pauseOnInterrupt                  bool
	implementation                    string
	unknownReceipt                    bool
	unknownAction                     string
	candidate, authoring              string
	candidateTree                     string
	env                               []string
	breakMarker, breakLog, breakStage string
	expectedNativeError               string
	observedNativeError               error
	holdCompletion                    bool
	heldCompletion                    *workflow.Event
	accepted                          []candidateAcceptance
}

func newCandidateDriver(t *testing.T, mode string, requirementPath ...string) *candidateDriver {
	t.Helper()
	return newCandidateDriverWithPlan(t, mode, candidatePlan([]string{"AC-001"}), requirementPath...)
}

func newCandidateDriverWithPlan(t *testing.T, mode string, plan *developmentplan.GranularityReview, requirementPath ...string) *candidateDriver {
	t.Helper()
	p := newInstalledStartProject(t)
	write := func(path, body string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(p.project, path)), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p.project, path), []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	path := p.intake.RequirementSource
	if len(requirementPath) > 0 {
		path = requirementPath[0]
	}
	write(path, candidateRequirement(plan))
	write("go.mod", "module candidate-app\n\ngo 1.22\n")
	write("old_test.go", "package main\nimport \"testing\"\nfunc TestOld(t *testing.T) {}\n")
	write("remove_test.go", "package main\nimport \"testing\"\nfunc TestRemove(t *testing.T) {}\n")
	write("mode_test.go", "package main\nimport \"testing\"\nfunc TestMode(t *testing.T) {}\n")
	p.git(t, "add", "--all")
	p.git(t, "commit", "-qm", "Candidate project inputs")
	p.base = p.git(t, "rev-parse", "HEAD")
	p.prepareIntake(t, path, p.base)
	p.install(t, "codex", "global")
	saveCandidateConfiguration(t, p, mode)
	runID := p.start(t)
	d := &candidateDriver{p: p, t: t, mode: mode, runID: runID, plan: plan}
	d.drive()
	return d
}

func saveCandidateConfiguration(t *testing.T, p installedStartProject, mode string) {
	t.Helper()
	if _, err := settings.SaveConfiguration(p.project, p.home, "project", "验证", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(p.project, p.home, "project", "验证", nil, func(configuration *settings.Configuration) error {
		gates := []string{"quality"}
		configuration.Gates = &gates
		configuration.QAModes = []string{}
		switch mode {
		case "blackbox", "whitebox":
			configuration.QAModes = []string{mode}
		case "both":
			configuration.Gates = nil
			configuration.QAModes = []string{"blackbox", "whitebox"}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(p.project, p.home, "project", "验证", nil); err != nil {
		t.Fatal(err)
	}
	p.selectIntake(t, "验证")
}
func (d *candidateDriver) id() workflow.EventID {
	d.seq++
	return workflow.EventID(fmt.Sprintf("semantic-%d", d.seq))
}
func (d *candidateDriver) submit(e workflow.Event) {
	d.t.Helper()
	if e.ID == "" {
		e.ID = d.id()
	}
	var completion *workflow.Event
	if e.Result != nil && e.Result.Execution.ExecutionID == "" {
		operation := d.execution(e.Result.ActionID)
		e.Result.Execution = operation.Ref
		progress := e.Result.Validation != nil && (e.Result.Validation.Status == "CONTINUE" || e.Result.Validation.Checkpoint)
		if !progress {
			ended := installedExecutionEvent(d.t, operation, d.id(), workflow.ExecutionEnded, workflow.ExecutionCompleted)
			completion = &ended
		}
	}
	acceptance, run, err := d.submitObservation(e)
	// An accepted event reports the native refusal of its follow-up work in
	// Run.Blocked; other refusals fail the submission itself.
	if blocked := run.Blocked[d.runID]; err == nil && d.expectedNativeError != "" && blocked != "" {
		err = errors.New(blocked)
	}
	if err != nil {
		if d.expectedNativeError == "" || !strings.Contains(err.Error(), d.expectedNativeError) || acceptance.EventID != string(e.ID) {
			d.t.Fatalf("simulated %s observation: %v", e.Kind, err)
		}
		d.observedNativeError = err
		opened, openErr := applicationDependencies().Open(d.p.project, d.runID)
		if openErr != nil {
			d.t.Fatal(openErr)
		}
		run, err = opened.Show()
		if err != nil {
			d.t.Fatal(err)
		}
	}
	if strings.Contains(acceptance.Status, "REJECTED") || acceptance.Status == "OBSOLETE_RESULT" {
		d.t.Fatalf("simulated %s observation rejected: %+v", e.Kind, acceptance)
	}
	d.run = run
	d.accepted = append(d.accepted, candidateAcceptance{event: e, receipt: acceptance})
	if completion != nil {
		if d.holdCompletion {
			d.heldCompletion = completion
		} else {
			d.submit(*completion)
		}
	}
}

func (d *candidateDriver) prepareControl(input app.ControlInput) candidateAcceptance {
	d.t.Helper()
	body := d.call(installedJSON(d.t, input), "workflow", "next", "--machine", "--root", d.p.project, "--run-id", d.runID, "--decision", "-")
	var response struct {
		app.ControlCandidate
		Position int `json:"confirmationCandidate"`
	}
	if err := json.Unmarshal(body, &response); err != nil || response.Position < 1 {
		d.t.Fatalf("prepare original control: %v %s", err, body)
	}
	if !reflect.DeepEqual(response.Input, input) {
		d.t.Fatalf("prepared control changed the original input: %+v", response.Input)
	}
	return candidateAcceptance{event: response.Event, confirmation: response.Position, candidate: response.ControlCandidate}
}

func (d *candidateDriver) control(input app.ControlInput) candidateAcceptance {
	d.t.Helper()
	record := d.prepareControl(input)
	record.receipt, d.run = d.confirmControl(record, false)
	if strings.Contains(record.receipt.Status, "REJECTED") || record.receipt.Status == "OBSOLETE_RESULT" {
		d.t.Fatalf("confirmed control was not accepted: %+v", record.receipt)
	}
	d.accepted = append(d.accepted, record)
	return record
}

func (d *candidateDriver) confirmControl(record candidateAcceptance, singleStep bool) (workflow.Acceptance, app.Run) {
	d.t.Helper()
	paths, err := app.OriginalPayloadPaths(filepath.Join(d.p.project, app.EngineNamespace, d.runID, "payloads", "control"))
	if err != nil || record.confirmation < 1 || record.confirmation > len(paths) {
		d.t.Fatalf("original control candidate missing: %v", err)
	}
	var saved app.ControlCandidate
	if err := json.Unmarshal(readInstalledFile(d.t, paths[record.confirmation-1]), &saved); err != nil || !reflect.DeepEqual(saved, record.candidate.ForPersistence()) {
		d.t.Fatalf("saved control changed the complete original candidate: %v", err)
	}
	tool := "confirm_control"
	opened, err := applicationDependencies().Open(d.p.project, d.runID)
	if err != nil {
		d.t.Fatal(err)
	}
	eligible, err := opened.ConversationControlEligible(saved)
	if err != nil {
		// Review verification is an operator observation. A decision that already
		// carries the form answer is not a chat decision either. Both stay on
		// the form confirmation. Any other classification error fails the test.
		formCandidate := saved.Event.Request == nil && (saved.Event.Decide == nil || saved.Event.Decide.UserInput != nil)
		if !formCandidate || !strings.Contains(err.Error(), "without native input") {
			d.t.Fatal(err)
		}
		eligible = false
	}
	if eligible {
		tool = "confirm_conversation"
	}
	// One run answers for itself; several are offered by number.
	shown := d.p.call(d.t, nil, "workflow", "show", "--root", d.p.project)
	position := 1
	if startedRun(shown) != d.runID {
		offered := regexp.MustCompile(`(?m)^(\d+)\. ` + regexp.QuoteMeta(d.runID) + `，`).FindSubmatch(shown)
		if offered == nil {
			d.t.Fatalf("original control run is absent from the published run choices: %s", shown)
		}
		if position, err = strconv.Atoi(string(offered[1])); err != nil {
			d.t.Fatal(err)
		}
	}
	displayed := false
	var body []byte
	if singleStep {
		if !eligible {
			d.t.Fatal("single-step request is not a conversation control")
		}
		body = d.call(nil, "workflow", "submit", "--machine", "--root", d.p.project, "--run-id", d.runID, "--confirmation-candidate", fmt.Sprint(record.confirmation), "--conversation")
	} else {
		body, err = d.p.confirmation(d.t, tool, map[string]any{"root": d.p.project, "run": position, "candidate": record.confirmation}, func(original map[string]any) {
			displayed = true
			if decision := record.event.Decide; decision != nil {
				matched := false
				for _, ask := range record.candidate.Run.PendingAsks {
					if ask.RequestID != string(decision.Request) {
						continue
					}
					for _, option := range ask.Options {
						if option.ID != decision.Choice {
							continue
						}
						matched = true
						if original["title"] != strings.Join(strings.Fields(option.Label), " ") {
							d.t.Fatal("confirmation title changed the original decision label", original)
						}
					}
				}
				if !matched {
					d.t.Fatal("confirmation lost its original request and decision option")
				}
			}
		}, d.env...)
	}
	interrupted := err != nil
	if err != nil {
		if !errors.Is(err, io.EOF) {
			d.t.Fatal(err)
		}
		d.run = d.p.run(d.t, "show", d.runID)
		d.observeNativeInterruption(err, nil, nil)
	}
	if record.event.Decide != nil && tool == "confirm_control" && !displayed {
		d.t.Fatal("new user decision bypassed the original native form")
	}
	if tool == "confirm_conversation" && displayed {
		d.t.Fatal("conversation decision unexpectedly used a native form")
	}
	if !interrupted && !strings.Contains(string(body), d.runID) {
		d.t.Fatalf("control response omitted its run: %s", body)
	}
	var request app.StartRequest
	if err := json.Unmarshal(readInstalledFile(d.t, filepath.Join(d.p.project, app.EngineNamespace, d.runID, "request.json")), &request); err != nil {
		d.t.Fatal(err)
	}
	_, state := d.p.bindings(d.t, d.runID, request.Provider)
	accepted := state.Events[string(record.event.ID)]
	digest, err := record.event.Digest()
	if err != nil || accepted.Digest != digest {
		d.t.Fatalf("native confirmation changed the complete original event: %v %+v", err, accepted)
	}
	receipt := accepted.Acceptance
	if receipt.EventID != string(record.event.ID) || receipt.Status == "" || receipt.Revision == 0 {
		d.t.Fatalf("native control response changed its durable event receipt: %s %+v", body, receipt)
	}
	return receipt, d.p.run(d.t, "show", d.runID)
}

// replayAccepted exercises the retained event ledger after candidate payloads
// have been reclaimed, using each already recorded original control or worker event.
func (d *candidateDriver) replayAccepted(record candidateAcceptance) (workflow.Acceptance, app.Run) {
	d.t.Helper()
	opened, err := applicationDependencies().Open(d.p.project, d.runID)
	if err != nil {
		d.t.Fatal(err)
	}
	var acceptance workflow.Acceptance
	var run app.Run
	if record.confirmation != 0 {
		acceptance, run, err = opened.SubmitControl(host.Call{}, record.candidate, nil)
	} else {
		acceptance, run, err = opened.Submit(record.event)
	}
	if err != nil {
		d.t.Fatal(err)
	}
	return acceptance, run
}

func (d *candidateDriver) ask(control workflow.ControlKind) int {
	d.t.Helper()
	for i, ask := range d.run.PendingAsks {
		if ask.Control == control {
			return i + 1
		}
	}
	d.t.Fatalf("missing current Ask %s", control)
	return 0
}

func (d *candidateDriver) call(input []byte, args ...string) []byte {
	d.t.Helper()
	cmd := d.p.command(input, args...)
	cmd.Env = append(cmd.Env, d.env...)
	started := time.Now()
	output, stderr, err := installedOutput(cmd)
	d.t.Logf("installed argv=%v exit=%v elapsed=%s", cmd.Args, err, time.Since(started))
	if err != nil {
		d.t.Fatalf("installed %v: %v\n%s%s", args, err, output, stderr)
	}
	return output
}
func (d *candidateDriver) drive() {
	d.t.Helper()
	d.driveOnce()
	for d.run.Next.Kind == workflow.KindHostAction && d.run.Next.HostAction != nil {
		pending := false
		for _, intent := range d.run.AdapterIntents {
			if intent.Adapter != nil && intent.Adapter.Operation == "op.check" && slices.Contains(d.run.Next.HostAction.Steps, intent.Step) {
				pending = true
				break
			}
		}
		if !pending {
			return
		}
		time.Sleep(100 * time.Millisecond)
		d.driveOnce()
	}
}

func (d *candidateDriver) driveOnce() {
	d.t.Helper()
	args := []string{"workflow", "drive", "--machine", "--root", d.p.project, "--run-id", d.runID}
	cmd := d.p.command(nil, args...)
	cmd.Env = append(cmd.Env, d.env...)
	started := time.Now()
	output, stderr, err := installedOutput(cmd)
	d.t.Logf("installed argv=%v exit=%v elapsed=%s", cmd.Args, err, time.Since(started))
	if err != nil {
		if d.observeNativeInterruption(err, output, stderr) {
			return
		}
		cmd = d.p.command(nil, args...)
		cmd.Env = append(cmd.Env, d.env...)
		output, stderr, err = installedOutput(cmd)
		if err != nil {
			d.t.Fatalf("native resume: %v\n%s%s", err, output, stderr)
		}
	}
	d.run = app.Run{}
	if err := json.Unmarshal(output, &d.run); err != nil {
		d.t.Fatal(err)
	}
}

func (d *candidateDriver) observeNativeInterruption(err error, output, stderr []byte) bool {
	d.t.Helper()
	if d.breakMarker == "" {
		d.t.Fatalf("unplanned native failure: %v\n%s%s", err, output, stderr)
	}
	if _, statErr := os.Stat(d.breakMarker); statErr != nil {
		d.t.Fatalf("native failure lacks its exact interception marker: %v\n%s%s", err, output, stderr)
	}
	d.t.Logf("native %s process interruption: %v %s%s", d.breakStage, err, output, stderr)
	if d.breakStage == "cleanup" {
		d.assertAcceptedReplay(false)
	}
	if d.unknownReceipt {
		d.unknownReceipt = false
		var intent workflow.HostActionIntent
		_, state := d.p.bindings(d.t, d.runID, "codex")
		for _, pending := range state.PendingHostActions {
			if pending.Adapter != nil && pending.Adapter.Operation == "op.workspace" {
				intent = pending
			}
		}
		if intent.ActionID == "" {
			d.t.Fatal("lost-response window has no original workspace intent")
		}
		d.unknownAction = intent.ActionID
		event, eventErr := workflow.NewAdapterHostActionReceiptEvent(d.id(), intent.ActionID, intent.Adapter.Operation, "codex", intent.Correlation, intent.PayloadDigest, workflow.HostActionStatusUnknown, "", "", map[string]any{})
		if eventErr != nil {
			d.t.Fatal(eventErr)
		}
		d.submit(event)
		_, state = d.p.bindings(d.t, d.runID, "codex")
		digest, digestErr := event.Digest()
		recorded := state.Events[string(event.ID)]
		if digestErr != nil || recorded.Digest != digest || recorded.Acceptance.Status != "ACCEPTED" {
			d.t.Fatal("unknown response was not durably accepted")
		}
		receipt := state.HostActionReceipts[intent.ActionID]
		if receipt.Status != workflow.HostActionStatusUnknown && (receipt.Status != workflow.HostActionStatusExecuted || receipt.AdapterEvidence == nil || state.ReconciledEffects[intent.ActionID].Intent.PayloadDigest != intent.PayloadDigest) {
			d.t.Fatal("unknown operation was settled without its original typed completion", receipt)
		}
		d.t.Logf("durable uncertain responsibility: action=%s receipt=%+v", intent.ActionID, state.HostActionReceipts[intent.ActionID])
	}
	if d.pauseOnInterrupt {
		d.run = d.p.run(d.t, "status", d.runID)
		return true
	}
	return false
}

func candidatePlan(points []string) *developmentplan.GranularityReview {
	return &developmentplan.GranularityReview{Reason: "One command is a cohesive deliverable.", VerificationTier: "FINAL", Batches: []developmentplan.DevelopmentBatch{{ID: "command", RequirementPoints: points, Subtasks: []developmentplan.DevelopmentSubtask{{ID: "input", Description: "Validate input"}}, Deliverable: "Command validates input", PublicEntry: "app", Artifacts: []string{"app.go"}, Interfaces: "Command arguments", StateBoundary: "No persistent command state", Risk: "Invalid input", DoD: []developmentplan.DevelopmentCriterion{{ID: "behavior", Description: "Command contract holds"}}, Checks: []developmentplan.DevelopmentCheck{{ID: "build", Purpose: developmentplan.CheckFullBuild, Goal: "Build the complete command project"}, {ID: "tests", Purpose: developmentplan.CheckFullTests, Goal: "Run the complete command project suite"}}, Rollback: "Revert app.go", Recovery: "Run command again", Handoff: "Command ready", ContextCost: "One small package"}}}
}
func (d *candidateDriver) reviews() {
	document := candidateRequirement(d.plan)
	for _, kind := range []review.Action{review.ProductReview, review.StartReadiness} {
		var id string
		for action, pending := range d.run.PendingActions {
			if pending.ReviewSeries == kind {
				id = action
			}
		}
		if id == "" {
			d.t.Fatalf("missing review %s", kind)
		}
		d.registerExecution(id)
		var material worker.Material
		if err := json.Unmarshal(readInstalledFile(d.t, d.run.WorkerMaterials[id].Path), &material); err != nil {
			d.t.Fatal(err)
		}
		if material.Input.Pending.ActionID != id || material.Input.Provider != "codex" || material.Input.Review == nil || material.Input.Review.Action != kind || material.Input.Review.RequirementRevision != d.p.intake.RequirementRevision || material.Input.RequirementDocument.Content != document {
			d.t.Fatal("independent check found a different or incomplete original review input")
		}
		result := workflow.ReviewResultEvidence{Action: kind, DispatchID: id, RequirementRevision: d.p.intake.RequirementRevision, Status: "PASS", Findings: []review.Finding{}}
		if kind == review.StartReadiness {
			result.GranularityReview = d.plan
		}
		event, err := testkit.NewReviewWorkerResultEvent(d.id(), id, "codex", string(d.id()), result)
		if err != nil {
			d.t.Fatal(err)
		}
		d.submit(event)
		if len(d.run.ReviewVerifications) != 1 {
			d.t.Fatal("original raw review did not require independent acceptance", d.run.ReviewVerifications)
		}
		raw := d.run.ReviewVerifications[0]
		if raw.ActionID != id || raw.Provider != "codex" || raw.Review == nil || !reflect.DeepEqual(*raw.Review, result) || len(raw.Review.Findings) != 0 {
			d.t.Fatal("independent check found changed raw content or an unexpected finding", raw)
		}
		if kind == review.StartReadiness {
			if err := developmentplan.ValidateGranularity(raw.Review.GranularityReview); err != nil {
				d.t.Fatal(err)
			}
			if err := developmentplan.ValidateProjectChecks(raw.Review.GranularityReview); err != nil {
				d.t.Fatal(err)
			}
			for _, batch := range raw.Review.GranularityReview.Batches {
				if !batch.Spike && !reflect.DeepEqual(batch.RequirementPoints, requirement.PointIDs(material.Input.RequirementPoints)) {
					d.t.Fatal("command contribution differs from the original confirmed points", batch)
				}
				if batch.Spike && len(batch.RequirementPoints) != 0 {
					d.t.Fatal("spike conclusion claims completed command points", batch)
				}
			}
		}
		if source := readInstalledFile(d.t, filepath.Join(d.p.project, d.p.intake.RequirementSource)); string(source) != document {
			d.t.Fatal("independent check consumed a different confirmed command requirement")
		}
		d.control(app.ControlInput{ReviewVerification: &app.ReviewVerificationInput{Digest: raw.Digest, Findings: []workflow.ReviewFindingVerification{}, Verification: []string{
			"Compared the original action, Codex provider and confirmed requirement revision in its complete issued material.",
			"The original raw PASS has no findings; readiness, when supplied, has finite duties and passes the project-check validator.",
			"Read the complete confirmed command source and compared the original raw result with the issued review contract.",
			"The original raw report has no finding rows or locations; its source is the confirmed project document.",
			"The admitted native Git baseline contains app.go and go.mod; readiness declares the public app entry.",
			"Compared readiness command and extension duties with the original points; spike conclusions claim no completion.",
			"The verified content concerns this run's product or readiness contract and original command requirement only.",
			"The original raw report has zero findings; no severity or user disposition is invented.",
		}}})
		d.drive()
	}
	for _, pending := range d.run.PendingActions {
		if pending.ReviewSeries != "" {
			d.t.Fatal("completed reviews retained a pending review worker", pending)
		}
	}
	if !d.run.Review.RouteConfirmed || d.run.Review.Topology == nil || d.run.Review.Topology.Decision != "no-split" || len(d.run.PendingAsks) != 0 || !reflect.DeepEqual(d.run.Review.ReadinessProposal, d.plan) {
		d.t.Fatal("a proposal without plan differences was not adopted as the exact reviewed development plan")
	}
	var body []byte
	var names []string
	switch d.mode {
	case "none":
		names = []string{"quality"}
	case "blackbox":
		names = []string{"quality", "blackbox"}
	case "whitebox":
		names = []string{"quality", "whitebox"}
	}
	var catalog []string
	body = d.call(nil, "package", "route-candidates", "--root", d.p.source)
	if err := json.Unmarshal(body, &catalog); err != nil {
		d.t.Fatal(err)
	}
	if d.mode == "both" {
		names = slices.Clone(catalog)
	}
	for _, name := range names {
		index := slices.Index(catalog, name)
		if index < 0 {
			d.t.Fatalf("declared validation gate %s is not in the original route choices", name)
		}
	}
	actual, expected := slices.Clone(d.run.Review.SelectedGates), slices.Clone(names)
	slices.Sort(actual)
	slices.Sort(expected)
	if !slices.Equal(actual, expected) {
		d.t.Fatalf("confirmed validation differs from the saved configuration: got %v want %v", d.run.Review.SelectedGates, names)
	}
	if d.pauseOnInterrupt && d.breakMarker != "" {
		if _, err := os.Stat(d.breakMarker); err == nil {
			return
		} else if !os.IsNotExist(err) {
			d.t.Fatal(err)
		}
	}
	d.drive()
}
func (d *candidateDriver) business(id string, result workflow.ValidationResult) {
	d.t.Helper()
	input, ok := d.run.ValidationInputs[id]
	if !ok || input.Binding != result.Binding || input.Workspace == nil || input.Workspace.ID != input.Binding.WorkspaceID {
		d.t.Fatalf("worker input lacks its exact workspace binding: %+v", input)
	}
	if (input.Workspace.Path == d.p.project) != (input.Handler == "engine.development.batch.v6") {
		d.t.Fatalf("worker workspace does not match its development or validation responsibility: %+v", input)
	}
	if input.Workspace.Status != "READY" || input.Workspace.Owner != d.runID {
		d.t.Fatal("worker resource owner is not admitted")
	}
	expected := input.Workspace.Identity
	if input.Handler == "engine.qa.execution.v4" || input.Handler == "engine.gate.v3" {
		expected = input.Binding.Candidate
		if input.Workspace.Source != expected {
			d.t.Fatal("execution source is not Qn")
		}
	}
	if input.Handler == "engine.qa.design.v6" && input.Manifest.Binding.ReviewKind == qa.ReviewWhitebox && input.Workspace.Source != input.Binding.Candidate {
		d.t.Fatal("whitebox authoring source is not Dn")
	}
	if head := d.p.git(d.t, "-C", input.Workspace.Path, "rev-parse", "HEAD"); head != expected {
		d.t.Fatalf("worker consumed native identity %s, expected %s", head, expected)
	}
	d.registerExecution(id)
	event := workflow.Event{ID: d.id(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: "codex", Outcome: "PASS", PayloadDigest: string(d.id()), Validation: &result}}
	d.submit(event)
	d.submit(event)
}
func (d *candidateDriver) write(root, path, body string, mode os.FileMode) {
	d.t.Helper()
	if err := os.WriteFile(filepath.Join(root, path), []byte(body), mode); err != nil {
		d.t.Fatal(err)
	}
}
func (d *candidateDriver) develop(id string, input workflow.ValidationInput, extraPaths ...string) {
	if input.Handler != "engine.development.batch.v6" || input.Development == nil {
		d.t.Fatal("wrong development method")
	}
	body := d.implementation
	if body == "" {
		body = "package main\nimport \"os\"\nfunc main() {if len(os.Args)!=2 || !valid(os.Args[1]) {os.Exit(2)}}\nfunc valid(s string) bool {return s!=\"\"}\n"
	}
	d.write(input.Workspace.Path, "app.go", body, 0644)
	binary := executablePath(filepath.Join(d.t.TempDir(), "app"))
	build := exec.Command("go", "build", "-o", binary, ".")
	build.Dir = input.Workspace.Path
	if output, err := build.CombinedOutput(); err != nil {
		d.t.Fatalf("development command build: %v %s", err, output)
	}
	if output, err := exec.Command(binary, "ok").CombinedOutput(); err != nil {
		d.t.Fatalf("development valid input: %v %s", err, output)
	}
	if output, err := exec.Command(binary, "").CombinedOutput(); err == nil {
		d.t.Fatalf("development empty input was accepted: %s", output)
	} else if failed, ok := err.(*exec.ExitError); !ok || failed.ExitCode() != 2 {
		d.t.Fatalf("development empty input: %v %s", err, output)
	}
	completion := &developmentplan.DevelopmentCompletion{DoD: map[string]string{"behavior": "Input contract holds"}, Handoff: "Command ready"}
	for _, point := range input.Development.Batch.RequirementPoints {
		completion.RequirementResults = append(completion.RequirementResults, requirement.PointResult{PointID: point, Status: "PASS", Evidence: "The assigned app.go contribution builds and accepts ok with exit 0 while rejecting empty input with exit 2."})
	}
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Paths: append([]string{"app.go"}, extraPaths...), Summary: "Implemented input validation", Commands: []string{"go build ./...", "go test -timeout=0 ./..."}, Completion: completion}})
}
func (d *candidateDriver) designResult(input workflow.ValidationInput) workflow.ValidationResult {
	manifest := input.Manifest
	manifest.Cases = nil
	manifest.Edges = nil
	mode := manifest.Binding.ReviewKind
	result := workflow.ValidationResult{Binding: input.Binding, Status: "PASS"}
	if mode == qa.ReviewWhitebox {
		d.authoring = input.Workspace.Path
		d.write(d.authoring, "candidate_test.go", "package main\nimport \"testing\"\nfunc TestValid(t *testing.T) {if !valid(\"ok\"){t.Fatal(\"valid input\")}}\nfunc TestInvalid(t *testing.T) {if valid(\"\"){t.Fatal(\"invalid input\")}}\n", 0644)
		if err := os.Remove(filepath.Join(d.authoring, "remove_test.go")); err != nil {
			d.t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(d.authoring, "old_test.go"), filepath.Join(d.authoring, "renamed_test.go")); err != nil {
			d.t.Fatal(err)
		}
		d.write(d.authoring, "mode_test.go", "package main\nimport \"testing\"\nfunc TestMode(t *testing.T) {t.Log(\"native mode\")}\n", 0755)
		if err := os.Chmod(filepath.Join(d.authoring, "mode_test.go"), 0755); err != nil {
			d.t.Fatal(err)
		}
		d.p.git(d.t, "-C", d.authoring, "update-index", "--chmod=+x", "mode_test.go")
		result.Development = &workflow.DevelopmentEvidence{Paths: []string{"candidate_test.go", "remove_test.go", "old_test.go", "renamed_test.go", "mode_test.go"}, Summary: "Structural input cases and owned test changes"}
	}
	for i, scenario := range []string{"SUCCESS", "FAILURE"} {
		item := qa.AcceptanceCase{CaseID: fmt.Sprintf("%s-%d", mode, i), Scenario: scenario, Oracle: "Input contract holds"}
		if mode == qa.ReviewWhitebox {
			item.TestRef = "candidate_test.go::" + []string{"TestValid", "TestInvalid"}[i]
		} else {
			item.PublicEntry = "app"
			item.Preconditions = "Command built"
			item.Steps = "Invoke command with input"
			command := executablePath(fmt.Sprintf(".gates-command-%d", i))
			item.Operations = []qa.Operation{{Kind: qa.OperationArgv, Argv: []string{"go", "build", "-o", command, "."}}, {Kind: qa.OperationArgv, Argv: []string{"./" + command, []string{"ok", ""}[i]}}}
			item.Oracle = []string{"Valid input exits zero", "Empty input returns a nonzero exit"}[i]
		}
		manifest.Cases = append(manifest.Cases, item)
		manifest.Edges = append(manifest.Edges, qa.CoverageEdge{SourceID: "REQ-001", PointID: "AC-001", CaseID: item.CaseID})
	}
	result.Manifest = &manifest
	return result
}
func (d *candidateDriver) design(id string, input workflow.ValidationInput) {
	d.business(id, d.designResult(input))
}
func (d *candidateDriver) caseReview(id string, input workflow.ValidationInput) {
	result := qa.ReviewResult{Binding: input.Manifest.Binding, Scope: qa.ScopeFull}
	for _, source := range input.Manifest.Sources {
		result.SourceDecisions = append(result.SourceDecisions, qa.ReviewDecision{ID: source, Status: qa.StatusPass, Reason: "Cases cover the command requirement"})
	}
	for _, point := range input.Manifest.Points {
		result.PointDecisions = append(result.PointDecisions, qa.ReviewDecision{ID: point.PointID, Status: qa.StatusPass, Reason: "Positive and negative input cases cover the point"})
	}
	for _, item := range input.Manifest.Cases {
		result.CaseDecisions = append(result.CaseDecisions, qa.ReviewDecision{ID: item.CaseID, Status: qa.StatusPass, Reason: "Concrete command or Go test oracle"})
	}
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Review: &result})
	if input.Manifest.Binding.ReviewKind == qa.ReviewWhitebox {
		// After the reviewed artifact is immutable, opposite mutable bytes must not
		// influence the assembled candidate. Runtime residue is not another input.
		d.write(d.authoring, "mode_test.go", "package main\n", 0644)
		if err := os.Chmod(filepath.Join(d.authoring, "mode_test.go"), 0644); err != nil {
			d.t.Fatal(err)
		}
		d.p.git(d.t, "-C", d.authoring, "update-index", "--chmod=-x", "mode_test.go")
		d.write(d.authoring, "remove_test.go", "package main\n", 0644)
	}
}
func (d *candidateDriver) assertTargetMatchesAcceptedWorkspace() {
	d.t.Helper()
	resources := map[string]workflow.NativeResource{}
	if d.run.Termination != nil {
		resources = d.run.Termination.NativeResources
	} else {
		_, state := d.p.bindings(d.t, d.runID, "codex")
		resources = state.NativeResources
	}
	expected := d.p.base
	for _, resource := range resources {
		if resource.Borrowed && resource.Path == d.p.project && resource.Identity != "" {
			expected = resource.Identity
		}
	}
	if head := d.p.git(d.t, "rev-parse", "HEAD"); head != expected {
		d.t.Fatalf("target HEAD differs from its accepted workspace: %s want %s", head, expected)
	}
	if d.p.git(d.t, "write-tree") != d.p.git(d.t, "rev-parse", expected+"^{tree}") {
		d.t.Fatal("validation changed the target index")
	}
	if out := d.p.git(d.t, "diff", "HEAD", "--"); out != "" {
		d.t.Fatalf("validation changed target/index: %s", out)
	}
}
func (d *candidateDriver) untilValidation() {
	interrupted := func() bool {
		_, err := os.Stat(d.breakMarker)
		return d.pauseOnInterrupt && err == nil
	}
	for n := 0; n < 30; n++ {
		if interrupted() {
			return
		}
		if d.run.Validation != nil && d.run.Validation.Candidate != nil {
			d.candidate = d.run.Validation.Candidate.Identity
			d.candidateTree = d.run.Validation.Candidate.Digest
			d.assertTargetMatchesAcceptedWorkspace()
			return
		}
		var ids []string
		for id := range d.run.ValidationInputs {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		if len(ids) == 0 {
			d.t.Fatalf("candidate progression has no semantic worker: %+v", d.run.Next)
		}
		for _, id := range ids {
			input := d.run.ValidationInputs[id]
			switch input.Handler {
			case "engine.development.batch.v6":
				d.develop(id, input)
			case "engine.qa.design.v6":
				d.design(id, input)
			case "engine.qa.review.rationale.v2":
				d.caseReview(id, input)
			case "engine.gate.v3":
				if input.Binding.BatchID == "" {
					d.t.Fatal("candidate preparation issued a gate without a development batch")
				}
				d.business(id, d.gateResult(id, input))
			default:
				d.t.Fatalf("unexpected worker %s", input.Handler)
			}
			if interrupted() {
				return
			}
		}
		d.drive()
		if interrupted() {
			return
		}
		d.assertTargetMatchesAcceptedWorkspace()
	}
	d.t.Fatal("candidate did not freeze")
}
func (d *candidateDriver) execute() {
	for n := 0; n < 12 && d.run.Status != "COMPLETE"; n++ {
		d.executeWorkers()
		d.drive()
	}
	if d.run.Status != "COMPLETE" {
		d.t.Fatalf("run failed to complete: %s %+v", d.run.Status, d.run.Next)
	}
}
func (d *candidateDriver) executeWorkers() {
	var ids []string
	for id := range d.run.ValidationInputs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		input := d.run.ValidationInputs[id]
		if input.Binding.Candidate != d.candidate {
			d.t.Fatal("execution is not bound to exact Qn")
		}
		result := workflow.ValidationResult{Binding: input.Binding, Status: "PASS"}
		if input.Handler == "engine.qa.execution.v4" {
			if input.Execution == nil || input.Execution.Candidate.Identity != d.candidate || input.Whitelist == nil {
				d.t.Fatal("wrong execution method or input identity")
			}
			report := qa.ExecutionReport{Binding: *input.Execution}
			for _, fact := range input.ExecutionFacts {
				if !slices.Contains(input.PendingCases, fact.CaseID) {
					continue
				}
				item := slices.IndexFunc(input.Manifest.Cases, func(item qa.AcceptanceCase) bool { return item.CaseID == fact.CaseID })
				if item < 0 || len(fact.Operations) == 0 {
					d.t.Fatal("native facts have no approved case")
				}
				last := fact.Operations[len(fact.Operations)-1]
				if input.Manifest.Binding.ReviewKind == qa.ReviewWhitebox {
					if last.Evidence.GoResult != "pass" || last.Evidence.ExitCode != 0 {
						d.t.Fatalf("Qn precise Go case failed: %+v", last.Evidence)
					}
				} else {
					accepted := last.Evidence.ExitCode == 0
					if input.Manifest.Cases[item].Scenario == "FAILURE" {
						accepted = last.Evidence.ExitCode != 0
					}
					if len(fact.Operations) != 2 || fact.Operations[0].Evidence.ExitCode != 0 || !accepted {
						d.t.Fatalf("Qn public input case failed: %+v", fact)
					}
				}
				procedure, observation, err := fact.Render()
				if err != nil {
					d.t.Fatal(err)
				}
				for _, edge := range input.Whitelist.Entries {
					if edge.CaseID == fact.CaseID {
						report.Records = append(report.Records, qa.ExecutionRecord{ReviewKind: edge.ReviewKind, SourceID: edge.SourceID, PointID: edge.PointID, CaseID: edge.CaseID, Procedure: procedure, Observation: observation, Comparison: "Actual command exit or exact Go run/pass matches the approved input oracle", Provenance: qa.ProvenanceExecuted, Result: qa.ExecutedPass})
					}
				}
				report.Binding.ActualCaseIDs = append(report.Binding.ActualCaseIDs, fact.CaseID)
			}
			if len(report.Records) != len(input.Whitelist.Entries) {
				d.t.Fatal("approved execution edges lack complete native facts")
			}
			result.Execution = &report
			result.Tool, result.Environment = workflow.ExecutionIdentities(input.ExecutionFacts)
		} else if input.Handler == "engine.gate.v3" {
			result = d.gateResult(id, input)
		} else {
			d.t.Fatalf("unexpected final worker %s", input.Handler)
		}
		d.business(id, result)
	}
}
func (d *candidateDriver) gateResult(id string, input workflow.ValidationInput) workflow.ValidationResult {
	d.t.Helper()
	if input.Gate == nil || input.Workspace == nil || input.Gate.Candidate.Identity != input.Binding.Candidate || input.Workspace.Source != input.Binding.Candidate {
		d.t.Fatal("gate lost its exact immutable source or workspace")
	}
	result := workflow.ValidationResult{Binding: input.Binding, Status: "PASS"}
	cmd := exec.Command("go", "test", "-timeout=0", "./...")
	cmd.Dir = input.Workspace.Path
	if out, err := cmd.CombinedOutput(); err != nil {
		d.t.Fatalf("Qn gate Go checks: %v %s", err, out)
	}
	binary := executablePath(filepath.Join(d.t.TempDir(), "app"))
	build := exec.Command("go", "build", "-o", binary, ".")
	build.Dir = input.Workspace.Path
	if output, err := build.CombinedOutput(); err != nil {
		d.t.Fatalf("Qn gate command build: %v %s", err, output)
	}
	if output, err := exec.Command(binary, "ok").CombinedOutput(); err != nil {
		d.t.Fatalf("Qn gate valid input: %v %s", err, output)
	}
	if output, err := exec.Command(binary, "").CombinedOutput(); err == nil {
		d.t.Fatalf("Qn gate empty input was accepted: %s", output)
	} else if failed, ok := err.(*exec.ExitError); !ok || failed.ExitCode() != 2 {
		d.t.Fatalf("Qn gate empty input: %v %s", err, output)
	}
	reference := d.run.WorkerMaterials[id]
	material, _, err := worker.ReadMaterialFile(reference.Path, reference.Digest)
	if err != nil {
		d.t.Fatal(err)
	}
	if input.RequirementDocument == nil || !reflect.DeepEqual(material.Input.RequirementDocument, *input.RequirementDocument) {
		d.t.Fatal("gate material differs from its frozen requirement document")
	}
	input.RequirementDocument = nil
	if material.Input.Validation == nil || !reflect.DeepEqual(*material.Input.Validation, input) || len(material.Input.RequirementPoints) == 0 {
		d.t.Fatal("gate material differs from its issued input or lacks requirement points")
	}
	for _, point := range material.Input.RequirementPoints {
		result.RequirementResults = append(result.RequirementResults, workflow.RequirementDecision{PointID: point.ID, Status: "PASS", Evidence: "The assembled candidate passes its Go tests, accepts ok with exit 0 and rejects empty input with exit 2 under the admitted native Git workflow."})
	}
	return result
}
func (d *candidateDriver) assertClean() {
	d.t.Helper()
	d.showTerminal()
	head := d.p.git(d.t, "rev-parse", "HEAD")
	if tree := d.p.git(d.t, "rev-parse", head+"^{tree}"); tree != d.candidateTree {
		d.t.Fatalf("final native tree %s != validated %s", tree, d.candidateTree)
	}
	if count := d.p.git(d.t, "rev-list", "--count", d.p.base+".."+head); count != "1" {
		d.t.Fatalf("delivery commit count %s", count)
	}
	state := d.run.Termination
	if state == nil || !state.ResourcesCleaned() {
		d.t.Fatal("terminal summary lacks resource cleanup proof")
	}
	for _, resource := range state.NativeResources {
		if resource.Status != "CLEANED" {
			d.t.Fatalf("unclean resource %+v", resource)
		}
		d.assertResourceReclaimed(resource)
	}
	trees := d.p.git(d.t, "worktree", "list", "--porcelain")
	d.t.Logf("native cleanup worktrees=%s refs=%s Qn entries=\n%s\nF entries=\n%s", trees, d.p.git(d.t, "for-each-ref", "--format=%(refname) %(objectname)", "refs/formal-gates/"), d.p.git(d.t, "ls-tree", "-r", "--full-tree", d.candidate), d.p.git(d.t, "ls-tree", "-r", "--full-tree", head))
	if strings.Count(trees, "worktree ") != 1 {
		d.t.Fatalf("native worktree residuals: %s", trees)
	}
	var cleanup int
	for _, receipt := range state.HostActionReceipts {
		if receipt.AdapterOperation == "op.cleanup" && receipt.Status == workflow.HostActionStatusExecuted {
			cleanup++
		}
	}
	if cleanup != 1 {
		d.t.Fatalf("cleanup typed receipts %d", cleanup)
	}
	if d.mode == "whitebox" || d.mode == "both" {
		for _, path := range []string{"remove_test.go", "old_test.go"} {
			if out := d.p.git(d.t, "ls-tree", head, "--", path); out != "" {
				d.t.Fatalf("deleted artifact path survived: %s", out)
			}
		}
		for _, path := range []string{"candidate_test.go", "renamed_test.go"} {
			if out := d.p.git(d.t, "ls-tree", head, "--", path); out == "" {
				d.t.Fatalf("artifact path missing: %s", path)
			}
		}
		if out := d.p.git(d.t, "ls-tree", head, "--", "mode_test.go"); !strings.HasPrefix(out, "100755 ") {
			d.t.Fatalf("native executable mode lost: %s", out)
		}
	}
	if cases := d.p.git(d.t, "ls-tree", "-r", "--name-only", head, "--", ".gates/results"); cases != "" {
		d.t.Fatalf("the delivery carries the run's cases: %s", cases)
	}
	raw, _ := json.Marshal(state)
	d.t.Logf("terminal native proof: base=%s Qn=%s tree=%s F=%s resources/state/receipts=%s", d.p.base, d.candidate, d.candidateTree, head, raw)
	summaryPath := d.run.SummaryPath
	before := readInstalledFile(d.t, summaryPath)
	d.drive()
	after := readInstalledFile(d.t, summaryPath)
	if string(before) != string(after) {
		d.t.Fatal("terminal replay changed summary")
	}
	d.assertAcceptedReplay(true)
}

func (d *candidateDriver) assertResourceReclaimed(resource workflow.NativeResource) {
	d.t.Helper()
	if resource.Borrowed {
		if resource.Path != d.p.project || resource.Ref != "" {
			d.t.Fatal("borrowed resource lost its main workspace binding", resource)
		}
		if _, err := os.Stat(resource.Path); err != nil {
			d.t.Fatal("cleanup removed the main workspace", err)
		}
		return
	}
	if _, err := os.Stat(resource.Path); !os.IsNotExist(err) {
		d.t.Fatalf("resource directory remains: %s %v", resource.Path, err)
	}
	if ref := d.p.git(d.t, "for-each-ref", "--format=%(objectname)", resource.Ref); ref != "" {
		d.t.Fatalf("resource ref remains %s", ref)
	}
}

// Replaying accepted business facts must preserve every receipt and durable
// byte, including events accepted before the final gate or abort decision.
func (d *candidateDriver) assertAcceptedReplay(terminal bool) {
	d.t.Helper()
	dir := filepath.Join(d.p.project, app.EngineNamespace, d.runID)
	before := map[string][]byte{}
	for _, name := range []string{"state.json", "terminal-summary.intent.json", "terminal-summary.json"} {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil && !os.IsNotExist(err) {
			d.t.Fatal(err)
		}
		before[name] = data
	}
	head, index := d.p.git(d.t, "rev-parse", "HEAD"), d.p.git(d.t, "write-tree")
	var trace []byte
	if d.breakLog != "" {
		trace = readInstalledFile(d.t, d.breakLog)
	}
	for _, original := range d.accepted {
		acceptance, _ := d.replayAccepted(original)
		if !reflect.DeepEqual(acceptance, original.receipt) {
			d.t.Fatalf("accepted %s receipt changed: %+v != %+v", original.event.ID, acceptance, original.receipt)
		}
		if terminal {
			digest, err := original.event.Digest()
			if err != nil {
				d.t.Fatal(err)
			}
			record := d.run.Termination.Events[string(original.event.ID)]
			if record.Digest != digest || !reflect.DeepEqual(record.Acceptance, original.receipt) {
				d.t.Fatalf("terminal event record changed: %+v", record)
			}
		}
	}
	if terminal && len(d.accepted) > 0 {
		var summary app.TerminalSummary
		if err := json.Unmarshal(before["terminal-summary.json"], &summary); err != nil {
			d.t.Fatal(err)
		}
		last := d.accepted[len(d.accepted)-1]
		if summary.Termination == nil || !reflect.DeepEqual(summary.Termination.Events[string(last.event.ID)].Acceptance, last.receipt) {
			d.t.Fatal("native cleanup replaced the frozen terminal business receipt")
		}
		conflict := testkit.RequestEvent(last.event.ID, workflow.ControlAbort, workflow.AskOption{ID: "abort", Label: "Stop"})
		unknown := last.event
		unknown.ID = d.id()
		for _, item := range []struct {
			event workflow.Event
			code  string
		}{{conflict, string(workflow.CodeDuplicateEventMismatch)}, {unknown, string(workflow.CodeNotInitialized)}} {
			opened, err := applicationDependencies().Open(d.p.project, d.runID)
			if err != nil {
				d.t.Fatal(err)
			}
			_, _, err = opened.Submit(item.event)
			if err == nil || !strings.Contains(err.Error(), item.code) {
				d.t.Fatalf("terminal rejection expected %s: %v", item.code, err)
			}
		}
	}
	for name, data := range before {
		after, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil && !os.IsNotExist(err) {
			d.t.Fatal(err)
		}
		if !reflect.DeepEqual(data, after) {
			d.t.Fatalf("replay changed %s", name)
		}
	}
	if d.p.git(d.t, "rev-parse", "HEAD") != head || d.p.git(d.t, "write-tree") != index {
		d.t.Fatal("event replay mutated native content")
	}
	if d.breakLog != "" && string(trace) != string(readInstalledFile(d.t, d.breakLog)) {
		d.t.Fatal("event replay performed a native command")
	}
}
func TestInstalledCandidateLifecycle(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	for _, mode := range []string{"none", "blackbox", "whitebox", "both"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			d := newCandidateDriver(t, mode)
			d.reviews()
			d.untilValidation()
			d.execute()
			d.assertClean()
		})
	}
}

// breakNative wraps the actual Git command in the installed process. It kills
// that process only after the selected native write has returned successfully.
func (d *candidateDriver) breakNative(stage string) {
	d.t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		d.t.Fatal(err)
	}
	dir := d.t.TempDir()
	d.breakMarker = filepath.Join(dir, "interrupted")
	d.breakLog = filepath.Join(dir, "native.log")
	d.breakStage = stage
	script := `#!/bin/sh
"$CANDIDATE_NATIVE_GIT" "$@"
result=$?
printf '%s' "$PWD" >> "$CANDIDATE_NATIVE_LOG"
printf '\t%s' "$@" >> "$CANDIDATE_NATIVE_LOG"
printf '\n' >> "$CANDIDATE_NATIVE_LOG"
match=false
while [ "$#" -gt 0 ]; do
 case "$1" in
 -c) shift 2 ;;
 --git-dir=*|--work-tree=*|--literal-pathspecs) shift ;;
 *) break ;;
 esac
done
message=
for argumentValue in "$@"; do
 if [ "$argumentValue" = "-m" ]; then
  message=next
 elif [ "$message" = next ]; then
  message=$argumentValue
  break
 fi
done
case "$CANDIDATE_NATIVE_STAGE:$1:$2" in
 workspace:worktree:add|checkout:reset:--hard|cleanup:worktree:remove|promotion:merge:--ff-only|squash:update-ref:HEAD|track:add:--all|pin:update-ref:refs/*|artifact:restore:--source=*) match=true ;;
 freeze:commit:*) case "$message" in *"formal-gates candidate "*) match=true ;; esac ;;
 promotion:commit-tree:*|delivery:commit-tree:*) case "$message" in *"formal-gates 流程："*) match=true ;; esac ;;
esac
if [ "$result" -eq 0 ] && [ "$match" = true ] && [ ! -f "$CANDIDATE_NATIVE_MARKER" ]; then
 : > "$CANDIDATE_NATIVE_MARKER"
 kill -KILL "$PPID"
fi
exit "$result"
`
	if runtime.GOOS == "windows" {
		buildInstalledBinaryAt(d.t, repoRoot(d.t), "./internal/engine/acceptance/testdata/native_git_peer.go", filepath.Join(dir, "git.exe"))
	} else if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0755); err != nil {
		d.t.Fatal(err)
	}
	d.env = []string{"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"), "CANDIDATE_NATIVE_GIT=" + realGit, "CANDIDATE_NATIVE_LOG=" + d.breakLog, "CANDIDATE_NATIVE_STAGE=" + stage, "CANDIDATE_NATIVE_MARKER=" + d.breakMarker}
}

func TestNativeGitInterceptionParent(t *testing.T) {
	if os.Getenv("FORMAL_GATES_GIT_INTERCEPTION_PARENT") != "1" {
		return
	}
	var arguments []string
	if err := json.Unmarshal([]byte(os.Getenv("FORMAL_GATES_GIT_INTERCEPTION_ARGS")), &arguments); err != nil {
		panic(err)
	}
	command := exec.Command(os.Getenv("FORMAL_GATES_GIT_INTERCEPTION_PEER"), arguments...)
	command.Env = append(os.Environ(), "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=candidate.environment", "GIT_CONFIG_VALUE_0=native environment")
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := command.Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			os.Exit(exit.ExitCode())
		}
		panic(err)
	}
	os.Exit(0)
}

func TestNativeGitInterceptionPreservesNativeEffects(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"workspace", "checkout"} {
		t.Run(stage, func(t *testing.T) { assertNativeGitInterception(t, stage) })
	}
}

func assertNativeGitInterception(t *testing.T, stage string) {
	t.Helper()
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	peer := executablePath(filepath.Join(t.TempDir(), "git"))
	buildInstalledBinaryAt(t, repoRoot(t), "./internal/engine/acceptance/testdata/native_git_peer.go", peer)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	runGit := func(arguments ...string) string {
		t.Helper()
		command := exec.Command(realGit, arguments...)
		command.Dir = directory
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("native git %q: %v %s", arguments, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	runGit("init", "-q")
	runGit("config", "user.name", "Native Git fixture")
	runGit("config", "user.email", "native-git@example.invalid")
	runGit("config", "core.autocrlf", "false")
	const content = "native input\n"
	if err := os.WriteFile(filepath.Join(directory, "artifact.txt"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "artifact.txt")
	runGit("commit", "-qm", "Native source")
	base := runGit("rev-parse", "HEAD")
	log, marker := filepath.Join(t.TempDir(), "native.log"), filepath.Join(t.TempDir(), "interrupted")
	parent, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var expectedLog strings.Builder
	invoke := func(cwd string, arguments ...string) ([]byte, error) {
		t.Helper()
		body, err := json.Marshal(arguments)
		if err != nil {
			t.Fatal(err)
		}
		command := exec.Command(parent, "-test.run=^TestNativeGitInterceptionParent$")
		command.Dir = cwd
		command.Env = append(os.Environ(), "FORMAL_GATES_GIT_INTERCEPTION_PARENT=1", "FORMAL_GATES_GIT_INTERCEPTION_ARGS="+string(body), "FORMAL_GATES_GIT_INTERCEPTION_PEER="+peer, "CANDIDATE_NATIVE_GIT="+realGit, "CANDIDATE_NATIVE_LOG="+log, "CANDIDATE_NATIVE_MARKER="+marker, "CANDIDATE_NATIVE_STAGE="+stage)
		output, callErr := command.CombinedOutput()
		expectedLog.WriteString(cwd + "\t" + strings.Join(arguments, "\t") + "\n")
		if actual := string(readInstalledFile(t, log)); actual != expectedLog.String() {
			t.Fatalf("native cwd or full arguments changed:\n%s\nwant:\n%s", actual, &expectedLog)
		}
		return output, callErr
	}
	if output, err := invoke(directory, "-c", "core.longpaths=true", "config", "--get", "candidate.environment"); err != nil || string(output) != "native environment\n" {
		t.Fatalf("nonmatching native command changed its environment or result: %q %v", output, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("nonmatching command interrupted its parent: %v", err)
	}
	for index := range 2 {
		workspace := filepath.Join(directory, fmt.Sprintf("workspace-%d", index))
		cwd, gitdir := directory, filepath.Join(directory, ".git")
		operation := []string{"worktree", "add", "--detach", workspace, base}
		if stage == "checkout" {
			runGit("worktree", "add", "--no-checkout", "--detach", "--", workspace, base)
			cwd, gitdir = workspace, runGit("-C", workspace, "rev-parse", "--absolute-git-dir")
			operation = []string{"reset", "--hard", "--no-recurse-submodules", base}
		}
		arguments := append([]string{"-c", "core.longpaths=true", "-c", "candidate.argument=two words", "--git-dir=" + gitdir, "--work-tree=."}, operation...)
		output, err := invoke(cwd, arguments...)
		if (err != nil) != (index == 0) {
			t.Fatalf("native prefix must interrupt only its first successful execution: call=%d output=%q err=%v", index, output, err)
		}
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("native interruption marker missing: %v", err)
		}
		if actual, err := os.ReadFile(filepath.Join(workspace, "artifact.txt")); err != nil || string(actual) != content {
			t.Fatalf("interception did not preserve its successful native effect: %q %v", actual, err)
		}
	}
}

func TestInstalledCandidateResumesNativeWrites(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	for _, stage := range []string{"workspace", "track", "artifact", "pin", "unknown", "freeze", "promotion", "squash", "delivery", "cleanup"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			d := newCandidateDriver(t, "both")
			if stage == "unknown" {
				d.breakNative("pin")
				d.unknownReceipt = true
			} else {
				d.breakNative(stage)
			}
			d.reviews()
			d.untilValidation()
			d.execute()
			d.assertClean()
			if stage == "unknown" && (d.unknownAction == "" || d.run.Termination.HostActionReceipts[d.unknownAction].Status != workflow.HostActionStatusExecuted) {
				t.Fatal("unknown native responsibility did not reconcile through its original receipt")
			}
			if _, err := os.Stat(d.breakMarker); err != nil {
				t.Fatalf("native boundary %s was not exercised: %v", stage, err)
			}
			native := string(readInstalledFile(t, d.breakLog))
			t.Logf("raw native command trace:\n%s", native)
			// The final HEAD update is the durable commit organization boundary.
			if count := strings.Count(native, "\tupdate-ref\tHEAD\t"); count != 1 {
				t.Fatalf("final HEAD update count: %d", count)
			}
		})
	}
}
func TestInstalledCandidateConcurrentDrive(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	d := newCandidateDriver(t, "both")
	d.reviews()
	for id, input := range d.run.ValidationInputs {
		if input.Handler == "engine.development.batch.v6" {
			d.develop(id, input)
		} else if input.Handler == "engine.qa.design.v6" {
			d.design(id, input)
		}
	}
	var group sync.WaitGroup
	for i := 0; i < 2; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			cmd := d.p.command(nil, "workflow", "drive", "--root", d.p.project, "--run-id", d.runID)
			out, err := cmd.CombinedOutput()
			if err != nil && !strings.Contains(string(out), "REVISION_CONFLICT") && !strings.Contains(string(out), "LOCK_HELD") {
				t.Errorf("concurrent public drive: %v %s", err, out)
			}
		}()
	}
	group.Wait()
	d.drive()
	d.untilValidation()
	d.execute()
	d.assertClean()
}

func TestInstalledAcceptedEventsReplayInParallelWithTerminalDrive(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	d := newCandidateDriver(t, "none")
	d.reviews()
	d.untilValidation()
	d.executeWorkers()
	if len(d.accepted) < 2 {
		t.Fatal("missing accepted business facts")
	}
	var group sync.WaitGroup
	group.Add(1)
	go func() {
		defer group.Done()
		out, err := d.p.command(nil, "workflow", "drive", "--root", d.p.project, "--run-id", d.runID).CombinedOutput()
		if err != nil {
			t.Errorf("parallel terminal drive: %v %s", err, out)
		}
	}()
	for _, original := range []candidateAcceptance{d.accepted[0], d.accepted[len(d.accepted)-1]} {
		group.Add(1)
		go func(original candidateAcceptance) {
			defer group.Done()
			acceptance, _ := d.replayAccepted(original)
			if !bytes.Equal(installedJSON(t, original.receipt), installedJSON(t, acceptance)) {
				t.Errorf("parallel event %s receipt changed", original.event.ID)
			}
		}(original)
	}
	group.Wait()
	d.drive()
	if d.run.Status != "COMPLETE" {
		t.Fatalf("terminal cleanup did not complete: %s", d.run.Status)
	}
	d.assertClean()
}
func TestInstalledCandidateAbortCleansRegisteredResources(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	d := newCandidateDriver(t, "both")
	d.reviews()
	d.control(app.ControlInput{Request: workflow.ControlAbort})
	d.drive()
	if d.run.Status != "ABORTED" || d.run.Termination == nil || !d.run.Termination.ResourcesCleaned() {
		t.Fatalf("abort did not clean native resources: %+v", d.run)
	}
	d.assertTargetMatchesAcceptedWorkspace()
	for _, r := range d.run.Termination.NativeResources {
		d.assertResourceReclaimed(r)
	}
	t.Logf("abort typed resource proof: %+v", d.run.Termination)
	d.assertAcceptedReplay(true)
}

func (d *candidateDriver) expectNativeError(fragment string) {
	d.t.Helper()
	if d.expectedNativeError != "" && (d.observedNativeError == nil || !strings.Contains(d.observedNativeError.Error(), fragment)) {
		d.t.Fatal("automatic submission did not reject the invalid native content", d.observedNativeError)
	}
	head := d.p.git(d.t, "rev-parse", "HEAD")
	index := d.p.git(d.t, "write-tree")
	diff := d.p.git(d.t, "diff", "HEAD", "--")
	cmd := d.p.command(nil, "workflow", "drive", "--root", d.p.project, "--run-id", d.runID)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), fragment) {
		d.t.Fatalf("native boundary accepted invalid content: %v %s", err, out)
	}
	d.t.Logf("native rejection: argv=%v exit=%v raw=%s", cmd.Args, err, out)
	if d.p.git(d.t, "rev-parse", "HEAD") != head || d.p.git(d.t, "write-tree") != index || d.p.git(d.t, "diff", "HEAD", "--") != diff {
		d.t.Fatal("rejected native operation changed the main workspace HEAD, index or tracked content")
	}
}
func TestInstalledCandidateRejectsUndeclaredContent(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	d := newCandidateDriver(t, "none")
	d.reviews()
	for id, input := range d.run.ValidationInputs {
		if input.Handler == "engine.development.batch.v6" {
			d.write(input.Workspace.Path, "other.go", "package main\n", 0644)
			d.expectedNativeError = "undeclared change: other.go"
			d.develop(id, input)
			d.expectNativeError("undeclared change: other.go")
			if head := d.p.git(t, "-C", input.Workspace.Path, "rev-parse", "HEAD"); head != d.p.base {
				t.Fatal("invalid freeze moved its source HEAD")
			}
			if body := readInstalledFile(t, filepath.Join(input.Workspace.Path, "other.go")); string(body) != "package main\n" {
				t.Fatal("invalid freeze cleaned undeclared content")
			}
			return
		}
	}
	t.Fatal("missing development worker")
}
func TestInstalledWhiteboxRejectsProductionInput(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	d := newCandidateDriver(t, "whitebox")
	d.reviews()
	for n := 0; n < 6; n++ {
		for id, input := range d.run.ValidationInputs {
			if input.Handler == "engine.development.batch.v6" {
				d.develop(id, input)
				continue
			}
			if input.Handler == "engine.qa.design.v6" && input.Manifest.Binding.ReviewKind == qa.ReviewWhitebox {
				result := d.designResult(input)
				d.write(input.Workspace.Path, "app.go", "package main\nfunc main() {}\nfunc valid(s string) bool {return true}\n", 0644)
				result.Development.Paths = append(result.Development.Paths, "app.go")
				d.expectedNativeError = "whitebox change is not test-owned: app.go"
				d.business(id, result)
				d.expectNativeError("whitebox change is not test-owned: app.go")
				if head := d.p.git(t, "-C", input.Workspace.Path, "rev-parse", "HEAD"); head != input.Workspace.Source {
					t.Fatal("invalid whitebox freeze moved Dn")
				}
				return
			}
		}
		d.drive()
	}
	t.Fatal("missing whitebox design worker")
}

func TestInstalledPromotionRejectsTargetChanges(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	for _, change := range []string{"dirty", "drift"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			d := newCandidateDriver(t, "none")
			d.reviews()
			d.untilValidation()
			d.holdCompletion = true
			d.executeWorkers()
			d.write(d.p.project, "app.go", "package main\nfunc main() {println(\"ordinary user change\")}\n", 0644)
			expectedError := "unsubmitted git changes"
			if change == "drift" {
				d.p.git(t, "add", "--", "app.go")
				d.p.git(t, "commit", "-qm", "Concurrent user change")
				expectedError = "target drifted"
			}
			head := d.p.git(t, "rev-parse", "HEAD")
			index := d.p.git(t, "write-tree")
			body := readInstalledFile(t, filepath.Join(d.p.project, "app.go"))
			if d.heldCompletion == nil {
				t.Fatal("target change did not precede the real final worker termination")
			}
			d.expectedNativeError = expectedError
			d.submit(*d.heldCompletion)
			cmd := d.p.command(nil, "workflow", "drive", "--root", d.p.project, "--run-id", d.runID)
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), expectedError) {
				t.Fatalf("target boundary accepted %s: %v %s", change, err, out)
			}
			if d.p.git(t, "rev-parse", "HEAD") != head || d.p.git(t, "write-tree") != index || string(readInstalledFile(t, filepath.Join(d.p.project, "app.go"))) != string(body) {
				t.Fatal("rejected promotion changed user HEAD/index/content")
			}
			t.Logf("target %s rejection: argv=%v exit=%v raw=%s head=%s index=%s body=%s", change, cmd.Args, err, out, head, index, body)
		})
	}
}

func TestInstalledCandidatePreservesUndeclaredIndexEdit(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	d := newCandidateDriver(t, "none")
	d.reviews()
	for id, input := range d.run.ValidationInputs {
		if input.Handler != "engine.development.batch.v6" {
			continue
		}
		root := input.Workspace.Path
		original := readInstalledFile(t, filepath.Join(root, "mode_test.go"))
		d.write(root, "mode_test.go", "package main\n// ordinary staged user edit\n", 0644)
		d.p.git(t, "-C", root, "add", "--", "mode_test.go")
		d.write(root, "mode_test.go", string(original), 0644)
		if net := d.p.git(t, "-C", root, "diff", "HEAD", "--", "mode_test.go"); net != "" {
			t.Fatal("fixture working bytes are not restored")
		}
		head, index := d.p.git(t, "-C", root, "rev-parse", "HEAD"), d.p.git(t, "-C", root, "write-tree")
		d.expectedNativeError = "undeclared change: mode_test.go"
		d.develop(id, input)
		d.expectNativeError("undeclared change: mode_test.go")
		if d.p.git(t, "-C", root, "rev-parse", "HEAD") != head || d.p.git(t, "-C", root, "write-tree") != index || string(readInstalledFile(t, filepath.Join(root, "mode_test.go"))) != string(original) {
			t.Fatal("rejected declaration changed native user state")
		}
		return
	}
	t.Fatal("missing development dispatch")
}

func TestInstalledGateRetainsChangedProductionEmbed(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	d := newCandidateDriver(t, "none")
	d.reviews()
	d.implementation = "package main\nimport (\"os\"; _ \"embed\")\n//go:embed old_test.go\nvar content string\nfunc main(){if len(os.Args)!=2 || !valid(os.Args[1]){os.Exit(2)}}\nfunc valid(s string)bool{return s!=\"\"}\n"
	for id, input := range d.run.ValidationInputs {
		if input.Handler == "engine.development.batch.v6" {
			d.write(input.Workspace.Path, "old_test.go", "package main\nimport \"testing\"\nfunc TestOld(t *testing.T) {t.Log(\"production embed\")}\n", 0644)
			d.develop(id, input, "old_test.go")
		}
	}
	d.drive()
	d.untilValidation()
	found := false
	for _, input := range d.run.ValidationInputs {
		if input.Handler == "engine.gate.v3" {
			found = true
			if input.Gate == nil || slices.Contains(input.Gate.TestOwnedPaths, "old_test.go") {
				t.Fatalf("production build input removed from gate range: %+v", input.Gate)
			}
		}
	}
	if !found {
		t.Fatal("no selected gate input")
	}
	d.execute()
	d.assertClean()
}

func TestInstalledRequirementBarrierPreventsCandidateWrites(t *testing.T) {
	if testkit.RunLimitedNativePackageTest(t, installedSlots) {
		return
	}
	d := newCandidateDriver(t, "none")
	d.reviews()
	var workspaces []workflow.NativeResource
	for id, input := range d.run.ValidationInputs {
		if input.Handler == "engine.development.batch.v6" {
			d.develop(id, input)
			workspaces = append(workspaces, *input.Workspace)
		}
	}
	if len(d.run.AdapterIntents) == 0 {
		t.Fatal("no issued candidate responsibility")
	}
	facts := func(workspace workflow.NativeResource) [4]string {
		ref := ""
		if workspace.Ref != "" {
			ref = d.p.git(t, "show-ref", "--verify", "--hash", workspace.Ref)
		}
		return [4]string{
			d.p.git(t, "-C", workspace.Path, "rev-parse", "HEAD"),
			d.p.git(t, "-C", workspace.Path, "write-tree"),
			d.p.git(t, "-C", workspace.Path, "status", "--porcelain"),
			ref,
		}
	}
	workspaceFacts := make([][4]string, len(workspaces))
	for i, workspace := range workspaces {
		workspaceFacts[i] = facts(workspace)
	}
	d.control(app.ControlInput{Request: workflow.ControlRequestRequirementChange})
	before := d.p.git(t, "worktree", "list", "--porcelain")
	d.drive()
	if d.run.PendingRequirementAsk == nil {
		t.Fatal("requirement barrier not visible")
	}
	if d.p.git(t, "worktree", "list", "--porcelain") != before {
		t.Fatal("barrier executed candidate write")
	}
	for i, workspace := range workspaces {
		after := facts(workspace)
		if after != workspaceFacts[i] {
			t.Fatalf("barrier changed development workspace %s: %v != %v", workspace.ID, after, workspaceFacts[i])
		}
	}
}
