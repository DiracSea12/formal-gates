package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func TestCancelledExecutionRetainsOriginalCost(t *testing.T) {
	for _, control := range []workflow.ControlKind{workflow.ControlAbort, workflow.ControlReset} {
		for _, available := range []bool{false, true} {
			name := string(control) + "/unavailable"
			if available {
				name = string(control) + "/measured"
			}
			t.Run(name, func(t *testing.T) {
				f, session := executionApplication(t, host.Codex)
				op := onlyExecution(t, executionAdvance(t, f, session))
				ended := executionStarted(t, op)
				executionAdvance(t, f, session, executionEvent(t, ended))
				path := filepath.Join(op.Directory, "original-usage.jsonl")
				if available {
					if err := os.WriteFile(path, []byte(`{"type":"token_usage_record","payload":{"response_id":"original","usage":{"input_tokens":6,"cached_input_tokens":1,"output_tokens":2}}}`+"\n"), 0600); err != nil {
						t.Fatal(err)
					}
				}
				f.dependencies.NativeUsageSource = func(provider, directory string, _ workflow.NativeHandle, _ []byte) (string, error) {
					if provider != op.Provider || directory != op.Directory {
						return "", errors.New("different execution")
					}
					if !available {
						return "", errors.New("original source unavailable")
					}
					return path, nil
				}
				choice := "abort"
				if control == workflow.ControlReset {
					choice = "proceed"
				}
				request, err := f.PrepareControl(ControlInput{Request: control})
				if err != nil {
					t.Fatal(err)
				}
				request.Event.Request.Adoption = nil
				if _, _, _, err := f.submit(request.Event, "USER_INTERACTION", true); err != nil {
					t.Fatal(err)
				}
				run, err := f.Show()
				if err != nil {
					t.Fatal(err)
				}
				position := 0
				for index, ask := range run.PendingAsks {
					if ask.Control == control {
						position = index + 1
					}
				}
				decision, err := f.PrepareControl(ControlInput{Ask: position, Choice: choice, Reason: "User cancels unfinished work"})
				if err != nil {
					t.Fatal(err)
				}
				if _, _, err := f.SubmitUserControl(host.Call{}, decision, func(any) error { return nil }); err != nil {
					t.Fatal(err)
				}
				ended.Kind, ended.Cause, ended.EventID = workflow.ExecutionEnded, workflow.ExecutionInterrupted, "original-stopped"
				fact := executionEvent(t, ended)
				if _, err := f.AdmitAndAdvance(context.Background(), Session{ObserveOnly: true}, fact); err != nil {
					t.Fatal(err)
				}
				state, err := f.currentOrTerminalState()
				if err != nil {
					t.Fatal(err)
				}
				if len(state.State.PendingHostActions) != 0 || len(state.State.PendingActions()) != 0 {
					t.Fatal("cancellation remained blocked by usage")
				}
				if state.State.Cost == nil || len(state.State.Cost.Dispatches) != 1 {
					t.Fatal("cancelled cost was lost", state.State.Cost)
				}
				measured := state.State.Cost.Dispatches[op.Ref.ExecutionID]
				if available {
					if measured.Source != workflow.CostTranscript || measured.InputCacheMissTokens != 5 || measured.InputCacheHitTokens != 1 || measured.OutputTokens != 2 {
						t.Fatal("original usage was altered", measured)
					}
				} else if measured.Source != workflow.CostUnavailable || measured.Reason != "original source unavailable" {
					t.Fatal("original source failure was lost", measured)
				}
				before := state.State.Cost
				reopened, err := f.dependencies.Open(f.Root(), f.runID)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := reopened.AdmitAndAdvance(context.Background(), Session{ObserveOnly: true}, fact); err != nil {
					t.Fatal(err)
				}
				after, err := reopened.currentOrTerminalState()
				if err != nil || !reflect.DeepEqual(before, after.State.Cost) {
					t.Fatal("replay changed cancelled usage", err)
				}
				if control == workflow.ControlAbort {
					summary, err := reopened.readSummary()
					if err != nil || !reflect.DeepEqual(before, summary.Termination.Cost) {
						t.Fatal("terminal publication lost original cost", err)
					}
				}
			})
		}
	}
}
