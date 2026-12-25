package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

func TestDesignRetentionPassesOriginalAdmissionAndKeepsReviewInheritance(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	id, in := d.action("engine.qa.design.v6")
	m := simpleManifest(in)
	m.SharedSteps = []qa.SharedStep{{ID: "setup", Procedure: "prepare the existing fixture", Operations: []qa.Operation{{Kind: qa.OperationShell, Command: commandfixture.Shell("printf fixture", "[Console]::Write('fixture')")}}}}
	m.Cases[1].SharedSteps = []string{"setup"}
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m})
	id, in = d.action("engine.qa.review.rationale.v2")
	r := approvedReview(m)
	r.SharedStepDecisions = []qa.ReviewDecision{{ID: "setup", Status: qa.StatusPass, Reason: "The fixed fixture preparation supplies the referenced negative case"}}
	r.CaseDecisions[0].Status, r.PointDecisions[0].Status, r.SourceDecisions[0].Status = qa.StatusFail, qa.StatusFail, qa.StatusFail
	r.SetStatus = qa.StatusFail
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "FAIL", Review: &r})
	id, in = d.action("engine.qa.design.v6")
	d.reopen()
	d.drive()
	in = d.run.ValidationInputs[id]
	changed := m.Cases[0]
	changed.Oracle = "exit zero and print accepted input"
	coverageChoices := make([][]int, len(in.Manifest.Points))
	for index, point := range in.Manifest.Points {
		for _, edge := range m.Edges {
			if edge.PointID == point.PointID {
				selected := 1
				if edge.CaseID == m.Cases[1].CaseID {
					selected = 2
				}
				if !slices.Contains(coverageChoices[index], selected) {
					coverageChoices[index] = append(coverageChoices[index], selected)
				}
			}
		}
	}
	value := worker.Design{DesignManifest: worker.DesignManifest{Cases: []worker.DesignedCase{{Case: 1, Scenario: changed.Scenario, PublicEntry: changed.PublicEntry, Preconditions: changed.Preconditions, Steps: changed.Steps, Oracle: changed.Oracle, Operations: changed.Operations}}, Coverage: coverageChoices}, Answers: acceptFindings(in)}
	missingShared := value
	missingShared.RemoveSharedSteps = []int{1}
	invalidRaw, err := json.Marshal(missingShared)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := worker.DecodeResultWithFacts(workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.qa.design.v6", Provider: fixtureProvider, Pending: workflow.PendingAction{ActionID: id}, Validation: &in}, d.eventID(), invalidRaw, "original-native-answer", nil, nil); err == nil {
		t.Fatal("a revision removed the shared step a kept case uses")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResultWithFacts(workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.qa.design.v6", Provider: fixtureProvider, Pending: workflow.PendingAction{ActionID: id}, Validation: &in}, d.eventID(), raw, "original-native-answer", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	contract := *in.Contract
	contract.Manifests = []qa.AcceptanceManifest{*event.Result.Validation.Manifest}
	if err := contract.Validate(); err != nil {
		t.Fatalf("retained complete contract rejected: %v", err)
	}
	d.receipt(id)
	a := d.submit(event)
	if a.Status == "REJECTED_INVALID_RESULT" {
		t.Fatal("retained issued content failed original admission")
	}
	_, current := d.action("engine.qa.review.rationale.v2")
	if len(current.Manifest.Cases) != 2 || !reflect.DeepEqual(current.Manifest.Cases[1], m.Cases[1]) || len(current.CarriedReview.CaseDecisions) != 1 || current.CarriedReview.CaseDecisions[0].ID != m.Cases[1].CaseID || len(current.Manifest.Edges) != len(m.Edges) {
		t.Fatalf("continued design lost retained responsibility or its unchanged review: cases=%#v original=%#v inherited=%#v edges=%#v originalEdges=%#v", current.Manifest.Cases, m.Cases[1], current.CarriedReview.CaseDecisions, current.Manifest.Edges, m.Edges)
	}
}

func TestDesignCheckpointsPreserveDutyAcrossExecutionReplacement(t *testing.T) {
	t.Parallel()
	for _, resume := range []bool{false, true} {
		t.Run(map[bool]string{false: "reopen", true: "replacement"}[resume], func(t *testing.T) {
			d := newValidationDriver(t, "blackbox", "quality")
			id, in := d.action("engine.qa.design.v6")
			full := simpleManifest(in)
			part := full
			part.Cases = append([]qa.AcceptanceCase(nil), full.Cases[:1]...)
			part.Edges = nil
			for _, e := range full.Edges {
				if e.CaseID == part.Cases[0].CaseID {
					part.Edges = append(part.Edges, e)
				}
			}
			d.receipt(id)
			event := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "record first designed case", Validation: &workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &part, Checkpoint: true}}}
			accepted := d.submit(event)
			before, _ := d.f.engine.Load()
			again := d.submit(event)
			after, _ := d.f.engine.Load()
			if !reflect.DeepEqual(accepted, again) || !reflect.DeepEqual(before, after) {
				t.Fatal("checkpoint replay changed original receipt or state")
			}
			d.reopen()
			d.drive()
			current, ok := d.run.ValidationInputs[id]
			if !ok || current.Binding != in.Binding || !reflect.DeepEqual(current.Manifest, part) {
				t.Fatal("checkpoint changed duty or lost recorded design")
			}
			for _, next := range d.run.ValidationInputs {
				if next.Handler == "engine.qa.review.rationale.v2" {
					t.Fatal("partial design prepared review")
				}
			}
			if resume {
				operation := replaceFixtureExecution(t, d, id)
				context, ok := driverState(t, d).WorkerExecutionContext(operation.Ref, d.f.definition)
				if !ok || context.Validation == nil || !reflect.DeepEqual(context.Validation.Manifest, part) || context.Validation.Binding != in.Binding {
					t.Fatal("replacement lost the original design checkpoint")
				}
			}

			d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "completed all designed cases", Validation: &workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &full}}})
			review, ri := d.action("engine.qa.review.rationale.v2")
			if !reflect.DeepEqual(ri.Manifest, full) {
				t.Fatal("final completion lost cumulative cases")
			}
			r := approvedReview(full)
			d.business(review, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Review: &r})
			snapshot, _ := d.f.engine.Load()
			if !reflect.DeepEqual(*snapshot.State.Results[id].Validation.Manifest, full) {
				t.Fatal("final original result lost content")
			}
		})
	}
}

func TestDesignCheckpointCannotOmitPreviouslyApprovedCase(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	id, in := d.action("engine.qa.design.v6")
	m := simpleManifest(in)
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m})
	id, in = d.action("engine.qa.review.rationale.v2")
	r := approvedReview(m)
	r.CaseDecisions[0].Status = qa.StatusFail
	r.PointDecisions[0].Status = qa.StatusFail
	r.SourceDecisions[0].Status = qa.StatusFail
	r.SetStatus = qa.StatusFail
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "FAIL", Review: &r})
	id, in = d.action("engine.qa.design.v6")
	part := m
	part.Cases = append([]qa.AcceptanceCase(nil), m.Cases[:1]...)
	part.Edges = nil
	for _, e := range m.Edges {
		if e.CaseID == part.Cases[0].CaseID {
			part.Edges = append(part.Edges, e)
		}
	}
	d.receipt(id)
	operation, err := fixtureExecution(t, d.f, id)
	if err != nil {
		t.Fatal(err)
	}
	before := driverState(t, d)
	event := workflow.Event{ID: d.eventID(), Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Execution: operation.Ref, Outcome: workflow.OutcomePass, PayloadDigest: "repeat original failed case with no actual repair", Validation: &workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &part, Checkpoint: true}}}
	if _, _, err := d.f.Submit(event); err == nil || !strings.Contains(err.Error(), "QA increment has no substantive additions") {
		t.Fatal("no-op checkpoint repair was not rejected", err)
	}
	if !reflect.DeepEqual(before, driverState(t, d)) {
		t.Fatal("invalid active checkpoint changed original duty, budget or retained approval")
	}
	retry, ri := d.action("engine.qa.design.v6")
	if retry != id || ri.Binding.Task != in.Binding.Task {
		t.Fatal("invalid active checkpoint replaced the original writer")
	}
	m.Cases[0].Oracle = "exit zero and print accepted input"
	d.business(retry, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Manifest: &m})
	_, ri = d.action("engine.qa.review.rationale.v2")
	if len(ri.CarriedReview.CaseDecisions) != 1 || ri.CarriedReview.CaseDecisions[0].ID != "invalid" {
		t.Fatal("retained approval was lost or changed case inherited")
	}
}

func TestDesignCheckpointCorrectsUnchangedNativeSubmissionInPlace(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	_, design := d.action(definition.HandlerQADesign)
	manifest := simpleManifest(design)
	normal, invalid := manifest.Cases[0].Operations[0], manifest.Cases[1].Operations[0]
	manifest.SharedSteps = []qa.SharedStep{{ID: "clean", Procedure: "Check that the project has a clean working tree."}}
	manifest.Cases[0].SharedSteps = []string{"clean"}
	for i := range manifest.Cases {
		manifest.Cases[i].Operations = nil
	}
	d.reviewReadyWithManifest(manifest)
	execution, _ := d.action(definition.HandlerQAExecution)
	reportQAInvocationInterruption(t, d, execution, interruptionReport{InterruptionReason: "The input calls could not be prepared."})
	approveQAInvocationRevision(t, d, 1, 2)
	action, _ := d.action(definition.HandlerQADesign)
	first, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	managedQAContext(t, d, first)("revision", 1)
	page := callNativeWorkspace(t, d.f, first.Directory, map[string]any{"action": "requirement", "from": 1, "to": 1})
	stdin, err := json.Marshal(page["lines"].([]any)[0])
	if err != nil {
		t.Fatal(err)
	}
	invalidCall, err := json.Marshal(invalid)
	if err != nil {
		t.Fatal(err)
	}
	prepared := fmt.Sprintf(`{"checkpoint":true,"cases":[{"case":1,"operations":[{"kind":"ARGV","argv":["git","hash-object","--stdin"],"stdin":%s}]},{"case":2,"operations":[%s]}]}`, stdin, invalidCall)
	submitQAAnswer(t, d, action, []byte(prepared))
	d.reopen()
	d.receipt(action)
	current, err := fixtureExecution(t, d.f, action)
	if err != nil || current.Material != first.Material || current.Ref == first.Ref {
		t.Fatal("the next execution did not retain the original design material", err)
	}
	initial := fixtureNativeRequest(t, first)["prompt"].(string)
	resumed := fixtureNativeRequest(t, current)["prompt"].(string)
	if strings.Contains(initial, "上次 checkpoint 已保存") || !strings.Contains(resumed, "上次 checkpoint 已保存") {
		t.Error("the issued task did not distinguish the original repair from its accepted checkpoint")
	}
	context := managedQAContext(t, d, current)
	context("revision", 1)
	if len(context("cases", 1)["operations"].([]any)) != 1 {
		t.Fatal("the resumed context lost the accepted operation")
	}
	source := callNativeWorkspace(t, d.f, current.Directory, map[string]any{"action": "requirement", "from": 1, "to": 1})
	raw := fmt.Sprintf(`{"checkpoint":true,"cases":[{"case":1,"operations":[{"reuse":1,"stdin":{"read":%.0f,"from":1,"to":1}}]},{"case":2}]}`, source["read"])
	call := func(body string, wantError bool) {
		t.Helper()
		wire := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"submit_semantics","arguments":` + body + `}}`
		var out, diagnostic bytes.Buffer
		services := harness.ExecutionServices{AdmitWorkspace: d.f.dependencies.AdmitWorkspaceExecution, EvidenceWindow: d.f.dependencies.WorkerEvidenceWindow}
		if code := harness.NativeTools(current.Directory, strings.NewReader(wire+"\n"), &out, &diagnostic, services); code != 0 {
			t.Fatal("native design submission failed", diagnostic.String())
		}
		var reply struct {
			Result struct {
				IsError bool `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal(out.Bytes(), &reply); err != nil || reply.Result.IsError != wantError || wantError && !strings.Contains(out.String(), "保留已有的有效操作") {
			t.Fatal("unexpected native design reply", out.String(), err)
		}
	}
	before := driverState(t, d)
	call(raw, true)
	call(`{"cases":[{"case":1,"operations":[]},{"case":2,"operations":[]}]}`, true)
	if !reflect.DeepEqual(before, driverState(t, d)) {
		t.Fatal("an unchanged design submission consumed its original attempt")
	}
	normalCall, err := json.Marshal(normal)
	if err != nil {
		t.Fatal(err)
	}
	corrected := fmt.Sprintf(`{"checkpoint":true,"cases":[{"case":1,"operations":[{"reuse":1},%s]},{"case":2}],"sharedSteps":[{"step":1,"operations":[{"kind":"ARGV","argv":["git","status","--porcelain"]}]}]}`, normalCall)
	call(corrected, false)
	call(corrected, false)
	var evidence struct {
		Facts []struct {
			Kind, SourceResult string
			Content            []byte
		}
	}
	if err := readNativeFactsSnapshot(current.Directory, &evidence); err != nil {
		t.Fatal(err)
	}
	_, prior := d.action(definition.HandlerQADesign)
	if prior.ReviewedDesignDigest != manifest.DesignDigest() || prior.Manifest.DesignDigest() == prior.ReviewedDesignDigest {
		t.Fatal("the active draft must differ from the original reviewed design")
	}
	if !slices.Contains(prior.RevisionInstruction.Execution.CommandSources, "shared:clean") || len(prior.Manifest.SharedSteps[0].Operations) != 0 {
		t.Fatal("the shared preparation must still be missing from the interrupted calls")
	}
	var published []byte
	for _, fact := range evidence.Facts {
		if fact.Kind == "semantics" {
			if published != nil || prior.SourceResult == "" || fact.SourceResult != prior.SourceResult {
				t.Fatal("native submission published duplicate results or lost its checkpoint")
			}
			published = fact.Content
		}
	}
	if published == nil {
		t.Fatal("the corrected submission was not published")
	}
	submitQAAnswer(t, d, action, published)
	d.reopen()
	_, next := d.action(definition.HandlerQADesign)
	if next.SourceResult == prior.SourceResult || len(next.Manifest.Cases[0].Operations) != 2 || !reflect.DeepEqual(next.Manifest.Cases[0].Operations[0], prior.Manifest.Cases[0].Operations[0]) || !reflect.DeepEqual(next.Manifest.Cases[1], prior.Manifest.Cases[1]) {
		t.Fatal("the correction did not retain the exact preparation and add only the new operation")
	}
	clean := qa.Operation{Kind: qa.OperationArgv, Argv: []string{"git", "status", "--porcelain"}}
	if !reflect.DeepEqual(next.Manifest.Cases[0].Operations[1], normal) || !reflect.DeepEqual(next.Manifest.Cases[1].Operations, []qa.Operation{invalid}) || !reflect.DeepEqual(next.Manifest.SharedSteps[0].Operations, []qa.Operation{clean}) {
		t.Fatal("checkpoint changed the public calls or lost the shared preparation")
	}
	submitQAAnswer(t, d, action, []byte(`{"cases":[{"case":1},{"case":2}]}`))
	d.reopen()
	_, review := d.action(definition.HandlerQAReview)
	if !reflect.DeepEqual(review.Manifest, next.Manifest) {
		t.Fatal("the completed checkpoint did not reach independent review unchanged")
	}
}

func TestDesignCompletionChecksTheCurrentReviewBinding(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox")
	action, input := d.action(definition.HandlerQADesign)
	manifest := simpleManifest(input)
	d.business(action, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Checkpoint: true, Manifest: &manifest})
	d.reopen()
	raw, err := json.Marshal(worker.Design{DesignManifest: worker.DesignManifest{Cases: []worker.DesignedCase{}, Coverage: make([][]int, len(manifest.Points))}})
	if err != nil {
		t.Fatal(err)
	}
	submitQAAnswer(t, d, action, raw)
	review, issued := d.action(definition.HandlerQAReview)
	if !reflect.DeepEqual(issued.Manifest, manifest) {
		t.Fatal("a first draft could not go to review without another edit")
	}
	failed := approvedReview(manifest)
	failed.SetStatus, failed.SourceDecisions[0].Status, failed.PointDecisions[0].Status = qa.StatusFail, qa.StatusFail, qa.StatusFail
	failed.CaseDecisions[0].Status, failed.CaseDecisions[0].Reason = qa.StatusFail, "The entry needs its input argument."
	d.business(review, workflow.ValidationResult{Binding: issued.Binding, Status: "FAIL", Review: &failed})
	d.reopen()
	retry, next := d.action(definition.HandlerQADesign)
	d.receipt(retry)
	current, ok := driverState(t, d).WorkerInput(retry, d.f.definition)
	if !ok {
		t.Fatal("missing the reviewed design duty")
	}
	raw, err = json.Marshal(worker.Design{DesignManifest: worker.DesignManifest{Cases: []worker.DesignedCase{}, Coverage: make([][]int, len(manifest.Points))}, Answers: acceptFindings(next)})
	if err != nil {
		t.Fatal(err)
	}
	var answers []qa.CaseAnswer
	for _, answer := range acceptFindings(next) {
		answers = append(answers, qa.CaseAnswer{Group: answer.Kind, ID: next.Manifest.ReviewIDs(answer.Kind)[answer.Entry-1], Accept: true, Reason: answer.Reason})
	}
	_, live := worker.DecodeSubmission(current, raw, nil, nil)
	_, recovered := worker.DecodeResultWithFacts(current, d.eventID(), raw, definition.Digest(raw), nil, nil)
	accepted := d.submit(d.businessEvent(retry, workflow.ValidationResult{Binding: next.Binding, Status: "PASS", Manifest: &next.Manifest, Answers: answers}))
	reason := driverState(t, d).RejectedResults[retry].Reason
	if accepted.Status != "REJECTED_INVALID_RESULT" || live == nil || recovered == nil || live.Error() != recovered.Error() || !strings.Contains(reason, live.Error()) {
		t.Fatal("a completion that accepts its findings without a change disagreed across tool, recovery and acceptance", live, recovered, accepted.Status, reason)
	}
}

func TestDesignCompletionRequiresCoverageAndLocksOnlyItsMode(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "whitebox", "quality")
	id, in := d.action("engine.development.batch.v6")
	d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: batchEvidence(in)})
	d.materialize()
	d.materialize()
	id, in = qaModeAction(d, "engine.qa.design.v6", qa.ReviewBlackbox)
	full := simpleManifest(in)
	part := full
	part.Cases = append([]qa.AcceptanceCase(nil), full.Cases[:1]...)
	part.Edges = nil
	for _, edge := range full.Edges {
		if edge.CaseID == part.Cases[0].CaseID {
			part.Edges = append(part.Edges, edge)
		}
	}
	d.receipt(id)
	a := d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "incomplete final design", Validation: &workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &part}}})
	if a.Status != "REJECTED_INVALID_RESULT" {
		t.Fatal("partial final design skipped full scenario contract")
	}
	retry, ri := qaModeAction(d, "engine.qa.design.v6", qa.ReviewBlackbox)
	if ri.Binding.Task != in.Binding.Task || d.run.Attempts[ri.Binding.Task].BusinessFailures != 1 {
		t.Fatal("invalid final design reset original allowance")
	}
	d.business(retry, workflow.ValidationResult{Binding: ri.Binding, Status: "PASS", Manifest: &full})
	_, white := qaModeAction(d, "engine.qa.design.v6", qa.ReviewWhitebox)
	if white.Binding.Task == ri.Binding.Task {
		t.Fatal("mode responsibilities folded")
	}
	review, reviewInput := qaModeAction(d, "engine.qa.review.rationale.v2", qa.ReviewBlackbox)
	r := approvedReview(full)
	d.business(review, workflow.ValidationResult{Binding: reviewInput.Binding, Status: "PASS", Review: &r})
	d.chooseValidation(workflow.ValidationRequest{Kind: "THAW", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", AffectedCases: []string{"normal"}}, "")
	design, di := qaModeAction(d, "engine.qa.design.v6", qa.ReviewBlackbox)
	replacement := full
	replacement.Cases = append([]qa.AcceptanceCase(nil), full.Cases[1:]...)
	replacement.Edges = nil
	for _, edge := range full.Edges {
		if edge.CaseID == replacement.Cases[0].CaseID {
			replacement.Edges = append(replacement.Edges, edge)
		}
	}
	d.business(design, workflow.ValidationResult{Binding: di.Binding, Status: "PASS", Manifest: &replacement, DesignChange: &qa.QADesignChange{Replace: true}})
	review, reviewInput = qaModeAction(d, "engine.qa.review.rationale.v2", qa.ReviewBlackbox)
	if len(reviewInput.Manifest.Cases) != 1 {
		t.Fatal("explicit final replacement could not remove obsolete case")
	}
	r = approvedReview(replacement)
	d.business(review, workflow.ValidationResult{Binding: reviewInput.Binding, Status: "PASS", Review: &r})
	d.reopen()
	_, afterWhite := qaModeAction(d, "engine.qa.design.v6", qa.ReviewWhitebox)
	if afterWhite.Binding != white.Binding {
		t.Fatal("blackbox final edits replaced independent whitebox duty")
	}
	if len(d.run.Validation.Sets[qa.ReviewBlackbox].ReviewHistory) != 2 {
		t.Fatal("explicit replacement erased original approval")
	}
}

func TestThawRetiresCheckpointedDesignWithoutLosingLateEvidence(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	id, in := d.action("engine.qa.design.v6")
	m := simpleManifest(in)
	d.receipt(id)
	operation, err := fixtureExecution(t, d.f, id)
	if err != nil {
		t.Fatal(err)
	}
	d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "record draft", Validation: &workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m, Checkpoint: true}}})
	d.chooseValidation(workflow.ValidationRequest{Kind: "THAW", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", AffectedCases: []string{"normal"}}, "")
	d.reopen()
	d.drive()
	next, ni := d.action("engine.qa.design.v6")
	if next == id || ni.Binding.Task == in.Binding.Task {
		t.Fatal("THAW retained superseded design duty")
	}
	late := workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m}
	d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Execution: operation.Ref, Provider: fixtureProvider, Outcome: workflow.OutcomePass, PayloadDigest: "late completed design", Validation: &late}})
	d.submit(fixtureExecutionFact(t, d.f, operation, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
	snapshot, _ := d.f.engine.Load()
	if len(snapshot.State.ObsoleteResults[id]) != 1 || !reflect.DeepEqual(snapshot.State.ObsoleteResults[id][0].Validation, &late) {
		t.Fatalf("late design evidence lost its original content: %#v", snapshot.State.ObsoleteResults[id])
	}
	if _, ok := snapshot.State.Results[id]; ok {
		t.Fatal("superseded design became effective")
	}
	d.business(next, workflow.ValidationResult{Binding: ni.Binding, Status: "PASS", Manifest: &m})
	_, ri := d.action("engine.qa.review.rationale.v2")
	if !reflect.DeepEqual(ri.Manifest, m) {
		t.Fatal("replacement did not prepare actual complete design")
	}
}

func TestDesignIncrementExplicitRemovalSurvivesReplayAndRecovery(t *testing.T) {
	t.Parallel()
	d := newValidationDriver(t, "blackbox", "quality")
	design, input := d.action("engine.qa.design.v6")
	manifest := simpleManifest(input)
	obsolete := manifest.Cases[0]
	obsolete.CaseID, obsolete.Steps = "obsolete", "repeat the superseded public example"
	manifest.Cases = append(manifest.Cases, obsolete)
	for _, link := range input.SourcePoints {
		manifest.Edges = append(manifest.Edges, qa.CoverageEdge{SourceID: link.SourceID, PointID: link.PointID, CaseID: obsolete.CaseID})
	}
	d.business(design, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
	review, ri := d.action("engine.qa.review.rationale.v2")
	judgment := approvedReview(manifest)
	judgment.CaseDecisions[2].Status = qa.StatusFail
	judgment.PointDecisions[0].Status, judgment.SourceDecisions[0].Status, judgment.SetStatus = qa.StatusFail, qa.StatusFail, qa.StatusFail
	d.business(review, workflow.ValidationResult{Binding: ri.Binding, Status: "FAIL", Review: &judgment})
	design, input = d.action("engine.qa.design.v6")
	value := worker.Design{DesignManifest: worker.DesignManifest{RemoveCases: []int{3}, Cases: []worker.DesignedCase{}, Coverage: make([][]int, len(input.Manifest.Points))}, Answers: acceptFindings(input)}
	raw, _ := json.Marshal(value)
	event, err := worker.DecodeResultWithFacts(workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: input.Handler, Provider: d.host(), Pending: d.run.PendingActions[design], Validation: &input}, d.eventID(), raw, "original-explicit-removal", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	d.receipt(design)
	if accepted := d.submit(event); accepted.Status != "ACCEPTED" {
		t.Fatalf("explicit removal rejected: %+v", accepted)
	}
	before, _ := d.f.engine.Load()
	d.submit(event)
	after, _ := d.f.engine.Load()
	if !reflect.DeepEqual(before, after) {
		t.Fatal("removal replay changed the retained projection")
	}
	d.reopen()
	_, current := d.action("engine.qa.review.rationale.v2")
	if !reflect.DeepEqual(current.Manifest.Cases, manifest.Cases[:2]) || len(current.CarriedReview.CaseDecisions) != 2 || slices.ContainsFunc(current.Manifest.Edges, func(edge qa.CoverageEdge) bool { return edge.CaseID == "obsolete" }) {
		t.Fatal("explicit removal lost retained IDs, approval or coverage after recovery")
	}
}
