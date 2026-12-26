package harness

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	proofcodec "formal-gates/internal/harness/proof"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/settings"
)

func nativePathsFixture(t *testing.T) (string, func(string, string) string) {
	t.Helper()
	workspace := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"config", "user.name", "Fixture"}, {"config", "user.email", "fixture@example.invalid"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = workspace
		if body, err := cmd.CombinedOutput(); err != nil {
			t.Fatal(err, string(body))
		}
	}
	for _, name := range []string{"left.txt", "right.txt"} {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte("initial\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"add", "."}, {"commit", "-qm", "Fixture"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = workspace
		if body, err := cmd.CombinedOutput(); err != nil {
			t.Fatal(err, string(body))
		}
	}
	return workspace, func(name, artifact string) string {
		job := filepath.Join(t.TempDir(), "native")
		if err := os.Mkdir(job, 0700); err != nil {
			t.Fatal(err)
		}
		material := worker.Material{Input: workflow.WorkerInput{
			InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, VCS: "git", Handler: "engine.development.batch.v6",
			Provider: "claude", Pending: workflow.PendingAction{ActionID: name},
			Validation: &workflow.ValidationInput{
				Workspace: &workflow.NativeResource{Path: workspace}, Development: &workflow.DevelopmentInput{Batch: plan.DevelopmentBatch{Artifacts: []string{artifact}}},
			},
		}}
		materialPath := filepath.Join(job, "material.json")
		body, _ := json.Marshal(material)
		if err := os.WriteFile(materialPath, body, 0600); err != nil {
			t.Fatal(err)
		}
		request := map[string]any{"workspace": workspace, "read_only": false, "engine": map[string]any{"workerMaterial": map[string]any{"path": materialPath, "actionId": name}, "runId": name}}
		if err := writeAtomicJSON(filepath.Join(job, "native-request.json"), request); err != nil {
			t.Fatal(err)
		}
		if err := claimJob(job, request); err != nil {
			t.Fatal(err)
		}
		for _, file := range []string{"native-source.json", "native-events.jsonl"} {
			if err := os.WriteFile(filepath.Join(job, file), []byte("{}\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return job
	}
}

func TestNativeTerminalPathsPreserveSharedWorkspaceAndOriginalSource(t *testing.T) {
	workspace, job := nativePathsFixture(t)
	left, right := job("left", "left.txt"), job("right", "right.txt")
	for _, name := range []string{"left.txt", "right.txt"} {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte("delivered\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, directory := range []string{left, right} {
		if err := submitTerminalPathFixture(t, directory, ExecutionServices{WorkspacePaths: fixtureWorkspacePaths}); err != nil {
			t.Fatal(err)
		}
		source, err := evidenceSource(directory, "fixture", "session", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := verifyNativeSource(directory, source, "fixture", ExecutionServices{}); err != nil {
			t.Fatal(err)
		}
		if !jsondoc.ValuesEqual(jsondoc.Get(jsondoc.Get(source, "effects"), "paths"), []any{"left.txt", "right.txt"}) {
			t.Fatal("workspace diff was filtered by an individual batch", source)
		}
		if err := writeAtomicJSON(filepath.Join(directory, "exit.json"), map[string]any{"exit_code": 0}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workspace, "later.txt"), []byte("later writer\n"), 0600); err != nil {
			t.Fatal(err)
		}
		recovered, err := evidenceSource(directory, "fixture", "session", nil)
		if err != nil || !jsondoc.ValuesEqual(source, recovered) {
			t.Fatal("lost response absorbed later workspace changes", err)
		}
		effects := jsondoc.Object(recovered["effects"])
		effects["workspace"] = filepath.Join(workspace, "other")
		if _, err := verifyNativeSource(directory, recovered, "fixture", ExecutionServices{}); err == nil {
			t.Fatal("source ignored the captured workspace binding")
		}
		if err := os.Remove(filepath.Join(workspace, "later.txt")); err != nil {
			t.Fatal(err)
		}
	}
}

func TestNativeTerminalPathsFollowAcceptedContextAndRetainOriginalProof(t *testing.T) {
	workspace, _ := nativePathsFixture(t)
	directory := t.TempDir()
	request := map[string]any{"workspace": workspace, "read_only": true, "engine": map[string]any{"execution": fixtureOperation(directory).Ref}}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	if err := claimJob(directory, request); err != nil {
		t.Fatal(err)
	}
	original := readBytes(t, filepath.Join(directory, "native-request.json"))
	var originalRequest map[string]any
	if err := json.Unmarshal(original, &originalRequest); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "left.txt"), []byte("accepted continuation\n"), 0600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	services := ExecutionServices{
		Context: func(string) (workflow.WorkerInput, error) {
			return workflow.WorkerInput{Handler: "engine.development.batch.v6", Validation: &workflow.ValidationInput{Development: &workflow.DevelopmentInput{}}}, nil
		},
		WorkspacePaths: func(actual map[string]any) ([]string, error) {
			calls++
			if !hostEvidenceEqual(actual, originalRequest) {
				t.Fatal("path capture changed signed input")
			}
			return vcs.NewNative(workspace, "git", nil).ChangedPaths()
		},
	}
	facts, err := nativePathEvidence(directory, `{"message":"original"}`, true, services)
	if err != nil || facts == nil || !reflect.DeepEqual(facts.Paths, []string{"left.txt"}) {
		t.Fatal(facts, err)
	}
	services.Context = func(string) (workflow.WorkerInput, error) {
		return workflow.WorkerInput{}, errors.New("retired execution cannot use current context")
	}
	services.WorkspacePaths = func(map[string]any) ([]string, error) {
		t.Fatal("retired proof recaptured later workspace")
		return nil, nil
	}
	if err := os.WriteFile(filepath.Join(workspace, "later.txt"), []byte("later writer"), 0600); err != nil {
		t.Fatal(err)
	}
	repeated, err := nativePathEvidence(directory, `{"message":"original"}`, true, services)
	if err != nil || !reflect.DeepEqual(facts, repeated) || calls != 1 || !bytes.Equal(original, readBytes(t, filepath.Join(directory, "native-request.json"))) {
		t.Fatal("original context/proof changed", repeated, err)
	}
}

func TestNativeTerminalPathsRejectMissingOriginalEvidence(t *testing.T) {
	workspace, job := nativePathsFixture(t)
	directory := job("completed", "left.txt")
	if err := writeAtomicJSON(filepath.Join(directory, "exit.json"), map[string]any{"exit_code": 0}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "future.txt"), []byte("future\n"), 0600); err != nil {
		t.Fatal(err)
	}
	actual, err := vcs.NewNative(workspace, "git", nil).ChangedPaths()
	if err != nil || !reflect.DeepEqual(actual, []string{"future.txt"}) {
		t.Fatal("negative control lacks real later diff", actual, err)
	}
	queries := 0
	services := ExecutionServices{WorkspacePaths: func(map[string]any) ([]string, error) {
		queries++
		return actual, nil
	}}
	const answer = `{"interruptionReason":"Path evidence fixture ended"}`
	if _, err := nativePathEvidence(directory, answer, false, services); err == nil || !strings.Contains(err.Error(), "original native terminal path facts are missing") {
		t.Fatal("recovery did not reject missing original path facts", err)
	}
	err = submitTerminalPathFixture(t, directory, services)
	var missing *os.PathError
	if !errors.As(err, &missing) || !os.IsNotExist(err) || missing.Path != filepath.Join(directory, "request.json") {
		t.Fatal("capture accepted an exit without its issued request", err)
	}
	if queries != 0 {
		t.Fatalf("missing original evidence allowed %d queries of future workspace state", queries)
	}
	for _, file := range []string{nativePathsFile, "answer.json", "answer.raw.txt"} {
		if _, err := os.Stat(filepath.Join(directory, file)); !os.IsNotExist(err) {
			t.Fatal("recovery created completion evidence", file, err)
		}
	}
}

func TestBorrowedNativeTerminalPathsUseOriginalWriterFactsOnRecovery(t *testing.T) {
	workspace, job := nativePathsFixture(t)
	directory := job("writers", "guide.csv")
	calls := 0
	query := func(request map[string]any) ([]string, error) {
		calls++
		if jsondoc.Text(request["workspace"]) != workspace || jsondoc.Text(jsondoc.Get(request["engine"], "runId")) != "writers" {
			t.Fatal("path query lost original execution identity", request)
		}
		return vcs.NewNative(workspace, "git", nil).WithRecords("notes.csv").ChangedPaths()
	}
	for _, name := range []string{"notes.csv", "guide.csv", "NOTES"} {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte("written\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := submitTerminalPathFixture(t, directory, ExecutionServices{WorkspacePaths: query}); err != nil {
		t.Fatal(err)
	}
	facts, err := nativePathEvidence(directory, `{"interruptionReason":"Path evidence fixture ended"}`, false, ExecutionServices{})
	if err != nil || !reflect.DeepEqual(facts.Paths, []string{"NOTES", "guide.csv"}) {
		t.Fatal("writer classification lost developer or unknown input", facts, err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "later.txt"), []byte("later writer"), 0600); err != nil {
		t.Fatal(err)
	}
	recovered, err := nativePathEvidence(directory, `{"interruptionReason":"Path evidence fixture ended"}`, false, ExecutionServices{})
	if err != nil || !reflect.DeepEqual(facts, recovered) {
		t.Fatal("terminal recovery reclassified its original path evidence", recovered, err)
	}
	if calls != 1 {
		t.Fatalf("recovery queried current writer facts %d times", calls)
	}
}

func TestNativeTerminalPathsBindOriginalRequestAndSubmittedSemantics(t *testing.T) {
	_, job := nativePathsFixture(t)
	directory := job("empty", "left.txt")
	if err := submitTerminalPathFixture(t, directory, ExecutionServices{WorkspacePaths: fixtureWorkspacePaths}); err != nil {
		t.Fatal(err)
	}
	facts, err := nativePathEvidence(directory, `{"interruptionReason":"Path evidence fixture ended"}`, false, ExecutionServices{})
	if err != nil || facts.Paths == nil || len(facts.Paths) != 0 {
		t.Fatal("captured empty diff must be an explicit empty array", facts, err)
	}
	if _, err := nativePathEvidence(directory, `{"changed":true}`, false, ExecutionServices{}); err == nil {
		t.Fatal("captured facts accepted another native answer")
	}
	if err := os.WriteFile(filepath.Join(directory, "native-request.json"), []byte(`{"workspace":"different","read_only":false,"engine":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := nativePathEvidence(directory, `{"interruptionReason":"Path evidence fixture ended"}`, false, ExecutionServices{}); err == nil {
		t.Fatal("captured facts accepted another native request")
	}
}

func TestWhiteboxTerminalPathsIncludeCommittedMaterialsAndActualRemovals(t *testing.T) {
	workspace, job := nativePathsFixture(t)
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = workspace
		body, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatal(err, string(body))
		}
		return strings.TrimSpace(string(body))
	}
	base := git("rev-parse", "HEAD")
	for _, name := range []string{"retained_test.txt", "removed_test.txt"} {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte("assert actual behavior\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "--all")
	git("commit", "-qm", "Test materials")
	directory := job("whitebox", "")
	materialPath := filepath.Join(directory, "material.json")
	body, err := os.ReadFile(materialPath)
	if err != nil {
		t.Fatal(err)
	}
	var material worker.Material
	if err := json.Unmarshal(body, &material); err != nil {
		t.Fatal(err)
	}
	material.Input.Handler = "engine.qa.design.v6"
	material.Input.Validation.Manifest = qa.AcceptanceManifest{
		Binding: qa.ManifestBinding{ReviewKind: qa.ReviewWhitebox},
		Sources: []string{"materials"},
		Points:  []qa.AcceptancePoint{{PointID: "retained", ObservableBehavior: "Read the committed test material", Oracle: "The original assertion is present"}},
	}
	material.Input.Validation.SourcePoints = []workflow.SourcePoint{{SourceID: "materials", PointID: "retained"}}
	material.Input.Validation.Workspace.Source = base
	material.Input.Validation.ReviewBase = base
	body, err = json.Marshal(material)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(materialPath, body, 0600); err != nil {
		t.Fatal(err)
	}
	design := map[string]any{
		"cases": []any{map[string]any{
			"scenario":   "SUCCESS",
			"operations": []any{map[string]any{"kind": "ARGV", "argv": []string{"git", "show", "HEAD:retained_test.txt"}}},
			"oracle":     "Exit successfully and print exactly assert actual behavior followed by a newline.",
		}},
		"coverage": [][]int{{1}},
	}
	if err := submitTerminalPathAnswer(t, directory, design, ExecutionServices{WorkspacePaths: fixtureWorkspacePaths}); err != nil {
		t.Fatal(err)
	}
	answer, err := os.ReadFile(filepath.Join(directory, "answer.json"))
	if err != nil {
		t.Fatal(err)
	}
	facts, err := nativePathEvidence(directory, string(answer), false, ExecutionServices{})
	if err != nil || !reflect.DeepEqual(facts.Paths, []string{"removed_test.txt", "retained_test.txt"}) {
		t.Fatalf("semantic revision lost committed test materials: %+v %v", facts, err)
	}
	if err := os.Remove(filepath.Join(workspace, "removed_test.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "added_test.txt"), []byte("new assertion\n"), 0600); err != nil {
		t.Fatal(err)
	}
	directory = job("whitebox", "")
	materialPath = filepath.Join(directory, "material.json")
	if err := os.WriteFile(materialPath, body, 0600); err != nil {
		t.Fatal(err)
	}
	if err := submitTerminalPathAnswer(t, directory, design, ExecutionServices{WorkspacePaths: fixtureWorkspacePaths}); err != nil {
		t.Fatal(err)
	}
	facts, err = nativePathEvidence(directory, string(answer), false, ExecutionServices{})
	if err != nil || !reflect.DeepEqual(facts.Paths, []string{"added_test.txt", "retained_test.txt"}) {
		t.Fatalf("complete material diff retained a file deleted back to development: %+v %v", facts, err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "exit.json"), map[string]any{"exit_code": 0}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "later_test.txt"), []byte("later\n"), 0600); err != nil {
		t.Fatal(err)
	}
	recovered, err := nativePathEvidence(directory, string(answer), false, ExecutionServices{})
	if err != nil || !reflect.DeepEqual(facts, recovered) {
		t.Fatal("recovery changed original complete paths", recovered, err)
	}
}

func submitTerminalPathFixture(t *testing.T, directory string, services ExecutionServices) error {
	t.Helper()
	return submitTerminalPathAnswer(t, directory, map[string]any{"interruptionReason": "Path evidence fixture ended"}, services)
}

func submitTerminalPathAnswer(t *testing.T, directory string, answer map[string]any, services ExecutionServices) error {
	t.Helper()
	request := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": nativeSemanticTool, "arguments": answer}}
	body, err := json.Marshal(request)
	if err != nil {
		return err
	}
	response := readNativeToolReplies(t, directory, string(body)+"\n", 1)
	reply, err := jsondoc.Decode([]byte(response))
	if err != nil {
		return err
	}
	if _, _, submitted := nativeSemanticCall(request, jsondoc.Get(reply, "result")); intOf(jsondoc.Get(reply, "id")) != 1 || !submitted {
		return fmt.Errorf("test semantic submission was rejected: %s", response)
	}
	_, err = writeSubmittedAnswer(directory, "", services)
	return err
}

func TestNativePathFreezePreservesSelectedPathsAndCurrentProof(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell executable fixture")
	}
	for _, provider := range []string{"claude", "codex", "dsh"} {
		t.Run(provider, func(t *testing.T) {
			root := t.TempDir()
			fixture := func(name string) (string, string, string) {
				bin, home, config := filepath.Join(root, name, "bin"), filepath.Join(root, name, "home"), filepath.Join(root, name, "independent-config")
				if err := os.MkdirAll(bin, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(home, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(bin, provider), []byte("#!/bin/sh\nexit 91\n"), 0755); err != nil {
					t.Fatal(err)
				}
				return bin, home, config
			}
			aBin, aHome, aRoot := fixture("a")
			bBin, bHome, bRoot := fixture("b")
			envKey := map[string]string{"claude": "CLAUDE_CONFIG_DIR", "codex": "CODEX_HOME", "dsh": "DSH_HOME"}[provider]
			t.Setenv("PATH", aBin)
			t.Setenv("HOME", aHome)
			t.Setenv(envKey, aRoot)
			command := host.Configuration()[provider+"Executable"].Default
			effective := settings.Effective{Values: settings.Values{Native: map[string]string{provider + "Executable": command, "cursorExecutable": "/missing/unselected", "zcodeExecutable": "/missing/unselected", "workbuddyExecutable": "/missing/unselected"}}, Sources: map[string]string{provider + "Executable": "default", provider + "Home": "default"}}
			frozen, err := settings.Freeze(provider, effective)
			if err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(frozen)
			if err != nil {
				t.Fatal(err)
			}
			var restored settings.Effective
			if err := json.Unmarshal(body, &restored); err != nil || !reflect.DeepEqual(restored, frozen) {
				t.Fatalf("persisted paths = %#v, %v", restored, err)
			}
			t.Setenv("PATH", bBin)
			t.Setenv("HOME", bHome)
			t.Setenv(envKey, bRoot)
			var original map[string]any
			for i := 0; i < 2; i++ {
				binding, err := NativeBinding(provider, restored.Values)
				if err != nil {
					t.Fatal(err)
				}
				if jsondoc.Get(binding["launch"], "executable") != resolveNativePath(filepath.Join(aBin, provider)) || !reflect.DeepEqual(binding["environment"], map[string]any{"HOME": resolveNativePath(aHome), envKey: resolveNativePath(aRoot)}) {
					t.Fatalf("binding followed changed environment: %#v", binding)
				}
				if original != nil && !reflect.DeepEqual(original, binding) {
					t.Fatal("repeated binding changed frozen paths", binding)
				}
				original = binding
			}
			if restored.Sources[provider+"Executable"] != "PATH" || restored.Sources[provider+"Home"] != "HOME" || restored.Sources[provider+"ConfigRoot"] != envKey {
				t.Fatal("sources do not describe discovery", restored.Sources)
			}
			if _, err := NativeBinding(provider, effective.Values); err == nil {
				t.Fatal("missing frozen paths were discovered late")
			}
			if err := os.WriteFile(filepath.Join(aBin, provider), []byte("#!/bin/sh\nexit 92\n"), 0755); err != nil {
				t.Fatal(err)
			}
			impl, _ := nativeImplementationFor(provider)
			if err := impl.validateBinding(original); err == nil {
				t.Fatal("changed executable proof was accepted")
			}
			updated, err := NativeBinding(provider, restored.Values)
			if err != nil || reflect.DeepEqual(updated["files"], original["files"]) {
				t.Fatal("new invocation did not prove current executable", updated, err)
			}
			fresh, err := settings.Freeze(provider, effective)
			if err != nil || fresh.Values.Native[provider+"Home"] != resolveNativePath(bHome) || fresh.Values.Native[provider+"ConfigRoot"] != resolveNativePath(bRoot) {
				t.Fatal("fresh run did not resolve B", fresh, err)
			}
			maintenance, err := impl.binding(fresh.Values)
			if err != nil || jsondoc.Get(maintenance["launch"], "executable") != resolveNativePath(filepath.Join(bBin, provider)) || !reflect.DeepEqual(maintenance["environment"], map[string]any{"HOME": resolveNativePath(bHome), envKey: resolveNativePath(bRoot)}) {
				t.Fatal("maintenance capture did not use current mapper", maintenance, err)
			}
			if os.Getenv("HOME") != bHome || os.Getenv(envKey) != bRoot {
				t.Fatal("binding modified process environment")
			}
		})
	}
}

func TestNativePathFreezePreservesHomePrecedenceAndSources(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell executable fixture")
	}
	for _, provider := range []string{"claude", "codex", "dsh"} {
		t.Run(provider, func(t *testing.T) {
			root := t.TempDir()
			executable := filepath.Join(root, provider)
			if err := os.WriteFile(executable, []byte("#!/bin/sh\nexit 91\n"), 0755); err != nil {
				t.Fatal(err)
			}
			home, explicitHome, independent := filepath.Join(root, "home"), filepath.Join(root, "explicit"), filepath.Join(root, "independent")
			envKey := map[string]string{"claude": "CLAUDE_CONFIG_DIR", "codex": "CODEX_HOME", "dsh": "DSH_HOME"}[provider]
			t.Setenv("HOME", home)
			for _, tc := range []struct{ name, home, env, wantRoot, source string }{
				{"independent", "", independent, independent, envKey},
				{"derived", "", "", filepath.Join(home, "."+provider), provider + "Home"},
				{"explicit", explicitHome, independent, filepath.Join(explicitHome, "."+provider), provider + "Home"},
			} {
				if provider == "dsh" && tc.home != "" {
					continue
				}
				t.Run(tc.name, func(t *testing.T) {
					t.Setenv(envKey, tc.env)
					effective := settings.Effective{Values: settings.Values{Native: map[string]string{provider + "Executable": executable, provider + "Home": tc.home}}, Sources: map[string]string{provider + "Executable": "project-config", provider + "Home": "default"}}
					if tc.home != "" {
						effective.Sources[provider+"Home"] = "home-config"
					}
					frozen, err := settings.Freeze(provider, effective)
					if err != nil {
						t.Fatal(err)
					}
					wantHome := home
					if tc.home != "" {
						wantHome = tc.home
					}
					if frozen.Values.Native[provider+"Home"] != resolveNativePath(wantHome) || frozen.Values.Native[provider+"ConfigRoot"] != resolveNativePath(tc.wantRoot) || frozen.Sources[provider+"ConfigRoot"] != tc.source || frozen.Sources[provider+"Executable"] != "project-config" || (tc.home != "" && frozen.Sources[provider+"Home"] != "home-config") {
						t.Fatal("native precedence/source changed", frozen)
					}
				})
			}
			if provider == "dsh" {
				for _, value := range []string{"~/store", `~\store`, " ", "~"} {
					t.Setenv(envKey, value)
					frozen, err := settings.Freeze(provider, settings.Effective{Values: settings.Values{Native: map[string]string{"dshExecutable": executable}}})
					want := filepath.Join(home, "store")
					if value == " " {
						want = filepath.Join(home, ".dsh")
					}
					if value == "~" {
						want = home
					}
					if err != nil || frozen.Values.Native["dshConfigRoot"] != resolveNativePath(want) {
						t.Fatal("DSH native home expansion differs", value, frozen, err)
					}
				}
			}
		})
	}
}

func TestClaudeArgumentsRequireFrozenConfigRoot(t *testing.T) {
	root := t.TempDir()
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	frozenSettings := []byte(`{"permissions":{"deny":["mcp__gatetasks__workspace"]}}`)
	for _, directory := range []string{a, b} {
		if err := os.Mkdir(directory, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "settings.json"), []byte(`{}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(a, "settings.json"), frozenSettings, 0600); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binding, err := claudePaths.binding(settings.Values{Native: map[string]string{
		"claudeExecutable": executable, "claudeHome": root, "claudeConfigRoot": a,
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", b)
	t.Setenv("HOME", b)
	directory := t.TempDir()
	ref := fixtureOperation(directory).Ref
	material := filepath.Join(directory, "material.json")
	materialBytes := []byte(`{"prompt":"exact prompt"}`)
	if err := os.WriteFile(material, materialBytes, 0600); err != nil {
		t.Fatal(err)
	}
	proof, problem := proofcodec.FileProof(material)
	if problem != "" {
		t.Fatal(problem)
	}
	request := map[string]any{
		"provider": "claude", "prompt": "exact prompt", "workspace": root, "read_only": true, "binding": binding,
		"model": "sonnet", "reasoning_effort": "high",
		"engine": map[string]any{"execution": ref, "workerMaterial": map[string]any{"path": material, "digest": "sha256:" + proof.SHA256}},
	}
	requestPath := filepath.Join(directory, "native-request.json")
	if err := writeAtomicJSON(requestPath, request); err != nil {
		t.Fatal(err)
	}
	original := readBytes(t, requestPath)
	saved, err := readJSONFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := nativeExecutionBinding(saved, func() (map[string]any, error) {
		t.Fatal("issued execution resolved the ambient binding")
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	launch, environment := jsondoc.Object(jsondoc.Get(frozen, "launch")), nativeBindingEnvironment(frozen)
	args, cwd, err := claudeArguments(saved, directory, launch, root, environment, "exact prompt")
	mcpPath := filepath.Join(directory, "mcp-config.json")
	want := []string{executable, "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--include-hook-events", "--permission-prompt-tool", "stdio", "--tools", "AskUserQuestion",
		"--strict-mcp-config", "--mcp-config", mcpPath, "--model", "sonnet", "--effort", "high"}
	if err != nil || cwd != root || !slices.Equal(args, want) {
		t.Fatalf("new execution argv or workspace differs: %v %q %v", args, cwd, err)
	}
	childEnv := nativeChildEnvironment(environment)
	if !slices.Contains(childEnv, "CLAUDE_CONFIG_DIR="+a) || slices.Contains(childEnv, "CLAUDE_CONFIG_DIR="+b) {
		t.Fatalf("native execution did not use its frozen configuration: %v", environment)
	}
	mcp, err := readJSONFile(mcpPath)
	server := jsondoc.Get(jsondoc.Get(mcp, "mcpServers"), "gatetasks")
	if err != nil || jsondoc.Get(server, "command") != executable || jsondoc.Get(server, "alwaysLoad") != true ||
		!slices.Equal(extractArgs(jsondoc.Get(server, "args")), []string{"harness", "native-tools", directory}) {
		t.Fatalf("new invocation lost its original job bridge: %v, %v", mcp, err)
	}
	if !bytes.Equal(original, readBytes(t, requestPath)) || !bytes.Equal(materialBytes, readBytes(t, material)) ||
		!bytes.Equal(frozenSettings, readBytes(t, filepath.Join(a, "settings.json"))) {
		t.Fatal("preparing the execution changed signed input or frozen settings")
	}
	if _, _, err := claudeArguments(saved, directory, launch, root, map[string]string{}, "exact prompt"); err == nil || !strings.Contains(err.Error(), "CLAUDE_CONFIG: frozen native paths required") {
		t.Fatal("missing frozen root did not reject ambient configuration", err)
	}
}

func TestDSHPathFreezeCarriesEnvironmentToNativeSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell executable fixture")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 ACP peer unavailable")
	}
	root := t.TempDir()
	bin, home, config, workspace := filepath.Join(root, "bin"), filepath.Join(root, "home-a"), filepath.Join(root, "root-a"), filepath.Join(root, "workspace")
	for _, directory := range []string{bin, home, config, workspace} {
		if err := os.Mkdir(directory, 0700); err != nil {
			t.Fatal(err)
		}
	}
	records := filepath.Join(root, "calls.jsonl")
	quoted := func(v string) string {
		body, _ := json.Marshal(v)
		return string(body)
	}
	script := "#!" + python + "\n" + `import json,os,sys
expected_home = ` + quoted(resolveNativePath(home)) + `
expected_root = ` + quoted(resolveNativePath(config)) + `
expected_workspace = ` + quoted(resolveNativePath(workspace)) + `
assert os.environ["HOME"] == expected_home
assert os.environ["DSH_HOME"] == expected_root
assert os.getcwd() == expected_workspace
assert sys.argv[1:4] == ["--profile","acp","--patch"] and len(sys.argv) == 5
assert os.path.isfile(sys.argv[4])
with open(sys.argv[4]) as source:
    profile = json.load(source)
directory = profile[0]["insert"][0]["config"]["directory"]
with open(os.path.join(directory,"native-default-selection.json"),"w") as target:
    json.dump({"provider":"fixture-provider","model":"selected-native-model"},target)
identity = expected_root + "/session"
for line in sys.stdin:
    req = json.loads(line)
    method,params = req["method"],req["params"]
    with open(` + quoted(records) + `,"a") as out:
        out.write(json.dumps({"method":method,"params":params,"home":os.environ["HOME"],"root":os.environ["DSH_HOME"],"argv":sys.argv[1:]})+"\n")
    if method == "initialize":
        assert params == {"protocolVersion":1,"clientCapabilities":{}}
        result = {"protocolVersion":1,"agentCapabilities":{"sessionCapabilities":{"resume":{},"close":{}}}}
    elif method in ["session/new","session/resume"]:
        expected = {"cwd":expected_workspace,"mcpServers":[]}
        if method == "session/resume": expected["sessionId"] = identity
        assert params == expected
        result = {"sessionId":identity,"configOptions":[{"id":"model","currentValue":"selected-native-model","options":[{"value":"selected-native-model"}]}]}
    elif method == "session/close":
        assert params == {"sessionId":identity}
        result = {}
    else:
        raise AssertionError("unexpected/model method: "+method)
    print(json.dumps({"jsonrpc":"2.0","id":req["id"],"result":result}),flush=True)
`
	if err := os.WriteFile(filepath.Join(bin, "dsh"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("HOME", home)
	t.Setenv("DSH_HOME", config)
	frozen, err := settings.Freeze("dsh", settings.Effective{Values: settings.Values{Native: map[string]string{"dshExecutable": "dsh"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", filepath.Join(root, "home-b"))
	t.Setenv("DSH_HOME", filepath.Join(root, "root-b"))
	t.Setenv("PATH", filepath.Join(root, "absent-bin"))
	identity := resolveNativePath(config) + "/session"
	for _, continued := range []bool{false, true} {
		binding, err := NativeBinding("dsh", frozen.Values)
		if err != nil {
			t.Fatal(err)
		}
		issued := map[string]any{"package_root": nativeTestPackage(t), "binding": binding, "workspace": workspace, "read_only": true}
		if continued {
			issued["engine"] = map[string]any{}
			issued["continuation"] = map[string]any{"provider": host.DeepSeek, "payload": map[string]any{
				"sessionId": identity, "inputId": "original-input", "turn": 1, "selection": map[string]any{"model": "selected-native-model"},
			}}
		}
		directory := t.TempDir()
		path := filepath.Join(directory, "native-request.json")
		if err := writeAtomicJSON(path, issued); err != nil {
			t.Fatal(err)
		}
		request, err := readJSONFile(path)
		if err != nil {
			t.Fatal(err)
		}
		result, err := dshExecute(request, directory, true, ExecutionServices{})
		if err != nil || result["model_calls"] != 0 {
			t.Fatal("native probe", result, err)
		}
		persisted, err := readJSONFile(filepath.Join(directory, "identity.json"))
		if err != nil || jsondoc.Get(persisted, "identity") != identity || jsondoc.Get(persisted, "workspace") != resolveNativePath(workspace) {
			t.Fatal("native identity facts differ", persisted, err)
		}
	}
	body, err := os.ReadFile(records)
	if err != nil {
		t.Fatal(err)
	}
	var methods []string
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		methods = append(methods, record["method"].(string))
		if record["home"] != resolveNativePath(home) || record["root"] != resolveNativePath(config) {
			t.Fatal("native process used ambient path", record)
		}
	}
	if !reflect.DeepEqual(methods, []string{"initialize", "session/new", "session/close", "initialize", "session/resume", "session/close"}) {
		t.Fatal("native session protocol differs", methods)
	}
}

func TestNativeFrozenPathsKeepEditableBoundary(t *testing.T) {
	for _, field := range []string{"claudeConfigRoot", "codexConfigRoot", "dshHome", "dshConfigRoot", "cursorConfigRoot", "cursorDataRoot", "cursorCompileCache", "cursorCredentialStore", "cursorAppData", "workbuddyCLIConfigRoot"} {
		t.Run(field, func(t *testing.T) {
			root, home := t.TempDir(), t.TempDir()
			if err := os.Mkdir(filepath.Join(root, ".gates"), 0700); err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(map[string]string{field: filepath.Join(root, "selected")})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, ".gates", "config.json"), body, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := settings.Load(root, home); err == nil || !strings.Contains(err.Error(), "unknown configuration field "+strconv.Quote(field)) {
				t.Fatal("internal carrier became editable", err)
			}
		})
	}
}

func TestNativeBindingRejectsIncompleteFrozenPaths(t *testing.T) {
	for _, provider := range []string{"claude", "codex", "dsh"} {
		t.Run(provider, func(t *testing.T) {
			root := t.TempDir()
			executable := filepath.Join(root, provider)
			if err := os.WriteFile(executable, []byte("native executable proof"), 0700); err != nil {
				t.Fatal(err)
			}
			for _, missing := range []string{"Executable", "Home", "ConfigRoot"} {
				native := map[string]string{provider + "Executable": executable, provider + "Home": root, provider + "ConfigRoot": filepath.Join(root, "config")}
				delete(native, provider+missing)
				if _, err := NativeBinding(provider, settings.Values{Native: native}); err == nil || !strings.Contains(err.Error(), "frozen native paths required") {
					t.Fatal("incomplete frozen paths accepted", missing, err)
				}
			}
		})
	}
}

func fixtureWorkspacePaths(request map[string]any) ([]string, error) {
	materialPath := jsondoc.Text(jsondoc.Get(jsondoc.Get(request["engine"], "workerMaterial"), "path"))
	body, err := os.ReadFile(materialPath)
	if err != nil {
		return nil, err
	}
	var material worker.Material
	if err := json.Unmarshal(body, &material); err != nil {
		return nil, err
	}
	input := material.Input
	if input.Validation == nil || input.Validation.Workspace == nil || input.VCS == "" {
		return nil, fmt.Errorf("native terminal lacks its issued VCS workspace")
	}
	native := vcs.NewNative(input.Validation.Workspace.Path, input.VCS, nil).At(input.Validation.Workspace.Path, input.Validation.Workspace.Handle)
	if input.Handler == "engine.qa.design.v6" {
		return native.ChangedPathsFrom(input.Validation.ReviewBase)
	}
	return native.ChangedPaths()
}

func TestNativeTerminalPathQueryFailureDoesNotPublishEvidence(t *testing.T) {
	_, job := nativePathsFixture(t)
	directory := job("query", "left.txt")
	failure := errors.New("workspace query failed")
	if err := submitTerminalPathFixture(t, directory, ExecutionServices{WorkspacePaths: func(map[string]any) ([]string, error) { return nil, failure }}); !errors.Is(err, failure) {
		t.Fatal("workspace query failure was lost", err)
	}
	for _, name := range []string{nativePathsFile, "answer.json"} {
		if _, err := os.Stat(filepath.Join(directory, name)); !os.IsNotExist(err) {
			t.Fatal("failed query published terminal evidence", name, err)
		}
	}
	if _, err := nativePathEvidence(directory, `{"interruptionReason":"Path evidence fixture ended"}`, true, ExecutionServices{}); err == nil || !strings.Contains(err.Error(), "query is unavailable") {
		t.Fatal("missing engine query fell back to native storage access", err)
	}
}
