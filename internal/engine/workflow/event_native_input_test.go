package workflow

import "testing"

func TestNativeInputKeepsOriginalDecisionReplayWithoutChangingItsEffect(t *testing.T) {
	original, err := NewDecideEvent("choice", "question", "before", "approve")
	if err != nil {
		t.Fatal(err)
	}
	current := original
	decision := *original.Decide
	current.Decide = &decision
	current.Decide.Token = "current"
	current.Decide.UserInput = &ControlUserInput{Session: "original-session", Choice: "review-findings", Text: "Keep the exception", Action: "accept"}
	bound, err := current.WithOriginalRequest(original)
	if err != nil || bound.originalRequestDigest == "" || bound.Decide.UserInput.Session != "original-session" {
		t.Fatal("native input lost original replay identity", bound, err)
	}
	current.Decide.Choice = "decline"
	if _, err := current.WithOriginalRequest(original); err == nil {
		t.Fatal("another effect borrowed the original replay identity")
	}
}

func TestCombinedResponseKeepsOnlyMatchingOriginalDecisionReplay(t *testing.T) {
	original, err := NewDecideEvent("choice", "question", "before", "approve")
	if err != nil {
		t.Fatal(err)
	}
	other := DecidePayload{Request: "other-question", Token: "current", Choice: "decline"}
	refreshed := *original.Decide
	refreshed.Token = "current"
	for _, request := range []bool{false, true} {
		combined := original
		if request {
			combined.Decide = nil
			combined.Request = &RequestPayload{Additional: []DecidePayload{other, refreshed}}
		} else {
			primary := other
			primary.Additional = []DecidePayload{refreshed}
			combined.Decide = &primary
		}
		bound, err := combined.WithOriginalRequest(original)
		if err != nil || bound.originalRequestDigest == "" {
			t.Fatal("complete response lost constituent replay", request, err)
		}
		if !request {
			latest := bound
			primary := *bound.Decide
			primary.Token = "latest"
			latest.Decide = &primary
			rebound, err := latest.WithOriginalRequest(bound)
			if err != nil || rebound.originalRequestDigest != bound.originalRequestDigest {
				t.Fatal("refreshing the whole group lost the original constituent", err)
			}
		}
		changed := original
		choice := *original.Decide
		choice.Choice = "decline"
		changed.Decide = &choice
		if _, err := combined.WithOriginalRequest(changed); err == nil {
			t.Fatal("changed original effect borrowed another decision", request)
		}
		choice.Request = "missing-question"
		if _, err := combined.WithOriginalRequest(changed); err == nil {
			t.Fatal("unanswered original question borrowed the combined response", request)
		}
	}
}
