package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestExecutionPlatformEnumerationUsesCanonicalIdentity(t *testing.T) {
	id := strings.ToLower(t.Name())
	alias := "display-" + id
	platform := &executionSelectionPlatform{descriptor: host.Descriptor{ID: id, InstallName: alias, Aliases: []string{alias}, Installable: true}}
	platform.options = func(_, _ string, _ map[string]string, _ string) (host.SelectionCatalogue, error) {
		return host.SelectionCatalogue{Models: []host.ModelOption{{Value: "native-model"}}}, nil
	}
	if err := host.Register(platform); err != nil {
		t.Fatal(err)
	}
	root, home := t.TempDir(), t.TempDir()
	queried, err := QueryExecutionOptions(t.Context(), root, "", "", nil, workflow.ExecutionChoice{Provider: host.Codex}, ExecutionSelectionInput{Node: "product-review", Platform: alias})
	if err != nil || queried.Platform != id || !slices.Contains(queried.Platforms, id) || slices.Contains(queried.Platforms, alias) {
		t.Fatalf("enumerated execution identity = %+v %v", queried, err)
	}
	position := strconv.Itoa(slices.Index(queried.Platforms, id) + 1)
	for _, input := range []string{id, alias, position} {
		selection, err := PrepareExecutionSelection(t.Context(), root, "", "", nil, workflow.ExecutionChoice{Provider: host.Codex}, ExecutionSelectionInput{Node: "product-review", Platform: input, Model: "native-model"})
		if err != nil || selection.Choice.Provider != id {
			t.Fatalf("resolved %q = %+v %v", input, selection, err)
		}
		if _, err := settings.WriteConfiguration(root, home, "project", input, settings.Configuration{Execution: map[string]settings.ExecutionChoice{selection.Node: selection.Choice}}, false, nil); err != nil {
			t.Fatalf("save enumerated platform %q: %v", input, err)
		}
	}
}

type executionSelectionPlatform struct {
	descriptor host.Descriptor
	options    func(string, string, map[string]string, string) (host.SelectionCatalogue, error)
}

func ensureEditableConfiguration(t *testing.T, root string) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	effective, err := settings.Load(root, home)
	if err != nil {
		t.Fatal(err)
	}
	if effective.ConfigurationName != settings.DefaultConfigurationName {
		return
	}
	if _, err := settings.SaveConfiguration(root, home, "project", "验证", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(root, home, "project", "验证", nil); err != nil {
		t.Fatal(err)
	}
}

func (p *executionSelectionPlatform) HostDescriptor() *host.Descriptor {
	return &p.descriptor
}
func (p *executionSelectionPlatform) SelectionOptionsContext(_ context.Context, root, launcher, runtimeTarget string, native map[string]string, model string) (host.SelectionCatalogue, error) {
	return p.options(root, runtimeTarget, native, model)
}

func selectionPlatformFixture(t *testing.T, suffix string, defaults bool) *executionSelectionPlatform {
	t.Helper()
	id := strings.ToLower(t.Name()) + "-" + suffix
	// Fixtures model the platform whose catalogue answers depend on the model.
	p := &executionSelectionPlatform{descriptor: host.Descriptor{ID: id, InstallName: id, Installable: true, ModelScopedSelection: true}}
	p.options = func(root, runtimeTarget string, native map[string]string, model string) (host.SelectionCatalogue, error) {
		catalogue := host.SelectionCatalogue{Source: "native fixture metadata", Models: []host.ModelOption{{Value: "opaque-fast", Label: "Fast", Efforts: []string{"low", "high"}}, {Value: "opaque-careful", Label: "Careful", Efforts: []string{"medium", "high"}}}, Current: host.ModelSelection{Model: "opaque-fast"}}
		if defaults {
			catalogue.Default = host.ModelSelection{Model: "opaque-fast", Effort: "low"}
			catalogue.Models[0].DefaultEffort = "low"
			catalogue.Models[1].DefaultEffort = "high"
		}
		return catalogue, nil
	}
	if err := host.Register(p); err != nil {
		t.Fatal(err)
	}
	return p
}

// saveExecution resolves a native choice as the settings command does and saves
// it in the run's bound configuration.
func saveExecution(t *testing.T, f *Application, input ExecutionSelectionInput) workflow.ExecutionChoice {
	t.Helper()
	snap, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	native := snap.State.Settings.Values.Native
	var saved workflow.ExecutionChoice
	if _, err := settings.EditConfiguration(f.root, home, "project", snap.State.ConfigurationName(), nil, func(configuration *settings.Configuration) error {
		node, err := SelectFlowNode(definition.ExecutionNodes(), input.Node)
		if err != nil {
			return err
		}
		current := configuration.EffectiveExecutionChoice(node.ID, snap.State.EffectiveExecutionChoice(""))
		selection, err := PrepareExecutionSelection(t.Context(), f.root, f.admission.LauncherPath, f.admission.Target, native, current, input)
		if err != nil {
			return err
		}
		if configuration.Execution == nil {
			configuration.Execution = map[string]settings.ExecutionChoice{}
		}
		configuration.Execution[selection.Node], saved = selection.Choice, selection.Choice
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return saved
}

func TestExecutionOptionsReadRunNativeContextWithoutWriting(t *testing.T) {
	requireEndToEnd(t)
	f, _ := workerMaterialFacade(t)
	platform := selectionPlatformFixture(t, "defaults", true)
	t.Parallel()
	before, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	query := platform.options
	platform.options = func(root, runtimeTarget string, native map[string]string, model string) (host.SelectionCatalogue, error) {
		if root != f.root || runtimeTarget != f.admission.Target || !reflect.DeepEqual(native, before.State.Settings.Values.Native) {
			t.Fatal("selection query lost frozen native paths, runtime target or run root", root, runtimeTarget, native)
		}
		return query(root, runtimeTarget, native, model)
	}
	statePath := filepath.Join(f.stateDir, "state.json")
	original := readWorkerFile(t, statePath)
	options, err := f.QueryExecutionOptions(t.Context(), ExecutionSelectionInput{Node: "1", Platform: platform.descriptor.ID, Model: "Careful"})
	if err != nil || options.Catalogue.Models[1].DefaultEffort != "high" || options.Catalogue.Default.Effort != "low" || !bytes.Equal(original, readWorkerFile(t, statePath)) {
		t.Fatal("native option query changed state or lost selected model defaults", options, err)
	}
}

func TestExecutionQueryLeavesTheRunFreeWhileThePlatformAnswers(t *testing.T) {
	requireEndToEnd(t)
	f, _ := workerMaterialFacade(t)
	platform := selectionPlatformFixture(t, "waiting", true)
	t.Parallel()
	answer, asked := platform.options, 0
	platform.options = func(root, runtimeTarget string, native map[string]string, model string) (host.SelectionCatalogue, error) {
		asked++
		acquired := make(chan error, 1)
		go func() {
			unlock, err := f.acquireNativeWindow()
			if err == nil {
				unlock()
			}
			acquired <- err
		}()
		select {
		case err := <-acquired:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the query held the run while the platform answered")
		}
		return answer(root, runtimeTarget, native, model)
	}
	input := ExecutionSelectionInput{Node: "1", Platform: platform.descriptor.ID, Refresh: true}
	if _, err := f.QueryExecutionOptions(t.Context(), input); err != nil {
		t.Fatal(err)
	}
	if _, err := f.QueryExecutionDefaults(t.Context(), input); err != nil || asked != 2 {
		t.Fatalf("platform asked %d times: %v", asked, err)
	}
}

func TestSavedPartialExecutionChoicesKeepNativeOmissions(t *testing.T) {
	requireEndToEnd(t)
	f, _ := workerMaterialFacade(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	platform := selectionPlatformFixture(t, "defaults", true)
	for _, step := range []struct {
		input ExecutionSelectionInput
		want  workflow.ExecutionChoice
	}{
		{ExecutionSelectionInput{Node: "产品审", Platform: platform.descriptor.ID, Model: "2"}, workflow.ExecutionChoice{Provider: platform.descriptor.ID, Model: "opaque-careful"}},
		{ExecutionSelectionInput{Node: "product-review", Effort: "high"}, workflow.ExecutionChoice{Provider: platform.descriptor.ID, Model: "opaque-careful", ReasoningEffort: "high"}},
		{ExecutionSelectionInput{Node: "product-review", Model: "Fast"}, workflow.ExecutionChoice{Provider: platform.descriptor.ID, Model: "opaque-fast", ReasoningEffort: "high"}},
		{ExecutionSelectionInput{Node: "product-review", Effort: "1"}, workflow.ExecutionChoice{Provider: platform.descriptor.ID, Model: "opaque-fast", ReasoningEffort: "low"}},
	} {
		if got := saveExecution(t, f, step.input); !got.Equal(step.want) {
			t.Fatalf("saved choice for %+v = %+v, want %+v", step.input, got, step.want)
		}
	}
	run, err := f.Drive()
	if err != nil || !run.ExecutionNodes[0].Execution.Equal(workflow.ExecutionChoice{Provider: platform.descriptor.ID, Model: "opaque-fast", ReasoningEffort: "low"}) {
		t.Fatal("run did not read the saved partial choices", run.ExecutionNodes, err)
	}
	withoutDefault := selectionPlatformFixture(t, "unreported-default", false)
	withoutDefault.descriptor.Installable = false
	if got := saveExecution(t, f, ExecutionSelectionInput{Node: "product-review", Platform: withoutDefault.descriptor.ID}); !got.Equal(workflow.ExecutionChoice{Provider: withoutDefault.descriptor.ID}) {
		t.Fatal("unreported native defaults were invented", got)
	}
	defaultOutsideList := selectionPlatformFixture(t, "native-default", true)
	defaultOutsideList.options = func(root, runtimeTarget string, native map[string]string, model string) (host.SelectionCatalogue, error) {
		return host.SelectionCatalogue{Default: host.ModelSelection{Model: "native-default-outside-list", Effort: "native-default-effort"}, Models: []host.ModelOption{{Value: "listed-model", Label: "Listed"}}}, nil
	}
	if got := saveExecution(t, f, ExecutionSelectionInput{Node: "product-review", Platform: defaultOutsideList.descriptor.ID}); !got.Equal(workflow.ExecutionChoice{Provider: defaultOutsideList.descriptor.ID}) {
		t.Fatal("native default outside the choice list was materialized or replaced", got)
	}
}

func TestExecutionSelectionRejectsUnavailableNativeChoices(t *testing.T) {
	requireEndToEnd(t)
	f, _ := workerMaterialFacade(t)
	platform := selectionPlatformFixture(t, "available", true)
	t.Parallel()
	snap, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	native, current := snap.State.Settings.Values.Native, snap.State.EffectiveExecutionChoice("product-review")
	prepare := func(input ExecutionSelectionInput) error {
		_, err := PrepareExecutionSelection(t.Context(), f.root, f.admission.LauncherPath, f.admission.Target, native, current, input)
		return err
	}
	for _, input := range []ExecutionSelectionInput{
		{Node: "product-review", Platform: "missing-native-platform"},
		{Node: "product-review", Platform: host.Default},
		{Node: "product-review", Platform: platform.descriptor.ID, Model: "missing-model"},
		{Node: "product-review", Platform: platform.descriptor.ID, Model: "99"},
		{Node: "product-review", Platform: platform.descriptor.ID, Effort: "ultra"},
		{Node: "product-review", Platform: platform.descriptor.ID, Effort: "unsupported"},
		{Node: "product-review", Platform: platform.descriptor.ID, Effort: "99"},
	} {
		if err := prepare(input); err == nil || !strings.Contains(err.Error(), "available") && !strings.Contains(err.Error(), "adapter") && !strings.Contains(err.Error(), "native options") {
			t.Fatalf("unavailable execution choice was not precise: %+v %v", input, err)
		}
	}
	input := ExecutionSelectionInput{Node: "product-review", Platform: platform.descriptor.ID, Model: "Careful", Effort: "high", Refresh: true}
	for _, test := range []struct {
		efforts []string
		problem string
	}{
		{nil, "did not report effort options"},
		{[]string{}, "no selectable reasoning effort"},
		{[]string{"medium"}, "native options: [medium]"},
	} {
		platform.options = func(root, runtimeTarget string, native map[string]string, model string) (host.SelectionCatalogue, error) {
			return host.SelectionCatalogue{Models: []host.ModelOption{{Value: "opaque-careful", Label: "Careful", Efforts: test.efforts}}}, nil
		}
		if err := prepare(input); err == nil || !strings.Contains(err.Error(), test.problem) {
			t.Fatal("effort report did not preserve its native meaning", test.problem, err)
		}
	}
	platform.options = func(root, runtimeTarget string, native map[string]string, model string) (host.SelectionCatalogue, error) {
		return host.SelectionCatalogue{}, fmt.Errorf("native executable is not installed: fixture-command")
	}
	if _, err := f.QueryExecutionOptions(t.Context(), input); err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatal("native installation failure was hidden", err)
	}
}

func TestSavedExecutionRefreshesReadyAndPreservesClaim(t *testing.T) {
	requireEndToEnd(t)
	f, root := workerMaterialFacade(t)
	run, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	var ready workflow.WorkerMaterial
	for _, material := range run.WorkerMaterials {
		ready = material
	}
	originalBytes := readWorkerFile(t, ready.Path)
	platform := selectionPlatformFixture(t, "selected", true)
	originalOptions := platform.options
	platform.options = func(root, target string, native map[string]string, model string) (host.SelectionCatalogue, error) {
		catalogue, err := originalOptions(root, target, native, model)
		catalogue.Models[1].Options = []host.SelectionOption{{ID: "speed", Kind: "select", Choices: []host.SelectionOptionValue{{Value: "fast"}, {Value: "normal"}}}, {ID: "context", Kind: "integer"}}
		return catalogue, err
	}

	saveExecution(t, f, ExecutionSelectionInput{Node: "product-review", Platform: platform.descriptor.ID, Model: "Careful", Effort: "high", Options: map[string]string{"speed": "fast", "context": "512"}})
	if _, err := f.Drive(); err != nil {
		t.Fatal(err)
	}
	f.dependencies.NativeExecutionBinding = func(provider string, _ settings.Values) (map[string]any, error) {
		if provider != platform.descriptor.ID {
			t.Fatal("binding used a different original provider", provider)
		}
		return map[string]any{"fixture": "original native binding"}, nil
	}
	invocationRequestDirectorySelected, err := fixtureExecution(t, f, ready.ActionID)
	request, directory, selected := fixtureNativeRequest(t, invocationRequestDirectorySelected), invocationRequestDirectorySelected.Directory, invocationRequestDirectorySelected.Material
	if err != nil || selected == ready || selected.ActionID != ready.ActionID || selected.AttemptID != ready.AttemptID || request["provider"] != platform.descriptor.InstallName || request["model"] != "opaque-careful" || request["reasoning_effort"] != "high" {
		t.Fatalf("Ready reference was not refreshed from the current attempt: %+v %+v %v", selected, request, err)
	}
	var issued struct{ Options map[string]string }
	if err := json.Unmarshal(invocationRequestDirectorySelected.Request, &issued); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(issued.Options, map[string]string{"speed": "fast", "context": "512"}) {
		t.Fatal("issued native request lost original option map", issued.Options)
	}
	if !bytes.Equal(originalBytes, readWorkerFile(t, ready.Path)) {
		t.Fatal("new Ready rendering overwrote original material bytes")
	}
	next := selectionPlatformFixture(t, "future", true)
	saveExecution(t, f, ExecutionSelectionInput{Node: "product-review", Platform: next.descriptor.ID})
	reopened, err := testDependencies().Open(root, f.runID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.Drive(); err != nil {
		t.Fatal(err)
	}
	invocationResumedSameDirectoryActual, err := fixtureExecution(t, reopened, ready.ActionID)
	resumed, sameDirectory, actual := fixtureNativeRequest(t, invocationResumedSameDirectoryActual), invocationResumedSameDirectoryActual.Directory, invocationResumedSameDirectoryActual.Material
	if err != nil || sameDirectory != directory || actual != selected || !jsonValuesEqual(request, resumed) {
		t.Fatal("claimed worker did not retain its original native request", resumed, err)
	}
	snap, err := reopened.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	choice, ok := snap.State.ActionExecutionChoice(ready.ActionID)
	if !ok || choice.Provider != platform.descriptor.ID || choice.Model != "opaque-careful" || choice.ReasoningEffort != "high" || !reflect.DeepEqual(choice.Options, map[string]string{"speed": "fast", "context": "512"}) || snap.State.EffectiveExecutionChoice("product-review").Provider != next.descriptor.ID {
		t.Fatal("a later saved value replaced original action responsibility", choice)
	}
}

func TestQAExecutionGroupsSelectAndRetainTheirWholePipeline(t *testing.T) {
	d := newValidationDriver(t, "blackbox", "whitebox", "quality")
	blackPlatform := selectionPlatformFixture(t, "black", true)
	whitePlatform := selectionPlatformFixture(t, "white", true)
	t.Parallel()
	saveExecution(t, d.f, ExecutionSelectionInput{Node: "4", Platform: blackPlatform.descriptor.ID, Model: "Careful", Effort: "high"})
	saveExecution(t, d.f, ExecutionSelectionInput{Node: "白盒 QA 的设计、独立审查与执行", Platform: whitePlatform.descriptor.ID, Model: "Fast", Effort: "low"})
	saveExecution(t, d.f, ExecutionSelectionInput{Node: "qa-blackbox", Effort: "medium"})
	want := map[qa.ReviewKind]workflow.ExecutionChoice{
		qa.ReviewBlackbox: {Provider: blackPlatform.descriptor.ID, Model: "opaque-careful", ReasoningEffort: "medium"},
		qa.ReviewWhitebox: {Provider: whitePlatform.descriptor.ID, Model: "opaque-fast", ReasoningEffort: "low"},
	}
	if _, err := d.f.QueryExecutionOptions(t.Context(), ExecutionSelectionInput{Node: "qa"}); err == nil {
		t.Fatal("public options accepted an ambiguous shared QA group")
	}
	d.reopen()
	seen := map[qa.ReviewKind]map[string]bool{qa.ReviewBlackbox: {}, qa.ReviewWhitebox: {}}
	check := func(id string, input workflow.ValidationInput) {
		t.Helper()
		mode := input.Manifest.Binding.ReviewKind
		state := driverState(t, d)
		worker, ok := state.WorkerInput(id, d.f.definition)
		if !ok || !worker.Execution.Equal(want[mode]) || state.ExecutionNode(input.Binding.Task, d.f.definition) != "qa-"+strings.ToLower(string(mode)) {
			t.Fatal("QA worker lost its group's complete tuple", input.Handler, mode, worker.Execution, want[mode])
		}
		entry := workflow.ConfirmedRevision{StateRevision: 100, Revision: "revised-requirement", WorkDecisions: []workflow.RequirementWorkDecision{{Work: workflow.RequirementWork{Task: input.Binding.Task}, Disposition: workflow.RequirementWorkRedo}}}
		state.RequirementRevisions = append(state.RequirementRevisions, entry)
		replacement := input.Binding.Task
		replacement.Scope = "requirement:100:0"
		if state.ExecutionNode(replacement, d.f.definition) != state.ExecutionNode(input.Binding.Task, d.f.definition) {
			t.Fatal("authorized replacement lost its group's source task", mode, input.Handler)
		}
		seen[mode][input.Handler] = true
	}
	business := func(id string, input workflow.ValidationInput, result workflow.ValidationResult) {
		t.Helper()
		check(id, input)
		original := d.provider
		d.provider = want[input.Manifest.Binding.ReviewKind].Provider
		d.receipt(id)
		d.provider = original
		d.submit(workflow.Event{Kind: workflow.KindWorkerResult, Result: &workflow.WorkerResultPayload{ActionID: id, Provider: want[input.Manifest.Binding.ReviewKind].Provider, Outcome: workflow.OutcomePass, PayloadDigest: string(d.eventID()), Validation: &result}})
		if d.mockNative && result.Development != nil {
			d.drive()
		}
	}
	dev, devInput := d.action("engine.development.batch.v6")
	d.business(dev, workflow.ValidationResult{Binding: devInput.Binding, Status: "PASS", Development: &workflow.DevelopmentEvidence{Completion: commandCompletion(), Paths: []string{"app.go"}, Summary: "implemented command"}})
	d.materialize()
	d.materialize()
	black, blackInput := qaModeAction(d, "engine.qa.design.v6", qa.ReviewBlackbox)
	blackManifest := simpleManifest(blackInput)
	business(black, blackInput, workflow.ValidationResult{Binding: blackInput.Binding, Status: "PASS", Manifest: &blackManifest})
	black, blackInput = qaModeAction(d, "engine.qa.review.rationale.v2", qa.ReviewBlackbox)
	blackReview := approvedReview(blackManifest)
	business(black, blackInput, workflow.ValidationResult{Binding: blackInput.Binding, Status: "PASS", Review: &blackReview})
	white, whiteInput := qaModeAction(d, "engine.qa.design.v6", qa.ReviewWhitebox)
	whiteManifest := whiteInput.Manifest
	whiteManifest.Cases = []qa.AcceptanceCase{{CaseID: "white-valid", Scenario: "SUCCESS", TestRef: "app_test.go::TestValid", Oracle: "valid input succeeds"}, {CaseID: "white-invalid", Scenario: "FAILURE", TestRef: "app_test.go::TestInvalid", Oracle: "invalid input is rejected"}}
	whiteManifest.Edges = []qa.CoverageEdge{{SourceID: "REQ-001", PointID: "AC-001", CaseID: "white-valid"}, {SourceID: "REQ-001", PointID: "AC-001", CaseID: "white-invalid"}}
	business(white, whiteInput, workflow.ValidationResult{Binding: whiteInput.Binding, Status: "PASS", Manifest: &whiteManifest, Development: &workflow.DevelopmentEvidence{Paths: []string{"app_test.go"}}})
	d.materialize()
	white, whiteInput = qaModeAction(d, "engine.qa.review.rationale.v2", qa.ReviewWhitebox)
	whiteReview := approvedReview(whiteManifest)
	business(white, whiteInput, workflow.ValidationResult{Binding: whiteInput.Binding, Status: "PASS", Review: &whiteReview})
	d.materialize()
	for _, mode := range []qa.ReviewKind{qa.ReviewBlackbox, qa.ReviewWhitebox} {
		id, input := qaModeAction(d, "engine.qa.execution.v4", mode)
		check(id, input)
		if len(seen[mode]) != 3 {
			t.Fatal("QA group fixture did not cover design, independent review and execution", mode, seen[mode])
		}
	}
	d.reopen()
	for mode, choice := range want {
		if got := driverState(t, d).EffectiveExecutionChoice("qa-" + strings.ToLower(string(mode))); !got.Equal(choice) {
			t.Fatal("restart changed one group's saved tuple", mode, got, choice)
		}
	}
}

func TestNativeExecutionOptionsValidateAdvertisedValues(t *testing.T) {
	catalogue := host.SelectionCatalogue{Current: host.ModelSelection{Model: "m"}, Models: []host.ModelOption{{Value: "m", Options: []host.SelectionOption{{ID: "speed", Kind: "select", Choices: []host.SelectionOptionValue{{Value: "fast"}, {Value: "normal"}}}, {ID: "context", Kind: "integer"}, {ID: "observed", Kind: "display", Current: "native"}, {ID: "window", Kind: "text"}}}}}
	for _, test := range []struct {
		name    string
		options map[string]string
		valid   bool
	}{
		{"valid", map[string]string{"speed": "fast", "context": "42"}, true},
		{"text auto", map[string]string{"window": "auto"}, true},
		{"text original integer", map[string]string{"window": "345678"}, true},
		{"empty text", map[string]string{"window": ""}, false},
		{"unknown", map[string]string{"imaginary": "yes"}, false},
		{"enum", map[string]string{"speed": "impossible"}, false},
		{"integer", map[string]string{"context": "10.5"}, false},
		{"readonly", map[string]string{"observed": "changed"}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateExecutionChoice(workflow.ExecutionChoice{Provider: host.Codex, Options: test.options}, catalogue)
			if (err == nil) != test.valid {
				t.Fatal("native option validation", err)
			}
		})
	}
}
