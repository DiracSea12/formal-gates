package workflow

import "formal-gates/internal/engine/definition"

// NewRequirementRequestEvent builds a requirement change request carrying its
// prepared package.
func NewRequirementRequestEvent(id EventID, pkg RequirementDecisionPackage, options ...AskOption) (Event, error) {
	ev := Event{ID: id, Kind: KindRequestControl, Request: &RequestPayload{Control: ControlRequestRequirementChange, Options: options, Package: &pkg}}
	return ev, ev.Validate()
}

// NewRequirementPackageEvent builds a requirement change request that binds a
// package to an open request without resolving it.
func NewRequirementPackageEvent(id EventID, request RequestID, token string, pkg RequirementDecisionPackage) (Event, error) {
	ev := Event{ID: id, Kind: KindRequestControl, Request: &RequestPayload{Control: ControlRequestRequirementChange, Request: request, Token: token, Package: &pkg}}
	return ev, ev.Validate()
}

// NewDecideEvent builds a user decision that needs only its option.
func NewDecideEvent(id EventID, request RequestID, token string, choice AskOptionID) (Event, error) {
	ev := Event{ID: id, Kind: KindDecide, Decide: &DecidePayload{Request: request, Token: token, Choice: choice}}
	return ev, ev.Validate()
}

// NewReviewDecideEvent builds a user decision carrying a review payload.
func NewReviewDecideEvent(id EventID, request RequestID, token string, choice AskOptionID, payload ReviewDecisionPayload) (Event, error) {
	ev := Event{ID: id, Kind: KindDecide, Decide: &DecidePayload{Request: request, Token: token, Choice: choice, Review: &payload}}
	return ev, ev.Validate()
}

// NewRequirementDecideEvent builds a user decision carrying a requirement
// payload.
func NewRequirementDecideEvent(id EventID, request RequestID, token string, choice AskOptionID, payload RequirementDecisionPayload) (Event, error) {
	ev := Event{ID: id, Kind: KindDecide, Decide: &DecidePayload{Request: request, Token: token, Choice: choice, Requirement: &payload}}
	return ev, ev.Validate()
}

// NewWorkerResultEvent builds a worker result without semantic evidence.
func NewWorkerResultEvent(id EventID, actionID, provider, outcome, payloadDigest string, class definition.FailureClass) (Event, error) {
	ev := Event{ID: id, Kind: KindWorkerResult, Result: &WorkerResultPayload{
		ActionID: actionID, Provider: provider, Outcome: outcome, PayloadDigest: payloadDigest, FailureClass: class,
	}}
	return ev, ev.Validate()
}

// NewReviewWorkerResultEvent builds a completed review dispatch with its
// evidence.
func NewReviewWorkerResultEvent(id EventID, actionID, provider, payloadDigest string, evidence ReviewResultEvidence) (Event, error) {
	ev := Event{ID: id, Kind: KindWorkerResult, Result: &WorkerResultPayload{
		ActionID: actionID, Provider: provider, Outcome: OutcomePass, PayloadDigest: payloadDigest, Review: &evidence,
	}}
	return ev, ev.Validate()
}
