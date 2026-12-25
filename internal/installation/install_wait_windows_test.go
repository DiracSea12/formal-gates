//go:build windows

package installation

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/prompts"
)

func TestCompatibleUpgradeWaitsForPackageGateReader(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	project := repairGitProject(t)
	installation := t.TempDir()
	options := InstallOptions{Source: copyPackageFixture(t), Host: "claude", Scope: "project", Project: project, RegistryPath: filepath.Join(installation, "registry.json"), BinaryTarget: filepath.Join(installation, "bin", NativeBinaryName()), Force: true, SkipHooks: true}
	installed, err := Install(options)
	if err != nil {
		t.Fatal(err)
	}
	target := installed.Targets[0].TargetPath
	worker, run, err := repairStartEngine(project, target, options.RegistryPath, "gate-reader")
	if err != nil {
		t.Fatal(err)
	}
	release, err := prompts.ReadLockGateFiles(target, project, home)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	options.Context, options.UpgradeRuns = ctx, true
	authorized := make(chan InstallUpgradeCandidate, 1)
	options.ConfirmUpgrade = func(candidate InstallUpgradeCandidate) error {
		authorized <- candidate
		return nil
	}
	type outcome struct {
		report InstallReport
		err    error
	}
	done := make(chan outcome, 1)
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	os.Stderr = writer
	defer func() {
		os.Stderr = stderr
		writer.Close()
		reader.Close()
	}()
	waiting := make(chan struct{})
	go func() {
		scanner := bufio.NewScanner(reader)
		announced := false
		for scanner.Scan() {
			if !announced && strings.HasPrefix(scanner.Text(), "INSTALL_WAITING:") {
				announced = true
				close(waiting)
			}
		}
	}()
	go func() {
		report, err := Install(options)
		done <- outcome{report, err}
	}()
	select {
	case candidate := <-authorized:
		if len(candidate.Runs) != 1 || candidate.Runs[0].RunID != run.RunID {
			t.Fatalf("upgrade selected the wrong active run: %+v", candidate.Runs)
		}
	case out := <-done:
		t.Fatal("upgrade skipped authorization", out.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}

	select {
	case <-waiting:
	case out := <-done:
		t.Fatal("upgrade tried to switch a tree under its open gate reader", out.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var transaction outerInstallJournal
	body, err := os.ReadFile(installOuterJournalPath(options.RegistryPath))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &transaction); err != nil || transaction.Phase != "prepared" {
		t.Fatalf("waiting exposed a switching transaction: %s (%v)", transaction.Phase, err)
	}
	path := filepath.Join(project, "worker.txt")
	workerWriter := workflow.WorkspaceWriter{Session: "native-worker", Developer: true}
	if err := worker.RecordWorkspaceWrites(workerWriter, []string{path}); err != nil {
		t.Fatal("worker progress blocked while the installer waited", err)
	}
	release()
	release = nil
	select {
	case out := <-done:
		if out.err != nil || len(out.report.ReboundRuns) != 1 || out.report.ReboundRuns[0].RunID != run.RunID {
			t.Fatalf("upgrade did not rebind the original run after the reader closed: %v, %+v", out.err, out.report.ReboundRuns)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if len(authorized) != 0 {
		t.Fatal("waiting requested another approval")
	}
}

func TestUpgradeWaitingAllowsWorkerCompletion(t *testing.T) {
	for _, scenario := range []string{"released", "cancelled", "package-changed", "runs-changed", "rollback"} {
		t.Run(scenario, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			project := repairGitProject(t)
			options := InstallOptions{Source: copyPackageFixture(t), Host: "claude", Scope: "global", RegistryPath: filepath.Join(home, "registry.json"), BinaryTarget: filepath.Join(home, "bin", NativeBinaryName()), Force: true, SkipHooks: true}
			report, err := Install(options)
			if err != nil {
				t.Fatal(err)
			}
			worker, run, err := repairStartEngine(project, report.Targets[0].TargetPath, options.RegistryPath, "waiting-worker")
			if err != nil {
				t.Fatal(err)
			}
			held := holdInstallBinary(t, filepath.Join(report.Targets[0].TargetPath, "bin", NativeBinaryName()))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			options.Context, options.UpgradeRuns = ctx, true
			decisions := 0
			options.ConfirmUpgrade = func(InstallUpgradeCandidate) error {
				decisions++
				return nil
			}
			if scenario == "rollback" {
				t.Setenv("FORMAL_GATES_INSTALL_FAULT", "registry-commit")
			}
			registryBefore, err := os.ReadFile(options.RegistryPath)
			if err != nil {
				t.Fatal(err)
			}
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			originalStderr := os.Stderr
			os.Stderr = writer
			defer func() {
				os.Stderr = originalStderr
				writer.Close()
				reader.Close()
			}()
			waiting := make(chan struct{})
			go func() {
				scanner := bufio.NewScanner(reader)
				announced := false
				for scanner.Scan() {
					if !announced && strings.Contains(scanner.Text(), "INSTALL_WAITING:") {
						close(waiting)
						announced = true
					}
				}
			}()
			done := make(chan error, 1)
			go func() {
				_, err := Install(options)
				done <- err
			}()
			select {
			case <-waiting:
			case err := <-done:
				t.Fatal("installer did not wait", err)
			case <-time.After(20 * time.Second):
				cancel()
				<-done
				t.Fatal("installer did not announce waiting")
			}
			writeDone := make(chan error, 1)
			path := filepath.Join(project, "worker.txt")
			workerWriter := workflow.WorkspaceWriter{Session: "native-worker", Developer: true}
			go func() {
				writeDone <- worker.RecordWorkspaceWrites(workerWriter, []string{path})
			}()
			select {
			case err := <-writeDone:
				if err != nil {
					cancel()
					<-done
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				cancel()
				installErr := <-done
				writeErr := <-writeDone
				t.Fatalf("worker write blocked until installer cancellation: install=%v worker=%v", installErr, writeErr)
			}
			t.Log("worker write completed while installer waited for executable reader")
			if err := worker.RecordWorkspaceWrites(workerWriter, []string{path}); err != nil {
				t.Fatal("repeated write during wait", err)
			}
			switch scenario {
			case "cancelled":
				cancel()
			case "package-changed":
				prompt := filepath.Join(options.Source, "prompts", "actions", "development-worker.md")
				data, err := os.ReadFile(prompt)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(prompt, append(data, []byte("\nUpdated candidate.\n")...), 0600); err != nil {
					t.Fatal(err)
				}
			case "runs-changed":
				if _, _, err := repairStartEngine(project, report.Targets[0].TargetPath, options.RegistryPath, "another-worker"); err != nil {
					t.Fatal(err)
				}
			}
			if err := held.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-done:
				want := map[string]string{"cancelled": "context canceled", "package-changed": "INSTALL_UPGRADE_CANDIDATE_CHANGED", "runs-changed": "INSTALL_UPGRADE_CANDIDATE_CHANGED", "rollback": "registry-commit"}[scenario]
				if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
					t.Fatalf("upgrade result: %v, want %q", err, want)
				}
			case <-time.After(20 * time.Second):
				cancel()
				<-done
				t.Fatal("reader release did not complete upgrade")
			}
			state, err := os.ReadFile(filepath.Join(project, ".gates", "engine", run.RunID, "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			var saved struct {
				Content struct {
					WorkspaceWrites map[string][]workflow.WorkspaceWriter `json:"workspaceWrites"`
				} `json:"content"`
			}
			if err := json.Unmarshal(state, &saved); err != nil {
				t.Fatal(err)
			}
			if len(saved.Content.WorkspaceWrites) != 1 || !slices.Equal(saved.Content.WorkspaceWrites[vcs.CanonicalPath(path)], []workflow.WorkspaceWriter{workerWriter}) {
				t.Fatalf("worker write lost: %+v", saved.Content.WorkspaceWrites)
			}
			if decisions != 1 {
				t.Fatal("upgrade repeated the user decision", decisions)
			}
			if scenario == "released" {
				if err := worker.RecordWorkspaceWrites(workflow.WorkspaceWriter{Session: "native-worker"}, []string{path}); err == nil || !strings.Contains(err.Error(), "STALE_FENCING_TOKEN") {
					t.Fatal("old writer retained authority", err)
				}
			} else {
				after, err := os.ReadFile(options.RegistryPath)
				if err != nil || string(after) != string(registryBefore) {
					t.Fatal("unsuccessful upgrade changed registry", err)
				}
				if err := worker.RecordWorkspaceWrites(workerWriter, []string{path}); err != nil {
					t.Fatal("original writer lost authority", err)
				}
			}
			if _, err := os.Stat(installOuterJournalPath(options.RegistryPath)); !os.IsNotExist(err) {
				t.Fatal("transaction journal retained", err)
			}
		})
	}
}

func TestPreparedUpgradeRecoveryPreservesRegistryWrites(t *testing.T) {
	registry := filepath.Join(t.TempDir(), "registry.json")
	current := []byte(`{"schemaVersion":1,"epoch":4,"records":[]}` + "\n")
	if err := os.WriteFile(registry, current, 0600); err != nil {
		t.Fatal(err)
	}
	path, journal, err := beginOuterTransaction("install", registry, filepath.Join(t.TempDir(), "runtime"))
	if err != nil {
		t.Fatal(err)
	}
	// Before switching, the journal has no registry or run snapshots to restore.
	journal.Phase = "prepared"
	if err := persistOuterJournal(path, journal); err != nil {
		t.Fatal(err)
	}
	reconcileInstallForTest(t, registry)
	after, err := os.ReadFile(registry)
	if err != nil || string(after) != string(current) {
		t.Fatal("prepared recovery changed registry", err)
	}
	data, err := os.ReadFile(path + ".receipt.json")
	if err != nil {
		t.Fatal(err)
	}
	var receipt installRecoveryReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		t.Fatal(err)
	}
	if !receipt.Recovered || receipt.StableDigest != fmt.Sprintf("%x", sha256.Sum256(current)) {
		t.Fatalf("recovery lost stable registry identity: %+v", receipt)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("recovered journal retained", err)
	}
}
