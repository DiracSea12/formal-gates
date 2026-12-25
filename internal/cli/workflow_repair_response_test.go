package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func repairContinuationFixture(t *testing.T) (*app.Application, app.Run, *app.RepairBinding) {
	t.Helper()
	original, _ := workerCallbackApplication(t, host.Codex, true)
	started, err := original.Show()
	if err != nil {
		t.Fatal(err)
	}
	binding, err := app.OriginalRepairBinding(original.Root(), started.RunID)
	if err != nil {
		t.Fatal(err)
	}
	f, run, err := original.Dependencies().Start(app.StartOptions{
		Root: binding.Root, Admission: &binding.Admission,
		Request: app.StartRequest{RunID: "repair-run", Provider: binding.Admission.Provider, VCS: "git", BaseSnapshot: started.BaseSnapshot,
			IntakeConfirmationReceipt: writerIntakeReceipt(t, binding.Root)},
	})
	if err != nil {
		t.Fatal(err)
	}
	return f, run, &binding
}

func TestRepairContinuationReturnsCompleteSuccessorResponse(t *testing.T) {
	f, run, binding := repairContinuationFixture(t)
	ref := workflow.ExecutionRef{RunID: binding.RunID, Task: workflow.TaskKey{Node: "original-task", Step: "WORK"}, Generation: 1, AttemptID: "original-attempt", ExecutionID: "original-execution"}
	want := workflowConsumption{Run: app.Run{RunID: binding.RunID, Status: "ACTIVE", Revision: 27}, Boundary: workflowHostFeedback,
		Operations: []workflow.ExecutionOperation{{Kind: workflow.ExecutionStart, Ref: ref}},
		Feedback:   "original review feedback", FeedbackProblem: "present the original findings",
		FeedbackSources:   []map[string]string{{"runId": binding.RunID, "source": "original-source"}},
		HostConfirmations: []*workflowHostConfirmation{{Tool: "original-tool", Arguments: map[string]any{"execution": ref.ExecutionID}}},
		UserReply:         &workflowUserReply{RunID: binding.RunID, RequestID: "original-question", Content: "original answer", Reason: "original note", Accepted: true},
		Children:          map[string]workflowConsumption{"original-child": {Run: app.Run{RunID: "original-child", Revision: 9}, Feedback: "child feedback"}}}
	for _, resumeFailure := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "partial-error"}[resumeFailure], func(t *testing.T) {
			response := &workflowResponse{ctx: context.Background(), replies: make(chan workflowOutcome, 1)}
			streams := IO{Application: f.Dependencies(), Context: context.Background(), consumerResponse: response, installedResume: func(_ context.Context, got installedWorkflow) (workflowConsumption, error) {
				if got.root != binding.Root || got.runID != binding.RunID || got.registry != binding.Admission.RegistryPath || got.record != binding.Admission.InstalledTargetIdentity || got.binary == "" {
					t.Fatal("original installed repair binding changed", got)
				}
				body, err := json.Marshal(want)
				if err != nil {
					t.Fatal(err)
				}
				var value workflowConsumption
				if err := json.Unmarshal(body, &value); err != nil {
					t.Fatal(err)
				}
				if resumeFailure {
					return value, errors.New("successor observation unavailable")
				}
				return value, nil
			}}
			received, err := receiveRepairedWorkflow(context.Background(), streams, f, binding, app.AdvanceResult{Run: run})
			if !received || err != nil {
				t.Fatal("complete issued response was discarded", received, err)
			}
			got := <-response.replies
			operations, _ := json.Marshal(got.result.Operations)
			wantOperations, _ := json.Marshal(want.Operations)
			if got.err != nil || !bytes.Equal(operations, wantOperations) || got.result.Feedback != want.Feedback || !reflect.DeepEqual(got.result.FeedbackSources, want.FeedbackSources) || !reflect.DeepEqual(got.result.HostConfirmations, want.HostConfirmations) || !reflect.DeepEqual(got.result.UserReply, want.UserReply) || got.result.Children["original-child"].Run.Revision != 9 || got.result.Children[run.RunID].Run.RunID != run.RunID {
				t.Fatal("successor response lost original payload", string(operations), got.err)
			}
			if resumeFailure && !strings.Contains(got.result.Blocked[binding.RunID], "successor observation unavailable") {
				t.Fatal("partial failure was hidden", got.result.Blocked)
			}
			for _, machine := range []bool{false, true} {
				var output bytes.Buffer
				streams.Stdout = &output
				if code, err := printCurrentWorkflowConsumption(streams, f, got.result, machine, nil); err != nil || code != 0 {
					t.Fatal(code, err)
				}
				told := []string{want.FeedbackProblem, want.Feedback, "original note"}
				if machine {
					told = append(told, "original-execution", "original answer")
				}
				for _, part := range told {
					if !strings.Contains(output.String(), part) {
						t.Fatal("display refreshed from the completed repair", part, output.String())
					}
				}
			}
		})
	}
}

func TestRepairContinuationSkipsWithdrawnReceiver(t *testing.T) {
	f, run, binding := repairContinuationFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	withdrawn := &workflowResponse{ctx: ctx, replies: make(chan workflowOutcome, 1)}
	cancel()
	if !withdrawn.withdraw() {
		t.Fatal("unclaimed response did not withdraw")
	}
	calls := 0
	streams := IO{Application: f.Dependencies(), Context: context.Background(), consumerResponse: withdrawn, installedResume: func(context.Context, installedWorkflow) (workflowConsumption, error) {
		calls++
		return workflowConsumption{Run: app.Run{RunID: binding.RunID, Status: "ACTIVE"}}, nil
	}}
	if received, err := receiveRepairedWorkflow(context.Background(), streams, f, binding, app.AdvanceResult{Run: run}); received || err == nil || calls != 0 {
		t.Fatal("withdrawn request started successor", received, calls, err)
	}
	streams.consumerResponse = &workflowResponse{ctx: context.Background(), replies: make(chan workflowOutcome, 1)}
	if received, err := receiveRepairedWorkflow(context.Background(), streams, f, binding, app.AdvanceResult{Run: run}); !received || err != nil || calls != 1 {
		t.Fatal("later receiver could not continue", received, calls, err)
	}
	if got := <-streams.consumerResponse.replies; got.result.Run.RunID != binding.RunID {
		t.Fatal("later response lost original run", got)
	}
}
