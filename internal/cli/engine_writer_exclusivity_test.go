package cli

import (
	"bytes"
	"fmt"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

// frozenGitRunner 只读取单提交、无未提交内容的仓库；提交与树身份分别固定，
// 所有提交参数均须绑定 frozenSnapshot。
const frozenSnapshot = "0123456789abcdef0123456789abcdef01234567"
const frozenTree = "0123456789abcdef0123456789abcdef01234568"

type frozenGitRunner struct{}

func (frozenGitRunner) Run(dir, command string, args ...string) (string, error) {
	joined := strings.Join(args, " ")
	if command != "git" {
		return "", fmt.Errorf("frozen git fixture: unexpected command %s %s", command, joined)
	}
	switch {
	case joined == "rev-parse --show-toplevel":
		return dir, nil
	case joined == "rev-parse HEAD":
		return frozenSnapshot, nil
	case len(args) == 3 && args[0] == "rev-parse" && args[1] == "--verify" && args[2] == frozenSnapshot+"^{commit}":
		return frozenSnapshot, nil
	case len(args) == 2 && args[0] == "rev-parse" && args[1] == frozenSnapshot+"^{tree}":
		return frozenTree, nil
	case len(args) == 3 && args[0] == "merge-base" && args[1] == frozenSnapshot && args[2] == frozenSnapshot:
		return frozenSnapshot, nil
	case joined == "status --porcelain=v1 -z --no-renames --untracked-files=all":
		return "", nil
	case len(args) == 3 && args[0] == "rev-list" && args[1] == "--count" && args[2] == frozenSnapshot+".."+frozenSnapshot:
		return "0", nil
	}
	return "", fmt.Errorf("frozen git fixture: unexpected command git %s", joined)
}

// The single confirmed artifact carries both the requirement and its plan.
func writerIntakeReceipt(t *testing.T, root string) app.IntakeConfirmationReceipt {
	t.Helper()
	path := "requirements.md"
	writeWriterRequirement(t, root)
	preview, err := app.PrepareIntake(root, path, "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	chooseCLIIntake(t, root, &preview.IntakeCandidate, "")
	return preview.IntakeCandidate
}

func writeWriterRequirement(t *testing.T, root string) {
	t.Helper()
	path := filepath.Join(root, "requirements.md")
	if _, err := os.Stat(path); err == nil {
		return
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	content := cliStructuredRequirement("Engine entries preserve the authoritative run binding and reject legacy writes.") + "\n## 方案\n\nUse the engine namespace and its public entry points; legacy write commands must reject this run.\n"
	mustWriteCLI(t, path, content)
}

// startEngineRunForWriterTest 以 façade 建立真实 engine run（默认启用全部节点，
// 独立临时 root），返回 façade 与其权威 state.json 路径。
func startEngineRunForWriterTest(t *testing.T) (*app.Application, string, string) {
	t.Helper()
	root := t.TempDir()
	receipt := writerIntakeReceipt(t, root)
	f, _, err := testDependencies().Start(app.StartOptions{Root: testkit.WithVCSRunner(root, frozenGitRunner{}), ArtifactRoot: root, Request: app.StartRequest{
		RunID: "writer-exclusive", BaseSnapshot: frozenSnapshot,
		DefinitionSource: app.DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest,
		IntakeConfirmationReceipt: receipt,
	}, Admission: engineWriterAdmission(t, root)})
	if err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(root, app.EngineNamespace, "writer-exclusive", "state.json")
	return f, root, statePath
}

// 非引擎写入口不可创建其他状态，也不可改写 engine 权威状态。
func TestLegacyWritersCannotReachEngineRunState(t *testing.T) {
	t.Parallel()
	f, root, statePath := startEngineRunForWriterTest(t)
	if _, err := f.Drive(); err != nil {
		t.Fatalf("drive: %v", err)
	}
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range [][]string{
		{"workflow", "requirement", "--run-id", "writer-exclusive", "--revision", "rev-2", "--root", root},
		{"workflow", "authorize-repair", "--run-id", "writer-exclusive", "--root", root, "--package-root", "."},
	} {
		var stdout, stderr bytes.Buffer
		if code := Run("formal-gates", command, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}); code == 0 {
			t.Fatalf("%v unexpectedly succeeded: %s", command, stdout.String())
		}
		if _, err := os.Stat(filepath.Join(root, ".gates", "tmp", "writer-exclusive", "state.json")); !os.IsNotExist(err) {
			t.Fatalf("%v created legacy state: %v", command, err)
		}
	}
	after, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("legacy entry mutated the engine authoritative state")
	}
}

// startAdmittedEngineRun 建立可经公开 CLI 打开的 engine run：真实 install/bootstrap
// 产出稳定注册表与回执，Start 的 Admission 身份取自解析出的注册表记录（公开
// CLI 打开 engine run 的唯一合法通道）。
func startAdmittedEngineRun(t *testing.T, root string, nativeBase ...string) *app.Application {
	return startAdmittedEngineRunWithProviders(t, root, nil, nativeBase...)
}

func startAdmittedEngineRunWithProviders(t *testing.T, root string, providers []string, nativeBase ...string) *app.Application {
	t.Helper()
	return startAdmittedEngineRunForHost(t, root, host.Claude, providers, nativeBase...)
}

func startAdmittedEngineRunForHost(t *testing.T, root, provider string, providers []string, nativeBase ...string) *app.Application {
	t.Helper()
	return startAdmittedEngineRunForOwner(t, root, provider, app.OwnerBinding{}, providers, nativeBase...)
}

// installFixtureHost installs and bootstraps the fixture package for one host.
func installFixtureHost(t *testing.T, dependencies app.Dependencies, provider string, scope ...string) {
	t.Helper()
	source := writeInstallSource(t, "source")
	if err := os.Remove(filepath.Join(source, "prompts", "actions", "sample-action.md")); err != nil {
		t.Fatal(err)
	}
	for _, id := range prompts.RequiredActionIDs {
		mustWriteCLI(t, filepath.Join(source, "prompts", "actions", id+".md"), id+" instructions\n")
	}
	homePath, homeErr := os.UserHomeDir()
	if homeErr != nil {
		t.Fatal(homeErr)
	}
	originalInvocation := os.Args[0]
	os.Args[0] = filepath.Join(homePath, ".local", "bin", installTestBinaryName())
	t.Cleanup(func() { os.Args[0] = originalInvocation })
	var stdout, stderr bytes.Buffer
	if code := Run("formal-gates", append([]string{"install", "--source", source, "--host", provider, "--force"}, scope...), IO{Application: dependencies, Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}); code != 0 {
		t.Fatalf("install failed (rc=%d): %s%s", code, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run("formal-gates", append([]string{"install", "--source", source, "--host", provider, "--bootstrap"}, scope...), IO{Application: dependencies, Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}); code != 0 {
		t.Fatalf("bootstrap failed (rc=%d): %s%s", code, stdout.String(), stderr.String())
	}
}

// frozenStartSettings freezes every provider's paths.
func frozenStartSettings(t *testing.T, root string, providers ...string) *settings.Effective {
	t.Helper()
	effective, err := app.StartConfiguration(root, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, provider := range providers {
		effective, err = settings.Freeze(provider, effective)
		if err != nil {
			t.Fatal(err)
		}
	}
	return &effective
}

func startAdmittedEngineRunForOwner(t *testing.T, root, provider string, owner app.OwnerBinding, providers []string, nativeBase ...string) *app.Application {
	dependencies := testDependencies()
	t.Helper()
	originalResolver := dependencies.ResolveInstallation
	dependencies.ResolveInstallation = installation.ResolveRunInstallation
	t.Cleanup(func() { dependencies.ResolveInstallation = originalResolver })
	testkit.ConfigureNativePaths(t, root, append([]string{provider}, providers...)...)
	installFixtureHost(t, dependencies, provider, "--scope", "global")
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	registryPath := filepath.Join(home, ".formal-gates", "registry.json")
	doc, loadErr := installation.LoadRegistry(registryPath)
	if loadErr != nil || len(doc.Records) == 0 {
		t.Fatalf("load registry: %v (%d records)", loadErr, len(doc.Records))
	}
	admission, err := installation.ResolveEngineAdmission(root, "")
	if err != nil {
		t.Fatalf("resolve admission: %v", err)
	}
	var runner vcs.Runner = frozenGitRunner{}
	base := frozenSnapshot
	if len(nativeBase) != 0 {
		runner, base = vcs.ExecRunner{}, nativeBase[0]
	}
	receipt := writerIntakeReceipt(t, root)
	f, _, err := dependencies.Start(app.StartOptions{Root: testkit.WithVCSRunner(root, runner), ArtifactRoot: root, Owner: owner, Settings: frozenStartSettings(t, root, append([]string{provider}, providers...)...), Request: app.StartRequest{
		RunID: "writer-exclusive", BaseSnapshot: base, Provider: admission.Provider,
		DefinitionSource: app.DefaultDefinitionSource, DefinitionDigest: definition.WorkflowDefinitionDigest,
		IntakeConfirmationReceipt: receipt,
	}, Admission: &app.Admission{LauncherPath: admission.LauncherPath, RegistryPath: admission.RegistryPath, Target: admission.Target, Provider: admission.Provider, PackageDigest: admission.PackageDigest, InstalledTargetIdentity: admission.RecordID, Generation: admission.Generation, Lease: admission.Lease, Token: admission.Token}})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// snapshotEngineRunTree 固定 engine run 目录全部文件字节（相对路径→内容）。
// snapshotEngineRunTree reads the run's files. Presented-reply acknowledgements
// only route later calls, so they are not part of the run's facts.
func snapshotEngineRunTree(t *testing.T, root, runID string) map[string]string {
	t.Helper()
	files := map[string]string{}
	dir := filepath.Join(root, app.EngineNamespace, runID)
	presented := workflowNativeReplyDirectory(root, runID, workflowPresentedRepliesPayload)
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() && path == presented {
			return filepath.SkipDir
		}
		if err != nil || entry.IsDir() {
			return err
		}
		rel, relErr := filepath.Rel(dir, path)
		if relErr != nil {
			return relErr
		}
		// The lock holds no run content, and Windows refuses to read it while
		// the connection's native work holds it.
		if entry.Name() == "promotion.lock" {
			files[rel] = ""
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		files[rel] = string(data)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// Non-engine workflow entries cannot load or write a run.
func TestLegacyWriteCommandsRejectEngineRunPerCommand(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	startAdmittedEngineRun(t, root)
	statePath := filepath.Join(root, app.EngineNamespace, "writer-exclusive", "state.json")
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range retiredWorkflowCommands {
		runFlag := "--run-id"
		if command == "cleanup" {
			runFlag = "--run"
		}
		var stdout, stderr bytes.Buffer
		code := Run("formal-gates", []string{"workflow", command, runFlag, "writer-exclusive", "--root", root}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr})
		combined := stdout.String() + stderr.String()
		if code == 0 {
			t.Errorf("workflow %s reached a legacy writer for an engine run", command)
		}
		if !strings.Contains(combined, "unknown workflow subcommand") {
			t.Errorf("workflow %s rejected without %s: %s", command, "unknown workflow subcommand", combined)
		}
		if _, err := os.Stat(filepath.Join(root, ".gates", "tmp", "writer-exclusive", "state.json")); !os.IsNotExist(err) {
			t.Errorf("workflow %s created legacy state", command)
		}
	}
	after, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("fenced legacy entries mutated the engine authoritative state")
	}
}

// TestPublicCleanupCannotOperateOnActiveEngineRun：公开 cleanup 不是 engine 的
// 第二清理通道——对活动 engine run 显式拒绝且 run 目录文件字节不变。
func TestPublicCleanupCannotOperateOnActiveEngineRun(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	startAdmittedEngineRun(t, root)
	before := snapshotEngineRunTree(t, root, "writer-exclusive")
	var stdout, stderr bytes.Buffer
	code := Run("formal-gates", []string{"workflow", "cleanup", "--run", "writer-exclusive", "--root", root}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr})
	combined := stdout.String() + stderr.String()
	if code == 0 || !strings.Contains(combined, "unknown workflow subcommand") {
		t.Fatalf("public cleanup operated on an active engine run (rc=%d): %s", code, combined)
	}
	if tree := snapshotEngineRunTree(t, root, "writer-exclusive"); !reflect.DeepEqual(before, tree) {
		t.Fatal("rejected cleanup mutated the engine run directory")
	}
}

// TestAlternatingLegacyAndEngineEntriesKeepBindingLocked：同一 run 交替调用旧
// 入口与 engine 入口——legacy 写入口拒绝、engine 入口照常服务，writer/schema/
// definition 绑定（request.json＋state.json 字节）不可改。
func TestAlternatingLegacyAndEngineEntriesKeepBindingLocked(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	root := t.TempDir()
	startAdmittedEngineRun(t, root)
	statePath := filepath.Join(root, app.EngineNamespace, "writer-exclusive", "state.json")
	engineDir := filepath.Join(root, app.EngineNamespace, "writer-exclusive")
	stateBefore, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	requestBefore, err := os.ReadFile(filepath.Join(engineDir, "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	// 非引擎写入口被拒绝后，status 仍可读取；无效 next 候选不改变绑定。
	var stdout, stderr bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "requirement", "--run-id", "writer-exclusive", "--root", root, "--revision", "r2", "--meaning", "meaning-preserved"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}); code == 0 {
		t.Fatal("legacy requirement entry accepted an engine run")
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run("formal-gates", []string{"workflow", "status", "--run-id", "writer-exclusive", "--root", root}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}); code != 0 {
		t.Fatalf("engine status failed after a rejected legacy entry: %s%s", stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "writer-exclusive") {
		t.Fatalf("engine status lost the run identity: %s", stdout.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run("formal-gates", []string{"workflow", "next", "--run-id", "writer-exclusive", "--root", root, "--decision", "-"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdin: strings.NewReader(`{"request":"NOT_A_KIND"}`), Stdout: &stdout, Stderr: &stderr}); code == 0 {
		t.Fatal("engine control candidate accepted an unknown request kind")
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run("formal-gates", []string{"workflow", "abort", "--run-id", "writer-exclusive", "--root", root}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}); code == 0 {
		t.Fatal("legacy abort entry accepted an engine run")
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run("formal-gates", []string{"workflow", "status", "--run-id", "writer-exclusive", "--root", root}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}); code != 0 {
		t.Fatalf("engine status failed after alternating entries: %s%s", stdout.String(), stderr.String())
	}
	stateAfter, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	requestAfter, err := os.ReadFile(filepath.Join(engineDir, "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stateBefore, stateAfter) || !bytes.Equal(requestBefore, requestAfter) {
		t.Fatal("alternating entries changed the writer/schema/definition binding bytes")
	}
}

func engineWriterAdmission(t *testing.T, root string) *app.Admission {
	t.Helper()
	registryPath, target, generation, lease, token := testkit.Installation(t, root, "target-1", "sha256:package", host.Claude)
	catalog, err := prompts.LoadPromptCatalog(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, filepath.Join(target, "prompts", "reviewer-base.md"), catalog.Base)
	for _, action := range catalog.Actions {
		mustWriteCLI(t, filepath.Join(target, "prompts", "actions", action.ID+".md"), action.Content)
	}
	for _, gate := range catalog.Gates {
		mustWriteCLI(t, filepath.Join(target, "gates", gate.ID+".md"), gate.Content)
	}
	a := &app.Admission{RegistryPath: registryPath, Target: target, Root: root, Provider: host.Claude,
		PackageDigest: "sha256:package", InstalledTargetIdentity: "target-1", Generation: generation, Lease: lease, Token: token}
	return a
}

func (r frozenGitRunner) RunRaw(dir, command string, input []byte, args ...string) ([]byte, error) {
	out, err := r.Run(dir, command, args...)
	return []byte(out), err
}
