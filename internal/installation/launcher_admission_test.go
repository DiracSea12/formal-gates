package installation

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
)

func TestLocalUpgradeCandidateRequiresRegisteredLauncherAndRunApproval(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	profile, project := t.TempDir(), t.TempDir()
	t.Setenv("HOME", profile)
	t.Setenv("USERPROFILE", profile)
	source := copyPackageFixture(t)
	candidate := filepath.Join(source, "bin", NativeBinaryName())
	build := exec.Command("go", "build", "-o", candidate, "./cmd/formal-gates")
	build.Dir = repoRootValidateTest(t)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build candidate: %v\n%s", err, output)
	}
	launcher := filepath.Join(profile, ".local", "bin", NativeBinaryName())
	originalLauncher := readInstallTestFile(t, candidate)
	if err := os.MkdirAll(filepath.Dir(launcher), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(launcher, originalLauncher, 0700); err != nil {
		t.Fatal(err)
	}
	flags := []string{"install", "--source", source, "--host", "codex", "--scope", "project", "--project", project, "--force", "--skip-hooks"}
	reject := func(code string, extra ...string) {
		t.Helper()
		command := exec.Command(candidate, append(append([]string(nil), flags...), extra...)...)
		if output, err := command.CombinedOutput(); err == nil || !bytes.Contains(output, []byte(code)) {
			t.Fatalf("candidate admission should reject %v with %s: %v\n%s", extra, code, err, output)
		}
	}
	reject("UNREGISTERED_INSTALL", "--binary-target", launcher)
	report, err := Install(InstallOptions{Source: source, Host: "codex", Scope: "project", Project: project, BinaryTarget: launcher, SkipHooks: true})
	if err != nil {
		t.Fatal(err)
	}
	document, err := LoadRegistry(report.Registry)
	if err != nil || len(document.Records) != 1 {
		t.Fatalf("initial registration: %+v, %v", document, err)
	}
	before := readInstallTestFile(t, report.Registry)
	reject("UNREGISTERED_INSTALL")
	reject("UNREGISTERED_INSTALL", "--binary-target", candidate)
	reject("UNREGISTERED_INSTALL", "--binary-target", launcher, "--bootstrap")
	state := installRunFixture(t, project, "local-upgrade-active", report.Registry, document.Records[0])
	originalState := readInstallTestFile(t, state)
	reject("INSTALL_ACTIVE_RUN", "--binary-target", launcher)
	for path, want := range map[string][]byte{report.Registry: before, launcher: originalLauncher, state: originalState} {
		if !bytes.Equal(readInstallTestFile(t, path), want) {
			t.Fatalf("refused local upgrade changed %s", path)
		}
	}
}

func TestLauncherChecksApplyToTheActualTestExecutable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fixtureLauncherInvocation(t, executable)
	options := InstallOptions{Host: "codex", Scope: "global"}
	if err := RequireInstallLauncher(options); err == nil || !strings.Contains(err.Error(), "UNREGISTERED_INSTALL") {
		t.Fatalf("unregistered test executable passed launcher admission: %v", err)
	}
	if err := RequireUninstallLauncher(UninstallOptions{Host: "codex", Scope: "global"}); err == nil || !strings.Contains(err.Error(), "UNREGISTERED_INSTALL") {
		t.Fatalf("unregistered test executable passed uninstall admission: %v", err)
	}
	record := admissionRepairRecord(filepath.Join(home, "target"), filepath.Join(home, ".local", "bin", NativeBinaryName()), home)
	record.Scope = "project"
	fixtureLauncherInvocation(t, record.LauncherPath)
	if err := RequireInstallLauncher(options); err != nil {
		t.Fatal("the original invocation owner rejected its documented launcher", err)
	}
}

func TestAdmissionRequiresCompleteIdentityInEveryBuild(t *testing.T) {
	root := t.TempDir()
	record := admissionRepairRecord(filepath.Join(root, "target"), filepath.Join(root, "launcher"), root)
	record.Scope = "project"
	record.PackageDigest, record.InstalledDigest = "sha256:fixture-source", "sha256:fixture-target"
	if !validAdmissionRegistryRecord(record) {
		t.Fatal("complete fixture identity rejected")
	}
	for _, field := range []string{"native", "package", "installed", "generation", "lease", "token"} {
		copy := record
		switch field {
		case "native":
			copy.VCSIdentity = ""
		case "package":
			copy.PackageDigest = ""
		case "installed":
			copy.InstalledDigest = ""
		case "generation":
			copy.Generation = 0
		case "lease":
			copy.Lease = ""
		case "token":
			copy.Token = ""
		}
		if validAdmissionRegistryRecord(copy) {
			t.Fatalf("missing %s was accepted because of executable/build identity", field)
		}
	}
}

// Git Bash exports HOME as the same user profile. A registered target is still
// maintained through the launcher its registry record names, and a new target
// installed through that registered launcher shares it.
func TestRegisteredLauncherOwnsMaintenanceWhenHomeNamesTheProfile(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	profile := t.TempDir()
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", profile)
	t.Setenv("LOCALAPPDATA", filepath.Join(profile, "AppData", "Local"))
	source := copyPackageFixture(t)
	global := InstallOptions{Source: source, Host: "codex", Scope: "global", Force: true}
	report, err := Install(global)
	if err != nil {
		t.Fatal(err)
	}
	document, err := LoadRegistry(report.Registry)
	if err != nil || len(document.Records) != 1 {
		t.Fatalf("first installation did not register one target: %+v %v", document, err)
	}
	registered := document.Records[0].LauncherPath
	if vcs.CanonicalPath(registered) != vcs.CanonicalPath(defaultStableLauncherPath(global)) {
		t.Fatalf("first installation did not use the documented launcher: %s", registered)
	}

	t.Setenv("HOME", profile)
	fixtureLauncherInvocation(t, registered)
	if err := RequireInstallLauncher(global); err != nil {
		t.Fatalf("registered launcher was refused maintenance: %v", err)
	}
	if _, err := Install(global); err != nil {
		t.Fatalf("maintenance through the registered launcher failed: %v", err)
	}
	project := InstallOptions{Source: source, Host: "claude", Scope: "project", Project: t.TempDir(), Force: true}
	if err := RequireInstallLauncher(project); err != nil {
		t.Fatalf("registered launcher was refused a new target: %v", err)
	}
	if _, err := Install(project); err != nil {
		t.Fatalf("new target through the registered launcher failed: %v", err)
	}
	document, err = LoadRegistry(report.Registry)
	if err != nil || len(document.Records) != 2 {
		t.Fatalf("maintenance changed the registered targets: %+v %v", document, err)
	}
	for _, record := range document.Records {
		if vcs.CanonicalPath(record.LauncherPath) != vcs.CanonicalPath(registered) {
			t.Fatalf("target %s moved to launcher %s instead of %s", record.Target, record.LauncherPath, registered)
		}
	}
	if homeDefault := defaultStableLauncherPath(global); vcs.CanonicalPath(homeDefault) != vcs.CanonicalPath(registered) {
		if _, err := os.Stat(homeDefault); !os.IsNotExist(err) {
			t.Fatalf("maintenance published a second launcher at %s: %v", homeDefault, err)
		}
	}
}
