package panel

import (
	"bytes"
	"context"
	"encoding/json"
	"formal-gates/internal/installation"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

type countedPanelPlatform struct {
	descriptor     host.Descriptor
	reads          atomic.Int32
	lastModel      atomic.Value
	lastNative     atomic.Value
	useNativeModel bool
}

func (p *countedPanelPlatform) HostDescriptor() *host.Descriptor {
	return &p.descriptor
}
func (p *countedPanelPlatform) SelectionOptionsContext(ctx context.Context, _, _, _ string, native map[string]string, model string) (host.SelectionCatalogue, error) {
	p.reads.Add(1)
	p.lastModel.Store(model)
	p.lastNative.Store(maps.Clone(native))
	nativeModel := p.descriptor.ID + "-model"
	if value := native["codexExecutable"]; p.useNativeModel && value != "" {
		nativeModel = value + "-model"
	}
	return host.SelectionCatalogue{
		Source:  "panel fixture metadata",
		Models:  []host.ModelOption{{Value: nativeModel, Efforts: []string{"low"}}},
		Current: host.ModelSelection{Model: nativeModel},
	}, nil
}

// installPanelRuntime registers a project installation whose provider is the
// given platform, as a project-scope install leaves it.
func installPanelRuntime(t *testing.T, home, root, provider string) *app.Admission {
	t.Helper()
	admission, registryPath := panelAdmission(t, root, "panel-options", provider)
	putJSON(t, filepath.Join(admission.Target, "formal-gates.manifest.json"), `{"package_parts":["formal-gates.manifest.json","bin/","prompts/","gates/"]}`)
	receipt, err := installation.PackageReceipt(admission.Target)
	if err != nil {
		t.Fatal(err)
	}
	admission.PackageDigest = receipt.Digest
	var launcher string
	for _, name := range []string{"registry.json", "registry.json.bootstrap.json"} {
		path := filepath.Join(filepath.Dir(registryPath), name)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var document map[string]any
		if err := json.Unmarshal(data, &document); err != nil {
			t.Fatal(err)
		}
		for _, item := range document["records"].([]any) {
			record := item.(map[string]any)
			record["packageDigest"], record["installedDigest"] = receipt.Digest, receipt.Digest
			launcher, _ = record["launcherPath"].(string)
		}
		if name == "registry.json.bootstrap.json" {
			document["packageDigest"] = receipt.Digest
		}
		if data, err = json.Marshal(document); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	registryHome := filepath.Join(home, ".formal-gates")
	if err := os.MkdirAll(registryHome, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"registry.json", "registry.json.bootstrap.json"} {
		data, err := os.ReadFile(filepath.Join(filepath.Dir(registryPath), name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(registryHome, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	admission.LauncherPath = launcher
	if err := os.WriteFile(launcher, panelFixtureRuntime(t), 0o700); err != nil {
		t.Fatal(err)
	}
	original := os.Args[0]
	os.Args[0] = launcher
	t.Cleanup(func() {
		os.Args[0] = original
	})
	return admission
}

// installPanelCursorHost installs the panel for Cursor and configures the
// named fixture CLI as its program. Nodes that follow the installation's
// platform read their catalogue through Cursor's own adapter, whatever the
// machine installs.
func installPanelCursorHost(t *testing.T, home, root, cli string) string {
	t.Helper()
	installPanelRuntime(t, home, root, host.Cursor)
	program := programCLI(t, cli)
	putJSON(t, userConfigPath(home), mustJSON(t, map[string]string{"cursorExecutable": program}))
	return program
}

func TestPanelExecutionOptionsReadPlatformCatalogueOnceAcrossNodesUntilRefreshed(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home, root := panelHome(t), t.TempDir()
	installPanelRuntime(t, home, root, host.Cursor)
	program := programCLI(t, "cursor-cli")
	checkReads := tracePanelModelReads(t)
	putJSON(t, projectConfigPath(root), mustJSON(t, map[string]string{"cursorExecutable": program}))
	handler := panelTestHandler(t, home, "127.0.0.1:1234", "token")
	get := func(node string, refresh bool) {
		t.Helper()
		query := url.Values{"root": {root}, "node": {node}, "platform": {host.Cursor}}
		if refresh {
			query.Set("refresh", "1")
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest("GET", "http://127.0.0.1:1234/api/execution-options?"+query.Encode(), nil))
		var body app.ExecutionOptions
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil || recorder.Code != 200 ||
			body.Node.ID != node || body.Platform != host.Cursor ||
			len(body.Catalogue.Models) != 1 || body.Catalogue.Models[0].Value != "native-model" {
			t.Fatalf("%s options: %d %s %v", node, recorder.Code, recorder.Body.String(), err)
		}
	}
	for _, node := range []string{"product-review", "development", "qa-blackbox", "development"} {
		get(node, false)
	}
	checkReads(program)
	get("development", true)
	checkReads(program, program)
}

// unansweredPanelPlatform answers a model query only by its cancellation.
type unansweredPanelPlatform struct {
	descriptor         host.Descriptor
	started, cancelled chan struct{}
}

func (p *unansweredPanelPlatform) HostDescriptor() *host.Descriptor { return &p.descriptor }

func (p *unansweredPanelPlatform) SelectionOptionsContext(ctx context.Context, _, _, _ string, _ map[string]string, _ string) (host.SelectionCatalogue, error) {
	close(p.started)
	<-ctx.Done()
	close(p.cancelled)
	return host.SelectionCatalogue{}, ctx.Err()
}

func TestPanelModelQueryEndsWithItsClient(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home, root := panelHome(t), t.TempDir()
	installPanelRuntime(t, home, root, host.Cursor)
	platform := &unansweredPanelPlatform{descriptor: host.Descriptor{ID: "panel-unanswered"}, started: make(chan struct{}), cancelled: make(chan struct{})}
	if err := host.Register(platform); err != nil {
		t.Fatal(err)
	}
	server, _, stop := startPanelServer(t, Backend{Application: testDependencies(), Root: root, Home: home})
	query := url.Values{"root": {root}, "node": {"development"}, "platform": {"panel-unanswered"}}
	ctx, disconnect := context.WithCancel(t.Context())
	request, err := http.NewRequestWithContext(ctx, "GET", "http://"+server.Addr()+"/api/execution-options?"+query.Encode(), nil)
	if err != nil {
		t.Fatal(err)
	}
	answered := make(chan string, 1)
	go func() {
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			answered <- err.Error()
			return
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		answered <- string(body)
	}()
	select {
	case <-platform.started:
	case answer := <-answered:
		t.Fatalf("the platform was not asked: %s", answer)
	}
	disconnect()
	select {
	case <-platform.cancelled:
	case <-time.After(10 * time.Second):
		t.Fatal("the query outlived its client")
	}
	// The server's cleanup requires it to stop.
	stop()
}

func TestPanelExecutionDefaultsIgnoreConfigurationNodeOverrides(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home, root := panelHome(t), t.TempDir()
	installPanelRuntime(t, home, root, host.Cursor)
	base := programCLI(t, "cursor-model-host-native-model")
	override := programCLI(t, "devin-cli")
	checkReads := tracePanelModelReads(t)
	putJSON(t, projectConfigPath(root), mustJSON(t, map[string]any{
		"cursorExecutable": base, "devinExecutable": override,
		"model": "host-model", "reasoningEffort": "high",
		"configurations": map[string]any{
			"默认": map[string]any{"execution": map[string]map[string]string{
				"development": {"provider": host.Devin, "model": "override-model"},
			}},
			"副本": map[string]any{},
		},
	}))
	handler := panelTestHandler(t, home, "127.0.0.1:1234", "token")
	query := url.Values{"root": {root}, "node": {"development"}}
	type optionsView struct {
		app.ExecutionOptions
		Inherited settings.ExecutionChoice `json:"inherited"`
	}
	get := func() optionsView {
		t.Helper()
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest("GET", "http://127.0.0.1:1234/api/execution-options?"+query.Encode(), nil))
		var result optionsView
		if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil || recorder.Code != 200 {
			t.Fatalf("options: %d %s %v", recorder.Code, recorder.Body.String(), err)
		}
		return result
	}
	defaults := get()
	if defaults.Effective.Provider != host.Cursor || defaults.Effective.Model != "host-model" || defaults.Effective.ReasoningEffort != "high" || defaults.Platform != host.Cursor {
		t.Fatalf("host defaults inherited the development override: %+v", defaults)
	}
	if len(defaults.Catalogue.Models) != 1 || defaults.Catalogue.Models[0].Value != "host-native-model" {
		t.Fatal("native catalogue was resolved for the overriding platform")
	}
	if !defaults.Inherited.Equal(defaults.Effective) {
		t.Fatalf("same-platform defaults were not projected: %+v", defaults.Inherited)
	}
	checkReads(base)
	query.Set("platform", host.Devin)
	if other := get(); !other.Inherited.Equal(settings.ExecutionChoice{Provider: host.Devin}) || !other.Effective.Equal(defaults.Effective) {
		t.Fatalf("a new platform inherited unrelated options: %+v", other)
	}
}

type panelExecutionDefaults struct {
	run, model, effort, nativeModel string
	program                         string
}

func panelFrozenExecutionRuns(t *testing.T, home, root string) []panelExecutionDefaults {
	t.Helper()
	admission := installPanelRuntime(t, home, root, host.Cursor)
	putJSON(t, filepath.Join(root, "requirements.md"), panelRequirement)
	panelGit(t, root, "init", "-q")
	panelGit(t, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "add", "requirements.md")
	panelGit(t, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "Initial requirement")
	base := panelGit(t, root, "rev-parse", "HEAD")
	// The product review overrides the platform; every other node displays the
	// run's Cursor defaults.
	work := settings.DefaultConfiguration()
	work.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: host.Codex}}
	for _, node := range definition.ExecutionNodes() {
		if !node.Switchless {
			work.SetFlowNodeEnabled(node.ID, node.ID == "product-review")
		}
	}
	work.QAModes = []string{}
	defaults := []panelExecutionDefaults{
		{run: "first-run", model: "first-model", effort: "low", nativeModel: "first-native-model"},
		{run: "second-run", model: "second-model", effort: "high", nativeModel: "second-native-model"},
		{model: "library-model", effort: "xhigh", nativeModel: "library-native-model"},
	}
	for index := range defaults {
		input := &defaults[index]
		input.program = programCLI(t, "cursor-model-"+input.nativeModel)
		putJSON(t, projectConfigPath(root), mustJSON(t, map[string]any{
			"model": input.model, "reasoningEffort": input.effort, "cursorExecutable": input.program, "configuration": "工作",
			"configurations": map[string]any{"工作": work, "其他": map[string]any{}},
		}))
		if input.run != "" {
			_, _, err := startPanelRun(t, app.StartOptions{Root: root, Configuration: "工作", Admission: admission, Request: app.StartRequest{RunID: input.run, Provider: host.Cursor, VCS: "git", BaseSnapshot: base, IntakeConfirmationReceipt: panelReceipt(root, "requirements.md")}})
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	return defaults
}

func TestPanelExecutionDefaultsUseSelectedRunFrozenContext(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home, root := panelHome(t), t.TempDir()
	defaults := panelFrozenExecutionRuns(t, home, root)
	checkReads := tracePanelModelReads(t)
	before := map[string][]byte{}
	for _, view := range defaults[:2] {
		path := filepath.Join(root, app.EngineNamespace, view.run, "state.json")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		before[path] = data
	}
	b := Backend{Application: testDependencies(), Root: root, Home: home}
	query := app.ExecutionSelectionInput{Node: "development"}
	check := func(view panelExecutionDefaults) {
		t.Helper()
		got, err := b.ExecutionDefaults(t.Context(), view.run, query)
		if err != nil || got.Effective.Provider != host.Cursor || got.Platform != host.Cursor ||
			got.Effective.Model != view.model || got.Effective.ReasoningEffort != view.effort ||
			len(got.Catalogue.Models) != 1 || got.Catalogue.Models[0].Value != view.nativeModel {
			t.Fatalf("%s used wrong defaults or native catalogue: %+v (%v)", view.run, got, err)
		}
	}
	for _, view := range defaults {
		check(view)
		if view.run != "" {
			run, err := b.Application.Open(root, view.run)
			if err != nil {
				t.Fatal(err)
			}
			choice, err := run.FrozenExecutionDefaults()
			if err != nil || !choice.Equal(settings.ExecutionChoice{Provider: host.Cursor, Model: view.model, ReasoningEffort: view.effort}) {
				t.Fatalf("program validation would use other defaults for %s: %+v (%v)", view.run, choice, err)
			}
		}
	}
	check(defaults[0])
	check(defaults[1])
	checkReads(defaults[0].program, defaults[1].program, defaults[2].program)
	for path, original := range before {
		current, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(original, current) {
			t.Fatalf("options query changed run state %s: %v", path, err)
		}
	}
}

// panelModelReads counts the native catalogue calls traced so far.
func panelModelReads() int32 {
	records, _ := os.ReadFile(os.Getenv("FORMAL_GATES_PROGRAM_TRACE"))
	return int32(bytes.Count(records, []byte("\n")))
}

func tracePanelModelReads(t *testing.T) func(...string) {
	t.Helper()
	trace := filepath.Join(t.TempDir(), "native-arguments.jsonl")
	t.Setenv("FORMAL_GATES_PROGRAM_TRACE", trace)
	return func(programs ...string) {
		t.Helper()
		records := strings.Split(strings.TrimSpace(readText(t, trace)), "\n")
		if len(records) != len(programs) {
			t.Fatalf("native catalogue calls = %d, want %d: %v", len(records), len(programs), records)
		}
		for index, program := range programs {
			var invocation struct {
				Executable string   `json:"executable"`
				Args       []string `json:"args"`
			}
			if err := json.Unmarshal([]byte(records[index]), &invocation); err != nil ||
				!vcs.SamePath(invocation.Executable, program) || !slices.Equal(invocation.Args, []string{"models"}) {
				t.Fatalf("native catalogue call %d = %q, want %s models: %v", index+1, records[index], program, err)
			}
		}
	}
}
