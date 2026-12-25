package app

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
	"formal-gates/internal/settings"
)

func TestStartRefusesDutiesWhoseRunnerCannotTakeTheCallersPermissions(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	verifiedStartFixture(t, root)
	receipt, candidate := publishSelectionIntake(t, root)
	effective, err := StartConfiguration(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", effective.ConfigurationName, nil, func(config *settings.Configuration) error {
		if config.Execution == nil {
			config.Execution = map[string]settings.ExecutionChoice{}
		}
		config.Execution["development"] = settings.ExecutionChoice{Provider: host.DeepSeek}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	options := StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), ArtifactRoot: root, Admission: testAdmission(t, root, "permission-runtime", "sha256:package", host.Claude),
		Request: StartRequest{RunID: "permitted", BaseSnapshot: testkit.FrozenSnapshot, IntakeConfirmationReceipt: receipt}}
	selectOriginalIntake(t, options)
	options.Caller = host.Call{Provider: host.Claude, Session: "controller", Source: host.CallSource{Session: "controller", PermissionMode: "default"}}
	dependencies := testDependencies()
	dependencies.NativeConfigRoot = func(string, settings.Values) (string, error) { return home, nil }
	_, _, err = dependencies.Start(options)
	if err == nil {
		t.Fatal("a run started with a duty its caller cannot authorize")
	}
	for _, text := range []string{"HOST_PERMISSION_UNAVAILABLE", "开发（由 DeepSeek Harness 执行）", "主对话当前的权限模式无法转交", "在原主对话补齐上述权限"} {
		if !strings.Contains(err.Error(), text) {
			t.Errorf("the refusal does not state %q: %v", text, err)
		}
	}
	if strings.Count(err.Error(), "\n- ") != 1 {
		t.Error("the refusal names a duty that keeps its own platform", err)
	}
	for _, path := range []string{filepath.Join(root, EngineNamespace, "permitted"), startIntentPath(root, "permitted")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("the refused start wrote run state", path, err)
		}
	}
	if _, err := CheckIntakeSelection(root, candidate, effective.ConfigurationName, ""); err != nil {
		t.Fatal("the refusal dropped the user's selection", err)
	}
	if runtime.GOOS != "windows" {
		return
	}
	options.Caller.Source.PermissionMode = "bypassPermissions"
	if _, run, err := dependencies.Start(options); err != nil || run.Status != "ACTIVE" {
		t.Fatal("the original selection did not start after the permission changed", run.Status, err)
	}
}

func TestStartPermissionsFollowWhetherTheCallersPlatformRunsItsOwnChildren(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	parent := &host.Descriptor{ID: "parent-platform", ManifestName: "Parent", Children: &host.ChildWorkers{}}
	minimal := &host.Descriptor{ID: "minimal-platform", ManifestName: "Minimal"}
	for _, platform := range []*host.Descriptor{parent, minimal} {
		if err := host.Register(platform); err != nil {
			t.Fatal(err)
		}
	}
	effective := settings.Effective{Configuration: settings.Configuration{QAModes: settings.QAModes, Execution: map[string]settings.ExecutionChoice{}}}
	check := func(provider string) error {
		return testDependencies().checkStartPermissions(t.TempDir(), provider, effective, host.Call{Provider: provider, Session: "controller"})
	}
	if err := check(parent.ID); err != nil {
		t.Fatal("children of the caller need no transferred permission", err)
	}
	err := check(minimal.ID)
	if err == nil {
		t.Fatal("a platform without a permission reader handed its commands to its own independent sessions")
	}
	for _, text := range []string{"- 开发（由 Minimal 执行）", "- 返修（由 Minimal 执行）", "无法转交给独立会话"} {
		if !strings.Contains(err.Error(), text) {
			t.Errorf("the refusal does not state %q: %v", text, err)
		}
	}
	if strings.Count(err.Error(), "\n- ") != 2 {
		t.Error("the refusal names a duty that runs no commands", err)
	}
	effective.Configuration.Execution["development"] = settings.ExecutionChoice{Provider: host.Codex}
	if err := check(parent.ID); err == nil || !strings.Contains(err.Error(), "- 开发（由 Codex 执行）") {
		t.Fatal("a platform without a permission reader handed its commands to another platform", err)
	}
}
