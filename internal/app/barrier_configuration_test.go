package app

import (
	"formal-gates/internal/app/runstate"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
	"os"
	"reflect"
	"testing"
)

func TestRequirementBarrierConfigurationEditAllowsControl(t *testing.T) {
	for _, action := range []string{"decide", "cancel"} {
		t.Run(action, func(t *testing.T) {
			d := startValidationDriver(t, nil)
			barrier, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlRequestRequirementChange})
			if err != nil {
				t.Fatal(err)
			}
			_, run, err := d.f.SubmitConversationControl(host.Call{}, barrier)
			if err != nil {
				t.Fatal(err)
			}
			home, err := os.UserHomeDir()
			if err != nil {
				t.Fatal(err)
			}
			_, err = settings.EditConfiguration(d.f.root, home, "project", run.Configuration.Name, nil, func(c *settings.Configuration) error {
				c.RoundLimits = map[string]int{"product-review": 5}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := d.f.engine.Drive(runstate.Observation{}); err != nil {
				t.Fatal(err)
			}
			input := ControlInput{Ask: askPosition(t, run, workflow.ControlRequestRequirementChange), Choice: "abort", Reason: "Keep the current requirement"}
			if action == "cancel" {
				input = ControlInput{Request: workflow.ControlAbort}
			}
			candidate, err := d.f.PrepareControl(input)
			if err != nil {
				t.Fatal(err)
			}
			accepted, _, err := d.f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil })
			if err != nil {
				t.Fatalf("pending requirement control blocked by saved configuration: %v", err)
			}
			replay, _, err := d.f.SubmitUserControl(host.Call{}, candidate, func(any) error { t.Fatal("replay requested confirmation"); return nil })
			if err != nil || !reflect.DeepEqual(replay, accepted) {
				t.Fatalf("decision replay differs: %v", err)
			}
			if action == "decide" {
				if _, _, err := d.f.engine.Drive(runstate.Observation{}); err != nil {
					t.Fatal(err)
				}
				state := driverState(t, d)
				if state.RequirementBarrierActive() || state.AppliedConfiguration().RoundLimits["product-review"] != 5 {
					t.Fatal("resolved barrier did not apply saved configuration")
				}
			}
		})
	}
}

func TestResetPendingConfigurationEditAllowsCancellation(t *testing.T) {
	d := nativeMasterDriver(t)
	request, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlReset})
	if err != nil {
		t.Fatal(err)
	}
	_, d.run, err = submitControlWithHost(t, d.f, request)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := d.f.PrepareControl(ControlInput{Ask: askPosition(t, d.run, workflow.ControlReset), Choice: "proceed", Reason: "Reset unfinished work"})
	if err != nil {
		t.Fatal(err)
	}
	_, d.run, err = submitControlWithHost(t, d.f, decision)
	if err != nil {
		t.Fatal(err)
	}
	d.run, err = d.f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	if !driverState(t, d).ResetPending() {
		t.Fatal("reset did not await requirement confirmation")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	_, err = settings.EditConfiguration(d.f.root, home, "project", d.run.Configuration.Name, nil, func(c *settings.Configuration) error {
		c.RoundLimits = map[string]int{"product-review": 5}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := d.f.PrepareControl(ControlInput{Request: workflow.ControlAbort})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.f.SubmitUserControl(host.Call{}, candidate, func(any) error { return nil }); err != nil {
		t.Fatal(err)
	}
}
