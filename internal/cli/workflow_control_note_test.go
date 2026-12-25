package cli

import (
	"encoding/json"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

func TestWorkflowDecisionAcceptsOmittedNoteWithoutAddingChoiceField(t *testing.T) {
	for _, control := range []workflow.ControlKind{workflow.ControlRequestRequirementChange, workflow.ControlSelectRoute} {
		for _, action := range []string{"accept", "decline"} {
			t.Run(string(control)+"/"+action, func(t *testing.T) {
				keep := "decline"
				proceed := "approve"
				if control == workflow.ControlRequestRequirementChange {
					keep = "abort"
					proceed = "proceed"
				}
				ask := app.PendingAskFace{RequestID: "original", Control: control, Options: []workflow.AskOption{{ID: workflow.AskOptionID(proceed)}}}
				if control == workflow.ControlRequestRequirementChange {
					ask.Options = append(ask.Options, workflow.AskOption{ID: workflow.AskOptionID(keep)})
				}
				run := app.Run{PendingAsks: []app.PendingAskFace{ask}}
				if control == workflow.ControlRequestRequirementChange {
					run.PendingRequirementAsk = &ask
				}
				accept, keepOption, binary := workflowAskConfirmation(ask)
				if !binary {
					t.Fatal("the original choices did not form a native confirmation", ask)
				}
				input, err := readWorkflowControlConfirmation(IO{Application: testDependencies(), Services: testExecutionServices(), nativeForm: func(value any) error {
					form := value.(*harness.Form)
					properties := form.RequestedSchema["properties"].(map[string]any)
					if !form.IsConfirmation() || len(properties) != 1 || properties["reason"] == nil || len(form.RequestedSchema["required"].([]string)) != 0 || len(form.Questions) != 0 {
						t.Fatal("decision must use native buttons and one optional note", form)
					}
					form.Action = action
					if action == "accept" {
						form.Content = json.RawMessage(`{}`)
					} else {
						form.UnacceptedContent = json.RawMessage(`{}`)
					}
					return nil
				}}, run, ask, accept, keepOption)
				if action == "decline" && control != workflow.ControlRequestRequirementChange {
					if err == nil || input.Choice != "" {
						t.Fatal("declining an approval-only Ask must preserve its pending decision", input, err)
					}
					return
				}
				choice := proceed
				if action == "decline" {
					choice = keep
				}
				if err != nil || input.Choice != choice || input.Reason != "" || input.Ask != 1 {
					t.Fatal("omitted note changed the explicit user decision", input, err)
				}
			})
		}
	}
}
