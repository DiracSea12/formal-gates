package app

import (
	"errors"
	"formal-gates/internal/host"
	"os"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/settings"
)

func TestUserControlRejectsAgentPermissionBeforeConfirmation(t *testing.T) {
	t.Parallel()
	for _, request := range []workflow.ControlKind{workflow.ControlAbort, workflow.ControlReset, workflow.ControlContinueNode} {
		t.Run(string(request), func(t *testing.T) {
			d := startValidationDriver(t, nil)
			input := ControlInput{Request: request}
			if request == workflow.ControlContinueNode {
				input.Node = 1
			}
			candidate, err := d.f.PrepareControl(input)
			if err != nil {
				t.Fatal(err)
			}
			before, err := d.f.engine.Load()
			if err != nil {
				t.Fatal(err)
			}
			candidate.Confirmation = "HOST_PERMISSION"
			called := false
			_, _, err = d.f.SubmitControl(host.Call{}, candidate, func(any) error { called = true; return nil })
			if err == nil || !strings.Contains(err.Error(), "USER_CONTROL_REQUIRED") || called {
				t.Fatalf("agent permission reached user interaction: called=%t error=%v", called, err)
			}
			if _, _, err := d.f.Submit(candidate.Event); err == nil || !strings.Contains(err.Error(), "USER_CONTROL_REQUIRED") || !strings.Contains(err.Error(), "current host's native user confirmation window") || strings.Contains(err.Error(), "panel") {
				t.Fatalf("direct Submit bypassed user control: %v", err)
			}
			after, err := d.f.engine.Load()
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatal("rejected agent control changed authoritative state", err)
			}
		})
	}
}

func TestUserControlCancellationRetryAndReplayPreserveOriginalDecision(t *testing.T) {
	t.Parallel()
	d := startValidationDriver(t, nil)
	candidate, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	candidate.Event.Request.Adoption = nil
	before, _ := d.f.engine.Load()
	cancel := errors.New("user cancelled")
	if _, _, err := d.f.SubmitUserControl(host.Call{}, candidate, func(any) error { return cancel }); !errors.Is(err, cancel) {
		t.Fatal("user cancellation was not retained", err)
	}
	after, _ := d.f.engine.Load()
	if !reflect.DeepEqual(before, after) {
		t.Fatal("cancelled request changed workflow")
	}
	confirmations := 0
	_, run, err := d.f.SubmitUserControl(host.Call{}, candidate, func(value any) error {
		confirmations++
		if !reflect.DeepEqual(value, candidate) {
			t.Fatal("request confirmation differs from original candidate")
		}
		return nil
	})
	if err != nil || confirmations != 1 {
		t.Fatalf("request confirmation calls=%d: %v", confirmations, err)
	}
	decision, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, run, workflow.ControlAbort), Choice: "decline", Reason: "keep the current flow"})
	if err != nil {
		t.Fatal(err)
	}
	accepted, run, err := d.f.SubmitUserControl(host.Call{}, decision, func(value any) error {
		confirmations++
		if !reflect.DeepEqual(value, decision) {
			t.Fatal("decision confirmation differs from original candidate")
		}
		return nil
	})
	if err != nil || confirmations != 2 || accepted.Confirmation != "USER_INTERACTION" || run.Status != "ACTIVE" {
		t.Fatal("confirmed decline did not preserve the workflow", accepted, run.Status, confirmations, err)
	}
	before, _ = d.f.engine.Load()
	replay, _, err := d.f.SubmitControl(host.Call{}, decision, nil)
	after, _ = d.f.engine.Load()
	if err != nil || !reflect.DeepEqual(accepted, replay) || !reflect.DeepEqual(before, after) {
		t.Fatal("exact replay required fresh approval or changed state", err)
	}
}

func TestUserControlConfigurationChangeDuringConfirmationNeedsFreshCandidate(t *testing.T) {
	t.Parallel()
	d := startValidationDriver(t, nil)
	input := ControlInput{Request: workflow.ControlAbort}
	candidate, err := d.f.PrepareControl(input)
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	before, err := d.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = d.f.SubmitUserControl(host.Call{}, candidate, func(any) error {
		_, err := settings.EditConfiguration(d.f.root, home, "project", candidate.Run.Configuration.Name, nil, func(configuration *settings.Configuration) error {
			configuration.RoundLimits = map[string]int{"product-review": 5}
			return nil
		})
		return err
	})
	if err == nil || err.Error() != "保存配置已变化，本次决定未提交；请先执行 workflow drive 同步当前配置，再重新准备" {
		t.Fatalf("configuration changed during confirmation: %v", err)
	}
	after, err := d.f.engine.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("stale configuration confirmation changed authoritative state", err)
	}
	if _, _, err := d.f.engine.Drive(runstate.Observation{}); err != nil {
		t.Fatal(err)
	}
	fresh, err := d.f.PrepareControl(input)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.Run.Configuration.Configuration.RoundLimits["product-review"] != 5 {
		t.Fatal("fresh candidate did not present the changed configuration")
	}
	accepted, _, err := d.f.SubmitUserControl(host.Call{}, fresh, func(any) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	replayed, _, err := d.f.SubmitUserControl(host.Call{}, fresh, func(any) error {
		t.Fatal("accepted event replay requested another user decision")
		return nil
	})
	if err != nil || !reflect.DeepEqual(accepted, replayed) {
		t.Fatal("accepted event replay lost its original receipt", err)
	}
}
