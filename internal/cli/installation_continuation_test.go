package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/validate"
)

func TestInstalledRunRejectsReinstallAcrossCLIAndNativeAssembly(t *testing.T) {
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
	var material facade.WorkerMaterial
	for _, ref := range original.WorkerMaterials {
		material = ref
		break
	}
	if material.Path == "" {
		t.Fatal("original worker material was not issued")
	}
	request, _, directory, _, err := f.WorkerExecutionRequest(material, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	requestBytes, _ := json.Marshal(request)
	if err := os.WriteFile(filepath.Join(directory, "native-request.json"), requestBytes, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "owner"), []byte("original fixture process"), 0600); err != nil {
		t.Fatal(err)
	}
	var origin facade.StartRequest
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(root, facade.EngineNamespace, original.RunID, "request.json"))), &origin); err != nil {
		t.Fatal(err)
	}
	// The accepted event and the native request remain usable with the original
	// installation, including exact replay without any additional writes.
	event, err := protocol.NewSpawnReceiptEvent("original-spawn", material.ActionID, "zcode", "fixture-worker", protocol.SpawnStatusSpawned)
	if err != nil {
		t.Fatal(err)
	}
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
	if code := Run("formal-gates", []string{"workflow", "show", "--root", root, "--run-id", original.RunID, "--machine"}, IO{Stdout: &output, Stderr: &failures}); code != 0 {
		t.Fatal("same-installation show", code, failures.String())
	}
	var shown facade.Run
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
	if _, err := validate.Install(validate.InstallOptions{Source: source, Host: "zcode", Scope: "global", Force: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := validate.Install(validate.InstallOptions{Source: source, Host: "zcode", Scope: "global", Bootstrap: true}); err != nil {
		t.Fatal(err)
	}
	assertOriginal("reinstallation")
	admitted, err := validate.ResolveEngineAdmissionForRun(root, origin.InstalledTargetIdentity, origin.AdmissionRegistryPath)
	if err != nil {
		t.Fatal(err)
	}
	if admitted.PackageDigest == origin.PackageDigest || admitted.Generation == origin.AdmissionGeneration {
		t.Fatal("normal installation did not change package/fencing")
	}
	if !admitted.RuntimeFiles.ContainsFile(filepath.Join(origin.AdmissionTarget, "internal", "installed-runtime.go")) || admitted.RuntimeFiles.ContainsFile(filepath.Join(origin.AdmissionTarget, "internal", ".keep")) || admitted.RuntimeFiles.ContainsFile(filepath.Join(origin.AdmissionTarget, "user-notes.md")) {
		t.Fatal("verified current inventory retained stale or neighboring leaves")
	}
	for _, operation := range []string{"show", "status", "next", "drive"} {
		output.Reset()
		failures.Reset()
		if code := Run("formal-gates", []string{"workflow", operation, "--root", root, "--run-id", original.RunID, "--machine"}, IO{Stdout: &output, Stderr: &failures}); code == 0 || !strings.Contains(failures.String(), "UNSUPPORTED_RUN_VERSION") {
			t.Fatalf("reinstalled %s accepted original run: %d %s", operation, code, failures.String())
		}
		assertOriginal(operation)
	}
	body, err = callNative()
	if !strings.Contains(string(body), "UNSUPPORTED_RUN_VERSION") {
		t.Fatal("reinstalled native assembly did not reject the original material with its version error", err, string(body))
	}
	assertOriginal("native assembly")
	if after := readFile(t, filepath.Join(directory, "native-request.json")); after != string(requestBytes) {
		t.Fatal("native assembly rewrote original request")
	}
	if !reflect.DeepEqual(before, snapshotEngineRunTree(t, root, original.RunID)) {
		t.Fatal("reinstalled entrypoints changed original run evidence")
	}
	stateBefore := snapshotEngineRunTree(t, root, original.RunID)
	mustWriteCLI(t, filepath.Join(origin.AdmissionTarget, "README.md"), "damaged current installed payload\n")
	output.Reset()
	failures.Reset()
	if code := Run("formal-gates", []string{"workflow", "show", "--root", root, "--run-id", original.RunID, "--machine"}, IO{Stdout: &output, Stderr: &failures}); code == 0 || !strings.Contains(failures.String(), "digest is stale") {
		t.Fatal("damaged current package accepted", code, failures.String())
	}
	if !reflect.DeepEqual(stateBefore, snapshotEngineRunTree(t, root, original.RunID)) {
		t.Fatal("damaged current package changed original run")
	}
}
