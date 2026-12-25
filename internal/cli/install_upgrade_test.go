package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/installation"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/coordination"
	"formal-gates/internal/harness"
)

func TestInstallationConfirmationReadsProjectConversation(t *testing.T) {
	clearHostEnv(t)
	root := t.TempDir()
	f := startAdmittedEngineRunWithProviders(t, root, []string{"codex"})
	caller, presentationRun := projectConfirmationFixture(t, root)
	run, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	var request app.StartRequest
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(root, app.EngineNamespace, run.RunID, "request.json"))), &request); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(t.TempDir(), "package")
	if err := os.CopyFS(source, os.DirFS(request.AdmissionTarget)); err != nil {
		t.Fatal(err)
	}
	options := installation.InstallOptions{Source: source, Host: "claude", Scope: "global", Project: root, UpgradeRuns: true, Force: true}
	var candidate installation.InstallUpgradeCandidate
	prepared := errors.New("installation awaits its original candidate")
	options.ConfirmUpgrade = func(current installation.InstallUpgradeCandidate) error {
		candidate = current
		return prepared
	}
	if _, err := installation.Install(options); !errors.Is(err, prepared) {
		t.Fatal("fixture did not prepare an installation candidate", err)
	}
	_, position, err := app.SaveOriginalCandidate(workflowPayloadDirectory(root, "", "installation"), candidate)
	if err != nil {
		t.Fatal(err)
	}
	declined := errors.New("host declined original installation choice")
	forms := 0
	streams := IO{nativeCall: caller, nativeForm: func(any) error {
		forms++
		return declined
	}}
	_, err = confirmInstallUpgrade(streams, root, position, false)
	var feedback *workflowControlFeedbackRequired
	if !errors.As(err, &feedback) || forms != 0 {
		t.Fatalf("installation did not prepare its original confirmation: %v", err)
	}
	recordConfirmationProof(t, presentationRun, *caller, "confirm_control", preparedReply(feedback))
	if _, err := confirmInstallUpgrade(streams, root, position, false); !errors.Is(err, declined) || forms != 1 {
		t.Fatalf("installation did not use the displayed project conversation: forms=%d err=%v", forms, err)
	}
	streams.nativeForm = func(value any) error {
		value.(*harness.Form).Action = "cancel"
		return errors.New("host closed the form")
	}
	if _, err := confirmInstallUpgrade(streams, root, position, false); !errors.Is(err, errUserControlCancelled) || strings.Contains(err.Error(), "host closed the form") {
		t.Fatalf("a closed installation form was not told as the user's cancellation: %v", err)
	}
}

func TestInstalledDriveRequiresTheApprovedGeneration(t *testing.T) {
	clearHostEnv(t)
	root := t.TempDir()
	writeWriterRequirement(t, root)
	cliStartRepo(t, root)
	f := startAdmittedEngineRun(t, root, cliGit(t, root, "rev-parse", "HEAD"))
	original, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(root, app.EngineNamespace, original.RunID, "state.json")
	before := readFile(t, state)
	var stdout, stderr bytes.Buffer
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &stdout, Stderr: &stderr}
	args := []string{"workflow", "drive", "--root", root, "--run-id", original.RunID, "--machine", installedGenerationFlag}
	if code := Run("formal-gates", append(args, strconv.FormatUint(f.InstallationGeneration()+1, 10)), streams); code == 0 ||
		!strings.Contains(stderr.String(), "no longer matches the approved generation") || readFile(t, state) != before {
		t.Fatal("different installation generation advanced the original run", code, stderr.String())
	}
	stderr.Reset()
	if code := Run("formal-gates", append(args, strconv.FormatUint(f.InstallationGeneration(), 10)), streams); code != 0 {
		t.Fatal("approved continuation failed", code, stderr.String())
	}
	var continued workflowConsumption
	if err := json.Unmarshal(stdout.Bytes(), &continued); err != nil || continued.Run.RunID != original.RunID ||
		continued.Run.Envelope != original.Envelope || continued.Run.Revision <= original.Revision ||
		len(continued.Run.PendingActions) == 0 || len(continued.Operations) != 0 {
		t.Fatal("unowned continuation did not advance to the original issued work without claiming it", continued.Run.Revision, err)
	}
}

func TestInstallationConfirmationUsesOriginalCandidate(t *testing.T) {
	installed := buildUpgradePackage(t)
	for _, mode := range []string{"conversation", "native-accept", "reconnect", "shared-conversation", "shared-native-accept", "shared-reconnect", "decline", "cancel", "unoffered-decline", "unoffered-cancel", "changed-package"} {
		t.Run(mode, func(t *testing.T) {
			mode, shared := strings.CutPrefix(mode, "shared-")
			clearHostEnv(t)
			root := t.TempDir()
			accepted := mode == "conversation" || mode == "native-accept" || mode == "reconnect"
			var base []string
			if accepted {
				writeWriterRequirement(t, root)
				cliStartRepo(t, root)
				base = []string{cliGit(t, root, "rev-parse", "HEAD")}
			}
			f := startAdmittedEngineRun(t, root, base...)
			run, err := f.Show()
			if err != nil {
				t.Fatal(err)
			}
			var request app.StartRequest
			if err := json.Unmarshal([]byte(readFile(t, filepath.Join(root, app.EngineNamespace, run.RunID, "request.json"))), &request); err != nil {
				t.Fatal(err)
			}
			originalRecord := upgradeRegistryRecord(t, request.AdmissionRegistryPath, request.InstalledTargetIdentity)
			source := filepath.Join(t.TempDir(), "package")
			copyFrom := request.AdmissionTarget
			if accepted {
				copyFrom = installed
			}
			if err := os.CopyFS(source, os.DirFS(copyFrom)); err != nil {
				t.Fatal(err)
			}
			host := "claude"
			if shared {
				host = "zcode"
			}
			options := installation.InstallOptions{Source: source, Host: host, Scope: "global", Project: root, UpgradeRuns: true, Force: true}
			var original installation.InstallUpgradeCandidate
			pending := errors.New("capture original candidate")
			options.ConfirmUpgrade = func(candidate installation.InstallUpgradeCandidate) error {
				original = candidate
				return pending
			}
			if _, err := installation.Install(options); !errors.Is(err, pending) {
				t.Fatal("preparation did not reach the real transaction", err)
			}
			body, err := json.Marshal(original)
			if err != nil {
				t.Fatal("cannot encode the original installation candidate", err)
			}
			var saved installation.InstallUpgradeCandidate
			if err := json.Unmarshal(body, &saved); err != nil || original.Match(saved) != nil {
				t.Fatal("saved candidate changed its original binding", err)
			}
			var output bytes.Buffer
			if code, err := saveInstallUpgrade(IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output}, original); code != 0 || err != nil {
				t.Fatal(code, err)
			}
			var view struct {
				InstallationCandidate int `json:"installationCandidate"`
			}
			if err := json.Unmarshal(output.Bytes(), &view); err != nil || view.InstallationCandidate < 1 {
				t.Fatal("candidate not published", output.String(), err)
			}
			before := snapshotEngineRunTree(t, root, run.RunID)
			registry := readFile(t, request.AdmissionRegistryPath)
			installed, err := installation.PackageReceipt(request.AdmissionTarget)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "changed-package" {
				mustWriteCLI(t, filepath.Join(source, "README.md"), "different candidate package\n")
			}
			checkAdvanced := func() app.Run {
				t.Helper()
				reopened, err := testDependencies().Open(root, run.RunID)
				if err != nil {
					t.Fatal(err)
				}
				current, err := reopened.Show()
				if err != nil || current.RunID != run.RunID || current.Envelope != run.Envelope || current.Revision <= run.Revision || len(current.PendingActions) == 0 {
					t.Fatal("installation did not advance the rebound original run to its issued work", current.RunID, current.Revision, err)
				}
				var rebound app.StartRequest
				if err := json.Unmarshal([]byte(readFile(t, filepath.Join(root, app.EngineNamespace, run.RunID, "request.json"))), &rebound); err != nil || rebound.AdmissionGeneration != request.AdmissionGeneration+1 {
					t.Fatal("original run did not bind exactly one replacement generation", rebound.AdmissionGeneration, err)
				}
				actual := upgradeRegistryRecord(t, request.AdmissionRegistryPath, request.InstalledTargetIdentity)
				if rebound.InstalledTargetIdentity != originalRecord.ID || rebound.AdmissionTarget != originalRecord.Target ||
					rebound.AdmissionGeneration != actual.Generation || rebound.AdmissionPackageDigest != actual.PackageDigest ||
					rebound.AdmissionLease != actual.Lease || rebound.AdmissionToken != actual.Token || rebound.AdmissionToken == request.AdmissionToken {
					t.Fatal("run did not retain its own installation identity with new credentials", actual.ID, actual.Generation)
				}
				if shared {
					actual.Generation, actual.Lease, actual.Token = originalRecord.Generation, originalRecord.Lease, originalRecord.Token
					if !reflect.DeepEqual(actual, originalRecord) || originalRecord.PackageDigest == saved.PackageDigest {
						t.Fatal("shared launcher transition changed the sibling's installed package, host, or paths", actual.ID)
					}
				}
				return current
			}
			if mode == "reconnect" {
				// Finish the exact confirmed publication without a foreground
				// continuation, as after loss of the confirming connection.
				options.OriginalUpgrade, options.ConfirmUpgrade = &saved, saved.Match
				report, err := installation.Install(options)
				if err != nil || len(report.ReboundRuns) != 1 || report.ReboundRuns[0].RunID != run.RunID {
					t.Fatal("exact original upgrade was not committed", report.ReboundRuns, err)
				}
				runState := filepath.Join(root, app.EngineNamespace, run.RunID, "state.json")
				if readFile(t, runState) != before["state.json"] {
					t.Fatal("publication itself changed original run state")
				}
				runUpgradeServe(t, report.Targets[0].LauncherPath, t.TempDir())
				if readFile(t, runState) != before["state.json"] {
					t.Fatal("unrelated connection advanced the rebound run")
				}
				otherRoot := t.TempDir()
				otherLauncher := filepath.Join(t.TempDir(), filepath.Base(report.Targets[0].LauncherPath))
				other, err := installation.Install(installation.InstallOptions{Source: source, Host: "cursor", Scope: "project", Project: otherRoot, BinaryTarget: otherLauncher, SkipHooks: true})
				if err != nil || other.Registry != report.Registry || other.RegistryEpoch <= report.RegistryEpoch || len(other.ReboundRuns) != 0 {
					t.Fatal("independent launcher install did not share the registry without rebinding the original run", other.Registry, other.RegistryEpoch, other.ReboundRuns, err)
				}
				runUpgradeServe(t, otherLauncher, root)
				if readFile(t, runState) != before["state.json"] {
					t.Fatal("unrelated launcher advanced the rebound run in its original project")
				}
				promotion := filepath.Join(root, app.EngineNamespace, run.RunID, "promotion.lock")
				release, err := coordination.AcquirePath(promotion, "competing workflow drive")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if release != nil {
						release()
					}
				})
				var childCheck func()
				runUpgradeServe(t, report.Targets[0].LauncherPath, root, func(servePID int) bool {
					childCheck = observeUpgradeServeChild(t, servePID)
					return childCheck != nil
				})
				childCheck()
				if runtime.GOOS == "windows" {
					t.Log("initialized while the continuation waited for the competing run, then reaped its Windows process on EOF")
				}
				if readFile(t, runState) != before["state.json"] {
					t.Fatal("disconnecting while a competing holder owned the run changed its state")
				}
				if unlock, err := coordination.AcquirePath(promotion, "verify original holder"); err == nil {
					unlock()
					t.Fatal("disconnecting disturbed the original competing holder")
				}
				release()
				release = nil
				runUpgradeServe(t, report.Targets[0].LauncherPath, root, func(int) bool {
					return readFile(t, runState) != before["state.json"] && upgradeRunHasIssuedWork(t, root, run.RunID)
				})
				current := checkAdvanced()
				after := readFile(t, runState)
				runUpgradeServe(t, report.Targets[0].LauncherPath, root)
				if readFile(t, runState) != after {
					t.Fatal("repeated EOF and reconnection changed the issued boundary")
				}
				beforeReplay := readFile(t, request.AdmissionRegistryPath)
				options.ConfirmUpgrade = func(installation.InstallUpgradeCandidate) error {
					t.Fatal("already published candidate requested confirmation again")
					return nil
				}
				replayed, err := installation.Install(options)
				if err != nil || replayed.RegistryEpoch != report.RegistryEpoch || replayed.UpgradeDigest != report.UpgradeDigest ||
					replayed.PackageDigest != report.PackageDigest || !reflect.DeepEqual(replayed.ReboundRuns, report.ReboundRuns) ||
					readFile(t, request.AdmissionRegistryPath) != beforeReplay || readFile(t, runState) != after {
					t.Fatal("replaying the original candidate changed installation or run evidence", replayed.RegistryEpoch, replayed.ReboundRuns, err)
				}
				t.Logf("the installed process recovered %s revision %d to %d at generation %d after unrelated epoch %d, without a drive call or new confirmation", run.RunID, run.Revision, current.Revision, report.RegistryEpoch, other.RegistryEpoch)
				if shared {
					replacement := options
					replacement.Source = filepath.Join(t.TempDir(), "package")
					if err := os.CopyFS(replacement.Source, os.DirFS(source)); err != nil {
						t.Fatal(err)
					}
					mustWriteCLI(t, filepath.Join(replacement.Source, "README.md"), "next compatible package\n")
					replacement.OriginalUpgrade, replacement.ConfirmUpgrade = nil, func(candidate installation.InstallUpgradeCandidate) error {
						if !reflect.DeepEqual(candidate.Runs, saved.Runs) {
							t.Fatal("replacement candidate did not preserve the exact affected run", candidate.Runs)
						}
						return nil
					}
					newer, err := installation.Install(replacement)
					if err != nil || newer.RegistryEpoch <= other.RegistryEpoch {
						t.Fatal("later approved upgrade did not replace the original target", newer.RegistryEpoch, err)
					}
					beforeStale := readFile(t, request.AdmissionRegistryPath)
					options.ConfirmUpgrade = saved.Match
					if _, err := installation.Install(options); err == nil || !strings.Contains(err.Error(), "INSTALL_UPGRADE_CANDIDATE_CHANGED") ||
						readFile(t, request.AdmissionRegistryPath) != beforeStale || readFile(t, runState) != after {
						t.Fatal("replaying an approval for a replaced target changed installation or run evidence", err)
					}
				}
				return
			}
			tool, action, capability := "confirm_control", "accept", true
			if mode == "conversation" || mode == "changed-package" {
				tool, capability = "confirm_conversation", false
			}
			if mode == "decline" {
				action = "decline"
			}
			if mode == "cancel" {
				action = "cancel"
			}
			forms := 0
			content := map[string]any{}
			if mode == "unoffered-decline" {
				content["response"] = "decline"
			} else if mode == "unoffered-cancel" {
				content["response"] = "cancel"
			}
			arguments := map[string]any{"installation": view.InstallationCandidate}
			var metadata []any
			if tool == "confirm_control" {
				// The window opens only after the operation is shown in the main conversation.
				caller, presentationRun := projectConfirmationFixture(t, root)
				metadata = append(metadata, map[string]any{"x-codex-turn-metadata": map[string]string{"thread_id": caller.Session, "turn_id": caller.Turn}})
				prepared := userDecisionFormCall(t, []string{"--root", root}, tool, arguments, capability, action, content, &forms, metadata...)
				feedback := replyText(t, prepared)
				if prepared["isError"] != false || quotedText(feedback) == "" || forms != 0 {
					t.Fatal("installation did not return its operation for the main conversation", prepared, forms)
				}
				recordConfirmationProof(t, presentationRun, *caller, tool, feedback)
			}
			result := userDecisionFormCall(t, []string{"--root", root}, tool, arguments, capability, action, content, &forms, metadata...)
			if (result["isError"] == true) == accepted {
				t.Fatal("wrong installation outcome", mode, result)
			}
			if tool == "confirm_conversation" && forms != 0 {
				t.Fatal("conversation confirmation opened a second window")
			}
			if tool == "confirm_control" && forms != 1 {
				t.Fatal("native confirmation did not use exactly one user decision form", forms)
			}
			if accepted {
				current := checkAdvanced()
				t.Logf("confirmation continued %s revision %d to %d using %d original forms", run.RunID, run.Revision, current.Revision, forms)
				return
			}
			if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, run.RunID)) || readFile(t, request.AdmissionRegistryPath) != registry {
				t.Fatal("rejected installation changed original run or registry")
			}
			after, err := installation.PackageReceipt(request.AdmissionTarget)
			if err != nil || after.Digest != installed.Digest {
				t.Fatal("rejected installation changed runtime", err)
			}
		})
	}
}

func upgradeRegistryRecord(t *testing.T, path, recordID string) installation.RegistryRecord {
	t.Helper()
	document, err := installation.LoadRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range document.Records {
		if record.ID == recordID {
			return record
		}
	}
	t.Fatalf("installation record %q not found", recordID)
	return installation.RegistryRecord{}
}

func upgradeRunHasIssuedWork(t *testing.T, root, runID string) bool {
	t.Helper()
	f, err := testDependencies().Open(root, runID)
	if err != nil {
		return false
	}
	current, err := f.Show()
	return err == nil && len(current.PendingActions) != 0
}

func runUpgradeServe(t *testing.T, launcher, root string, ready ...func(int) bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, launcher, "workflow", "serve")
	command.Dir = root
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
	if _, err := fmt.Fprintln(input, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{}}}`); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(output).ReadBytes('\n')
	if err != nil || !bytes.Contains(line, []byte(`"serverInfo"`)) {
		t.Fatalf("initialization did not respond with stdin still open: %s %v", line, err)
	}
	for _, finished := range ready {
		for !finished(command.Process.Pid) {
			select {
			case <-ctx.Done():
				t.Fatal("connected serve did not continue the installed run", ctx.Err())
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err != nil || diagnostics.Len() != 0 {
		t.Fatal("installed workflow serve did not exit normally on EOF", err, diagnostics.String())
	}
}

func buildUpgradePackage(t *testing.T) string {
	t.Helper()
	repository, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Parts []string `json:"package_parts"`
	}
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(repository, "formal-gates.manifest.json"))), &manifest); err != nil {
		t.Fatal(err)
	}
	pack := t.TempDir()
	for _, part := range append(manifest.Parts, "go.sum", "install.bat", "install.command", "install.ps1") {
		if part == "bin/" {
			continue
		}
		original := filepath.Join(repository, filepath.FromSlash(part))
		target := filepath.Join(pack, filepath.FromSlash(part))
		info, err := os.Stat(original)
		if err != nil {
			t.Fatal(err)
		}
		if info.IsDir() {
			if err := os.CopyFS(target, os.DirFS(original)); err != nil {
				t.Fatal(err)
			}
		} else {
			mustWriteCLI(t, target, readFile(t, original))
		}
	}
	binary := filepath.Join(pack, "bin", installTestBinaryName())
	build := exec.Command("go", "build", "-buildvcs=false", "-o", binary, "./cmd/formal-gates")
	build.Dir = repository
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("installed program build: %v\n%s", err, output)
	}
	return pack
}
