package workflow

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/host"
	"formal-gates/internal/requirement"
	"formal-gates/internal/settings"
)

// boundLibrary serves one named configuration and records each requested name.
type boundLibrary struct {
	name  string
	value settings.Configuration
	err   error
	reads []string
}

func (l *boundLibrary) read(name string) (settings.Configuration, error) {
	l.reads = append(l.reads, name)
	if l.err != nil {
		return settings.Configuration{}, l.err
	}
	if name != l.name {
		return settings.Configuration{}, &ConfigurationUnavailable{Reason: "bound configuration " + name + " does not exist"}
	}
	return settings.CloneConfiguration(l.value), nil
}

// bindLibrary records the initial applied value of the built-in default name.
func bindLibrary(t *testing.T, e *fixtureEngine, value settings.Configuration) *boundLibrary {
	t.Helper()
	library := &boundLibrary{name: settings.DefaultConfigurationName, value: value}
	e.configurationReader = library.read
	reconcile(t, e)
	return library
}

func reconcile(t *testing.T, e *fixtureEngine) {
	t.Helper()
	// Keep dispatch capacity closed while exercising production configuration application.
	local, rules := *e, *e.Engine
	rules.cfg.Capacity = 0
	local.Engine = &rules
	local.connect()
	if _, _, err := local.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
}

func executionLibrary(node string, choice ExecutionChoice) settings.Configuration {
	return settings.Configuration{QAModes: []string{}, Execution: map[string]ExecutionChoice{node: choice}}
}

func readyReviewEngine(t *testing.T) (*fixtureEngine, string) {
	t.Helper()
	e, dir := selectedReviewEngine(t, nil)
	snapshot := e.LoadMustSucceed(t)
	snapshot.State.Validation = &Validation{RequirementRevision: snapshot.State.RequirementRevision(), Generation: snapshot.State.requirementGeneration(), Document: requirement.FrozenRequirementProjection{Content: "confirmed requirement"}}
	if _, err := e.seedState(snapshot.State, snapshot.Revision, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	return e, dir
}

func TestRunCreationWritesConfigurationAndLimitHistory(t *testing.T) {
	e, dir := readyReviewEngine(t)
	before := stateBytesOf(t, dir)
	state := e.LoadMustSucceed(t).State
	if len(state.AppliedConfigurations) != 1 || state.ConfigurationName() != settings.DefaultConfigurationName {
		t.Fatal("a run was created without its initial configuration history")
	}
	entry := state.AppliedConfigurations[0]
	if entry.Revision != 1 || entry.Preview == nil || entry.Effect == nil || entry.Effect.AppliedRevision != 1 || entry.Changed != nil {
		t.Fatal("initial configuration facts were not recorded at creation", entry)
	}
	for _, series := range []review.Series{state.ReviewSeries.ProductReview, state.ReviewSeries.StartReadiness} {
		if !reflect.DeepEqual(series.LimitHistory, []review.LimitInterval{{Value: settings.DefaultRoundLimit, Revision: 1}}) {
			t.Fatal("initial round limit history was not recorded at creation", series.LimitHistory)
		}
	}
	if !slices.Equal(before, stateBytesOf(t, dir)) || len(state.Decisions) != 0 {
		t.Fatal("loading backfilled run facts or fabricated a user decision")
	}
}

func TestLibraryExecutionRebindsOnlyUnclaimedDispatch(t *testing.T) {
	t.Parallel()
	for _, claimed := range []bool{false, true} {
		t.Run(map[bool]string{false: "unclaimed", true: "claimed"}[claimed], func(t *testing.T) {
			e, dir := readyReviewEngine(t)
			library := bindLibrary(t, e, settings.Configuration{QAModes: []string{}})
			action := issueReady(t, e)[0]
			before := e.LoadMustSucceed(t).State
			pending := before.PendingActions()[action]
			original := before.ActiveAttempts()[pending.Task]
			if claimed {
				if _, err := e.Submit(executionUnknownEvent(t, e, "claim-selection", action, "owned-job"), fixtureObservation{}); err != nil {
					t.Fatal(err)
				}
			}
			saved := ExecutionChoice{Provider: host.Claude, Model: "chosen-native-model", ReasoningEffort: "high", Options: map[string]string{"context": "4242", "speed": "fast"}}
			library.value = executionLibrary("product-review", saved)
			if _, _, err := e.Drive(fixtureObservation{}); err != nil {
				t.Fatal(err)
			}
			after := e.LoadMustSucceed(t).State
			want := saved
			if claimed {
				want = before.executionChoice(original.Bindings)
			}
			if got, ok := after.ActionExecutionChoice(action); !ok || !got.Equal(want) {
				t.Fatalf("execution binding = %+v/%t, want %+v", got, ok, want)
			}
			if !after.EffectiveExecutionChoice("product-review").Equal(saved) || after.PendingActions()[action] != pending || after.ActiveAttempts()[pending.Task].ID != original.ID || after.ActiveAttempts()[pending.Task].BusinessFailures != original.BusinessFailures || after.RunProvider != before.RunProvider || !reflect.DeepEqual(after.FlowSelection, before.FlowSelection) {
				t.Fatal("library value changed execution identity, policy, controller or flow selection")
			}
			if input, ok := after.WorkerInput(action, e.cfg.Definition); !ok || !input.Execution.Equal(want) || input.Provider != want.Provider {
				t.Fatal("native material did not project its action's execution choice", input)
			}
			history := after.AppliedConfigurations
			if len(history) != 2 || !slices.Equal(history[1].Changed, []string{"execution.product-review"}) || !reflect.DeepEqual(history[1].Configuration, library.value) {
				t.Fatalf("applied history = %+v", history)
			}
			reopened, err := e.reopen(mustStore(t, dir))
			if err != nil {
				t.Fatal(err)
			}
			recovered := reopened.LoadMustSucceed(t).State
			if got, _ := recovered.ActionExecutionChoice(action); !got.Equal(want) || !recovered.EffectiveExecutionChoice("product-review").Equal(saved) {
				t.Fatal("restart changed original or future execution choice")
			}
		})
	}
}

func TestUnclaimedExecutionParentFollowsTheSelectedProvider(t *testing.T) {
	e, _ := readyReviewEngine(t)
	library := bindLibrary(t, e, executionLibrary("product-review", ExecutionChoice{Provider: host.Codex}))
	action := issueReady(t, e)[0]
	ref, _, err := e.ReserveExecution(action, "codex-parent", fixtureObservation{})
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []struct{ provider, parent string }{
		{host.Codex, "codex-parent"},
		{host.Claude, ""},
	} {
		library.value = executionLibrary("product-review", ExecutionChoice{Provider: change.provider, Model: "selected-model", ReasoningEffort: "low"})
		reconcile(t, e)
		attempt, reserved, err := e.LoadMustSucceed(t).State.Execution(ref)
		if err != nil || attempt.Bindings.Responsibility != change.provider || reserved.Parent != change.parent || reserved.ClaimRevision != 0 {
			t.Fatalf("selection for %s left parent %q, want %q on the same reservation: %v", change.provider, reserved.Parent, change.parent, err)
		}
	}
}

func TestSavedLibraryValueReachesNextDispatch(t *testing.T) {
	t.Parallel()
	e, _ := readyReviewEngine(t)
	library := bindLibrary(t, e, settings.Configuration{QAModes: []string{}})
	revision := e.LoadMustSucceed(t).Revision
	if _, _, err := e.Plan(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	if e.LoadMustSucceed(t).Revision != revision {
		t.Fatal("a read-only plan wrote the library value")
	}
	saved := ExecutionChoice{Provider: host.Claude, Model: "saved-model", ReasoningEffort: "low"}
	library.value = executionLibrary("product-review", saved)
	if _, _, err := e.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	state := e.LoadMustSucceed(t).State
	if len(state.PendingActions()) != 1 {
		t.Fatal("drive did not issue the next dispatch", state.PendingActions())
	}
	for _, pending := range state.PendingActions() {
		bindings := state.ActiveAttempts()[pending.Task].Bindings
		if bindings.Responsibility != saved.Provider || *bindings.Model != saved.Model || *bindings.ReasoningEffort != saved.ReasoningEffort {
			t.Fatal("dispatch record does not carry the saved library value", bindings)
		}
	}
	settled := e.LoadMustSucceed(t).Revision
	if _, _, err := e.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	if e.LoadMustSucceed(t).Revision != settled || len(e.LoadMustSucceed(t).State.AppliedConfigurations) != 2 {
		t.Fatal("an unchanged library produced a commit or history entry")
	}
}

func TestInitialSnapshotAndFieldLevelHistory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cd := compiledCanonicalWorkflow(t)
	initial := settings.Configuration{QAModes: []string{"blackbox"}, Execution: map[string]ExecutionChoice{"development": {Model: "dev-model"}}}
	library := &boundLibrary{name: "甲", value: initial}
	effective := &settings.Effective{ConfigurationName: "甲", Configuration: initial, ConfigurationSource: "/project/.gates/config.json"}
	e, err := newFixtureEngine(mustStore(t, dir), Config{Settings: effective, Definition: cd, Registry: definition.WorkflowRegistry(), Capacity: 4})
	if err != nil {
		t.Fatal(err)
	}
	e.configurationReader = library.read
	view, err := NewPlanningState(definition.Version, PhaseIntakeRegistered)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.InitWithMetadata(view, testProvider, fixtureObservation{}, "bound-run", reviewConfirmation(), "", "", nil); err != nil {
		t.Fatal(err)
	}
	state := e.LoadMustSucceed(t).State
	if len(state.AppliedConfigurations) != 1 || state.AppliedConfigurations[0].Revision != 1 || state.AppliedConfigurations[0].Changed != nil || !reflect.DeepEqual(state.AppliedConfigurations[0].Configuration, initial) {
		t.Fatalf("initial applied snapshot = %+v", state.AppliedConfigurations)
	}
	if state.ConfigurationName() != "甲" || !reflect.DeepEqual(state.Settings.Configuration, settings.Configuration{}) || state.Settings.ConfigurationSource != "" {
		t.Fatal("run kept a frozen configuration beside its binding", state.Settings)
	}
	gates := []string{"security"}
	library.value = settings.Configuration{
		FlowSelection: &settings.FlowSelection{Disabled: []string{"repair"}},
		QAModes:       []string{"blackbox", "whitebox"},
		Gates:         &gates,
		Execution:     map[string]ExecutionChoice{"development": {Model: "dev-model"}, "qa-whitebox": {Provider: host.Claude}},
	}
	if _, err := e.RecordIntakeReceipt(IntakeReceipt{Confirmation: *reviewConfirmation(), IntakeDigest: "sha256:intake"}, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	state = e.LoadMustSucceed(t).State
	latest := state.AppliedConfigurations[len(state.AppliedConfigurations)-1]
	want := []string{"execution.qa-whitebox", "flowSelection", "gates", "qaModes"}
	if len(state.AppliedConfigurations) != 2 || !slices.Equal(latest.Changed, want) || !reflect.DeepEqual(latest.Configuration, library.value) || latest.Revision != e.LoadMustSucceed(t).Revision {
		t.Fatalf("field-level history = %+v, want changed %v", latest, want)
	}
	if !slices.Equal(library.reads[len(library.reads)-1:], []string{"甲"}) {
		t.Fatal("reconciliation did not read the bound name", library.reads)
	}
}

func TestUnavailableConfigurationHoldsNewDispatchUntilResolved(t *testing.T) {
	t.Parallel()
	e, _ := readyReviewEngine(t)
	library := bindLibrary(t, e, settings.Configuration{QAModes: []string{}})
	assertHeld := func(detail string) {
		t.Helper()
		revision := e.LoadMustSucceed(t).Revision
		for _, plan := range []func() (*Plan, uint64, error){func() (*Plan, uint64, error) { return e.Plan(fixtureObservation{}) }, func() (*Plan, uint64, error) { return e.Drive(fixtureObservation{}) }} {
			got, _, err := plan()
			if err != nil || got.Next.Kind != KindWait || got.Next.Wait.Reason != WaitConfigurationUnavailable || got.Next.Wait.Detail != detail {
				t.Fatalf("unavailable configuration plan = %+v %v", got, err)
			}
		}
		if state := e.LoadMustSucceed(t); state.Revision != revision || len(state.State.PendingActions()) != 0 {
			t.Fatal("an unavailable configuration issued work or persisted a stop")
		}
	}
	library.err = &ConfigurationUnavailable{Reason: "config.json: expected a JSON object"}
	assertHeld("config.json: expected a JSON object")
	library.err, library.name = nil, "renamed"
	assertHeld("bound configuration 默认 does not exist")

	library.name, library.err = settings.DefaultConfigurationName, errors.New("config.json: file is being replaced")
	library.value = executionLibrary("product-review", ExecutionChoice{Provider: host.Claude, Model: "unread-model"})
	plan, _, err := e.Plan(fixtureObservation{})
	if err != nil || plan.Next.Kind != KindReady {
		t.Fatal("a transient read stopped dispatch", plan, err)
	}
	reconcile(t, e)
	if state := e.LoadMustSucceed(t).State; len(state.AppliedConfigurations) != 1 || !state.EffectiveExecutionChoice("product-review").Equal(ExecutionChoice{Provider: testProvider}) {
		t.Fatal("a transient read replaced the applied value", state.AppliedConfigurations)
	}

	library.err = nil
	library.value = executionLibrary("product-review", ExecutionChoice{Provider: host.Claude, Model: "restored-model"})
	if _, _, err := e.Drive(fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	state := e.LoadMustSucceed(t).State
	if len(state.PendingActions()) != 1 {
		t.Fatal("resolved configuration did not resume dispatch")
	}
	for id := range state.PendingActions() {
		if got, _ := state.ActionExecutionChoice(id); got.Model != "restored-model" {
			t.Fatal("resumed dispatch did not use the restored value", got)
		}
	}
}

func TestMergeQAExecutionFollowsSelectedQAModes(t *testing.T) {
	t.Parallel()
	black := ExecutionChoice{Provider: host.Codex, Model: "black-model", ReasoningEffort: "medium"}
	white := ExecutionChoice{Provider: host.Claude, Model: "white-model"}
	cd := compiledCanonicalWorkflow(t)
	for _, sample := range []struct {
		modes []string
		want  ExecutionChoice
	}{{[]string{"whitebox"}, white}, {[]string{"blackbox", "whitebox"}, white}, {[]string{"blackbox"}, black}} {
		state := &State{RunProvider: host.Codex, SliceChild: &SliceChildBinding{MasterRunID: "master", SliceID: "core"}, SelectedGates: []string{settings.MergeQAID}, Validation: &Validation{Generation: 1}}
		state.AppliedConfigurations = []AppliedConfiguration{{Configuration: settings.Configuration{QAModes: sample.modes, Execution: map[string]ExecutionChoice{"qa-blackbox": black, "qa-whitebox": white}}}}
		task := pipelineTask(cd, "engine.qa.design.v6", state.nextDesignScope(qa.ReviewMerge, cd))
		if node := state.ExecutionNode(task, cd); !state.EffectiveExecutionChoice(node).Equal(sample.want) {
			t.Fatalf("merge QA with modes %v used %q %+v", sample.modes, node, state.EffectiveExecutionChoice(node))
		}
	}
	if (&State{}).ExecutionNode(TaskKey{}, cd) != "" {
		t.Fatal("unknown task invented a major node")
	}
}

func TestUnclaimedExecutionBindingsPreserveFieldPresence(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, fields string
		want         ExecutionChoice
	}{
		{"omitted", `{}`, ExecutionChoice{Provider: host.Claude, Model: "gpt-6.1-sol", ReasoningEffort: "high"}},
		{"omitted-model", `{"reasoningEffort":"off"}`, ExecutionChoice{Provider: host.Claude, Model: "gpt-6.1-sol", ReasoningEffort: "off"}},
		{"omitted-effort", `{"model":"original-model"}`, ExecutionChoice{Provider: host.Claude, Model: "original-model", ReasoningEffort: "high"}},
		{"native-defaults", `{"model":"","reasoningEffort":""}`, ExecutionChoice{Provider: host.Claude}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var bindings AttemptBindings
			if err := json.Unmarshal([]byte(test.fields), &bindings); err != nil {
				t.Fatal(err)
			}
			s := richState(t)
			s.Settings = &settings.Effective{Values: settings.Values{Model: "gpt-6.1-sol", ReasoningEffort: "high"}}
			s.AppliedConfigurations = []AppliedConfiguration{{Configuration: executionLibrary("product-review", ExecutionChoice{Provider: host.Codex, Model: "future-model", ReasoningEffort: "low"})}}
			pending := s.PendingActions()[reviewAction]
			bindings.Task, bindings.Responsibility = pending.Task, host.Claude
			attempt := s.ActiveAttempts()[pending.Task]
			attempt.Bindings = bindings
			attempt.Choice, attempt.Executions = nil, nil
			s.setAttemptFixture(pending.Task, attempt, false)
			body, err := json.Marshal(s)
			if err != nil {
				t.Fatal(err)
			}
			var recovered State
			if err := json.Unmarshal(body, &recovered); err != nil {
				t.Fatal(err)
			}
			if got, ok := recovered.ActionExecutionChoice(reviewAction); !ok || !got.Equal(test.want) {
				t.Fatal("original binding lost frozen value or explicit omission", got, ok, test.want)
			}
			if !bindings.Equal(recovered.ActiveAttempts()[pending.Task].Bindings) {
				t.Fatal("equal binding values changed identity across serialization")
			}
		})
	}
	empty := ""
	if (AttemptBindings{}).Equal(AttemptBindings{Model: &empty}) || (AttemptBindings{}).Equal(AttemptBindings{ReasoningEffort: &empty}) || (AttemptBindings{Model: &empty}).Equal(AttemptBindings{Model: &empty, ReasoningEffort: &empty}) {
		t.Fatal("field presence was discarded from binding identity")
	}
	if got := (&State{RunProvider: host.Codex}).executionChoice(AttemptBindings{Responsibility: host.Claude}); !got.Equal(ExecutionChoice{Provider: host.Claude}) {
		t.Fatal("missing fields invented a model or effort", got)
	}
}

func TestPlatformSelectionPreservesNativeOmissionAfterRestart(t *testing.T) {
	t.Parallel()
	e, dir := readyReviewEngine(t)
	snapshot := e.LoadMustSucceed(t)
	snapshot.State.Settings = &settings.Effective{ConfigurationName: settings.DefaultConfigurationName, Values: settings.Values{Model: "gpt-6.1-sol", ReasoningEffort: "high"}}
	if _, err := e.seedState(snapshot.State, snapshot.Revision, fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	library := bindLibrary(t, e, settings.Configuration{QAModes: []string{}})
	action := issueReady(t, e)[0]
	library.value = executionLibrary("product-review", ExecutionChoice{Provider: host.Claude})
	reconcile(t, e)
	reopened, err := e.reopen(mustStore(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	s := reopened.LoadMustSucceed(t).State
	bindings := s.ActiveAttempts()[s.PendingActions()[action].Task].Bindings
	if bindings.Model == nil || bindings.ReasoningEffort == nil || *bindings.Model != "" || *bindings.ReasoningEffort != "" {
		t.Fatal("platform-only selection did not persist explicit native omission", bindings)
	}
	if input, ok := s.WorkerInput(action, e.cfg.Definition); !ok || !input.Execution.Equal(ExecutionChoice{Provider: host.Claude}) {
		t.Fatal("restart substituted run settings for native defaults", input.Execution, ok)
	}
}

func TestLibraryExecutionPreservesParallelAndAuxiliaryResponsibilities(t *testing.T) {
	t.Parallel()
	e, before, issued := parallelValidationInputState(t)
	library := bindLibrary(t, e, settings.Configuration{QAModes: []string{"blackbox", "whitebox"}})
	saved := ExecutionChoice{Provider: host.Claude, Model: "qa-model", ReasoningEffort: "off", Options: map[string]string{"context": "65536", "speed": "normal"}}
	library.value = settings.Configuration{QAModes: []string{"blackbox", "whitebox"}, Execution: map[string]ExecutionChoice{"qa-blackbox": saved}}
	reconcile(t, e)
	after := e.LoadMustSucceed(t).State
	qa, other := 0, 0
	for _, action := range issued {
		original, _ := before.ActionExecutionChoice(action.ActionID)
		want := original
		if after.ExecutionNode(action.Task, e.cfg.Definition) == "qa-blackbox" {
			want = saved
			qa++
		} else {
			other++
		}
		input, ok := after.WorkerInput(action.ActionID, e.cfg.Definition)
		if !ok || !input.Execution.Equal(want) {
			t.Fatal("parallel responsibility used another stage's choice", action.Task, input.Execution, want)
		}
	}
	if qa == 0 || other == 0 {
		t.Fatal("fixture did not exercise independent parallel responsibilities")
	}
	for handler, want := range map[string]string{"engine.merge.resolve.v3": "", "engine.validation.observation.v3": "judgement"} {
		task := pipelineTask(e.cfg.Definition, handler, "auxiliary")
		if node := after.ExecutionNode(task, e.cfg.Definition); node != want || !after.EffectiveExecutionChoice(node).Equal(before.EffectiveExecutionChoice("")) {
			t.Fatal("auxiliary worker changed its node or followed another node's choice", handler, node)
		}
	}
}

func TestMixedProviderEvidenceUsesOriginalExecution(t *testing.T) {
	t.Parallel()
	e, _, issued := parallelValidationInputState(t)
	library := bindLibrary(t, e, settings.Configuration{QAModes: []string{"blackbox", "whitebox"}})
	library.value = settings.Configuration{QAModes: []string{"blackbox", "whitebox"}, Execution: map[string]ExecutionChoice{"qa-blackbox": {Provider: host.Claude, Model: "qa-model"}}}
	reconcile(t, e)
	var action string
	for _, item := range issued {
		if e.LoadMustSucceed(t).State.ExecutionNode(item.Task, e.cfg.Definition) == "qa-blackbox" {
			action = item.ActionID
			break
		}
	}
	wrong, err := fixtureExecutionObservation(t, e, "wrong-platform", action, testProvider, "shared-session", "SPAWNED")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(wrong, fixtureObservation{}); err == nil || rejectionCode(t, err) != CodeProviderMismatch {
		t.Fatal("controller provider was accepted as this worker's provider", err)
	}

	spawn, err := fixtureExecutionObservation(t, e, "actual-worker", action, host.Claude, "shared-session", "SPAWNED")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(spawn, fixtureObservation{}); err != nil {
		t.Fatal("native worker provider did not bind", err)
	}
	before := e.LoadMustSucceed(t)
	foreignEnd := *spawn.Execution
	foreignEnd.Kind, foreignEnd.Cause, foreignEnd.EventID = ExecutionEnded, ExecutionCompleted, "wrong-platform-end"
	foreignEnd.Reference.Provider = testProvider
	event, err := NewExecutionObservationEvent(foreignEnd)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.Submit(event, fixtureObservation{}); err == nil || rejectionCode(t, err) != CodeProviderMismatch {
		t.Fatal("controller ended the worker's execution", err)
	}
	if after := e.LoadMustSucceed(t); !reflect.DeepEqual(before, after) {
		t.Fatal("another provider's ending changed the original execution")
	}
	s := e.LoadMustSucceed(t).State
	attempt, execution, err := s.Execution(spawn.Execution.Ref)
	if err != nil || execution.Reference.Provider != host.Claude || execution.Termination() != nil || len(attempt.Executions) != 1 {
		t.Fatal("native registration lost its original provider or execution", execution, err)
	}
	e = e.observing(fixtureObservation{Costs: map[CostSourceRef]ResolvedCostSource{{Execution: spawn.Execution.Ref, RunID: s.RunID, ActionID: action, Provider: host.Claude, Correlation: "shared-session"}: {State: CostSourceReady, Usage: TokenUsage{OutputTokens: 7}}}})
	if e.dispatchCostHeld(s, action) || s.Cost == nil || s.Cost.OutputTokens != 7 {
		t.Fatal("original worker usage did not settle", s.Cost)
	}
	wrongResult, _ := NewInvalidWorkerResultEvent("wrong-result-platform", action, testProvider, "output", "invalid native output")
	wrongResult.Result.Execution = spawn.Execution.Ref
	if _, err := e.Submit(wrongResult, fixtureObservation{}); err == nil || rejectionCode(t, err) != CodeProviderMismatch {
		t.Fatal("worker result used a different platform", err)
	}
}

func TestReplacementWorkerKeepsOriginalChoiceAndExactStop(t *testing.T) {
	t.Parallel()
	e, s, pending := unfinishedDevelopmentState(t, "engine.development.batch.v6")
	s.ReconciledEffects = map[string]ReconciledEffect{}
	choice := ExecutionChoice{Provider: host.Claude, Model: "original-model", ReasoningEffort: "high"}
	attempt := s.ActiveAttempts()[pending.Task]
	attempt.Bindings = AttemptBindings{Task: pending.Task, Responsibility: choice.Provider, Model: &choice.Model, ReasoningEffort: &choice.ReasoningEffort}
	attempt.Choice = &choice
	s.storeAttempt(attempt, false)
	original, _ := s.ExecutionRef(pending.Task)
	finishExecutionFixture(t, s, original, ExecutionInterrupted)
	if err := e.advanceExecutions(s, 3, Observation{}); err != nil {
		t.Fatal(err)
	}
	current := appendExecution(t, s, pending.Task, "replacement")
	started := executionFact(current, ExecutionStarted, "")
	started.Reference.Provider = choice.Provider
	acceptExecutionFact(t, e, s, started)
	s.AppliedConfigurations = append(s.AppliedConfigurations, AppliedConfiguration{Revision: 4, Configuration: executionLibrary("development", ExecutionChoice{Provider: host.Codex, Model: "future-model"})})
	input, err := s.WorkerExecutionIdentity(current, e.cfg.Definition)
	if err != nil || !input.Execution.Equal(choice) {
		t.Fatal("replacement lost its original execution selection", input.Execution, err)
	}
	if _, err := s.WorkerExecutionIdentity(original, e.cfg.Definition); err == nil {
		t.Fatal("historical stopped execution retained write qualification")
	}
	if _, err := e.stopControlledWorkers(s, "stop-original", "Stop ", 5, true); err != nil {
		t.Fatal(err)
	}
	if s.PendingActions()[pending.ActionID] != pending || s.ObsoleteActions[pending.ActionID].ActionID != "" {
		t.Fatal("historical stop retired the current replacement")
	}
	var stop HostActionIntent
	for _, intent := range s.PendingHostActions {
		if intent.Terminate != nil && intent.Terminate.Execution == current {
			stop = intent
		}
	}
	if stop.ActionID == "" {
		t.Fatal("control did not name the exact replacement")
	}
	if err := s.checkHostActionProvider(stop.ActionID, s.RunProvider); err == nil {
		t.Fatal("stop accepted the controller as the original executor")
	}
	ack := started
	ack.Kind, ack.EventID, ack.ControlRequestID = ExecutionStopAccepted, "stop-accepted", stop.ActionID
	acceptExecutionFact(t, e, s, ack)
	if _, err := e.stopControlledWorkers(s, "stop-original", "Stop ", 6, true); err != nil {
		t.Fatal(err)
	}
	if s.PendingActions()[pending.ActionID] != pending {
		t.Fatal("stop acceptance released the native writer before its termination")
	}
	ended := started
	ended.Kind, ended.EventID, ended.Cause = ExecutionEnded, "stop-ended", ExecutionCancelled
	wrong := ended
	wrong.Reference.Provider = host.Codex
	event, err := NewExecutionObservationEvent(wrong)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := e.admitExecutionObservation(event, s, 7, time.Unix(1, 0)); err == nil {
		t.Fatal("another provider's termination stopped this execution")
	}
	acceptExecutionFact(t, e, s, ended)
	if _, err := e.stopControlledWorkers(s, "stop-original", "Stop ", 8, true); err != nil {
		t.Fatal(err)
	}
	retired, _, err := s.Execution(current)
	if got, ok := s.ActionExecutionChoice(pending.ActionID); err != nil || !ok || !got.Equal(choice) || retired.Choice == nil || !retired.Choice.Equal(choice) {
		t.Fatal("retirement changed the original execution selection", got, ok, err)
	}
}

func TestQALibraryExecutionRefreshesOnlyUnclaimedGroup(t *testing.T) {
	t.Parallel()
	e, before, issued := parallelValidationInputState(t)
	var claimed string
	for _, action := range issued {
		if before.validationMode(action.Task) == qa.ReviewBlackbox {
			claimed = action.ActionID
		}
	}
	if claimed == "" {
		t.Fatal("fixture did not issue real blackbox work")
	}
	library := bindLibrary(t, e, settings.Configuration{QAModes: []string{"blackbox", "whitebox"}})
	if _, err := e.Submit(executionUnknownEvent(t, e, "claim-group", claimed, "original-owner"), fixtureObservation{}); err != nil {
		t.Fatal(err)
	}
	black := ExecutionChoice{Provider: host.Claude, Model: "black-model", ReasoningEffort: "off"}
	white := ExecutionChoice{Provider: host.Codex, Model: "white-model", ReasoningEffort: "high"}
	library.value = settings.Configuration{QAModes: []string{"blackbox", "whitebox"}, Execution: map[string]ExecutionChoice{"qa-blackbox": black, "qa-whitebox": white}}
	reconcile(t, e)
	after := e.LoadMustSucceed(t).State
	whiteCount := 0
	for _, action := range issued {
		want, _ := before.ActionExecutionChoice(action.ActionID)
		if before.validationMode(action.Task) == qa.ReviewWhitebox {
			want = white
			whiteCount++
		}
		if got, ok := after.ActionExecutionChoice(action.ActionID); !ok || !got.Equal(want) {
			t.Fatal("group value changed another group or native-owned call", action.Task, got, want)
		}
	}
	if whiteCount == 0 || !after.EffectiveExecutionChoice("qa-blackbox").Equal(black) || !after.EffectiveExecutionChoice("qa-whitebox").Equal(white) {
		t.Fatal("QA group values were not independent")
	}
	entry := ConfirmedRevision{StateRevision: 100, Revision: "revised-requirement"}
	for _, action := range issued {
		entry.WorkDecisions = append(entry.WorkDecisions, RequirementWorkDecision{Work: RequirementWork{Task: action.Task}, Disposition: RequirementWorkRedo})
	}
	after.RequirementRevisions = append(after.RequirementRevisions, entry)
	for index, action := range issued {
		if got, want := after.ExecutionNode(replacementWorkTask(entry, index), e.cfg.Definition), before.ExecutionNode(action.Task, e.cfg.Definition); got != want {
			t.Fatal("authorized replacement lost its source QA group", got, want)
		}
	}
}

func TestConfigurationExecutionInheritsOnlyTheSelectedPlatformDefaults(t *testing.T) {
	t.Parallel()
	for _, sample := range []struct {
		name       string
		configured ExecutionChoice
		want       ExecutionChoice
	}{
		{"run-defaults", ExecutionChoice{}, ExecutionChoice{Provider: host.Codex, Model: "run-model", ReasoningEffort: "high"}},
		{"same-platform", ExecutionChoice{Provider: host.Codex}, ExecutionChoice{Provider: host.Codex, Model: "run-model", ReasoningEffort: "high"}},
		{"inherited-platform", ExecutionChoice{Model: "node-model"}, ExecutionChoice{Provider: host.Codex, Model: "node-model", ReasoningEffort: "high"}},
		{"different-platform", ExecutionChoice{Provider: host.Claude}, ExecutionChoice{Provider: host.Claude}},
		{"different-model", ExecutionChoice{Provider: host.Claude, Model: "node-model"}, ExecutionChoice{Provider: host.Claude, Model: "node-model"}},
		{"different-effort", ExecutionChoice{Provider: host.Claude, ReasoningEffort: "low"}, ExecutionChoice{Provider: host.Claude, ReasoningEffort: "low"}},
	} {
		t.Run(sample.name, func(t *testing.T) {
			state := State{RunProvider: host.Codex, Settings: &settings.Effective{Values: settings.Values{Model: "run-model", ReasoningEffort: "high"}}, AppliedConfigurations: []AppliedConfiguration{{Configuration: executionLibrary("qa-blackbox", sample.configured)}}}
			body, err := json.Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			var recovered State
			if err := json.Unmarshal(body, &recovered); err != nil {
				t.Fatal(err)
			}
			if got := recovered.EffectiveExecutionChoice("qa-blackbox"); !got.Equal(sample.want) {
				t.Fatalf("configuration choice = %+v, want %+v", got, sample.want)
			}
		})
	}
}
