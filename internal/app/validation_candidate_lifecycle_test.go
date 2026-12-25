package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/host"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
)

func TestNativeApprovalAppliesOnlyTheOriginalQAMaterialRepair(t *testing.T) {
	d := newValidationDriver(t, "blackbox", "quality")
	id, input := d.action("engine.qa.design.v6")
	manifest := simpleManifest(input)
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Manifest: &manifest})
	id, input = d.action("engine.qa.review.rationale.v2")
	review := approvedReview(input.Manifest)
	d.business(id, workflow.ValidationResult{Binding: input.Binding, Status: "PASS", Review: &review})
	before, err := d.f.Show()
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlValidation, Reason: "供展示的改法", Validation: &ValidationControlInput{
		Kind: "QA_ARTIFACT_REPAIR", Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", Cases: []int{1},
	}})
	if err != nil || !candidate.AcceptsNativeControlReply() || candidate.Event.Request.Validation.Digest == "" || len(candidate.Event.Request.Validation.Summary) != 0 || candidate.Event.Request.Adoption.Reason != "" {
		t.Fatal("candidate lost original binding or retained a copy of the original materials", candidate.Event, err)
	}
	if _, _, err := d.f.SubmitConversationControl(host.Call{}, candidate); err == nil {
		t.Fatal("ordinary conversation applied a user-exclusive prepared repair")
	}
	answer := &workflow.ControlUserInput{Session: "original-native-session", Choice: "accept", Action: "accept", Text: "只修这条", ContentDigest: definition.Digest([]byte(`{"reason":"只修这条"}`))}
	closed := errors.New("native window closed")
	_, _, err = d.f.SubmitNativeControlReply(host.Call{}, candidate, answer, func(any) error { return closed })
	if !errors.Is(err, closed) {
		t.Fatal("closed window was not rejected", err)
	}
	changed := candidate
	request, validation := *candidate.Event.Request, *candidate.Event.Request.Validation
	validation.Digest = definition.Digest([]byte("another scope"))
	request.Validation, changed.Event.Request = &validation, &request
	if _, _, err := d.f.SubmitNativeControlReply(host.Call{}, changed, answer, func(any) error { return nil }); err == nil {
		t.Fatal("approval applied a different material repair binding")
	}
	unchanged, err := d.f.Show()
	if err != nil || unchanged.Revision != before.Revision || unchanged.Validation.Sets[qa.ReviewBlackbox].Status != "FROZEN" {
		t.Fatal("unapproved candidate changed state", unchanged.Revision, err)
	}
	opened := 0
	accepted, _, err := d.f.SubmitNativeControlReply(host.Call{}, candidate, answer, func(any) error {
		opened++
		return openIndependentAbortAsk(d.f)
	})
	if err != nil || opened != 1 || accepted.Revision != before.Revision+2 {
		t.Fatal("original repair did not apply once across unrelated progress", accepted, opened, err)
	}
	state, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	requestID := string(candidate.Event.ID)
	decision := state.State.Decisions[requestID]
	set := state.State.Validation.Sets[qa.ReviewBlackbox]
	if !state.State.PendingAsks[requestID].Resolved || decision.Choice != "approve" || decision.UserInput == nil || *decision.UserInput != *answer || set.Status != "THAWED" || len(set.AffectedCases) != 1 || set.AffectedCases[0] != manifest.Cases[0].CaseID {
		t.Fatal("approval did not apply exactly the shown cases and original answer", decision, set.Status, set.AffectedCases)
	}
	replay, _, err := d.f.SubmitNativeControlReply(host.Call{}, candidate, answer, func(any) error { t.Fatal("replay reopened the original decision"); return nil })
	if err != nil || replay.EventID != accepted.EventID || replay.Revision != accepted.Revision {
		t.Fatal("replay did not retain the same accepted event", replay, err)
	}
}

// Blackbox cases are no part of a candidate. One that is delivered after the
// user reopened them still settles, once, and is checked with the new cases.
func TestFinalCandidateCompletionAfterQAChange(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"THAW", "QA_ARTIFACT_REPAIR"} {
		for _, held := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/held=%t", kind, held), func(t *testing.T) {
				d := newValidationDriver(t, "blackbox", "quality")
				id, in := d.action("engine.qa.design.v6")
				m := simpleManifest(in)
				d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m})
				id, in = d.action("engine.qa.review.rationale.v2")
				review := approvedReview(in.Manifest)
				d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &review})
				id, in = d.action("engine.development.batch.v6")
				d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implement input contract"}})
				d.materialize()
				var old workflow.HostActionIntent
				for _, v := range d.run.AdapterIntents {
					old = v
				}
				if old.Adapter == nil || old.Adapter.Operation != "op.candidate" || old.Adapter.Params["stage"] != "REVIEW_READY" {
					t.Fatal("missing final candidate intent")
				}
				d.chooseValidation(workflow.ValidationRequest{Kind: kind, Mode: qa.ReviewBlackbox, Category: "CASE_EXECUTABILITY", AffectedCases: []string{"normal"}}, "")
				id, in = d.action("engine.qa.design.v6")
				m = in.Manifest
				m.Cases[0].Preconditions += "; initialized input file"
				d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Manifest: &m})
				id, in = d.action("engine.qa.review.rationale.v2")
				review = approvedReview(in.Manifest)
				d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Review: &review})
				currentVersion := d.run.Validation.Sets[qa.ReviewBlackbox].Version
				var params workflow.CandidateParameters
				data, _ := json.Marshal(old.Adapter.Params)
				if err := json.Unmarshal(data, &params); err != nil {
					t.Fatal(err)
				}
				delivered := d.candidateReceipt(old.ActionID, old, params)
				if held {
					request := testkit.RequestEvent(d.eventID(), workflow.ControlRequestRequirementChange, workflow.AskOption{ID: "proceed", Label: "Revise"}, workflow.AskOption{ID: "abort", Label: "Keep"})
					d.submit(request)
				}
				d.submit(delivered)
				d.submit(delivered)
				d.reopen()
				d.drive()
				if held {
					if _, ok := d.run.AdapterIntents[old.ActionID]; !ok || d.run.Validation.Candidate != nil {
						t.Fatal("requirement barrier settled candidate prematurely")
					}
					ask := d.run.PendingRequirementAsk
					d.submit(workflow.Event{Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: workflow.RequestID(ask.RequestID), Token: ask.Token, Choice: "abort"}})
				}
				d.reopen()
				d.drive()
				snapshot, err := d.f.engine.Load()
				if err != nil {
					t.Fatal(err)
				}
				recorded, ok := snapshot.State.HostActionReceipts[old.ActionID]
				if !ok || recorded.AdapterEvidence == nil || recorded.AdapterEvidence.Values["identity"] != delivered.HostAction.AdapterEvidence.Values["identity"] || recorded.PayloadDigest != old.PayloadDigest {
					t.Fatal("old external completion facts lost")
				}
				if _, ok := d.run.AdapterIntents[old.ActionID]; ok {
					t.Fatal("stale intent blocks rebuilding")
				}
				if d.run.Validation.Candidate == nil || d.run.Validation.Candidate.Identity != delivered.HostAction.AdapterEvidence.Values["identity"] {
					t.Fatal("the reopened cases cost the delivered candidate its place", d.run.Validation.Candidate)
				}
				if len(d.run.Validation.Waves) != 1 {
					t.Fatalf("the delivered candidate has %d waves", len(d.run.Validation.Waves))
				}
				wave := d.run.Validation.Waves[0]
				if wave.Versions[qa.ReviewBlackbox] != currentVersion {
					t.Fatal("new wave does not bind newly approved cases")
				}
				id, in = d.action("engine.qa.execution.v4")
				execution := executionFor(in)
				d.business(id, nativeExecutionResult(in, workflow.ValidationResult{Binding: in.Binding, Status: "PASS", Execution: &execution}))
				id, in = d.gateAction("quality")
				d.business(id, workflow.ValidationResult{Binding: in.Binding, Status: "PASS"})
				d.reopen()
				d.drive()
				if d.run.Validation.Waves[len(d.run.Validation.Waves)-1].Status != "COMPLETE" {
					t.Fatal("current candidate cannot complete validation")
				}
			})
		}
	}
}
