package installation

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCodexWorkerProgramPreservesOriginalDispatchAndBoundaries(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js is unavailable")
	}
	for _, script := range []string{"../validate/testdata/codex_worker.test.mjs", "../validate/testdata/codex_worker_feedback.test.mjs"} {
		if output, err := exec.Command(node, script).CombinedOutput(); err != nil {
			t.Fatalf("Code Mode adapter %s: %v\n%s", script, err, output)
		}
	}
}

func TestCodexWorkerCandidateRejectsSourceBuildMismatch(t *testing.T) {
	t.Parallel()
	source := copyPackageFixture(t)
	binary := filepath.Join(source, "bin", NativeBinaryName())
	build := exec.Command("go", "build", "-o", binary, "./cmd/formal-gates")
	build.Dir = repoRootValidateTest(t)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build candidate: %v\n%s", err, output)
	}
	if _, err := validateInstallPackage(source); err != nil {
		t.Fatalf("matching candidate package was rejected: %v", err)
	}
	mustWriteValidateTest(t, filepath.Join(source, "internal", "validate", "codex_worker.js"), "source changed after candidate build\n")
	if _, err := validateInstallPackage(source); err == nil || !strings.Contains(err.Error(), "Codex worker source differs from embedded native program") {
		t.Fatalf("actual candidate did not reject source/build mismatch: %v", err)
	}
	project := t.TempDir()
	registry := filepath.Join(t.TempDir(), "registry.json")
	if _, err := Install(InstallOptions{Source: source, Host: "codex", Scope: "project", Project: project, RegistryPath: registry, Force: true}); err == nil || !strings.Contains(err.Error(), "Codex worker source differs from embedded native program") {
		t.Fatalf("installer did not honor candidate package rejection: %v", err)
	}
	for _, path := range []string{registry, filepath.Join(project, ".codex", "skills", "formal-gates")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("candidate mismatch rejection wrote install namespace %s: %v", path, err)
		}
	}
}
