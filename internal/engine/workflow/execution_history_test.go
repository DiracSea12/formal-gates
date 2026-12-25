package workflow

import (
	"testing"

	"formal-gates/internal/engine/review"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestCompletedCallPreservesIssuedExecutionChoice(t *testing.T) {
	explicit := ExecutionChoice{Provider: host.Claude, Model: "issued-model", ReasoningEffort: "high", Options: map[string]string{"service_tier": "fast", "model_context_window": "12345"}}
	other := ExecutionChoice{Provider: host.Codex, Model: "other-model", ReasoningEffort: "low", Options: map[string]string{"service_tier": "default", "model_context_window": "54321"}}
	for _, test := range []struct {
		name    string
		issued  ExecutionChoice
		changed ExecutionChoice
		claim   string
		want    ExecutionChoice
	}{
		{"issued", explicit, explicit, "", explicit},
		{"native-defaults", ExecutionChoice{Provider: host.Claude}, ExecutionChoice{Provider: host.Claude}, "", ExecutionChoice{Provider: host.Claude}},
		{"model-only", ExecutionChoice{Provider: host.Claude, Model: "issued-model"}, ExecutionChoice{Provider: host.Claude, Model: "issued-model"}, "", ExecutionChoice{Provider: host.Claude, Model: "issued-model"}},
		{"effort-only", ExecutionChoice{Provider: host.Claude, ReasoningEffort: "high"}, ExecutionChoice{Provider: host.Claude, ReasoningEffort: "high"}, "", ExecutionChoice{Provider: host.Claude, ReasoningEffort: "high"}},
		{"unclaimed", other, explicit, "", explicit},
		{"receipted", explicit, other, "receipt", explicit},
		{"claimed-before-receipt", explicit, other, "native", explicit},
	} {
		t.Run(test.name, func(t *testing.T) {
			e, dir := readyReviewEngine(t)
			snapshot := e.LoadMustSucceed(t)
			snapshot.State.Settings = &settings.Effective{ConfigurationName: settings.DefaultConfigurationName, Values: settings.Values{Model: "run-model", ReasoningEffort: "run-effort"}}
			if _, err := e.seedState(snapshot.State, snapshot.Revision, fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			library := bindLibrary(t, e, executionLibrary("product-review", test.issued))
			action := issueReady(t, e)[0]
			if test.claim == "receipt" {
				receipt := executionStartedEvent(t, e, "spawn-history", action, "history-agent")
				if _, err := e.Submit(receipt, fixtureObservation{}); err != nil {
					t.Fatal(err)
				}
			}
			if test.claim == "native" {
				if _, err := e.Submit(executionUnknownEvent(t, e, "unknown-history", action, "history-agent"), fixtureObservation{}); err != nil {
					t.Fatal(err)
				}
			}
			library.value = executionLibrary("product-review", test.changed)
			if _, _, err := e.Drive(fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			reopened, err := newFixtureEngine(mustStore(t, dir), e.cfg)
			if err != nil {
				t.Fatal(err)
			}
			assertChoice := func(stage string) {
				t.Helper()
				if actual, known := reopened.LoadMustSucceed(t).State.ActionExecutionChoice(action); !known || !actual.Equal(test.want) {
					t.Fatalf("%s call lost its issued execution choice: %+v/%t, want %+v", stage, actual, known, test.want)
				}
			}
			assertChoice("recovered")
			detached, _ := reopened.LoadMustSucceed(t).State.ActionExecutionChoice(action)
			if len(detached.Options) > 0 {
				detached.Options["service_tier"] = "external-change"
				assertChoice("detached-read")
			}

			if input, ok := reopened.LoadMustSucceed(t).State.WorkerInput(action, reopened.cfg.Definition); !ok || !input.Execution.Equal(test.want) || input.Provider != test.want.Provider {
				t.Fatal("recovered worker input changed the native execution choice", input.Execution, ok)
			}
			receipt := executionStartedEvent(t, reopened, "registered-history", action, "history-agent")
			if _, err := reopened.Submit(receipt, fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			evidence := plannedReviewEvidence(review.ProductReview, action, "", "PASS", "complete", nil)
			result, err := NewReviewWorkerResultEvent("completed-model", action, test.want.Provider, "sha256:completed-model", evidence)
			if err != nil {
				t.Fatal(err)
			}
			observed := completedResultObservation(t, reopened, &result)
			observed.Costs = map[CostSourceRef]ResolvedCostSource{{Execution: result.Result.Execution, RunID: result.Result.Execution.RunID, ActionID: action, Provider: test.want.Provider, Correlation: "history-agent"}: {State: CostSourceReady, Usage: TokenUsage{OutputTokens: 7}}}
			if _, err := reopened.Submit(result, observed); err != nil {
				t.Fatal(err)
			}
			state := reopened.LoadMustSucceed(t).State
			source := state.Results[action]
			verification, judgments := fixtureIndependentReview(t, state, source)
			observation := Event{ID: "verified-history", Kind: KindOperatorObservation, Observation: &OperatorObservationPayload{Subject: action, Review: &ReviewVerificationObservation{ResultDigest: source.Digest, Verification: verification, Findings: judgments}}}
			if _, err := reopened.Submit(observation, fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			completed := reopened.LoadMustSucceed(t).State
			if completed.Results[action].Outcome != OutcomePass || completed.Cost == nil || completed.Cost.OutputTokens != 7 {
				t.Fatal("completed call lost result or original dispatch cost", completed.Cost)
			}
			attempt, execution, err := completed.Execution(result.Result.Execution)
			if err != nil || attempt.Choice == nil || !attempt.Choice.Equal(test.want) || execution.Reference.Provider != test.want.Provider {
				t.Fatal("durable execution lost the actual signed choice", attempt, execution, err)
			}
			if _, _, current := completed.workerActionTarget(action); current {
				t.Fatal("completed call still owns a live attempt")
			}
			assertChoice("completed")
			library.value = executionLibrary("product-review", other)
			reconcile(t, reopened)
			assertChoice("library-changed")
			snapshot = reopened.LoadMustSucceed(t)
			snapshot.State.retireAction(action, "", "Reset authorized by user")
			if _, err := reopened.seedState(snapshot.State, snapshot.Revision, fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			reopened, err = newFixtureEngine(mustStore(t, dir), reopened.cfg)
			if err != nil {
				t.Fatal(err)
			}
			assertChoice("retired-and-recovered")
		})
	}
}
