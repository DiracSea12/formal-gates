package testkit

import "formal-gates/internal/engine/workflow"

// RequestEvent builds a request-only control event without validating it, so
// admission and Event.Validate stay the code under test.
func RequestEvent(id workflow.EventID, control workflow.ControlKind, options ...workflow.AskOption) workflow.Event {
	return workflow.Event{ID: id, Kind: workflow.KindRequestControl, Request: &workflow.RequestPayload{Control: control, Options: options}}
}

// AbortOrKeepRunningOptions is the abort question's answer pair: stop the run or keep it running.
func AbortOrKeepRunningOptions() []workflow.AskOption {
	return []workflow.AskOption{{ID: "abort", Label: "Abort"}, {ID: "decline", Label: "Keep running"}}
}
