package panel

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"formal-gates/internal/installation"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

const panelRequirement = "# Delivery\n\n## 需求点\n\n### REQ-001：命令\n\n#### 要求\n命令验证输入。\n\n#### 验收条件\n- AC-001：正常输入成功，错误输入拒绝。\n\n#### 来源\n用户要求。\n"

func panelHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("LOCALAPPDATA", home)
	t.Setenv("XDG_CACHE_HOME", home)
	return home
}

func userConfigPath(home string) string {
	return filepath.Join(home, ".config", "formal-gates", "config.json")
}

func projectConfigPath(root string) string {
	return filepath.Join(root, ".gates", "config.json")
}

func putJSON(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func overlayBytes(t *testing.T, root, home string) (user, project []byte) {
	t.Helper()
	user, _ = os.ReadFile(userConfigPath(home))
	project, _ = os.ReadFile(projectConfigPath(root))
	return user, project
}

func panelRevisions(t *testing.T, b Backend) map[string]string {
	t.Helper()
	revisions, err := settings.Revisions(b.Root, b.Home)
	if err != nil {
		t.Fatal(err)
	}
	return revisions
}

var panelRuntime struct {
	once sync.Once
	data []byte
	err  error
}

func panelFixtureRuntime(t *testing.T) []byte {
	t.Helper()
	panelRuntime.once.Do(func() {
		source, err := filepath.Abs("../..")
		if err != nil {
			panelRuntime.err = err
			return
		}
		name := "formal-gates"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		binary := filepath.Join(t.TempDir(), name)
		command := exec.Command("go", "build", "-o", binary, "./cmd/formal-gates")
		command.Dir = source
		if output, err := command.CombinedOutput(); err != nil {
			panelRuntime.err = fmt.Errorf("build fixture runtime: %w: %s", err, output)
			return
		}
		panelRuntime.data, panelRuntime.err = os.ReadFile(binary)
	})
	if panelRuntime.err != nil {
		t.Fatal(panelRuntime.err)
	}
	return panelRuntime.data
}

// panelInstallSource copies this repository's package parts beside a launcher
// built from the current source, as an installable candidate package.
func panelInstallSource(t *testing.T) string {
	t.Helper()
	repository, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(repository, "formal-gates.manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Parts []string `json:"package_parts"`
	}
	if err := json.Unmarshal(body, &manifest); err != nil {
		t.Fatal(err)
	}
	source := t.TempDir()
	for _, part := range manifest.Parts {
		if part == "bin/" {
			continue
		}
		destination := filepath.Join(source, filepath.FromSlash(part))
		if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
			t.Fatal(err)
		}
		copyTree(t, filepath.Join(repository, filepath.FromSlash(part)), destination)
	}
	binary := filepath.Join(source, "bin", "formal-gates")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	if err := os.MkdirAll(filepath.Dir(binary), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, panelFixtureRuntime(t), 0o700); err != nil {
		t.Fatal(err)
	}
	return source
}

// panelAdmission installs a registered fixture runtime: the testkit registry
// record plus the real prompt/gate package and a compiled runtime binary.
func panelAdmission(t *testing.T, root, recordID, provider string) (*app.Admission, string) {
	t.Helper()
	registryPath, target, generation, lease, token := testkit.Installation(t, root, recordID, "sha256:package", provider)
	source, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{"prompts", "gates"} {
		copyTree(t, filepath.Join(source, directory), filepath.Join(target, directory))
	}
	name := "formal-gates"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := os.MkdirAll(filepath.Join(target, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "bin", name), panelFixtureRuntime(t), 0o700); err != nil {
		t.Fatal(err)
	}
	quality, err := os.ReadFile(filepath.Join(source, "gates", "implementation-quality-gate.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, gate := range []string{"quality", "security", "performance"} {
		if err := os.WriteFile(filepath.Join(target, "gates", gate+".md"), quality, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return &app.Admission{RegistryPath: registryPath, Target: target, Root: root,
		Provider: provider, PackageDigest: "sha256:package", InstalledTargetIdentity: recordID,
		Generation: generation, Lease: lease, Token: token}, registryPath
}

func copyTree(t *testing.T, source, destination string) {
	t.Helper()
	err := filepath.WalkDir(source, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, _ := filepath.Rel(source, path)
		target := filepath.Join(destination, relative)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, body, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func panelReceipt(root, requirementPath string) app.IntakeConfirmationReceipt {
	data, err := os.ReadFile(filepath.Join(root, requirementPath))
	if err != nil {
		return app.IntakeConfirmationReceipt{}
	}
	revision := fmt.Sprintf("%x", sha256.Sum256(data))
	return app.IntakeConfirmationReceipt{
		Source: app.DefaultIntakeSource, Authority: app.DefaultIntakeAuthority, Transport: app.DefaultIntakeTransport,
		RequirementSource: requirementPath, RequirementRevision: revision,
		Artifacts:        []app.IntakeArtifact{{Path: requirementPath, Revision: revision}},
		SolutionRevision: revision, SolutionDigest: "sha256:" + revision,
	}
}

func panelGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// panelRun starts a real bound run: a saved project configuration, a git
// baseline, the native admission fixture, and a drive through app.Start.
func panelRun(t *testing.T, home string) (string, *app.Application, app.Run) {
	t.Helper()
	root := t.TempDir()
	testkit.ConfigureNativePaths(t, root, host.Claude)
	putJSON(t, filepath.Join(root, "requirements.md"), panelRequirement)
	putJSON(t, filepath.Join(root, "app.go"), "package main\nfunc main() {}\n")
	if _, err := settings.SaveConfiguration(root, home, "project", "工作", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(root, home, "project", "工作", nil); err != nil {
		t.Fatal(err)
	}
	panelGit(t, root, "init", "-q")
	panelGit(t, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "add", ".")
	panelGit(t, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "Initial command")
	base := panelGit(t, root, "rev-parse", "HEAD")
	admission, _ := panelAdmission(t, root, "panel-target", host.Claude)
	f, run, err := startPanelRun(t, app.StartOptions{Root: root,
		Request: app.StartRequest{RunID: "panel-run", Provider: host.Claude, VCS: "git",
			BaseSnapshot: base, DefinitionSource: app.DefaultDefinitionSource,
			DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: panelReceipt(root, "requirements.md")},
		Admission: admission, Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	return root, f, run
}

// panelBoundRun starts an additional run in an existing panelRun root, bound
// to a freshly saved configuration of the given name through the same
// app.Start path.
func panelBoundRun(t *testing.T, root, home, runID, configName string) app.Run {
	t.Helper()
	if _, err := settings.SaveConfiguration(root, home, "project", configName, "", nil); err != nil {
		t.Fatal(err)
	}
	base := panelGit(t, root, "rev-parse", "HEAD")
	admission, _ := panelAdmission(t, root, runID+"-target", host.Claude)
	_, run, err := startPanelRun(t, app.StartOptions{Root: root, Configuration: configName,
		Request: app.StartRequest{RunID: runID, Provider: host.Claude, VCS: "git",
			BaseSnapshot: base, DefinitionSource: app.DefaultDefinitionSource,
			DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: panelReceipt(root, "requirements.md")},
		Admission: admission, Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// claimFirstMaterial claims the exact execution through the application owner.
func claimFirstMaterial(t *testing.T, f *app.Application) {
	t.Helper()
	panelExecution(t, f, "")
}

func nodeState(states []workflow.ExecutionNodeState, node string) workflow.ExecutionNodeState {
	for _, state := range states {
		if state.Node == node {
			return state
		}
	}
	return workflow.ExecutionNodeState{Node: node}
}

func TestRunSummaryRequirementUsesIntakeSourceBasename(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	got := runSummary(app.Run{RunID: "r1", IntakeConfirmationReceipt: &app.IntakeConfirmationReceipt{RequirementSource: "docs/需求说明.md"}}, nil, nil)
	if got.Requirement != "需求说明.md" {
		t.Fatalf("nested requirement source = %q", got.Requirement)
	}
	if got := runSummary(app.Run{RunID: "r1"}, nil, nil); got.Requirement != "" {
		t.Fatalf("missing receipt must leave requirement empty: %q", got.Requirement)
	}
	if got := runSummary(app.Run{RunID: "r1", IntakeConfirmationReceipt: &app.IntakeConfirmationReceipt{}}, nil, nil); got.Requirement != "" {
		t.Fatalf("empty requirement source must leave requirement empty: %q", got.Requirement)
	}
}

func TestPanelStateReadsMergedLibraryBindingsAndRuns(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := panelHome(t)
	root := t.TempDir()
	putJSON(t, userConfigPath(home), `{"configurations":{"用户层":{"qaModes":["blackbox"]}}}`)
	if _, err := settings.SaveConfiguration(root, home, "project", "项目层", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(root, home, "project", "项目层", nil); err != nil {
		t.Fatal(err)
	}
	b := Backend{Application: testDependencies(), Root: root, Home: home}
	state, err := b.State()
	if err != nil {
		t.Fatal(err)
	}
	if state.Active != "项目层" || len(state.Configurations) != 4 || len(state.Runs) != 0 || len(state.Bindings) != 0 {
		t.Fatalf("empty library projection = %+v", state)
	}
	sources := map[string]string{}
	for _, option := range state.Configurations {
		sources[option.Name] = option.Source
	}
	if sources["默认"] != "default" || sources["用户层"] != userConfigPath(home) || sources["项目层"] != projectConfigPath(root) {
		t.Fatalf("merged sources = %v", sources)
	}
	if state.Revisions["user"] == "" || state.Revisions["project"] == "" {
		t.Fatalf("revisions = %v", state.Revisions)
	}

	root, _, run := panelRun(t, home)
	b = Backend{Application: testDependencies(), Root: root, Home: home}
	state, err = b.State()
	if err != nil {
		t.Fatal(err)
	}
	if run.Configuration.Name != "工作" || len(state.Runs) != 1 || state.Runs[0].RunID != run.RunID || state.Runs[0].Status != "ACTIVE" || state.Runs[0].Configuration != "工作" {
		t.Fatalf("run projection = %+v", state.Runs)
	}
	if state.Runs[0].Requirement != "requirements.md" {
		t.Fatalf("run requirement label = %q", state.Runs[0].Requirement)
	}
	if len(state.Runs[0].Nodes) == 0 || !nodeState(state.Runs[0].Nodes, "product-review").Owed {
		t.Fatalf("run node states = %+v", state.Runs[0].Nodes)
	}
	if !slices.Contains(state.Bindings["工作"], run.RunID) {
		t.Fatalf("bindings = %v", state.Bindings)
	}
}

func TestFullRouteBuiltinBindsByNameAcrossActivationAndReopen(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := panelHome(t)
	root, _, original := panelRun(t, home)
	base := panelGit(t, root, "rev-parse", "HEAD")
	admission, _ := panelAdmission(t, root, "full-route-target", host.Claude)
	_, run, err := startPanelRun(t, app.StartOptions{Root: root, Configuration: settings.FullConfigurationName,
		Request: app.StartRequest{RunID: "full-route-run", Provider: host.Claude, VCS: "git", BaseSnapshot: base,
			DefinitionSource: app.DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: panelReceipt(root, "requirements.md")},
		Admission: admission, Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	if run.Configuration.Name != settings.FullConfigurationName || !run.Configuration.Configuration.QAModeEnabled("blackbox") || !run.Configuration.Configuration.QAModeEnabled("whitebox") || run.Configuration.Configuration.Gates != nil {
		t.Fatalf("bound full route = %+v", run.Configuration)
	}
	if _, err := settings.UseConfiguration(root, home, "project", settings.DefaultConfigurationName, nil); err != nil {
		t.Fatal(err)
	}
	reopened, err := testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	shown, err := reopened.Show()
	if err != nil || shown.Configuration.Name != settings.FullConfigurationName || !shown.Configuration.Configuration.QAModeEnabled("blackbox") || !shown.Configuration.Configuration.QAModeEnabled("whitebox") {
		t.Fatalf("bound name changed with active pointer = %+v %v", shown.Configuration, err)
	}
	state, err := (Backend{Application: testDependencies(), Root: root, Home: home}).State()
	if err != nil || !slices.Contains(state.Bindings[settings.FullConfigurationName], run.RunID) || !slices.Contains(state.Bindings["工作"], original.RunID) {
		t.Fatalf("configuration bindings = %+v %v", state.Bindings, err)
	}
}

func TestPanelStateReportsEmptyProjectAndDanglingPointer(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := panelHome(t)
	root := t.TempDir()
	b := Backend{Application: testDependencies(), Root: root, Home: home}
	state, err := b.State()
	if err != nil {
		t.Fatal(err)
	}
	if state.Error != "" || state.Active != "默认" || len(state.Configurations) != 2 || len(state.Runs) != 0 {
		t.Fatalf("empty projection = %+v", state)
	}
	putJSON(t, projectConfigPath(root), `{"configuration":"不存在","configurations":{"甲":{}}}`)
	state, err = b.State()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(state.Error, `configuration "不存在" does not exist`) {
		t.Fatalf("dangling pointer error = %q", state.Error)
	}
	if len(state.Configurations) != 3 {
		t.Fatalf("dangling projection fell back: %+v", state.Configurations)
	}
}

func TestPanelSaveWritesCompleteDraftAndRespectsOwners(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := panelHome(t)
	root := t.TempDir()
	b := Backend{Application: testDependencies(), Root: root, Home: home}
	putJSON(t, userConfigPath(home), `{"configurations":{"用户层":{"qaModes":["blackbox"]}},"configuration":"用户层"}`)
	beforeUser, beforeProject := overlayBytes(t, root, home)
	revisions := panelRevisions(t, b)
	draft := settings.Configuration{
		FlowSelection: &settings.FlowSelection{Disabled: []string{"repair"}},
		QAModes:       []string{"blackbox", "whitebox"},
		Execution:     map[string]settings.ExecutionChoice{"development": {Provider: host.Claude, Model: "m"}},
		RoundLimits:   map[string]int{"product-review": 1, "tech-review": 2, "qa-blackbox": 3, "qa-whitebox": 4, "repair": 5},
	}
	if _, err := b.Save("project", "完整", draft, false, revisions); err != nil {
		t.Fatal(err)
	}
	_, options, err := settings.LoadConfigurations(root, home)
	if err != nil {
		t.Fatal(err)
	}
	var saved *settings.ConfigurationOption
	for i := range options {
		if options[i].Name == "完整" {
			saved = &options[i]
		}
	}
	if saved == nil || saved.Source != projectConfigPath(root) {
		t.Fatalf("saved option = %+v", saved)
	}
	if !slices.Equal(saved.Configuration.FlowSelection.Disabled, []string{"repair"}) ||
		!slices.Equal(saved.Configuration.QAModes, []string{"blackbox", "whitebox"}) ||
		saved.Configuration.Execution["development"].Model != "m" ||
		saved.Configuration.Gates != nil ||
		saved.Configuration.RoundLimits["repair"] != 5 {
		t.Fatalf("saved value = %+v", saved.Configuration)
	}
	effective, _, err := settings.LoadConfigurations(root, home)
	if err != nil || effective.ConfigurationName != "用户层" {
		t.Fatalf("active pointer moved: %v %v", effective.ConfigurationName, err)
	}

	// Overwrite keeps the scope owner; other layers are untouched.
	draft.QAModes = []string{"whitebox"}
	if _, err := b.Save("project", "完整", draft, true, panelRevisions(t, b)); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Save("user", "完整", draft, true, panelRevisions(t, b)); err == nil {
		t.Fatal("wrong-scope overwrite wrote through")
	}
	if _, err := b.Save("project", "默认", draft, true, panelRevisions(t, b)); err != nil {
		t.Fatalf("default overwrite = %v", err)
	}
	effective, options, err = settings.LoadConfigurations(root, home)
	builtin, selectErr := settings.SelectConfiguration(options, settings.DefaultConfigurationName)
	if err != nil || selectErr != nil || effective.ConfigurationName != "用户层" || !builtin.Builtin || builtin.Source != projectConfigPath(root) || !reflect.DeepEqual(builtin.Configuration, draft) {
		t.Fatalf("saved builtin value/owner/active = %+v %+v %v %v", builtin, effective, err, selectErr)
	}
	if _, err := b.Save("project", "   ", draft, false, panelRevisions(t, b)); err == nil {
		t.Fatal("whitespace name wrote")
	}
	afterUser, _ := overlayBytes(t, root, home)
	if string(afterUser) != string(beforeUser) || len(beforeProject) != 0 {
		t.Fatal("rejections touched overlay bytes")
	}

	// Copy uses the locked automatic names; Use writes the project pointer.
	created, err := b.Copy("project", "完整", panelRevisions(t, b))
	if err != nil || created == "完整" {
		t.Fatalf("copy = %q %v", created, err)
	}
	if _, err := b.Use("用户层", panelRevisions(t, b)); err != nil {
		t.Fatal(err)
	}
	effective, _, err = settings.LoadConfigurations(root, home)
	if err != nil || effective.ConfigurationName != "用户层" || effective.ConfigurationSource != userConfigPath(home) {
		t.Fatalf("use = %q %q %v", effective.ConfigurationName, effective.ConfigurationSource, err)
	}
}

func TestPanelLibraryRejectsBoundRenameAndDelete(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := panelHome(t)
	root, _, run := panelRun(t, home)
	b := Backend{Application: testDependencies(), Root: root, Home: home}
	beforeUser, beforeProject := overlayBytes(t, root, home)
	if _, err := b.Rename("project", "工作", "新名", panelRevisions(t, b)); err == nil {
		t.Fatal("bound rename wrote")
	}
	if _, err := b.Delete("project", "工作", panelRevisions(t, b)); err == nil {
		t.Fatal("bound delete wrote")
	}
	if _, err := b.Rename("project", "缺失", "新名", panelRevisions(t, b)); err == nil {
		t.Fatal("missing rename wrote")
	}
	afterUser, afterProject := overlayBytes(t, root, home)
	if string(beforeUser) != string(afterUser) || string(beforeProject) != string(afterProject) {
		t.Fatal("bound rejections changed overlay bytes")
	}
	if run.Configuration.Name != "工作" {
		t.Fatalf("fixture binding = %q", run.Configuration.Name)
	}
}

func TestPanelSaveGuardsBoundRunResponsibilities(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b, _, run := panelReviewFixture(t, "PASS", "P3")
	root, home := b.Root, b.Home
	beforeUser, beforeProject := overlayBytes(t, root, home)
	current := run.Configuration.Configuration

	if !nodeState(run.NodeStates, "product-review").Completed {
		t.Fatal("fixture must have a completed product review")
	}
	locked := settings.CloneConfiguration(current)
	locked.RoundLimits = map[string]int{"product-review": current.RoundLimit("product-review") + 1}
	if _, err := b.Save("project", "工作", locked, true, panelRevisions(t, b)); err == nil || !strings.Contains(err.Error(), "changes product-review, which is already completed") {
		t.Fatalf("completed responsibility round limit change: %v", err)
	}
	closed := settings.CloneConfiguration(current)
	closed.SetFlowNodeEnabled("product-review", false)
	if _, err := b.Save("project", "工作", closed, true, panelRevisions(t, b)); err == nil || !strings.Contains(err.Error(), "changes product-review, which is already completed") {
		t.Fatalf("completed responsibility closure: %v", err)
	}
	unjudged := settings.CloneConfiguration(current)
	unjudged.SetFlowNodeEnabled("judgement", false)
	if _, err := b.Save("project", "工作", unjudged, true, panelRevisions(t, b)); err == nil || !strings.Contains(err.Error(), "验证取舍随黑盒 QA、白盒 QA、质量门启用，不能单独关闭") {
		t.Fatalf("closing judgements on their own: %v", err)
	}
	afterUser, afterProject := overlayBytes(t, root, home)
	if string(beforeUser) != string(afterUser) || string(beforeProject) != string(afterProject) {
		t.Fatal("locked rejection changed overlay bytes")
	}

	// A disabled QA mode can be enabled for future work.
	enabledQA := settings.CloneConfiguration(current)
	enabledQA.QAModes = []string{"blackbox"}
	if _, err := b.Save("project", "工作", enabledQA, true, panelRevisions(t, b)); err != nil {
		t.Fatalf("disabled-node enable rejected: %v", err)
	}
	savedUser, savedProject := overlayBytes(t, root, home)

	// The gate owes future work, so development cannot be closed under it.
	tail := settings.CloneConfiguration(current)
	tail.FlowSelection = &settings.FlowSelection{Disabled: []string{"development"}}
	if _, err := b.Save("project", "工作", tail, true, panelRevisions(t, b)); err == nil || !strings.Contains(err.Error(), "outstanding QA, gate, or repair work") {
		t.Fatalf("closed development under an owed gate: %v", err)
	}

	// Disabling every owed enabled node leaves the run nothing to dispatch.
	stuck := settings.CloneConfiguration(current)
	stuck.FlowSelection = &settings.FlowSelection{Disabled: []string{"start-readiness", "development", "gate"}}
	if _, err := b.Save("project", "工作", stuck, true, panelRevisions(t, b)); err == nil || !strings.Contains(err.Error(), "no enabled node with outstanding dispatchable work") {
		t.Fatalf("zero-dispatchable candidate: %v", err)
	}
	afterUser, afterProject = overlayBytes(t, root, home)
	if !slices.Equal(savedUser, afterUser) || !slices.Equal(savedProject, afterProject) {
		t.Fatal("stuck rejection changed overlay bytes")
	}

	editable := settings.CloneConfiguration(enabledQA)
	choice := settings.ExecutionChoice{Provider: host.Claude, Model: "fresh"}
	editable.Execution = map[string]settings.ExecutionChoice{"product-review": choice}
	if _, err := b.Save("project", "工作", editable, true, panelRevisions(t, b)); err != nil {
		t.Fatalf("editable save rejected: %v", err)
	}
	effective, options, err := settings.LoadConfigurations(root, home)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := settings.SelectConfiguration(options, "工作")
	if err != nil || !saved.Configuration.Execution["product-review"].Equal(choice) || !slices.Equal(saved.Configuration.QAModes, enabledQA.QAModes) || effective.ConfigurationName != "工作" {
		t.Fatalf("saved value = %+v active=%q: %v", saved, effective.ConfigurationName, err)
	}

	// A non-bound save under a different name does not touch the binding.
	if _, err := b.Save("project", "旁路", editable, false, panelRevisions(t, b)); err != nil {
		t.Fatalf("nonbound save rejected: %v", err)
	}
	bindings, err := testDependencies().BoundConfigurations(root)
	if err != nil || !slices.Equal(bindings["工作"], []string{run.RunID}) || len(bindings["旁路"]) != 0 {
		t.Fatalf("nonbound save rebound: %v", bindings)
	}
}

// Repairs wait for the gates, so their switch and round limit stay editable
// until the gates have ended.
func TestPanelSaveChangesRepairBeforeTheGatesEnd(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := panelHome(t)
	root, _, run := panelRun(t, home)
	b := Backend{Application: testDependencies(), Root: root, Home: home}
	for _, id := range []string{"repair", "judgement"} {
		if node := nodeState(run.NodeStates, id); node.Completed || !node.Editable || node.WaitingReason != "等待验证结果" {
			t.Fatalf("%s before any verification = %+v", id, node)
		}
	}
	candidate := settings.CloneConfiguration(run.Configuration.Configuration)
	candidate.RoundLimits = map[string]int{"repair": candidate.RoundLimit("repair") + 1}
	if _, err := b.Save("project", "工作", candidate, true, panelRevisions(t, b)); err != nil {
		t.Fatalf("round limit before the gates ended: %v", err)
	}
	candidate.SetFlowNodeEnabled("repair", false)
	if _, err := b.Save("project", "工作", candidate, true, panelRevisions(t, b)); err != nil {
		t.Fatalf("closing repairs before the gates ended: %v", err)
	}
}

func TestPanelSaveCanonicalizesExecutionAliasesForBoundConfiguration(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	b, _, run := panelReviewFixture(t, "PASS", "P3")
	root := b.Root
	current := settings.CloneConfiguration(run.Configuration.Configuration)
	if !nodeState(run.NodeStates, "product-review").Completed {
		t.Fatal("fixture must have a completed product review")
	}
	for _, provider := range []struct{ alias, canonical string }{
		{"dsh", host.DeepSeek},
		{"claude", host.Claude},
	} {
		draft := settings.ExecutionChoice{Provider: provider.alias, Model: "review-model"}
		current.Execution = map[string]settings.ExecutionChoice{"product-review": draft}
		if _, err := b.Save("project", "工作", current, true, panelRevisions(t, b)); err != nil {
			t.Fatalf("saving %s for product review: %v", provider.alias, err)
		}
		if !current.Execution["product-review"].Equal(draft) {
			t.Fatalf("save changed caller's draft: %+v", current.Execution["product-review"])
		}
		data, err := os.ReadFile(projectConfigPath(root))
		if err != nil {
			t.Fatal(err)
		}
		var stored struct {
			Configurations map[string]settings.Configuration
		}
		if err := json.Unmarshal(data, &stored); err != nil {
			t.Fatal(err)
		}
		want := settings.ExecutionChoice{Provider: provider.canonical, Model: draft.Model}
		if got := stored.Configurations["工作"].Execution["product-review"]; !got.Equal(want) {
			t.Fatalf("saved %s execution = %+v, want %+v", provider.alias, got, want)
		}
	}
}

func TestPanelBuiltinOverwriteRemainsBoundAcrossReopen(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := panelHome(t)
	root, _, _ := panelRun(t, home)
	base := panelGit(t, root, "rev-parse", "HEAD")
	admission, _ := panelAdmission(t, root, "builtin-target", host.Claude)
	_, run, err := startPanelRun(t, app.StartOptions{Root: root, Configuration: settings.DefaultConfigurationName,
		Request: app.StartRequest{RunID: "builtin-run", Provider: host.Claude, VCS: "git",
			BaseSnapshot: base, DefinitionSource: app.DefaultDefinitionSource,
			DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: panelReceipt(root, "requirements.md")},
		Admission: admission, Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	b := Backend{Application: testDependencies(), Root: root, Home: home}
	candidate := settings.CloneConfiguration(run.Configuration.Configuration)
	candidate.Execution = map[string]settings.ExecutionChoice{"product-review": {Provider: "z-code", Model: "selected-native-model"}}
	if _, err := b.Save("project", settings.DefaultConfigurationName, candidate, true, panelRevisions(t, b)); err != nil {
		t.Fatal(err)
	}
	reopened, err := testDependencies().Open(root, run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	applied, err := reopened.Drive()
	if err != nil || applied.Configuration.Name != settings.DefaultConfigurationName || applied.Configuration.Configuration.Execution["product-review"].Provider != host.ZCode || applied.Configuration.Configuration.Execution["product-review"].Model != "selected-native-model" {
		t.Fatalf("bound builtin run did not read overwritten choice: %+v %v", applied.Configuration, err)
	}
	effective, options, err := settings.LoadConfigurations(root, home)
	selected, selectErr := settings.SelectConfiguration(options, settings.DefaultConfigurationName)
	if err != nil || selectErr != nil || effective.ConfigurationName != "工作" || !selected.Builtin || selected.Source != projectConfigPath(root) {
		t.Fatalf("overwrite changed active name or builtin identity: %+v %+v %v %v", effective, selected, err, selectErr)
	}
	beforeUser, beforeProject := overlayBytes(t, root, home)
	if _, err := b.Delete("project", settings.DefaultConfigurationName, panelRevisions(t, b)); err == nil {
		t.Fatal("overwritten builtin was deleted")
	}
	if _, err := b.Rename("project", settings.DefaultConfigurationName, "renamed", panelRevisions(t, b)); err == nil {
		t.Fatal("overwritten builtin was renamed")
	}
	afterUser, afterProject := overlayBytes(t, root, home)
	if !slices.Equal(beforeUser, afterUser) || !slices.Equal(beforeProject, afterProject) {
		t.Fatal("rejected builtin identity edit changed overlays")
	}
}

func TestPanelEditSettingRestrictsToPanelFlags(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := panelHome(t)
	root := t.TempDir()
	b := Backend{Application: testDependencies(), Root: root, Home: home}
	putJSON(t, projectConfigPath(root), `{"panelSelection":false}`)
	revisions := panelRevisions(t, b)
	if _, err := b.EditPanelSetting(context.Background(), "panelSelection", "true", programSelection{}, revisions); err != nil {
		t.Fatal(err)
	}
	effective, err := settings.Load(root, home)
	if err != nil || !effective.Values.PanelSelection {
		t.Fatalf("selection flag = %v %v", effective.Values.PanelSelection, err)
	}
	if _, err := b.EditPanelSetting(context.Background(), "panelSelection", "false", programSelection{}, panelRevisions(t, b)); err != nil {
		t.Fatal(err)
	}
	effective, err = settings.Load(root, home)
	if err != nil || effective.Values.PanelSelection {
		t.Fatalf("selection flag = %v %v", effective.Values.PanelSelection, err)
	}
	if _, err := b.EditPanelSetting(context.Background(), "panelIdleTimeout", "300", programSelection{}, panelRevisions(t, b)); err == nil {
		t.Fatal("retired panel setting wrote")
	}
	if _, err := b.EditPanelSetting(context.Background(), "capacity", "9", programSelection{}, panelRevisions(t, b)); err == nil {
		t.Fatal("non-panel flag wrote")
	}
	if _, err := b.EditPanelSetting(context.Background(), "panelSelection", "bogus", programSelection{}, panelRevisions(t, b)); err == nil {
		t.Fatal("invalid boolean wrote")
	}
}

func TestPanelExecutionOptionsAndGatesNeedRegisteredRuntime(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := panelHome(t)
	root := t.TempDir()
	b := Backend{Application: testDependencies(), Root: root, Home: home}
	if _, err := b.Gates(); err == nil || !strings.Contains(err.Error(), "UNREGISTERED_INSTALL") {
		t.Fatalf("gates without runtime = %v", err)
	}
	if _, err := b.ExecutionDefaults(t.Context(), "", app.ExecutionSelectionInput{Node: "development"}); err == nil || !strings.Contains(err.Error(), "UNREGISTERED_INSTALL") {
		t.Fatalf("options without runtime = %v", err)
	}
	state, err := b.State()
	if err != nil || state.Error != "" {
		t.Fatalf("library state failed with missing runtime: %+v %v", state, err)
	}

	// A registered runtime resolves candidates minus the QA gates. The record
	// needs a real installed package identity and the launcher's invocation
	// path, exactly as a project-scope install would leave them.
	admission, registryPath := panelAdmission(t, root, "panel-gates", host.Claude)
	putJSON(t, filepath.Join(admission.Target, "gates", "quality.md"), "---\r\n简介: |\r\n  安装目录的简介\r\n  第二行\r\n---\r\nQUALITY_PROMPT_BODY")
	putJSON(t, filepath.Join(admission.Target, "gates", "security.md"), "# 安全门\n简介: 正文不是简介字段")
	putJSON(t, filepath.Join(admission.Target, "gates", "performance.md"), "---\ndescription: Installed performance description\n---\nPERFORMANCE_PROMPT_BODY")
	// The installed identity covers the package parts the fixture declares.
	putJSON(t, filepath.Join(admission.Target, "formal-gates.manifest.json"), `{"package_parts":["formal-gates.manifest.json","bin/","prompts/","gates/"]}`)
	receipt, err := installation.PackageReceipt(admission.Target)
	if err != nil {
		t.Fatal(err)
	}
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
		data, err = json.Marshal(document)
		if err != nil {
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
	t.Cleanup(func() {
		os.Args[0] = original
	})
	b.Root, err = CanonicalRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	gates, err := b.Gates()
	if err != nil {
		t.Fatal(err)
	}

	if slices.Contains(gates.Candidates, "blackbox") || slices.Contains(gates.Candidates, "whitebox") || slices.Contains(gates.Candidates, "merge-gate") {
		t.Fatalf("reserved gates are selectable: %v", gates.Candidates)
	}
	want := map[string]string{"quality": "安装目录的简介\n第二行", "security": "", "performance": "Installed performance description"}
	for id, description := range want {
		index := slices.IndexFunc(gates.Gates, func(gate GateView) bool {
			return gate.ID == id
		})
		if index < 0 || gates.Gates[index].Description != description || gates.Gates[index].Content == "" || gates.Gates[index].Revision == "" {
			t.Fatalf("gate %s missing content or metadata: %+v", id, gates.Gates)
		}
	}
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "http://127.0.0.1:1234/api/gates?root="+url.QueryEscape(root), nil)
	panelTestHandler(t, b.Home, "127.0.0.1:1234", "token").ServeHTTP(recorder, req)
	if recorder.Code != 200 {
		t.Fatalf("gate API: %d %s", recorder.Code, recorder.Body.String())
	}
	var response GateList
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || !reflect.DeepEqual(response, gates) {
		t.Fatalf("gate API differs from the catalog: %+v %v", response, err)
	}

}

func startPanelRun(t *testing.T, options app.StartOptions) (*app.Application, app.Run, error) {
	t.Helper()
	if err := app.CompleteIntakeClarification(&options.Request.IntakeConfirmationReceipt); err != nil {
		t.Fatal(err)
	}
	if options.Request.IntakeConfirmationReceipt.IntakeID == "" {
		if err := app.IdentifyIntake(&options.Request.IntakeConfirmationReceipt); err != nil {
			t.Fatal(err)
		}
	}
	directory := filepath.Join(options.Root, ".gates", "tmp", "intake")
	_, position, err := app.SaveOriginalCandidate(directory, options.Request.IntakeConfirmationReceipt)
	if err != nil {
		t.Fatal(err)
	}
	paths, err := app.OriginalPayloadPaths(directory)
	if err != nil {
		t.Fatal(err)
	}
	configuration, err := app.StartConfiguration(options.Root, options.Configuration)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.SelectIntake(context.Background(), options.Root, paths[position-1], configuration.ConfigurationName, func(app.IntakeSelection, settings.Effective, app.IntakePreview) error {
		return nil
	}, nil, ""); err != nil {
		t.Fatal(err)
	}
	options.ArtifactRoot = options.Root
	if options.Owner.Session == "" {
		options.Owner.Session = "panel-parent"
	}
	return testDependencies().Start(options)
}

func TestPanelSaveChecksEveryRunBoundToTheName(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home := panelHome(t)
	root, first, firstRun := panelRun(t, home)
	b := Backend{Application: testDependencies(), Root: root, Home: home}
	const node = "product-review"
	originalChoice := settings.ExecutionChoice{Provider: host.Claude, Model: "original-model"}
	current := settings.CloneConfiguration(firstRun.Configuration.Configuration)
	current.Execution = map[string]settings.ExecutionChoice{node: originalChoice}
	if _, err := b.Save("project", "工作", current, true, panelRevisions(t, b)); err != nil {
		t.Fatal(err)
	}
	admission, _ := panelAdmission(t, root, "shared-target", host.Claude)
	second, secondRun, err := startPanelRun(t, app.StartOptions{Root: root, Configuration: "工作", Request: app.StartRequest{RunID: "shared-run", Provider: host.Claude, VCS: "git", BaseSnapshot: panelGit(t, root, "rev-parse", "HEAD"), DefinitionSource: app.DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest, IntakeConfirmationReceipt: panelReceipt(root, "requirements.md")}, Admission: admission, Capacity: 2})
	if err != nil {
		t.Fatal(err)
	}
	firstRun, err = first.Drive()
	if err != nil {
		t.Fatal(err)
	}
	claimed := panelExecution(t, second, "")
	if !claimed.Choice.Equal(originalChoice) || len(claimed.Request) == 0 {
		t.Fatalf("claimed request did not use the original choice: %+v", claimed.Choice)
	}
	unclaimed := firstRun.Attempts[claimed.Ref.Task]
	if !nodeState(firstRun.NodeStates, node).Editable || unclaimed.Bindings.Responsibility != originalChoice.Provider || unclaimed.Bindings.Model == nil || *unclaimed.Bindings.Model != originalChoice.Model {
		t.Fatalf("the first run must have an editable review issued with the original choice: %+v", unclaimed)
	}
	if execution, ok := unclaimed.CurrentExecution(); ok && execution.ClaimRevision != 0 {
		t.Fatal("the first run already claimed its review")
	}
	bound, err := b.Application.BoundConfigurations(root)
	boundRuns := bound["工作"]
	if err != nil || len(boundRuns) != 2 || !slices.Contains(boundRuns, firstRun.RunID) || !slices.Contains(boundRuns, secondRun.RunID) {
		t.Fatalf("bindings: %v %v", bound, err)
	}
	if _, err := b.Save("project", "工作", current, true, panelRevisions(t, b)); err != nil {
		t.Fatalf("unchanged candidate over a claimed obligation rejected: %v", err)
	}

	locked := settings.CloneConfiguration(current)
	locked.RoundLimits = map[string]int{node: current.RoundLimit(node) + 1}
	beforeUser, beforeProject := overlayBytes(t, root, home)
	if _, err := b.Save("project", "工作", locked, true, panelRevisions(t, b)); err == nil || !strings.Contains(err.Error(), "changes product-review, which is already completed, claimed, or bypassed") {
		t.Fatalf("round limit change under the claimed responsibility in %s: %v", secondRun.RunID, err)
	}
	afterUser, afterProject := overlayBytes(t, root, home)
	if !slices.Equal(beforeUser, afterUser) || !slices.Equal(beforeProject, afterProject) {
		t.Fatal("rejected multi-run save changed configuration sources")
	}

	candidate := settings.CloneConfiguration(current)
	nextChoice := settings.ExecutionChoice{Provider: host.Claude, Model: "changed-model"}
	candidate.Execution[node] = nextChoice
	if _, err := b.Save("project", "工作", candidate, true, panelRevisions(t, b)); err != nil {
		t.Fatalf("saving shared execution choice: %v", err)
	}
	second, err = b.Application.Open(root, secondRun.RunID)
	if err != nil {
		t.Fatal(err)
	}
	updated, err := second.Drive()
	if err != nil || !updated.Configuration.Configuration.Execution[node].Equal(nextChoice) || !nodeState(updated.NodeStates, node).Running {
		t.Fatalf("run did not apply the shared setting alongside the running review: %+v %v", updated.Configuration, err)
	}
	preserved, err := second.ExecutionOperation(claimed.Ref)
	if err != nil || preserved.Ref != claimed.Ref || !preserved.Choice.Equal(originalChoice) || preserved.RequestDigest != claimed.RequestDigest || !slices.Equal(preserved.Request, claimed.Request) {
		t.Fatalf("shared save changed the claimed request in %s: choice=%+v error=%v", secondRun.RunID, preserved.Choice, err)
	}
	next := panelExecution(t, first, unclaimed.ActionID)
	var request struct{ Model string }
	if err := json.Unmarshal(next.Request, &request); err != nil || request.Model != nextChoice.Model || !next.Choice.Equal(nextChoice) || next.Ref.AttemptID != unclaimed.ID {
		t.Fatalf("unclaimed review did not use the saved model: choice=%+v request model=%q attempt=%s error=%v", next.Choice, request.Model, next.Ref.AttemptID, err)
	}
}
