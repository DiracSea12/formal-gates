package canary

import (
	"crypto/sha256"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
	"formal-gates/internal/prompts"
)

// ZCode runs its duties in sessions of their own and carries no command
// permissions to them, so local synthetic evidence drives only its reviews.
func TestPortableZCodeInstalledWorkflowCompletes(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	project := t.TempDir()
	options := installation.InstallOptions{Source: portablePackageFixture(t), Host: host.ZCode, Scope: "project", Project: project, RegistryPath: filepath.Join(t.TempDir(), "registry.json"), BinaryTarget: filepath.Join(t.TempDir(), "bin", installation.NativeBinaryName()), Force: true, SkipHooks: true}
	report, err := installation.Install(options)
	if err != nil {
		t.Fatal(err)
	}
	options.Bootstrap = true
	if _, err := installation.Install(options); err != nil {
		t.Fatal(err)
	}
	target := report.Targets[0]
	restore := fixtureRegisteredInvocation(report.Registry, target.TargetPath, target.RegistryRecordID)
	defer restore()
	admission, err := installation.ResolveEngineAdmissionByRecord(target.RegistryRecordID, report.Registry)
	if err != nil || admission.Provider != host.ZCode {
		t.Fatalf("installed provider identity: %+v %v", admission, err)
	}
	binary := filepath.Join(target.TargetPath, "bin", installation.NativeBinaryName())
	body, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	info, err := exec.Command("go", "version", "-m", binary).CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("installed package=%s binary sha256=%x source identity:\n%s", report.PackageDigest, sha256.Sum256(body), info)
	catalog, err := prompts.LoadPromptCatalog(target.TargetPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := runQuickE2ECanaryAt(validateDependencies(), target.TargetPath, catalog, project, report.Registry, target.RegistryRecordID); err != nil {
		t.Fatal(err)
	}
	f, err := validateDependencies().Open(project, "canary")
	if err != nil {
		t.Fatal(err)
	}
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "COMPLETE" || run.PromotedSnapshot == "" || run.Envelope.InstalledTargetIdentity != target.RegistryRecordID {
		t.Fatalf("installed ZCode workflow lost its verified terminal: %+v", run)
	}
}
