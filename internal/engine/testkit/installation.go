package testkit

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/validate/nativefixture"
)

// ShortRoot keeps native worktree paths independent of test names.
func ShortRoot(t testing.TB) string {
	t.Helper()
	root, err := os.MkdirTemp(os.TempDir(), "engine-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})
	return root
}

// Installation supplies the registration of an isolated project's installation.
// Its files live outside the project so native VCS fixtures see only the files
// their business scenarios create.
func Installation(t testing.TB, root, recordID, packageDigest, provider string) (registryPath, target string, generation uint64, lease, token string) {
	t.Helper()
	dir := t.TempDir()
	registryPath, target = filepath.Join(dir, "registry.json"), filepath.Join(dir, "target")
	generation, lease, token = 1, "lease-1", "token-1"
	launcherName := "launcher"
	if runtime.GOOS == "windows" {
		launcherName += ".exe"
	}
	record := map[string]any{
		"id": recordID, "target": target, "host": provider, "scope": "project", "projectRoot": vcs.CanonicalPath(root),
		"launcherPath": filepath.Join(dir, launcherName),
		"status":       "active", "packageDigest": packageDigest, "installedDigest": packageDigest, "vcsIdentity": "fixture-native",
		"generation": generation, "lease": lease, "token": token,
	}
	data, err := json.Marshal(map[string]any{"schemaVersion": 1, "epoch": 1, "records": []any{record}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(registryPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	release, err := coordination.AcquirePath(registryPath+".lock", "registry")
	if err != nil {
		t.Fatal(err)
	}
	release()
	return
}

// SourcePackage copies the parts a checkout's manifest declares into a new
// package root. Its bin/ stays empty: a checkout holds no program, so the
// caller supplies the one under test.
func SourcePackage(t testing.TB, repository string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repository, "formal-gates.manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Parts []string `json:"package_parts"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	var files []string
	for _, part := range manifest.Parts {
		directory, isDirectory := strings.CutSuffix(part, "/")
		if !isDirectory {
			files = append(files, filepath.FromSlash(part))
			continue
		}
		if directory == "bin" {
			err = os.Mkdir(filepath.Join(root, directory), 0o700)
		} else {
			err = os.CopyFS(filepath.Join(root, directory), os.DirFS(filepath.Join(repository, directory)))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range files {
		body, err := os.ReadFile(filepath.Join(repository, file))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, file)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, file), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// NativeFixturePaths binds the fixture values for one test host.
func NativeFixturePaths(t testing.TB, provider string, fixture nativefixture.Options) map[string]string {
	t.Helper()
	values, err := nativefixture.Paths(provider, fixture)
	if err != nil {
		t.Fatalf("native path fixture %q: %v", provider, err)
	}
	return values
}

// ConfigureNativePaths isolates path-freezing scenarios from installed model
// hosts: each platform binds the Go executable into its own configuration
// fields, so a path-only freeze resolves without an installed host. Native host
// arguments fail against the Go executable; transport tests provide their own
// protocol peers instead.
func ConfigureNativePaths(t testing.TB, root string, providers ...string) {
	t.Helper()
	executable, err := exec.LookPath("go")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".gates", "config.json")
	values := map[string]any{}
	data, err := os.ReadFile(path)
	if err == nil {
		if err := json.Unmarshal(data, &values); err != nil {
			t.Fatal(err)
		}
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, provider := range providers {
		native := NativeFixturePaths(t, provider, nativefixture.Options{Executable: executable, ScriptDir: t.TempDir(), Home: t.TempDir()})
		for field, value := range native {
			values[field] = value
		}
	}
	data, err = json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}
