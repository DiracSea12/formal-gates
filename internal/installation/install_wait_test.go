package installation

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"formal-gates/internal/installation/registry"
)

// A running workflow meets an installer of another project while it writes the
// shared registry.
func TestRunningWorkflowWaitsForALiveInstallation(t *testing.T) {
	project, installation := repairGitProject(t), t.TempDir()
	registryPath := filepath.Join(installation, "registry.json")
	installed, err := Install(InstallOptions{Source: copyPackageFixture(t), Host: "claude", Scope: "project", Project: project, RegistryPath: registryPath, BinaryTarget: filepath.Join(installation, "bin", NativeBinaryName()), Force: true, SkipHooks: true})
	if err != nil {
		t.Fatal(err)
	}
	worker, run, err := repairStartEngine(project, installed.Targets[0].TargetPath, registryPath, "running")
	if err != nil {
		t.Fatal(err)
	}
	for name, enter := range map[string]func() error{
		"open the run": func() error {
			_, err := validateDependencies().Open(project, run.RunID)
			return err
		},
		"advance the run": func() error {
			_, err := worker.Drive()
			return err
		},
		"start a program": func() error { return ActivateInstallation(registryPath) },
	} {
		t.Run(name, func(t *testing.T) {
			releaseInstall, releaseRegistry, _, err := lockOuterTransaction(registryPath, "")
			if err != nil {
				t.Fatal(err)
			}
			journal := installOuterJournalPath(registryPath)
			if err := persistOuterJournal(journal, outerInstallJournal{Operation: "install", RegistryPath: registryPath, Phase: registry.Publishing}); err != nil {
				t.Fatal(err)
			}
			entered := make(chan error, 1)
			go func() { entered <- enter() }()
			select {
			case err := <-entered:
				t.Errorf("the workflow did not wait for the installation: %v", err)
				entered <- err
			case <-time.After(300 * time.Millisecond):
			}
			if err := os.Remove(journal); err != nil {
				t.Fatal(err)
			}
			releaseRegistry()
			releaseInstall()
			if err := <-entered; err != nil {
				t.Fatal("the workflow did not continue after the installation", err)
			}
		})
	}
}
