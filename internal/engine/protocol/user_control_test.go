package protocol

import (
	"reflect"
	"strings"
	"testing"
)

func TestUserControlSubmitRejectsHostPermissionAndRetainsTwoStages(t *testing.T) {
	t.Parallel()
	engine, dir, _, _ := preparedEngine(t)
	request, err := NewRequestEvent("user-reset", ControlReset, AskOption{ID: "decline", Label: "Keep the run"})
	if err != nil {
		t.Fatal(err)
	}
	before := stateBytesOf(t, dir)
	if _, err := engine.Submit(request, Observation{Confirmation: "HOST_PERMISSION"}); err == nil || !strings.Contains(err.Error(), "USER_CONTROL_REQUIRED") {
		t.Fatalf("host policy granted user control authority: %v", err)
	}
	if after := stateBytesOf(t, dir); !reflect.DeepEqual(before, after) {
		t.Fatal("rejected request changed state")
	}
	// Abort has no reset material prerequisites, allowing the original request
	// and decline path to exercise the common user-control transaction.
	request, err = NewRequestEvent("user-abort", ControlAbort, AskOption{ID: "decline", Label: "Keep the run"})
	if err != nil {
		t.Fatal(err)
	}
	confirmation := Observation{Confirmation: "USER_INTERACTION", UserControl: func(event Event) error {
		if !reflect.DeepEqual(event, request) {
			t.Fatal("user handler received another request")
		}
		return nil
	}}
	accepted, err := engine.Submit(request, confirmation)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := NewDecideEvent("user-decline", RequestID(accepted.RequestID), accepted.FreshnessToken, "decline")
	if err != nil {
		t.Fatal(err)
	}
	before = stateBytesOf(t, dir)
	if _, err := engine.Submit(decision, Observation{}); err == nil || !strings.Contains(err.Error(), "USER_CONTROL_REQUIRED") {
		t.Fatalf("request alone authorized its decision: %v", err)
	}
	if after := stateBytesOf(t, dir); !reflect.DeepEqual(before, after) {
		t.Fatal("unconfirmed decision changed state")
	}
	confirmation.UserControl = func(event Event) error {
		if !reflect.DeepEqual(event, decision) {
			t.Fatal("user handler received another decision")
		}
		return nil
	}
	decided, err := engine.Submit(decision, confirmation)
	if err != nil {
		t.Fatal(err)
	}
	before = stateBytesOf(t, dir)
	reopened := reopenEngine(t, dir)
	replay, err := reopened.Submit(decision, Observation{})
	if err != nil || !reflect.DeepEqual(decided, replay) || !reflect.DeepEqual(before, stateBytesOf(t, dir)) {
		t.Fatal("restored exact decision replay changed original authority", err)
	}
}

// userConfirmation is the observation of a direct user interaction that
// confirmed the protected event submitted with it.
func userConfirmation() Observation {
	return Observation{Confirmation: "USER_INTERACTION", UserControl: func(Event) error { return nil }}
}
