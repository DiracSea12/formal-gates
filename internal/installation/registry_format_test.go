package installation

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/lifecycle"
)

// registryJSON reads registry records as an earlier release sees them.
func registryJSON(t *testing.T, path string) (document map[string]any, records []map[string]any) {
	t.Helper()
	if err := json.Unmarshal(readInstallTestFile(t, path), &document); err != nil {
		t.Fatal(err)
	}
	for _, record := range document["records"].([]any) {
		records = append(records, record.(map[string]any))
	}
	return document, records
}

// An earlier release admits a target only when its record repeats the roots
// derived from it, their canonical forms agree and the copy beside the registry
// holds the same record.
func TestRegistryCarriesTheFieldsAnEarlierReleaseRequires(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home, project := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	registry := homeRegistryPath(home)
	options := InstallOptions{Source: copyPackageFixture(t), Host: "claude", Scope: "project", Project: project, ReleaseRoot: filepath.Join(home, "release"), RegistryPath: registry, BinaryTarget: filepath.Join(home, "bin", NativeBinaryName()), Force: true}
	report, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	_, records := registryJSON(t, registry)
	if len(records) != 1 {
		t.Fatalf("registry records = %+v", records)
	}
	record := records[0]
	root := vcs.CanonicalPath(project)
	for field, want := range map[string]string{
		"stateRoot":      filepath.Join(root, ".gates"),
		"resourceRoot":   filepath.Join(root, ".formal-gates-resources"),
		"runtimeSibling": filepath.Dir(report.Targets[0].TargetPath),
	} {
		if value, _ := record[field].(string); !vcs.SamePath(value, want) {
			t.Errorf("%s = %q, want %q", field, value, want)
		}
	}
	canonical := record["canonicalPaths"].(map[string]any)
	fields := map[string]string{"target": "target", "launcher": "launcherPath", "projectRoot": "projectRoot", "stateRoot": "stateRoot", "resourceRoot": "resourceRoot", "runtimeSibling": "runtimeSibling", "hookConfig": "hookConfig", "releaseRoot": "releaseRoot"}
	if len(canonical) != len(fields) {
		t.Errorf("canonical paths = %v", canonical)
	}
	for key, field := range fields {
		if want := vcs.CanonicalPath(record[field].(string)); canonical[key] != want {
			t.Errorf("canonical %s = %v, want %s", key, canonical[key], want)
		}
	}
	snapshot, copied := registryJSON(t, registry+".bootstrap.json")
	if snapshot["accepted"] != true || !reflect.DeepEqual(copied, records) {
		t.Errorf("the copy of the records differs from the registry: %+v", snapshot)
	}
}

// earlierReleaseRegistry rewrites a registry the way an earlier release leaves
// it: roots as the user typed them, a retired field, and the empty resource
// directory every record names.
func earlierReleaseRegistry(t *testing.T, registry string, projects map[string]string) {
	t.Helper()
	document, records := registryJSON(t, registry)
	for _, record := range records {
		project := projects[vcs.CanonicalPath(record["projectRoot"].(string))]
		resources := filepath.Join(project, ".formal-gates-resources")
		record["projectRoot"], record["resourceRoot"] = project, resources
		record["controlConfigCreated"] = true
		if err := os.MkdirAll(resources, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	data, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	mustWriteValidateTest(t, registry, string(data))
}

// otherSpelling names an existing directory differently from its canonical
// path, as a user may have typed it.
func otherSpelling(t *testing.T, directory string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return strings.ToUpper(directory)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(directory, alias); err != nil {
		t.Fatal(err)
	}
	return alias
}

// The stable launcher can be this release while the last registry write came
// from an earlier one, so its registry must be usable as it stands.
func TestEarlierReleaseRegistryIsUsableWithoutReinstalling(t *testing.T) {
	for _, provider := range []string{"git", "svn"} {
		t.Run(provider, func(t *testing.T) {
			if testkit.RunNativePackageTest(t) {
				return
			}
			home, project := t.TempDir(), filepath.Join(t.TempDir(), "project")
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			createWorkingCopy(t, provider, project)
			registry, launcher := homeRegistryPath(home), filepath.Join(home, "bin", NativeBinaryName())
			source := copyPackageFixture(t)
			// A released package holds the program sources its manifest declares.
			mustWriteValidateTest(t, filepath.Join(source, "cmd", "formal-gates", "main.go"), "package main\n")
			if _, err := Install(InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: launcher, Force: true}); err != nil {
				t.Fatal(err)
			}
			earlierReleaseRegistry(t, registry, map[string]string{vcs.CanonicalPath(project): otherSpelling(t, project)})

			fixtureLauncherInvocation(t, launcher)
			admission, err := ResolveEngineAdmission(project, "")
			if err != nil {
				t.Fatal(err)
			}
			native := vcs.NewNative(project, provider, nil).WithRuntimeFiles(lifecycle.VCSRuntimeFiles(admission.RuntimeFiles))
			if changes, err := native.ChangedPaths(); err != nil || len(changes) != 0 {
				t.Errorf("the installation counts as project changes: %v %v", changes, err)
			}
			if err := native.VerifyReady(); err != nil {
				t.Error(err)
			}
			mustWriteValidateTest(t, filepath.Join(project, ".formal-gates-resources", "notes.txt"), "added by the user\n")
			if changes, err := native.ChangedPaths(); err != nil || !slices.Equal(changes, []string{".formal-gates-resources/notes.txt"}) {
				t.Errorf("the user's file is not the only project change: %v %v", changes, err)
			}
			if native.VerifyReady() == nil {
				t.Error("a user file in the resource directory was ignored")
			}
		})
	}
}

// createWorkingCopy makes project an empty working copy of a new repository.
func createWorkingCopy(t *testing.T, provider, project string) {
	t.Helper()
	repository := filepath.Join(t.TempDir(), "repository")
	commands := [][]string{{"git", "init", project}, {"git", "-C", project, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-m", "initial"}}
	if provider == "svn" {
		commands = [][]string{{"svnadmin", "create", repository}, {"svn", "checkout", "file:///" + strings.TrimPrefix(filepath.ToSlash(repository), "/"), project}}
	}
	for _, command := range commands {
		if output, err := exec.Command(command[0], command[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s %v", command, output, err)
		}
	}
}

func TestUninstallClearsTheEarlierReleaseResourceDirectory(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home, empty, used := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	registry, source := homeRegistryPath(home), copyPackageFixture(t)
	for _, project := range []string{empty, used} {
		if _, err := Install(InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: filepath.Join(home, "bin", NativeBinaryName()), Force: true}); err != nil {
			t.Fatal(err)
		}
	}
	earlierReleaseRegistry(t, registry, map[string]string{vcs.CanonicalPath(empty): empty, vcs.CanonicalPath(used): used})
	kept := filepath.Join(used, ".formal-gates-resources", "notes.txt")
	mustWriteValidateTest(t, kept, "added by the user\n")
	for _, project := range []string{empty, used} {
		if _, err := Uninstall(UninstallOptions{Host: "claude", Scope: "project", Project: project, RegistryPath: registry}); err != nil {
			t.Fatal(err)
		}
	}
	if exists(filepath.Join(empty, ".formal-gates-resources")) {
		t.Error("uninstall left the empty resource directory")
	}
	if got := string(readInstallTestFile(t, kept)); got != "added by the user\n" {
		t.Errorf("uninstall changed a user file: %q", got)
	}
}

func TestEarlierReleaseRegistryIsUpgradedInPlace(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	home, base := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	first, second := filepath.Join(base, "first"), filepath.Join(base, "second")
	for _, project := range []string{first, second} {
		if err := os.MkdirAll(project, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(base, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	registry, source := homeRegistryPath(home), copyPackageFixture(t)
	options := func(project string) InstallOptions {
		return InstallOptions{Source: source, Host: "claude", Scope: "project", Project: project, RegistryPath: registry, BinaryTarget: filepath.Join(home, "bin", NativeBinaryName()), Force: true}
	}
	for _, project := range []string{first, second} {
		if _, err := Install(options(project)); err != nil {
			t.Fatal(err)
		}
	}
	earlierReleaseRegistry(t, registry, map[string]string{
		vcs.CanonicalPath(first):  filepath.Join(alias, "first"),
		vcs.CanonicalPath(second): filepath.Join(alias, "second"),
	})
	kept := filepath.Join(second, ".formal-gates-resources", "notes.txt")
	mustWriteValidateTest(t, kept, "added by the user\n")
	before, err := LoadRegistry(registry)
	if err != nil || len(before.Records) != 2 {
		t.Fatalf("earlier registry: %+v %v", before, err)
	}

	if _, err := Install(options(first)); err != nil {
		t.Fatalf("upgrade from the earlier registry: %v", err)
	}
	after, err := LoadRegistry(registry)
	if err != nil || len(after.Records) != 2 {
		t.Fatalf("upgraded registry: %+v %v", after, err)
	}
	if strings.Contains(string(readInstallTestFile(t, registry)), "controlConfigCreated") {
		t.Error("the upgrade kept a field no release reads")
	}
	if exists(filepath.Join(first, ".formal-gates-resources")) {
		t.Error("the upgrade kept the empty resource directory")
	}
	if got := string(readInstallTestFile(t, kept)); got != "added by the user\n" {
		t.Errorf("the upgrade changed a user file: %q", got)
	}
	fixtureLauncherInvocation(t, filepath.Join(home, "bin", NativeBinaryName()))
	for index, project := range []string{first, second} {
		admission, err := ResolveEngineAdmission(project, "")
		if err != nil {
			t.Fatalf("%s is no longer admitted: %v", project, err)
		}
		if admission.RecordID != before.Records[index].ID {
			t.Errorf("%s resolved %s, want %s", project, admission.RecordID, before.Records[index].ID)
		}
		if err := admission.VerifyPackage(); err != nil {
			t.Errorf("%s: %v", project, err)
		}
	}
	for _, project := range []string{first, second} {
		if _, err := Uninstall(UninstallOptions{Host: "claude", Scope: "project", Project: project, RegistryPath: registry}); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(first)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".formal-gates") {
			t.Errorf("uninstall left %s", entry.Name())
		}
	}
}
