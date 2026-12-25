package installation

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
)

func TestDshGlobalHomeFollowsNativeSelectionAndKeepsInstalledTarget(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := copyPackageFixture(t)
	home, bin := t.TempDir(), t.TempDir()
	config := filepath.Join(home, "AppData", "Roaming")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("DSH_HOME", "")
	t.Setenv("APPDATA", config)
	t.Setenv("LOCALAPPDATA", home)
	t.Setenv("PATH", bin)
	desktop := filepath.Join(home, "Programs", "DSH Desktop")
	mustWriteValidateTest(t, filepath.Join(desktop, "DSH Desktop.exe"), "desktop")
	mustWriteValidateTest(t, filepath.Join(desktop, "resources", "app.asar"), "bundle")
	desktopHome := filepath.Join(config, "dsh-desktop", "harness")
	cliHome := filepath.Join(home, ".dsh")
	profile := filepath.Join(desktopHome, "profiles", "web", dshPatchFileName)
	const userPatch = "- modify: user-plugin\n"
	mustWriteValidateTest(t, profile, userPatch)
	checkHome := func(want string) {
		t.Helper()
		target, err := resolveInstallTarget("dsh", "global", "")
		if err != nil {
			t.Fatal(err)
		}
		if !vcs.SamePath(target.targetPath, filepath.Join(want, "skills", "formal-gates")) ||
			!vcs.SamePath(target.hookConfig, filepath.Join(want, dshPatchFileName)) ||
			!vcs.SamePath(target.managedRulePath, filepath.Join(want, "AGENTS.md")) {
			t.Fatalf("expected DSH home %q, got %+v", want, target)
		}
	}
	checkHome(desktopHome)
	t.Run("separate user configuration", func(t *testing.T) {
		t.Setenv("APPDATA", t.TempDir())
		checkHome(cliHome)
	})
	options := InstallOptions{
		Host: "dsh", Scope: "global", Source: source, Force: true,
		RegistryPath: filepath.Join(home, "registry.json"),
		BinaryTarget: filepath.Join(home, "stable", NativeBinaryName()),
	}
	if _, err := Install(options); err != nil {
		t.Fatal(err)
	}
	mustWriteValidateTest(t, filepath.Join(bin, "dsh.exe"), "cli")
	checkHome(desktopHome)
	t.Setenv("APPDATA", filepath.Join(home, "fresh-configuration"))
	checkHome(cliHome)
	options.BinaryTarget = ""
	launcher, err := ResolveInstallLauncher(options)
	if err != nil || !vcs.SamePath(launcher, filepath.Join(home, "stable", NativeBinaryName())) {
		t.Fatalf("registered launcher %q, %v", launcher, err)
	}
	fixtureLauncherInvocation(t, launcher)
	if err := RequireInstallLauncher(options); err != nil {
		t.Fatal(err)
	}
	options.Bootstrap = true
	if _, err := Install(options); err != nil {
		t.Fatal(err)
	}
	options.Bootstrap = false
	if _, err := Install(options); err != nil {
		t.Fatal(err)
	}
	uninstall := UninstallOptions{Host: "dsh", Scope: "global", RegistryPath: options.RegistryPath}
	doc, err := LoadRegistry(options.RegistryPath)
	if err != nil || len(doc.Records) != 1 || !vcs.SamePath(doc.Records[0].Target, filepath.Join(desktopHome, "skills", "formal-gates")) {
		t.Fatalf("expected one desktop registration, got %+v, %v", doc.Records, err)
	}
	patch, err := os.ReadFile(filepath.Join(desktopHome, dshPatchFileName))
	if err != nil || strings.Count(string(patch), dshPluginRelName) != 1 {
		t.Fatalf("unexpected home patch %q, %v", patch, err)
	}
	if err := RequireUninstallLauncher(uninstall); err != nil {
		t.Fatal(err)
	}
	if _, err := Uninstall(uninstall); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(profile); err != nil || string(got) != userPatch {
		t.Fatalf("desktop profile changed %q, %v", got, err)
	}
	if _, err := os.Stat(cliHome); !os.IsNotExist(err) {
		t.Fatalf("maintenance created a CLI installation: %v", err)
	}
	checkHome(cliHome)
	options.BinaryTarget = launcher
	report, err := Install(options)
	if err != nil || len(report.Targets) != 1 || !vcs.SamePath(report.Targets[0].TargetPath, filepath.Join(cliHome, "skills", "formal-gates")) {
		t.Fatalf("fresh global installation did not follow the CLI: %+v %v", report.Targets, err)
	}
	t.Setenv("PATH", t.TempDir())
	checkHome(cliHome)
	if _, err := Uninstall(uninstall); err != nil {
		t.Fatal(err)
	}
	checkHome(filepath.Join(os.Getenv("APPDATA"), "dsh-desktop", "harness"))
}
