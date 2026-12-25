package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"formal-gates/internal/host"
	"formal-gates/internal/installation"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
	proofcodec "formal-gates/internal/harness/proof"
)

func TestInstalledRunContinuesAfterRejectedReinstallUntilCancellation(t *testing.T) {
	if os.Getenv("INSTALLED_WORKER_PROCESS") == "1" {
		time.Sleep(time.Hour)
		return
	}
	if testkit.RunNativePackageTest(t) {
		return
	}
	clearHostEnv(t)
	root := t.TempDir()
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Continue the original accepted workflow.")+"\n## 方案\n\nUse the existing output owner.\n")
	for _, args := range [][]string{{"init"}, {"config", "user.name", "Fixture"}, {"config", "user.email", "fixture@example.invalid"}, {"add", "requirements.md"}, {"commit", "-m", "Confirmed input"}} {
		cliGit(t, root, args...)
	}
	base := strings.TrimSpace(cliGit(t, root, "rev-parse", "HEAD"))
	f := startAdmittedEngineRun(t, root, base)
	original, err := f.Drive()
	if err != nil {
		t.Fatal(err)
	}
	var material workflow.WorkerMaterial
	for _, ref := range original.WorkerMaterials {
		material = ref
		break
	}
	if material.Path == "" {
		t.Fatal("original worker material was not issued")
	}
	operation := workflowExecutionFixture(t, f, material.ActionID)
	directory := operation.Directory
	requestBytes := operation.Request
	if err := os.WriteFile(filepath.Join(directory, "owner"), []byte("original fixture process"), 0600); err != nil {
		t.Fatal(err)
	}
	supervisorBytes, err := os.ReadFile(filepath.Join(directory, "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	var recorded map[string]any
	if err := json.Unmarshal(supervisorBytes, &recorded); err != nil {
		t.Fatal(err)
	}
	digest, err := proofcodec.CanonicalDigest(recorded)
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	process := exec.Command(executable, "-test.run=^TestInstalledRunContinuesAfterRejectedReinstallUntilCancellation$")
	process.Env = append(os.Environ(), "INSTALLED_WORKER_PROCESS=1")
	harness.DetachSupervisor(process)
	started := time.Now()
	if err := process.Start(); err != nil {
		t.Fatal(err)
	}
	stopProcess := func() { _ = process.Process.Kill(); _ = process.Wait() }
	t.Cleanup(stopProcess)
	if _, err := testkit.WriteProcessEvidence(directory, process.Process.Pid, process.Process.Pid, started, digest); err != nil {
		t.Fatal(err)
	}
	if !harness.NativeJobAlive(directory) {
		t.Fatal("original worker process is not alive")
	}

	var origin app.StartRequest
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(root, app.EngineNamespace, original.RunID, "request.json"))), &origin); err != nil {
		t.Fatal(err)
	}
	// The accepted event and the native request remain usable with the original
	// installation, including exact replay without any additional writes.
	event := workflowExecutionEvent(t, operation, workflow.ExecutionStarted, "")
	accepted, _, err := f.Submit(event)
	if err != nil {
		t.Fatal("original installation submission", err)
	}
	beforeReplay := snapshotEngineRunTree(t, root, original.RunID)
	replayed, _, err := f.Submit(event)
	if err != nil || !reflect.DeepEqual(accepted, replayed) || !reflect.DeepEqual(beforeReplay, snapshotEngineRunTree(t, root, original.RunID)) {
		t.Fatal("same-installation event replay changed the accepted result or run", err)
	}
	var output, failures bytes.Buffer
	if code := Run("formal-gates", []string{"workflow", "show", "--root", root, "--run-id", original.RunID, "--machine"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &failures}); code != 0 {
		t.Fatal("same-installation show", code, failures.String())
	}
	var shown app.Run
	if err := json.Unmarshal(output.Bytes(), &shown); err != nil || shown.Envelope != original.Envelope || shown.Revision <= original.Revision {
		t.Fatal("same-installation show lost the submitted run", err)
	}
	binary := filepath.Join(t.TempDir(), installTestBinaryName())
	build := exec.Command("go", "build", "-o", binary, "./cmd/formal-gates")
	build.Dir = filepath.Join("..", "..")
	if body, err := build.CombinedOutput(); err != nil {
		t.Fatal(err, string(body))
	}
	callNative := func() ([]byte, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, binary, "harness", "native-tools", directory)
		command.Stdin = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"workspace","arguments":{"action":"search","query":"Continue"}}}` + "\n")
		return command.CombinedOutput()
	}
	body, err := callNative()
	if err != nil {
		t.Fatal("same-installation native assembly", err, string(body))
	}
	var reply struct {
		Result struct {
			IsError bool
			Content []struct{ Text string }
		}
	}
	if err := json.Unmarshal(body, &reply); err != nil || reply.Result.IsError || len(reply.Result.Content) == 0 {
		t.Fatal("same-installation native assembly rejected original material", err, string(body))
	}
	before := snapshotEngineRunTree(t, root, original.RunID)
	assertOriginal := func(stage string) {
		t.Helper()
		after := snapshotEngineRunTree(t, root, original.RunID)
		for path, value := range before {
			if after[path] != value {
				t.Fatalf("%s changed original run file %s", stage, path)
			}
		}
		for path := range after {
			if _, ok := before[path]; !ok {
				t.Fatalf("%s added original run file %s", stage, path)
			}
		}
	}
	source := t.TempDir()
	if err := filepath.WalkDir(origin.AdmissionTarget, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(origin.AdmissionTarget, path)
		if err != nil {
			return err
		}
		destination := filepath.Join(source, relative)
		if entry.IsDir() {
			return os.MkdirAll(destination, 0700)
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(destination, body, 0700)
	}); err != nil {
		t.Fatal(err)
	}
	mustWriteCLI(t, filepath.Join(source, "README.md"), "different installed implementation\n")
	mustWriteCLI(t, filepath.Join(source, "internal", "installed-runtime.go"), "installed runtime leaf\n")
	if err := os.Remove(filepath.Join(source, "internal", ".keep")); err != nil {
		t.Fatal(err)
	}
	registryBefore := readFile(t, origin.AdmissionRegistryPath)
	notes := filepath.Join(filepath.Dir(origin.AdmissionTarget), "user-notes.md")
	mustWriteCLI(t, notes, "original neighboring user content\n")
	packageBefore, err := installation.PackageReceipt(origin.AdmissionTarget)
	if err != nil {
		t.Fatal(err)
	}
	for _, force := range []bool{false, true} {
		_, err := installation.Install(installation.InstallOptions{Source: source, Host: host.Claude, Scope: "global", Force: force})
		if err == nil || !strings.Contains(err.Error(), "INSTALL_ACTIVE_RUN") || !strings.Contains(err.Error(), original.RunID) || !strings.Contains(err.Error(), "取消并完成收尾后再安装") {
			t.Fatal("active reinstallation did not explain its supported cancellation path", err)
		}
		assertOriginal("rejected reinstallation")
		if after := readFile(t, origin.AdmissionRegistryPath); after != registryBefore {
			t.Fatal("rejected reinstallation changed installation credentials")
		}
		packageAfter, err := installation.PackageReceipt(origin.AdmissionTarget)
		if err != nil || packageBefore.Digest != packageAfter.Digest {
			t.Fatal("rejected reinstallation changed the installed package", err)
		}
		if after := readFile(t, notes); after != "original neighboring user content\n" {
			t.Fatal("rejected reinstallation changed neighboring user content")
		}
	}
	for _, operation := range []string{"show", "status", "next", "drive"} {
		output.Reset()
		failures.Reset()
		args := []string{"workflow", operation, "--root", root, "--run-id", original.RunID, "--machine"}
		if operation == "drive" {
			args = append(args, "--single-step")
		}
		if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &failures}); code != 0 || !json.Valid(output.Bytes()) || operation != "next" && !strings.Contains(output.String(), original.RunID) {
			t.Fatalf("rejected reinstallation prevented original %s: %d %s %s", operation, code, failures.String(), output.String())
		}
	}
	stateBeforeNative := readFile(t, filepath.Join(root, app.EngineNamespace, original.RunID, "state.json"))
	body, err = callNative()
	reply.Result.Content = nil
	if err != nil || json.Unmarshal(body, &reply) != nil || reply.Result.IsError || len(reply.Result.Content) == 0 {
		t.Fatal("rejected reinstallation prevented original native assembly", err, string(body))
	}
	if after := readFile(t, filepath.Join(directory, "native-request.json")); after != string(requestBytes) {
		t.Fatal("native assembly rewrote original request")
	}
	if after := readFile(t, filepath.Join(root, app.EngineNamespace, original.RunID, "state.json")); after != stateBeforeNative {
		t.Fatal("native assembly changed original run state")
	}
	stateBefore := snapshotEngineRunTree(t, root, original.RunID)
	readme := readFile(t, filepath.Join(origin.AdmissionTarget, "README.md"))
	mustWriteCLI(t, filepath.Join(origin.AdmissionTarget, "README.md"), "damaged current installed payload\n")
	output.Reset()
	failures.Reset()
	if code := Run("formal-gates", []string{"workflow", "show", "--root", root, "--run-id", original.RunID, "--machine"}, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, Stderr: &failures}); code != 0 || !strings.Contains(output.String(), original.RunID) {
		t.Fatal("editing an installed file interrupted the original run", code, failures.String())
	}
	if !reflect.DeepEqual(stateBefore, snapshotEngineRunTree(t, root, original.RunID)) {
		t.Fatal("damaged current package changed original run")
	}
	// Installation validation and a new run read the package and refuse it.
	if checked, err := installation.AdmitRegistry(origin.AdmissionRegistryPath, origin.InstalledTargetIdentity); err != nil || checked.Accepted || !strings.Contains(checked.Reason, "digest is stale") {
		t.Fatal("installation validation accepted the damaged package", checked, err)
	}
	current, err := installation.ResolveEngineAdmissionForRun(root, origin.InstalledTargetIdentity, origin.AdmissionRegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := current.VerifyPackage(); err == nil || !strings.Contains(err.Error(), "digest is stale") {
		t.Fatal("a new run accepted the damaged package", err)
	}
	mustWriteCLI(t, filepath.Join(origin.AdmissionTarget, "README.md"), readme)
	for _, input := range []app.ControlInput{{Request: workflow.ControlAbort, Reason: "The user cancels the original run before reinstallation."}} {
		candidate, err := f.PrepareControl(input)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.SubmitConversationControl(host.Call{}, candidate); err != nil {
			t.Fatal("original cancellation", err)
		}
	}
	stopProcess()
	retired, err := f.Show()
	if err != nil {
		t.Fatal(err)
	}
	for _, intent := range retired.AdapterIntents {
		if intent.Terminate == nil {
			continue
		}
		if intent.Terminate.Execution != operation.Ref {
			t.Fatal("cancellation targeted another worker", intent.Terminate.Execution)
		}
		ended := workflowExecutionEvent(t, operation, workflow.ExecutionEnded, workflow.ExecutionInterrupted)
		if accepted, _, err := f.Submit(ended); err != nil || accepted.Status != "ACCEPTED" {
			t.Fatal("original worker termination", accepted, err)
		}
	}
	retired, err = f.Drive()
	if err != nil || retired.Status != "ABORTED" {
		t.Fatal("original cancellation did not finish cleanup", retired.Status, err)
	}
	if _, err := os.Stat(filepath.Join(root, app.EngineNamespace, original.RunID, "state.json")); !os.IsNotExist(err) {
		t.Fatal("cancellation retained active run state", err)
	}
	before = snapshotEngineRunTree(t, root, original.RunID)
	if _, err := installation.Install(installation.InstallOptions{Source: source, Host: host.Claude, Scope: "global", Force: true}); err != nil {
		t.Fatal("reinstallation after cancellation", err)
	}
	if _, err := installation.Install(installation.InstallOptions{Source: source, Host: host.Claude, Scope: "global", Bootstrap: true}); err != nil {
		t.Fatal(err)
	}
	assertOriginal("reinstallation after cancellation")
	admitted, err := installation.ResolveEngineAdmissionForRun(root, origin.InstalledTargetIdentity, origin.AdmissionRegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	if admitted.PackageDigest == origin.PackageDigest || admitted.Generation == origin.AdmissionGeneration || admitted.Lease == origin.AdmissionLease || admitted.Token == origin.AdmissionToken {
		t.Fatal("normal installation did not change package/fencing")
	}
	if !admitted.RuntimeFiles.ContainsFile(filepath.Join(origin.AdmissionTarget, "internal", "installed-runtime.go")) || admitted.RuntimeFiles.ContainsFile(filepath.Join(origin.AdmissionTarget, "internal", ".keep")) || admitted.RuntimeFiles.ContainsFile(filepath.Join(origin.AdmissionTarget, "user-notes.md")) || admitted.RuntimeFiles.ContainsFile(notes) {
		t.Fatal("verified current inventory retained stale or neighboring leaves")
	}
	if after := readFile(t, notes); after != "original neighboring user content\n" {
		t.Fatal("reinstallation changed neighboring user content")
	}
}
