package worker

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
)

func hostPermissionDevelopmentInput() workflow.WorkerInput {
	return workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: OutputCodec, Handler: definition.HandlerDevelopmentBatch, Provider: "host", Pending: workflow.PendingAction{ActionID: "original-action"}, Validation: &workflow.ValidationInput{Development: &workflow.DevelopmentInput{Batch: plan.DevelopmentBatch{ID: "command"}}}}
}

func TestHostPermissionDenialAsksTheUser(t *testing.T) {
	const reason = "go test ./... failed: spawnSync go EPERM"
	input := hostPermissionDevelopmentInput()
	for _, test := range []struct {
		name  string
		raw   map[string]string
		class definition.FailureClass
		fact  string
	}{
		{"denied", map[string]string{"interruptionReason": reason, "blockingFact": workflow.BlockingHostPermissionDenied}, definition.FailureUserActionRequired, workflow.BlockingHostPermissionDenied},
		{"unclassified", map[string]string{"interruptionReason": reason}, definition.FailureAgentRecoverable, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw, _ := json.Marshal(test.raw)
			if err := submissionError(input, raw, []string{}, nil); err != nil {
				t.Fatal(err)
			}
			event, err := DecodeResultWithFacts(input, "interrupted", raw, "original-result", []string{}, nil)
			if err != nil || event.Result == nil {
				t.Fatal(err)
			}
			result := event.Result
			if result.Outcome != workflow.OutcomeRuntimeError || result.FailureClass != test.class || result.BlockingFact != test.fact || result.InterruptionReason != reason {
				t.Fatalf("interruption lost its structured cause: %+v", result)
			}
		})
	}
	for _, fact := range []string{"", "MATERIAL_CONTAMINATION", "SANDBOX"} {
		raw, _ := json.Marshal(map[string]string{"interruptionReason": reason, "blockingFact": fact})
		if _, err := DecodeResultWithFacts(input, "invalid", raw, "original-result", []string{}, nil); err == nil {
			t.Fatal("unsupported blocking fact accepted", fact)
		}
	}
	review := semanticInput()
	review.Handler = definition.HandlerQAReview
	raw, _ := json.Marshal(map[string]string{"interruptionReason": reason, "blockingFact": workflow.BlockingHostPermissionDenied})
	if _, err := DecodeResult(review, "invalid", raw, "original-result"); err == nil {
		t.Fatal("QA case review accepted a cause outside its own closed set")
	}
}

func TestHostWorkerRoutingKeepsTheIssuedRoleAndReportedHostRefusals(t *testing.T) {
	for _, handler := range []string{definition.HandlerGate, definition.HandlerReviewWorker, definition.HandlerDevelopmentBatch} {
		t.Run(handler, func(t *testing.T) {
			input := roleMaterialInput(handler, qa.ReviewBlackbox)
			material := Material{Input: input, Prompt: "Original signed duty"}
			stored, err := MarshalMaterial(material)
			if err != nil {
				t.Fatal(err)
			}
			reopened, err := DecodeMaterial(stored, definition.Digest(stored))
			if err != nil || reopened.Prompt != material.Prompt || reopened.ExecutionPrompt("tools") != material.ExecutionPrompt("tools") {
				t.Fatal("the original material or execution guidance changed on reopen", err)
			}
			managed := handler != definition.HandlerDevelopmentBatch
			prompt := reopened.ExecutionPrompt("tools")
			if strings.Contains(prompt, "worker operation=workspace") != managed {
				t.Fatal("host launch lost the issued role's tool boundary", prompt)
			}
			refusal := ManagedToolRefusal(handler)
			for _, hint := range []string{"action=context", "checkResults", "toolCalls", "nativeCalls", "entry", "record", "current candidate", "independent QA"} {
				if strings.Contains(prompt, hint) != (handler == definition.HandlerGate) || strings.Contains(refusal, hint) != (handler == definition.HandlerGate) {
					t.Fatal("gate guidance differs from the role's evidence access", hint, prompt, refusal)
				}
			}
			for _, reason := range []string{"exec_command: " + refusal, "worker operation=workspace: CreateFile: Access is denied."} {
				raw, _ := json.Marshal(Interruption{InterruptionReason: reason, BlockingFact: workflow.BlockingHostPermissionDenied})
				err := submissionError(input, raw, []string{}, nil)
				event, decodeErr := DecodeResultWithFacts(reopened.Input, "interrupted", raw, "original-result", nil, nil)
				if err != nil || decodeErr != nil || event.Result == nil || event.Result.FailureClass != definition.FailureUserActionRequired || event.Result.BlockingFact != workflow.BlockingHostPermissionDenied || event.Result.InterruptionReason != reason {
					t.Fatal("a reported host refusal was not kept with its exact original evidence", err, decodeErr, event.Result)
				}
			}
		})
	}
}

func TestInterruptionFormatsPublishTheDutyBlockingFacts(t *testing.T) {
	review := semanticInput()
	review.Handler = definition.HandlerQAReview
	designFacts := []string{"MATERIAL_CONTAMINATION", "MISSING_CONFIRMED_DECISION", workflow.BlockingHostPermissionDenied}
	commands := semanticInput()
	commands.Validation.CommandCases = []string{"new"}
	for _, test := range []struct {
		input workflow.WorkerInput
		facts []string
	}{
		{hostPermissionDevelopmentInput(), hostBlockingFacts},
		{review, qaReviewBlockingFacts},
		{semanticInput(), designFacts},
		{commands, hostBlockingFacts},
	} {
		published := publishedFields(t, test.input)
		if published["interruptionReason"] == nil {
			t.Fatal("format lacks the interruption reason", test.input.Handler)
		}
		fact := published["blockingFact"].(map[string]any)
		if !slices.Equal(fact["enum"].([]string), test.facts) {
			t.Fatalf("%s interruption published the wrong blocking facts: %+v", test.input.Handler, fact)
		}
		description := fact["description"].(string)
		if slices.Contains(test.facts, workflow.BlockingHostPermissionDenied) && (!strings.Contains(description, "sandbox") || !strings.Contains(description, "verbatim") || !strings.Contains(description, "Do not retry")) {
			t.Fatal("host permission fact lacks its usage contract", description)
		}
	}
}
