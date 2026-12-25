package app

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/lifecycle"
	"formal-gates/internal/prompts"
	"formal-gates/internal/settings"
)

func TestStartPublishesProjectWithinSharedDiscoveryWindow(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	verifiedStartFixture(t, root)
	admission := testAdmission(t, root, "project-source", "sha256:package", fixtureProvider)
	options := StartOptions{Root: testkit.WithVCSRunner(root, testkit.NewFrozenGitRepo()), Admission: admission, Request: StartRequest{RunID: "project-source", BaseSnapshot: testkit.FrozenSnapshot, IntakeConfirmationReceipt: testReceipt()}}
	selectOriginalIntake(t, options)
	release, err := prompts.LockGateFiles(admission.Target, root, home)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	started := make(chan error, 1)
	go func() {
		_, _, err := testDependencies().Start(options)
		started <- err
	}()
	waitForConfigurationWindow(t, filepath.Join(home, ".config", "formal-gates", "config.json.lock"), started)
	userGates, _ := settings.GateDirs(root, home)
	locations := lifecycle.ProjectLocations(userGates)
	if roots, err := lifecycle.ProjectRoots(locations); err != nil || len(roots) != 0 {
		t.Fatal("startup published a root while another discovery window was held", roots, err)
	}
	if _, err := os.Stat(startIntentPath(root, options.Request.RunID)); !os.IsNotExist(err) {
		t.Fatal("startup published an intent outside its shared discovery window", err)
	}
	release()
	release = nil
	select {
	case err := <-started:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("startup did not resume after the shared discovery window closed")
	}
	if roots, err := lifecycle.ProjectRoots(locations); err != nil || !slices.Contains(roots, root) {
		t.Fatal("startup did not retain its original location after publication", roots, err)
	}
}
