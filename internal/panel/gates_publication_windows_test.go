//go:build windows

package panel

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/coordination"
	"formal-gates/internal/installation"
	"formal-gates/internal/installation/registry"
	"formal-gates/internal/prompts"
	"golang.org/x/sys/windows"
)

func TestPanelGateWriteCompletesInterruptedInstallation(t *testing.T) {
	home, root := panelHome(t), t.TempDir()
	source := panelInstallSource(t)
	launcher := filepath.Join(home, "stable", "formal-gates.exe")
	registryPath := filepath.Join(home, ".formal-gates", "registry.json")
	options := installation.InstallOptions{Source: source, Host: "codex", Scope: "global", RegistryPath: registryPath, BinaryTarget: launcher, Force: true, SkipHooks: true}
	initial, err := installation.Install(options)
	if err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(filepath.FromSlash(initial.ReceiptPath))
	if err != nil {
		t.Fatal(err)
	}
	held, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, interruption := installation.Install(options)
	if err := windows.CloseHandle(held); err != nil {
		t.Fatal(err)
	}
	if pending, err := registry.PublicationPending(registryPath); interruption == nil || !pending || err != nil {
		t.Fatalf("install receipt did not preserve the interrupted operation: %v %t %v", interruption, pending, err)
	}
	previous := os.Args[0]
	os.Args[0] = launcher
	t.Cleanup(func() { os.Args[0] = previous })
	backend := Backend{Application: testDependencies(), Root: root, Home: home}
	const content = "# Local verification\n"
	if _, err := backend.CreateGate("after-publication", []string{"project"}, content); err != nil {
		t.Fatal("panel could not recover under its existing installation lock", err)
	}
	if actual := mustGate(t, backend, "after-publication").Content; actual != content {
		t.Fatalf("panel change missing: %q", actual)
	}
	document, err := installation.LoadRegistry(registryPath)
	if err != nil || document.Epoch != initial.RegistryEpoch+1 {
		t.Fatalf("panel repeated the original installation: %+v %v", document, err)
	}
}

// A replacement can hide the state name from a concurrent stat. Gate deletion
// checks the run its writer leaves instead of finding no run to protect.
func TestGateDeletionCheckWaitsForTheWriterOfAHiddenState(t *testing.T) {
	home := panelHome(t)
	root, _, run := panelRun(t, home)
	backend := Backend{Application: testDependencies(), Root: root, Home: home}
	directory := filepath.Join(root, app.EngineNamespace, run.RunID)
	state := filepath.Join(directory, "state.json")
	unlock, err := coordination.AcquirePath(filepath.Join(directory, "write.lock"), "engine state directory")
	if err != nil {
		t.Fatal(err)
	}
	hidden := state + ".hidden"
	if err := os.Rename(state, hidden); err != nil {
		unlock()
		t.Fatal(err)
	}
	checked := make(chan error, 1)
	go func() {
		checked <- backend.checkGateDeletion(prompts.PromptDefinition{ID: "unselected", Path: filepath.Join(root, "unselected.md")}, nil)
	}()
	var early error
	waited := false
	select {
	case early = <-checked:
	case <-time.After(200 * time.Millisecond):
		waited = true
	}
	restoreErr := os.Rename(hidden, state)
	unlock()
	if restoreErr != nil {
		t.Fatal(restoreErr)
	}
	if !waited {
		t.Fatalf("deletion check during the writer's replacement = %v", early)
	}
	if err := <-checked; err != nil {
		t.Fatalf("deletion check after the writer left = %v", err)
	}
}
