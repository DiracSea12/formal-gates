package panel

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
	"formal-gates/internal/validate"
)

type countedPanelPlatform struct {
	descriptor     host.Descriptor
	reads          atomic.Int32
	lastModel      atomic.Value
	lastNative     atomic.Value
	useNativeModel bool
}

func (p *countedPanelPlatform) HostDescriptor() *host.Descriptor { return &p.descriptor }
func (p *countedPanelPlatform) SelectionOptions(_, _ string, native map[string]string, model string) (host.SelectionCatalogue, error) {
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
func installPanelRuntime(t *testing.T, home, root, provider string) *facade.Admission {
	t.Helper()
	admission, registryPath := panelAdmission(t, root, "panel-options", provider)
	putJSON(t, filepath.Join(admission.Target, "formal-gates.manifest.json"), `{}`)
	receipt, err := validate.PackageReceipt(admission.Target)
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
	original := os.Args[0]
	os.Args[0] = launcher
	t.Cleanup(func() { os.Args[0] = original })
	return admission
}

func TestPanelExecutionOptionsReadPlatformCatalogueOnceAcrossNodesUntilRefreshed(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	platform := &countedPanelPlatform{descriptor: host.Descriptor{ID: strings.ToLower(t.Name()), InstallName: strings.ToLower(t.Name()), Installable: true}}
	if err := host.Register(platform); err != nil {
		t.Fatal(err)
	}
	home, root := panelHome(t), t.TempDir()
	installPanelRuntime(t, home, root, platform.descriptor.ID)
	handler := NewHandler(home, "127.0.0.1:1234", "token")
	get := func(node string, refresh bool) {
		t.Helper()
		query := url.Values{"root": {root}, "configuration": {"默认"}, "node": {node}, "platform": {platform.descriptor.ID}}
		if refresh {
			query.Set("refresh", "1")
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest("GET", "http://127.0.0.1:1234/api/execution-options?"+query.Encode(), nil))
		var body struct {
			Node struct {
				ID string `json:"id"`
			} `json:"node"`
			Platform  string `json:"platform"`
			Catalogue struct {
				Source string `json:"source"`
			} `json:"catalogue"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil || recorder.Code != 200 || body.Node.ID != node || body.Platform != platform.descriptor.ID || body.Catalogue.Source != "panel fixture metadata" {
			t.Fatalf("%s options: %d %s %v", node, recorder.Code, recorder.Body.String(), err)
		}
	}
	for _, node := range []string{"product-review", "development", "qa-blackbox", "development"} {
		get(node, false)
	}
	if got := platform.reads.Load(); got != 1 {
		t.Fatalf("native catalogue reads across nodes = %d, want 1", got)
	}
	if model, _ := platform.lastModel.Load().(string); model != "" {
		t.Fatalf("catalogue read model = %q, want the platform default", model)
	}
	get("development", true)
	if got := platform.reads.Load(); got != 2 {
		t.Fatalf("native catalogue reads after refresh = %d, want 2", got)
	}
}

func TestPanelExecutionDefaultsIgnoreConfigurationNodeOverrides(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	base := &countedPanelPlatform{descriptor: host.Descriptor{ID: "paneldefaultshost", InstallName: "paneldefaultshost", Installable: true}}
	override := &countedPanelPlatform{descriptor: host.Descriptor{ID: "paneldefaultsoverride", InstallName: "paneldefaultsoverride", Installable: true}}
	for _, platform := range []*countedPanelPlatform{base, override} {
		if err := host.Register(platform); err != nil {
			t.Fatal(err)
		}
	}
	home, root := panelHome(t), t.TempDir()
	installPanelRuntime(t, home, root, base.descriptor.ID)
	putJSON(t, projectConfigPath(root), `{"model":"host-model","reasoningEffort":"high","configurations":{"默认":{"execution":{"development":{"provider":"paneldefaultsoverride","model":"override-model"}}},"副本":{}}}`)
	handler := NewHandler(home, "127.0.0.1:1234", "token")
	get := func(configuration, node string, defaults bool) facade.ExecutionOptions {
		t.Helper()
		query := url.Values{"root": {root}, "configuration": {configuration}, "node": {node}}
		if defaults {
			query.Set("defaults", "1")
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest("GET", "http://127.0.0.1:1234/api/execution-options?"+query.Encode(), nil))
		var result facade.ExecutionOptions
		if err := json.Unmarshal(recorder.Body.Bytes(), &result); err != nil || recorder.Code != 200 {
			t.Fatalf("options: %d %s %v", recorder.Code, recorder.Body.String(), err)
		}
		return result
	}
	configured := get("默认", "development", false)
	if configured.Effective.Provider != override.descriptor.ID || configured.Effective.Model != "override-model" || configured.Effective.ReasoningEffort != "" || configured.Platform != override.descriptor.ID {
		t.Fatalf("configured node lost its override: %+v", configured)
	}
	defaults := get("默认", "development", true)
	if defaults.Effective.Provider != base.descriptor.ID || defaults.Effective.Model != "host-model" || defaults.Effective.ReasoningEffort != "high" || defaults.Platform != base.descriptor.ID {
		t.Fatalf("host defaults inherited the development override: %+v", defaults)
	}
	if len(configured.Catalogue.Models) != 1 || configured.Catalogue.Models[0].Value != override.descriptor.ID+"-model" || len(defaults.Catalogue.Models) != 1 || defaults.Catalogue.Models[0].Value != base.descriptor.ID+"-model" {
		t.Fatal("native catalogues were resolved for the wrong platform")
	}
	inherited := get("副本", "gate", false)
	if !reflect.DeepEqual(inherited.Effective, defaults.Effective) || inherited.Platform != defaults.Platform {
		t.Fatalf("unconfigured node differs from host defaults: %+v vs %+v", inherited, defaults)
	}
	if base.reads.Load() != 1 || override.reads.Load() != 1 {
		t.Fatalf("native catalogue reads base=%d override=%d", base.reads.Load(), override.reads.Load())
	}
}

func panelFrozenExecutionRuns(t *testing.T, home, root string, platform *countedPanelPlatform) (string, string) {
	t.Helper()
	platform.useNativeModel = true
	if err := host.Register(platform); err != nil {
		t.Fatal(err)
	}
	admission := installPanelRuntime(t, home, root, platform.descriptor.ID)
	putJSON(t, filepath.Join(root, "requirements.md"), panelRequirement)
	panelGit(t, root, "init", "-q")
	panelGit(t, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "add", "requirements.md")
	panelGit(t, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "Initial requirement")
	base := panelGit(t, root, "rev-parse", "HEAD")
	writeSettings := func(model, effort, native string) {
		t.Helper()
		data, err := json.Marshal(map[string]any{"model": model, "reasoningEffort": effort, "codexExecutable": native, "configuration": "工作", "configurations": map[string]any{"工作": map[string]any{}, "其他": map[string]any{}}})
		if err != nil {
			t.Fatal(err)
		}
		putJSON(t, projectConfigPath(root), string(data))
	}
	start := func(id string) {
		t.Helper()
		_, _, err := startPanelRun(t, facade.StartOptions{Root: root, Configuration: "工作", Admission: admission, Request: facade.StartRequest{RunID: id, Provider: platform.descriptor.ID, VCS: "git", BaseSnapshot: base, IntakeConfirmationReceipt: panelReceipt(root, "requirements.md")}})
		if err != nil {
			t.Fatal(err)
		}
	}
	writeSettings("first-model", "low", "first-native")
	start("first-run")
	writeSettings("second-model", "high", "second-native")
	start("second-run")
	writeSettings("library-model", "xhigh", "library-native")
	return "first-run", "second-run"
}

func TestPanelExecutionDefaultsUseSelectedRunFrozenContext(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home, root := panelHome(t), t.TempDir()
	platform := &countedPanelPlatform{descriptor: host.Descriptor{ID: "panelruncontext", InstallName: "panelruncontext", Installable: true}}
	first, second := panelFrozenExecutionRuns(t, home, root, platform)
	before := map[string][]byte{}
	for _, id := range []string{first, second} {
		path := filepath.Join(root, facade.EngineNamespace, id, "state.json")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		before[path] = data
	}
	b := Backend{Root: root, Home: home}
	query := facade.ExecutionSelectionInput{Node: "development"}
	get := func(configuration, run string) facade.ExecutionOptions {
		t.Helper()
		got, err := b.ExecutionOptions(configuration, run, query, true)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	for _, test := range []struct{ run, model, effort, native string }{
		{first, "first-model", "low", "first-native"},
		{second, "second-model", "high", "second-native"},
		{"", "library-model", "xhigh", "library-native"},
	} {
		got := get("工作", test.run)
		if got.Effective.Provider != platform.descriptor.ID || got.Effective.Model != test.model || got.Effective.ReasoningEffort != test.effort || len(got.Catalogue.Models) != 1 || got.Catalogue.Models[0].Value != test.native+"-model" {
			t.Fatalf("%s used wrong defaults or native catalogue: %+v", test.run, got)
		}
	}
	if _, err := b.ExecutionOptions("其他", first, query, true); err == nil {
		t.Fatal("unbound configuration borrowed another run's frozen context")
	}
	_ = get("工作", first)
	if platform.reads.Load() != 3 {
		t.Fatalf("native catalogue was not shared by the same frozen context: %d", platform.reads.Load())
	}
	for path, original := range before {
		current, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(original, current) {
			t.Fatalf("options query changed run state %s: %v", path, err)
		}
	}
}
