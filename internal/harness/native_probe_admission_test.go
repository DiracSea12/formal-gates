package harness

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/app"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

func engineOwnedProbeWorkspace(t *testing.T) string {
	t.Helper()
	owner := filepath.Join(t.TempDir(), ".gates", "engine", "native-work")
	workspace := filepath.Join(owner, "workspace")
	if err := os.MkdirAll(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{filepath.Join(owner, "request.json"): `{}`, filepath.Join(workspace, "app.txt"): "business source\n"} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return resolveNativePath(workspace)
}

func probeWorkspaceFiles(t *testing.T, workspace string) map[string]string {
	t.Helper()
	files := map[string]string{}
	if err := filepath.WalkDir(workspace, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		body, err := os.ReadFile(path)
		files[path] = string(body)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return files
}

func TestNativeSelectionReadsEngineWorkspaceWithoutExecutingWork(t *testing.T) {
	workspace := engineOwnedProbeWorkspace(t)
	before := probeWorkspaceFiles(t, workspace)
	dependencies := harnessDependencies()
	if access, err := dependencies.AdmitWorkspaceExecution(t.TempDir(), map[string]any{"workspace": workspace, "read_only": true}); err == nil {
		if access.Release != nil {
			access.Release()
		}
		t.Fatal("fixture does not require original engine execution admission")
	}
	executable, _ := startPeer(t, peerScript{
		Args:      []string{"models", "list", "--format", "json"},
		Workspace: workspace,
		Steps:     []peerStep{{Send: `{"families":[{"family_uid":"swe","family_label":"SWE","variants":[{"model_uid":"swe-2-flash-medium","label":"SWE 2 Flash Medium"}]}]}`, Close: true}},
	})
	repository, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	name := "formal-gates"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	launcher := filepath.Join(t.TempDir(), name)
	testkit.BuildBinary(t, repository, "./cmd/formal-gates", launcher)
	native := map[string]string{"devinExecutable": executable}
	current := workflow.ExecutionChoice{Provider: "devin"}
	selection, err := app.PrepareExecutionSelection(t.Context(), workspace, launcher, repository, native, current, app.ExecutionSelectionInput{Node: "development", Model: "SWE 2 Flash Medium"})
	if err != nil || selection == nil || selection.Choice.Model != "swe-2-flash-medium" {
		t.Fatalf("settings selection could not read its native catalogue: %+v %v", selection, err)
	}
	adapter, err := host.LookupAdapter("devin")
	if err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	errors := make(chan error, 3)
	for range 3 {
		group.Add(1)
		go func() {
			defer group.Done()
			catalogue, err := adapter.(host.SelectionAdapter).SelectionOptionsContext(context.Background(), workspace, launcher, repository, native, "swe-2-flash-medium")
			if err == nil && (len(catalogue.Models) != 1 || catalogue.Models[0].Value != "swe-2-flash-medium") {
				err = fmt.Errorf("native catalogue changed: %+v", catalogue)
			}
			errors <- err
		}()
	}
	group.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatal("parallel native catalogue read failed", err)
		}
	}
	if !maps.Equal(native, map[string]string{"devinExecutable": executable}) || !maps.Equal(before, probeWorkspaceFiles(t, workspace)) {
		t.Fatal("native catalogue query changed candidate settings or business workspace files")
	}
}

func TestNativeProbeDoesNotEnterWorkspaceExecutionAdmission(t *testing.T) {
	workspace := engineOwnedProbeWorkspace(t)
	before := probeWorkspaceFiles(t, workspace)
	executable, echo := startPeer(t, peerScript{
		Args:      []string{"acp"},
		Workspace: workspace,
		Steps: []peerStep{
			{On: `"method":"initialize"`, Params: map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}}, Send: `{"id":"@ID@","result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}}`},
			{On: `"method":"session/new"`, Params: map[string]any{"cwd": workspace, "mcpServers": []any{}}, Send: `{"id":"@ID@","result":{"sessionId":"probe-session","configOptions":[{"id":"model","currentValue":"probe-model","options":[{"value":"probe-model"}]}]}}`},
		},
	})
	binding, err := buildCaptureBinding("devin", map[string]any{"executable": executable})
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	request := map[string]any{"provider": "devin", "binding": binding, "workspace": workspace, "read_only": true, "probe": true}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	admissions := 0
	services := ExecutionServices{AdmitWorkspace: func(directory string, request map[string]any) (worker.WorkspaceAccess, error) {
		admissions++
		return harnessDependencies().AdmitWorkspaceExecution(directory, request)
	}}
	result, err := runNativeJob(directory, services)
	if err != nil || jsondoc.Get(result, "model_calls") != 0 || admissions != 0 {
		t.Fatalf("probe entered workspace execution: result=%v admissions=%d error=%v", result, admissions, err)
	}
	frames := strings.Split(strings.TrimSpace(readTestFile(t, echo)), "\n")
	if len(frames) != 2 || jsondoc.Get(decodeTestJSON(t, frames[0]), "method") != "initialize" || jsondoc.Get(decodeTestJSON(t, frames[1]), "method") != "session/new" {
		t.Fatalf("probe issued work beyond its original metadata protocol: %v", frames)
	}
	for _, name := range []string{"source.json", "native-source.json", "answer.json", "mcp-config.json", "devin-config.json"} {
		if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
			t.Fatalf("probe created workspace execution evidence %s: %v", name, err)
		}
	}
	if !maps.Equal(before, probeWorkspaceFiles(t, workspace)) {
		t.Fatal("probe changed business workspace files")
	}
}

func TestNativeExecutionCannotUseSelectionOrReadOnlyToSkipAdmission(t *testing.T) {
	workspace := engineOwnedProbeWorkspace(t)
	before := probeWorkspaceFiles(t, workspace)
	for _, provider := range []string{"dsh", "zcode", "claude", "codex", "workbuddy", "cursor", "devin"} {
		for _, selection := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/selection=%v", provider, selection), func(t *testing.T) {
				directory := t.TempDir()
				request := map[string]any{"provider": provider, "workspace": workspace, "read_only": true, "selection_options": selection, "prompt": "original work", "binding": map[string]any{"launch": map[string]any{"executable": "must-not-start"}}}
				if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
					t.Fatal(err)
				}
				_, err := runNativeJob(directory, ExecutionServices{AdmitWorkspace: harnessDependencies().AdmitWorkspaceExecution})
				if err == nil || !strings.Contains(err.Error(), "engine work requires its original issued reference") {
					t.Fatalf("real execution skipped original workspace admission: %v", err)
				}
				for _, name := range []string{"protocol.jsonl", "native-process.json", "identity.json", "source.json"} {
					if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
						t.Fatalf("unadmitted execution started a host: %s %v", name, err)
					}
				}
			})
		}
	}
	if !maps.Equal(before, probeWorkspaceFiles(t, workspace)) {
		t.Fatal("unadmitted execution changed business workspace files")
	}
}
