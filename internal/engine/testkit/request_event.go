package testkit

import (
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/workflow"
)

// RequestEvent builds a request-only control event without validating it, so
// admission and Event.Validate stay the code under test.
func RequestEvent(id workflow.EventID, control workflow.ControlKind, options ...workflow.AskOption) workflow.Event {
	return workflow.Event{ID: id, Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: control, Options: options}}
}

// AbortOrKeepRunningOptions is the abort question's answer pair: stop the run or keep it running.
func AbortOrKeepRunningOptions() []workflow.AskOption {
	return []workflow.AskOption{{ID: "abort", Label: "Abort"}, {ID: "decline", Label: "Keep running"}}
}

// NewRequirementRequestEvent builds a requirement change request carrying its
// prepared package.
func NewRequirementRequestEvent(id workflow.EventID, pkg workflow.RequirementDecisionPackage, options ...workflow.AskOption) (workflow.Event, error) {
	ev := workflow.Event{ID: id, Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: workflow.ControlRequestRequirementChange, Options: options, Package: &pkg}}
	return ev, ev.Validate()
}

// NewRequirementPackageEvent builds a requirement change request that binds a
// package to an open request without resolving it.
func NewRequirementPackageEvent(id workflow.EventID, request workflow.RequestID, token string, pkg workflow.RequirementDecisionPackage) (workflow.Event, error) {
	ev := workflow.Event{ID: id, Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: workflow.ControlRequestRequirementChange, Request: request, Token: token, Package: &pkg}}
	return ev, ev.Validate()
}

// NewDecideEvent builds a user decision that needs only its option.
func NewDecideEvent(id workflow.EventID, request workflow.RequestID, token string, choice workflow.AskOptionID) (workflow.Event, error) {
	ev := workflow.Event{ID: id, Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: request, Token: token, Choice: choice}}
	return ev, ev.Validate()
}

// NewReviewDecideEvent builds a user decision carrying a review payload.
func NewReviewDecideEvent(id workflow.EventID, request workflow.RequestID, token string, choice workflow.AskOptionID, payload workflow.ReviewDecisionPayload) (workflow.Event, error) {
	ev := workflow.Event{ID: id, Kind: workflow.KindDecide, Decide: &workflow.DecidePayload{Request: request, Token: token, Choice: choice, Review: &payload}}
	return ev, ev.Validate()
}

// NewWorkerResultEvent builds a worker result without semantic evidence.
func NewWorkerResultEvent(id workflow.EventID, actionID, provider, outcome, payloadDigest string, class definition.FailureClass) (workflow.Event, error) {
	ev := workflow.Event{ID: id, Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{
		ActionID: actionID, Provider: provider, Outcome: outcome, PayloadDigest: payloadDigest, FailureClass: class,
	}}
	return ev, ev.Validate()
}

// NewReviewWorkerResultEvent builds a completed review dispatch with its
// evidence.
func NewReviewWorkerResultEvent(id workflow.EventID, actionID, provider, payloadDigest string, evidence workflow.ReviewResultEvidence) (workflow.Event, error) {
	ev := workflow.Event{ID: id, Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{
		ActionID: actionID, Provider: provider, Outcome: workflow.OutcomePass, PayloadDigest: payloadDigest, Review: &evidence,
	}}
	return ev, ev.Validate()
}
