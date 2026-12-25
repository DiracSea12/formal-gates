//go:build windows

package installation

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/installation/registry"
)

func TestInstallPublicationRecoversAcrossProcesses(t *testing.T) {
	if encoded := os.Getenv("FORMAL_GATES_TEST_APPROVED_UPGRADE"); encoded != "" {
		var original InstallUpgradeCandidate
		if err := json.Unmarshal([]byte(encoded), &original); err != nil {
			t.Fatal(err)
		}
		options := original.Options
		home := filepath.Dir(filepath.Dir(options.RegistryPath))
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		options.OriginalUpgrade = &original
		options.ConfirmUpgrade = original.Match
		if _, err := Install(options); err != nil {
			fmt.Fprintln(os.Stdout, "publication interrupted:", err)
			_, _ = bufio.NewReader(os.Stdin).ReadByte()
			return
		}
		t.Fatal("file-use interruption did not occur")
	}
	built := filepath.Join(t.TempDir(), NativeBinaryName())
	build := exec.Command("go", "build", "-buildvcs=false", "-o", built, "./cmd/formal-gates")
	build.Dir = repoRootValidateTest(t)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build stable launcher: %s %v", output, err)
	}
	binaryBody, err := os.ReadFile(built)
	if err != nil {
		t.Fatal(err)
	}
	for _, boundary := range []string{"first-tree", "switched", "between-run-rebindings", "before-receipts", "changed-host-config", "malformed-host-config"} {
		t.Run(boundary, func(t *testing.T) {
			read := func(path string) []byte {
				t.Helper()
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			identity := func(path string) os.FileInfo {
				t.Helper()
				file, err := atomicfile.OpenRead(path)
				if err != nil {
					t.Fatal(err)
				}
				defer file.Close()
				info, err := file.Stat()
				if err != nil {
					t.Fatal(err)
				}
				return info
			}
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			project := repairGitProject(t)
			configEdit := boundary == "changed-host-config" || boundary == "malformed-host-config"
			options := InstallOptions{Source: copyPackageFixture(t), Host: "claude", Scope: "global", Project: project, RegistryPath: filepath.Join(home, ".formal-gates", "registry.json"), ReleaseRoot: filepath.Join(home, "release"), BinaryTarget: filepath.Join(home, "bin", NativeBinaryName()), Force: true, SkipHooks: !configEdit}
			hookConfig := filepath.Join(home, ".claude", "settings.json")
			if configEdit {
				mustWriteValidateTest(t, hookConfig, `{"verbose":false}`+"\n")
			}
			if err := os.WriteFile(filepath.Join(options.Source, "bin", NativeBinaryName()), binaryBody, 0700); err != nil {
				t.Fatal(err)
			}
			installed, err := Install(options)
			if err != nil {
				t.Fatal(err)
			}
			originalRelease := options.ReleaseRoot
			originalReleaseReadme := filepath.Join(originalRelease, "README.md")
			originalReleaseBytes := read(originalReleaseReadme)
			if boundary == "before-receipts" {
				options.ReleaseRoot = filepath.Join(home, "replacement-release")
			}
			target := installed.Targets[0]
			t.Cleanup(fixtureRegisteredInvocation(options.RegistryPath, target.TargetPath, target.RegistryRecordID))
			originalWorker, first, err := repairStartEngine(project, target.TargetPath, options.RegistryPath, "first")
			if err != nil {
				t.Fatal(err)
			}
			_, second, err := repairStartEngine(project, target.TargetPath, options.RegistryPath, "second")
			if err != nil {
				t.Fatal(err)
			}
			firstDir := filepath.Join(project, app.EngineNamespace, first.RunID)
			secondDir := filepath.Join(project, app.EngineNamespace, second.RunID)
			var oldInput io.WriteCloser
			var oldOutput *json.Decoder
			var oldServe *exec.Cmd
			if boundary == "before-receipts" {
				ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
				defer cancel()
				oldServe = exec.CommandContext(ctx, options.BinaryTarget, "workflow", "serve", "--root", project, "--package-root", target.TargetPath)
				oldInput, err = oldServe.StdinPipe()
				if err != nil {
					t.Fatal(err)
				}
				pipe, err := oldServe.StdoutPipe()
				if err != nil {
					t.Fatal(err)
				}
				if err := oldServe.Start(); err != nil {
					t.Fatal(err)
				}
				defer func() { _ = oldInput.Close(); _ = oldServe.Wait() }()
				oldOutput = json.NewDecoder(pipe)
				if _, err := fmt.Fprintln(oldInput, `{"jsonrpc":"2.0","id":"original-serve","method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{}}}`); err != nil {
					t.Fatal(err)
				}
				var frame struct {
					ID     string
					Result json.RawMessage
				}
				if err := oldOutput.Decode(&frame); err != nil || frame.ID != "original-serve" || len(frame.Result) == 0 {
					t.Fatal("original launcher did not start its MCP server", frame, err)
				}
			}
			state := filepath.Join(secondDir, "state.json")
			stateBefore := map[string][]byte{state: read(state), filepath.Join(firstDir, "state.json"): read(filepath.Join(firstDir, "state.json"))}
			prompt := filepath.Join(options.Source, "references", "local-validation.md")
			if err := os.WriteFile(prompt, append(read(prompt), []byte("\nChanged package; unchanged contract.\n")...), 0600); err != nil {
				t.Fatal(err)
			}
			if configEdit {
				if err := os.WriteFile(hookConfig, []byte(`{"verbose":false}`+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			// A PE overlay preserves executable behavior while distinguishing the approved image.
			candidateBinary := append(bytes.Clone(binaryBody), []byte("approved launcher version\n")...)
			if err := os.WriteFile(filepath.Join(options.Source, "bin", NativeBinaryName()), candidateBinary, 0700); err != nil {
				t.Fatal(err)
			}
			options.UpgradeRuns = true
			_, err = Install(options)
			var required *InstallUpgradeRequired
			if !errors.As(err, &required) {
				t.Fatal("program's original candidate is unavailable", err)
			}
			original := required.Candidate
			encoded, err := json.Marshal(original)
			if err != nil {
				t.Fatal(err)
			}
			blocked := filepath.FromSlash(installed.ReceiptPath)
			if boundary == "between-run-rebindings" {
				blocked = filepath.Join(secondDir, "request.json")
			}
			early := boundary == "first-tree" || boundary == "switched" || configEdit
			var held *os.File
			if !early {
				held = holdInstallBinary(t, blocked)
			}
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			child := exec.Command(executable, "-test.v", "-test.run=^TestInstallPublicationRecoversAcrossProcesses$")
			child.Env = append(os.Environ(), "FORMAL_GATES_TEST_APPROVED_UPGRADE="+string(encoded))
			inputPipe, err := child.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer inputPipe.Close()
			output, err := child.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			child.Stderr = child.Stdout
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			defer child.Wait()
			defer child.Process.Kill()
			journalPath := installOuterJournalPath(options.RegistryPath)
			var switchedTree string
			if early {
				diagnostic := make(chan []byte, 1)
				go func() {
					data, _ := io.ReadAll(output)
					diagnostic <- data
				}()
				deadline := time.Now().Add(20 * time.Second)
				for time.Now().Before(deadline) {
					body, err := atomicfile.ReadFile(journalPath)
					var journal outerInstallJournal
					if err == nil && json.Unmarshal(body, &journal) == nil && journal.PreparedInstall != nil {
						tree := journal.PreparedInstall.Trees[0]
						if boundary == "first-tree" && journal.Phase == registry.Switching && !exists(tree.Temp) && exists(tree.Destination) {
							switchedTree = tree.Destination
							break
						}
						if (boundary == "switched" || configEdit) && journal.Phase == registry.Switched {
							switchedTree = tree.Destination
							break
						}
					}
					runtime.Gosched()
				}
				if switchedTree == "" {
					_ = child.Process.Kill()
					_ = child.Wait()
					t.Fatalf("installer did not reach %s: %s", boundary, <-diagnostic)
				}
			} else {
				message := make(chan string, 1)
				go func() {
					scanner := bufio.NewScanner(output)
					var body []string
					for scanner.Scan() {
						body = append(body, scanner.Text())
						if strings.Contains(scanner.Text(), "publication interrupted:") {
							break
						}
					}
					message <- strings.Join(body, "\n")
				}()
				select {
				case body := <-message:
					t.Log(body)
					if !strings.Contains(body, "publication interrupted:") {
						t.Fatal(body)
					}
				case <-time.After(20 * time.Second):
					t.Fatal("installer did not reach the publication boundary")
				}
			}
			if err := child.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			_ = child.Wait()
			if held != nil {
				if err := held.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if early {
				var journal outerInstallJournal
				if err := json.Unmarshal(read(journalPath), &journal); err != nil {
					t.Fatal(err)
				}
				want := registry.Switched
				if boundary == "first-tree" {
					want = registry.Switching
				}
				if journal.Phase != want {
					t.Fatal("interruption escaped selected tree boundary", journal.Phase, want)
				}
				for _, tree := range journal.PreparedInstall.Trees {
					t.Logf("phase=%s dest=%s:%t staged=%t retired=%t executable-retired=%t", journal.Phase, tree.Destination, exists(tree.Destination), exists(tree.Temp), exists(tree.Retired), exists(tree.Retired+".exe"))
				}
			}
			if pending, err := registry.PublicationPending(options.RegistryPath); err != nil || !pending {
				t.Fatal("interruption lost the durable publication", pending, err)
			}
			if boundary == "before-receipts" && !bytes.Equal(read(originalReleaseReadme), originalReleaseBytes) {
				t.Fatal("partial publication changed the original release before commit")
			}
			registryPath := options.RegistryPath
			registryBefore := read(registryPath)
			registryDoc, err := LoadRegistry(registryPath)
			wantEpoch := installed.RegistryEpoch + 1
			if early {
				wantEpoch = installed.RegistryEpoch
			}
			if err != nil || registryDoc.Epoch != wantEpoch {
				t.Fatal("publication did not reach the registry", registryDoc.Epoch, err)
			}
			readRequest := func(directory string) app.StartRequest {
				var request app.StartRequest
				if err := json.Unmarshal(read(filepath.Join(directory, "request.json")), &request); err != nil {
					t.Fatal(err)
				}
				return request
			}
			wantSecond := registryDoc.Epoch
			if boundary == "between-run-rebindings" {
				wantSecond = installed.RegistryEpoch
			}
			if readRequest(firstDir).AdmissionGeneration != registryDoc.Epoch || readRequest(secondDir).AdmissionGeneration != wantSecond {
				t.Fatal("interruption did not stop at the planned rebinding boundary")
			}
			if _, err := originalWorker.Drive(); err == nil || !strings.Contains(err.Error(), "INSTALL_PUBLICATION_PENDING") {
				t.Fatal("original writer entered a partially published installation", err)
			}
			binary := identity(options.BinaryTarget)
			wantBinary := candidateBinary
			if early {
				wantBinary = binaryBody
			}
			if !bytes.Equal(read(options.BinaryTarget), wantBinary) {
				t.Fatal("stable launcher has the wrong version at the interruption")
			}
			if oldServe != nil {
				if _, err := fmt.Fprintln(oldInput, `{"jsonrpc":"2.0","id":"original-image-still-running","method":"ping"}`); err != nil {
					t.Fatal(err)
				}
				var frame struct {
					ID     string
					Result json.RawMessage
				}
				if err := oldOutput.Decode(&frame); err != nil || frame.ID != "original-image-still-running" || len(frame.Result) == 0 {
					t.Fatal("the original launcher process did not survive replacement", frame, err)
				}
			}
			journalBefore := read(journalPath)
			show := func() ([]byte, error) {
				return exec.Command(options.BinaryTarget, "workflow", "show", "--root", project, "--run-id", first.RunID, "--machine").CombinedOutput()
			}
			if body, err := show(); err == nil || !bytes.Contains(body, []byte("INSTALL_PUBLICATION_PENDING")) || !bytes.Equal(journalBefore, read(journalPath)) || !bytes.Equal(registryBefore, read(registryPath)) {
				t.Fatalf("read-only show did not preserve pending publication: %s %v", body, err)
			}
			for path, want := range stateBefore {
				if !bytes.Equal(read(path), want) {
					t.Fatal("installation publication changed workflow state before activation", path)
				}
			}
			var switchedInfo os.FileInfo
			if early {
				switchedInfo = identity(switchedTree)
				if err := os.WriteFile(prompt, []byte("source changed after original approval"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if configEdit {
				if got := string(read(hookConfig)); got != `{"verbose":false}`+"\n" {
					t.Fatal("host config was published before the selected process interruption", got)
				}
				user := []byte(`{"verbose":true,"userPreference":"keep"}` + "\n")
				if boundary == "malformed-host-config" {
					user = []byte(`{"verbose":true`)
				}
				if err := os.WriteFile(hookConfig, user, 0600); err != nil {
					t.Fatal(err)
				}
				if boundary == "malformed-host-config" {
					failed := exec.Command(options.BinaryTarget, "workflow", "serve", "--root", project, "--package-root", target.TargetPath)
					if body, err := failed.CombinedOutput(); err == nil || !bytes.Contains(body, []byte(hookConfig)) || !bytes.Contains(body, []byte("not valid JSON")) {
						t.Fatalf("recovering malformed configuration did not report the real user file: %s %v", body, err)
					}
					var failure installRecoveryReceipt
					if err := json.Unmarshal(read(journalPath+".failure.json"), &failure); err != nil || failure.Outcome != "ROLLED_BACK" || !strings.Contains(failure.ObservedFact, hookConfig) {
						t.Fatal("rollback receipt lost the user configuration path", failure, err)
					}
					if pending, err := registry.PublicationPending(registryPath); err != nil || pending {
						t.Fatal("malformed configuration left the original runs fenced", pending, err)
					}
					if !bytes.Equal(read(hookConfig), user) || !bytes.Equal(read(registryPath), registryBefore) || !bytes.Equal(read(options.BinaryTarget), binaryBody) {
						t.Fatal("failed recovery changed original installation or user data")
					}
					if body, err := show(); err != nil {
						t.Fatalf("original run is unavailable after rollback: %s %v", body, err)
					}
					if _, err := originalWorker.Drive(); err != nil {
						t.Fatal("original run cannot advance after rollback", err)
					}
					return
				}
			}
			servePublishedInstallation(t, options.BinaryTarget, project, target.TargetPath, func() bool {
				for _, original := range []app.Run{first, second} {
					f, err := validateDependencies().Open(project, original.RunID)
					if err != nil {
						return false
					}
					current, err := f.Show()
					if err != nil || current.IntakeReceipt == nil || current.Revision <= original.Revision {
						return false
					}
				}
				return true
			})
			if body, err := show(); err != nil {
				t.Fatalf("rebound run could not be shown: %s %v", body, err)
			}
			if boundary == "before-receipts" {
				if _, err := os.Lstat(originalRelease); !os.IsNotExist(err) {
					t.Fatalf("committed recovery did not retire the original release: %v", err)
				}
				if !bytes.Equal(read(filepath.Join(options.ReleaseRoot, "bin", NativeBinaryName())), candidateBinary) {
					t.Fatal("committed recovery lost the replacement release")
				}
			}
			if configEdit {
				var user map[string]any
				if err := json.Unmarshal(read(hookConfig), &user); err != nil || user["verbose"] != true || user["userPreference"] != "keep" || user["hooks"] == nil {
					t.Fatal("publication did not combine the original owned hook with the new preference", user, err)
				}
			}
			if early {
				if !os.SameFile(switchedInfo, identity(switchedTree)) {
					t.Fatal("recovery replaced a switched tree")
				}
				if bytes.Equal(read(prompt), read(filepath.Join(target.TargetPath, "references", "local-validation.md"))) {
					t.Fatal("original recovery consumed bytes changed after approval")
				}
				if err := os.WriteFile(prompt, read(filepath.Join(target.TargetPath, "references", "local-validation.md")), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := ResolveEngineAdmissionForRun(project, target.RegistryRecordID, registryPath); err != nil {
				t.Fatal("public launcher could not resume original publication", err)
			}
			if oldServe != nil {
				var retired outerInstallJournal
				if err := json.Unmarshal(read(journalPath), &retired); err != nil || retired.Phase != "committed" {
					t.Fatal("expected committed cleanup while the original launcher is mapped", retired.Phase, err)
				}
				retiredExecutable := filepath.Join(filepath.Dir(options.BinaryTarget), ".formal-gates-launcher-"+retired.Token+".retired")
				if !bytes.Equal(read(retiredExecutable), binaryBody) {
					t.Fatal("cleanup removed or changed the mapped original launcher")
				}
				journalBeforeReconnect := read(journalPath)
				// An independent program can serve MCP without acquiring another
				// launcher's install lock. A directory at that path forces a real
				// open error if the independent program attempts to acquire it.
				lockPath := installLockPath(registryPath)
				if err := os.Remove(lockPath); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(lockPath, 0700); err != nil {
					t.Fatal(err)
				}
				servePublishedInstallation(t, built, project, target.TargetPath, func() bool { return true })
				if !bytes.Equal(read(journalPath), journalBeforeReconnect) || !bytes.Equal(read(retiredExecutable), binaryBody) {
					t.Fatal("unrelated launcher modified the committed cleanup")
				}
				if err := os.Remove(lockPath); err != nil {
					t.Fatal(err)
				}
				if err := oldInput.Close(); err != nil {
					t.Fatal(err)
				}
				if err := oldServe.Wait(); err != nil {
					t.Fatal(err)
				}
				servePublishedInstallation(t, options.BinaryTarget, project, target.TargetPath, func() bool {
					return !exists(journalPath) && !exists(retiredExecutable)
				})
				if exists(retired.TransactionRoot) || exists(retiredExecutable) || exists(journalPath) {
					t.Fatal("reconnect left the committed installer transaction or its retired executable")
				}
			}
			options.OriginalUpgrade = &original
			options.ConfirmUpgrade = func(InstallUpgradeCandidate) error {
				t.Fatal("completed publication requested the original approval again")
				return nil
			}
			reused, err := Install(options)
			if err != nil || reused.RegistryEpoch != installed.RegistryEpoch+1 {
				t.Fatal("original upgrade did not complete exactly once", reused.RegistryEpoch, err)
			}
			if !early && !os.SameFile(binary, identity(options.BinaryTarget)) {
				t.Fatal("recovery replaced the already published launcher")
			}
			if !bytes.Equal(read(options.BinaryTarget), candidateBinary) {
				t.Fatal("stable launcher did not receive the approved executable")
			}
			if !early && !bytes.Equal(registryBefore, read(registryPath)) {
				t.Fatal("recovery rewrote already published registry bytes")
			}
			if _, err := os.Stat(installOuterJournalPath(registryPath)); !os.IsNotExist(err) {
				t.Fatal("completed publication retained an active journal", err)
			}
			for _, originalRun := range []struct {
				view app.Run
				dir  string
			}{{first, firstDir}, {second, secondDir}} {
				runID := originalRun.view.RunID
				request := readRequest(originalRun.dir)
				admission, err := app.UnfinishedRunAdmission(project, runID)
				if err != nil || admission == nil || request.RunID != runID || admission.Generation != reused.RegistryEpoch || request.AdmissionGeneration != admission.Generation || request.AdmissionLease != admission.Lease || request.AdmissionToken != admission.Token || request.AdmissionPackageDigest != admission.PackageDigest {
					t.Fatal("recovered request differs from the published binding", runID, err)
				}
				resumed, err := validateDependencies().Open(project, runID)
				if err != nil {
					t.Fatal(err)
				}
				current, err := resumed.Show()
				original := originalRun.view
				if err != nil || current.RunID != original.RunID || current.Envelope != original.Envelope || current.StartedAt != original.StartedAt || current.BaseSnapshot != original.BaseSnapshot || !reflect.DeepEqual(current.IntakeConfirmationReceipt, original.IntakeConfirmationReceipt) || current.IntakeReceipt == nil || current.Revision <= original.Revision || !reflect.DeepEqual(current.IntakeReceipt.Confirmation, *original.IntakeConfirmationReceipt) {
					t.Fatal("registered launcher did not drive the same original run through intake", runID, original.Revision, current.Revision, err)
				}
				intakeDigest, err := app.IntakeDigest(*original.IntakeConfirmationReceipt)
				if err != nil || current.IntakeReceipt.IntakeDigest != intakeDigest || current.IntakeReceipt.Revision != original.Revision+1 {
					t.Fatal("first-drive intake receipt does not bind the original confirmation", runID, current.IntakeReceipt, err)
				}
				if _, err := resumed.Drive(); err != nil {
					t.Fatal("rebound run could not continue", runID, err)
				}
			}
		})
	}
}

func servePublishedInstallation(t *testing.T, launcher, root, target string, ready func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, launcher, "workflow", "serve", "--root", root, "--package-root", target)
	input, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var diagnostics bytes.Buffer
	command.Stderr = &diagnostics
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = input.Close(); _ = command.Wait() }()
	if _, err := fmt.Fprintln(input, `{"jsonrpc":"2.0","id":"installed","method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{}}}`); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(output).ReadBytes('\n')
	if err != nil || !bytes.Contains(line, []byte(`"serverInfo"`)) {
		t.Fatalf("registered launcher did not initialize: %s %v", line, err)
	}
	for !ready() {
		select {
		case <-ctx.Done():
			t.Fatal("registered launcher did not finish the original work", ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err != nil || diagnostics.Len() != 0 {
		t.Fatal("registered launcher did not exit cleanly on EOF", err, diagnostics.String())
	}
}

func TestRecoveredInstallPreservesTheNextHookChoice(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	source := copyPackageFixture(t)
	testkit.BuildBinary(t, repoRootValidateTest(t), "./cmd/formal-gates", filepath.Join(source, "bin", NativeBinaryName()))
	launcher := defaultStableLauncherPath(InstallOptions{})
	registryPath := homeRegistryPath(home)
	initial, err := Install(InstallOptions{Source: source, Scope: "project", Project: project, Host: "claude", BinaryTarget: launcher, Force: true, SkipHooks: true})
	if err != nil {
		t.Fatal(err)
	}
	locked := holdInstallBinary(t, filepath.FromSlash(initial.ReceiptPath))
	args := []string{"install", "--source", source, "--scope", "project", "--project", project, "--host", "claude", "--force"}
	if output, err := exec.Command(launcher, append(slices.Clone(args), "--skip-hooks")...).CombinedOutput(); err == nil {
		t.Fatalf("interrupted original installation returned success: %s", output)
	}
	if err := locked.Close(); err != nil {
		t.Fatal(err)
	}
	if pending, err := registry.PublicationPending(registryPath); err != nil || !pending {
		t.Fatal("original no-hooks publication is missing", pending, err)
	}
	output, err := exec.Command(launcher, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("new enable-hooks install: %s %v", output, err)
	}
	document, err := LoadRegistry(registryPath)
	if err != nil || document.Epoch != initial.RegistryEpoch+2 || document.Records[0].SkipHooks {
		t.Fatalf("new effect was mistaken for the completed operation: %+v %s %v", document, output, err)
	}
	body, err := os.ReadFile(filepath.Join(project, ".claude", "settings.json"))
	if err != nil || !bytes.Contains(body, []byte("PreToolUse")) {
		t.Fatalf("new request did not publish the real hook: %s %v", body, err)
	}
	receipt, err := os.ReadFile(filepath.FromSlash(initial.ReceiptPath))
	var report InstallReport
	if err != nil || json.Unmarshal(receipt, &report) != nil || len(report.Targets) != 1 || report.Targets[0].HookAction != "CONFIGURED" {
		t.Fatal("new hook effect was not recorded", err)
	}
}
