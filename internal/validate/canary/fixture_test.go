package canary

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/harness"
	"formal-gates/internal/installation"
)

func TestMain(m *testing.M) {
	testkit.IsolateHostEnvironment()
	os.Exit(testkit.RunWithIsolatedHome(m.Run))
}

func validateDependencies() app.Dependencies {
	return app.Dependencies{
		ResolveInstallation: installation.ResolveRunInstallation,
		NativeConfigRoot:    harness.NativeConfigRoot,
		NativeStartVerifier: harness.VerifyNativeStart,
		WorkerTools:         harness.WorkerToolDeclarations,
		NativeJobAlive:      harness.NativeJobAlive,
	}
}

func fixtureRegisteredInvocation(registry, target, recordID string) func() {
	original := os.Args[0]
	if doc, err := installation.LoadRegistry(registry); err == nil {
		for _, record := range doc.Records {
			if record.ID == recordID && vcs.CanonicalPath(record.Target) == vcs.CanonicalPath(target) {
				os.Args[0] = record.LauncherPath
				break
			}
		}
	}
	return func() { os.Args[0] = original }
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, source, _, ok := runtime.Caller(0)
	if !ok || !filepath.IsAbs(source) {
		t.Fatal("could not locate canary test sources")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(source), "..", "..", ".."))
}

func writeFixtureFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Build the current command with its declared driver sources and runtime documents.
func portablePackageFixture(t *testing.T) string {
	t.Helper()
	source, target := repoRoot(t), t.TempDir()
	for _, dir := range []string{"agents", "definitions", "gates", "prompts", "references"} {
		if err := os.CopyFS(filepath.Join(target, dir), os.DirFS(filepath.Join(source, dir))); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{"bin", "cmd"} {
		if err := os.Mkdir(filepath.Join(target, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	copyFile := func(path string) {
		t.Helper()
		body, err := os.ReadFile(filepath.Join(source, path))
		if err != nil {
			t.Fatal(err)
		}
		writeFixtureFile(t, filepath.Join(target, path), string(body))
	}
	data, err := os.ReadFile(filepath.Join(source, "formal-gates.manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Parts []string `json:"package_parts"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	for _, path := range manifest.Parts {
		if !strings.HasSuffix(path, "/") {
			copyFile(path)
		}
	}
	for _, path := range []string{"install.command", "install.ps1", "install.bat"} {
		copyFile(path)
	}
	binary := filepath.Join(target, "bin", installation.NativeBinaryName())
	testkit.BuildBinary(t, source, "./cmd/formal-gates", binary)
	return target
}
