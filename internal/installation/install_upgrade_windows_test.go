//go:build windows

package installation

import (
	"path/filepath"
	"testing"

	"formal-gates/internal/installation/registry"
)

func TestRecoveredUnrelatedInstallKeepsApprovedRunsForTheirLauncher(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	project := repairGitProject(t)
	original := InstallOptions{Source: copyPackageFixture(t), Host: "claude", Scope: "global", Project: project,
		RegistryPath: homeRegistryPath(home), BinaryTarget: filepath.Join(home, "bin", NativeBinaryName()), Force: true, SkipHooks: true}
	first, err := Install(original)
	if err != nil {
		t.Fatal(err)
	}
	_, run, err := repairStartEngine(project, first.Targets[0].TargetPath, original.RegistryPath, "approved-run")
	if err != nil {
		t.Fatal(err)
	}
	original.UpgradeRuns = true
	original.ConfirmUpgrade = func(candidate InstallUpgradeCandidate) error {
		if len(candidate.Runs) != 1 || candidate.Runs[0].RunID != run.RunID {
			t.Fatal("original approval was not bound to its affected run", candidate.Runs)
		}
		return nil
	}
	approved, err := Install(original)
	if err != nil || len(approved.ReboundRuns) != 1 {
		t.Fatal("original upgrade did not publish", approved.ReboundRuns, err)
	}
	other := InstallOptions{Source: original.Source, Host: "cursor", Scope: "project", Project: t.TempDir(),
		RegistryPath: original.RegistryPath, BinaryTarget: filepath.Join(t.TempDir(), NativeBinaryName()), Force: true, SkipHooks: true}
	held := holdInstallBinary(t, filepath.FromSlash(approved.ReceiptPath))
	_, interrupted := Install(other)
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	if pending, err := registry.PublicationPending(original.RegistryPath); interrupted == nil || err != nil || !pending {
		t.Fatal("unrelated installation did not reach the interrupted publication boundary", pending, interrupted, err)
	}
	recovered, err := Install(other)
	if err != nil || recovered.RegistryEpoch != approved.RegistryEpoch+1 || len(recovered.ReboundRuns) != 0 {
		t.Fatal("completed unrelated operation claimed another launcher's approved run", recovered.RegistryEpoch, recovered.ReboundRuns, err)
	}
	current, err := CurrentInstallUpgrade(original.RegistryPath, original.BinaryTarget)
	if err != nil || current == nil || len(current.ReboundRuns) != 1 || current.ReboundRuns[0] != approved.ReboundRuns[0] {
		t.Fatal("unrelated recovery lost the original launcher's approved continuation", current, err)
	}
	t.Logf("unrelated epoch %d recovered without an affected run, original generation %d retained", recovered.RegistryEpoch, approved.RegistryEpoch)
}
