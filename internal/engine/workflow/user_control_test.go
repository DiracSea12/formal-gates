package workflow

import (
	"reflect"
	"strings"
	"testing"
)

func TestUserControlSubmitRejectsHostPermissionAndRetainsTwoStages(t *testing.T) {
	t.Parallel()
	engine, dir, _, _ := preparedEngine(t)
	request := requestEvent("user-reset", ControlReset, AskOption{ID: "decline", Label: "Keep the run"})
	before := stateBytesOf(t, dir)
	if _, err := engine.Submit(request, fixtureObservation{Confirmation: "HOST_PERMISSION"}); err == nil || !strings.Contains(err.Error(), "USER_CONTROL_REQUIRED") || !strings.Contains(err.Error(), "current host's native user confirmation window") || strings.Contains(err.Error(), "panel") {
		t.Fatalf("host policy granted user control authority: %v", err)
	}
	if after := stateBytesOf(t, dir); !reflect.DeepEqual(before, after) {
		t.Fatal("rejected request changed state")
	}
	// Abort has no reset material prerequisites, allowing the original request
	// and decline path to exercise the common user-control transaction.
	request = requestEvent("user-abort", ControlAbort, AskOption{ID: "decline", Label: "Keep the run"})
	accepted, err := engine.Submit(request, userConfirmation())
	if err != nil {
		t.Fatal(err)
	}
	decision, err := NewDecideEvent("user-decline", RequestID(accepted.RequestID), accepted.FreshnessToken, "decline")
	if err != nil {
		t.Fatal(err)
	}
	before = stateBytesOf(t, dir)
	if _, err := engine.Submit(decision, fixtureObservation{}); err == nil || !strings.Contains(err.Error(), "USER_CONTROL_REQUIRED") {
		t.Fatalf("request alone authorized its decision: %v", err)
	}
	if after := stateBytesOf(t, dir); !reflect.DeepEqual(before, after) {
		t.Fatal("unconfirmed decision changed state")
	}
	decided, err := engine.Submit(decision, userConfirmation())
	if err != nil {
		t.Fatal(err)
	}
	before = stateBytesOf(t, dir)
	reopened := reopenEngine(t, dir)
	replay, err := reopened.Submit(decision, fixtureObservation{})
	if err != nil || !reflect.DeepEqual(decided, replay) || !reflect.DeepEqual(before, stateBytesOf(t, dir)) {
		t.Fatal("restored exact decision replay changed original authority", err)
	}
}

// userConfirmation is the observation of a direct user interaction that
// confirmed the protected event submitted with it.
func userConfirmation() fixtureObservation {
	return fixtureObservation{Confirmation: "USER_INTERACTION", UserConfirmed: true}
}
