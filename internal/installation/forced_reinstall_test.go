package installation

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
)

// A lost registration and an altered target are repaired by reinstalling with
// --force through the stable launcher, the documented maintenance entry.
func TestForcedReinstallRestoresUsableInstallation(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	source := copyPackageFixture(t)
	candidate := filepath.Join(source, "bin", NativeBinaryName())
	build := exec.Command("go", "build", "-o", candidate, "./cmd/formal-gates")
	build.Dir = repoRootValidateTest(t)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build installer: %v\n%s", err, output)
	}
	loseRegistration := func(t *testing.T, home, _ string) {
		if err := os.RemoveAll(filepath.Join(home, ".formal-gates")); err != nil {
			t.Fatal(err)
		}
	}
	alterTarget := func(t *testing.T, _, target string) {
		mustWriteValidateTest(t, filepath.Join(target, "README.md"), "edited installed runtime\n")
		mustWriteValidateTest(t, filepath.Join(target, "stray.txt"), "left by the user\n")
		for _, path := range []string{"formal-gates.manifest.json", filepath.Join("bin", NativeBinaryName())} {
			if err := os.Remove(filepath.Join(target, path)); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, damage := range []struct {
		name  string
		apply []func(*testing.T, string, string)
	}{
		{"registration lost", []func(*testing.T, string, string){loseRegistration}},
		{"target altered", []func(*testing.T, string, string){alterTarget}},
		{"registration lost and target altered", []func(*testing.T, string, string){loseRegistration, alterTarget}},
	} {
		t.Run(damage.name, func(t *testing.T) {
			home, project := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			launcher := filepath.Join(home, ".local", "bin", NativeBinaryName())
			mustWriteValidateTest(t, launcher, string(readInstallTestFile(t, candidate)))
			if err := os.Chmod(launcher, 0o700); err != nil {
				t.Fatal(err)
			}
			install := func(extra ...string) {
				t.Helper()
				arguments := append([]string{"install", "--source", source, "--host", "claude", "--scope", "project", "--project", project}, extra...)
				if output, err := exec.Command(launcher, arguments...).CombinedOutput(); err != nil {
					t.Fatalf("install %v: %v\n%s", extra, err, output)
				}
			}
			install()
			target := filepath.Join(project, ".claude", "skills", "formal-gates")
			for _, apply := range damage.apply {
				apply(t, home, target)
			}
			install("--force")

			fixtureLauncherInvocation(t, launcher)
			admission, err := ResolveHostedEngineAdmission(project, target, host.Claude)
			if err != nil {
				t.Fatalf("reinstalled target was not admitted: %v", err)
			}
			if err := admission.VerifyPackage(); err != nil {
				t.Fatalf("reinstalled target differs from its registration: %v", err)
			}
			want := readInstallTestFile(t, filepath.Join(source, "README.md"))
			if got := readInstallTestFile(t, filepath.Join(target, "README.md")); string(got) != string(want) {
				t.Fatalf("reinstallation kept the altered file: %s", got)
			}
			if exists(filepath.Join(target, "stray.txt")) {
				t.Fatal("reinstallation kept a file outside the package")
			}
		})
	}
}
