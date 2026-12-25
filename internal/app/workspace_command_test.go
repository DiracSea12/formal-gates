package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

func TestApprovedCommandsUseRegisteredWorkspaceEnvironment(t *testing.T) {
	root := t.TempDir()
	peer := filepath.Join(t.TempDir(), "原文 workspace-peer")
	if os.PathSeparator == '\\' {
		peer += ".exe"
	}
	build := exec.Command("go", "build", "-o", peer, filepath.Join("testdata", "workspace_command_peer.go"))
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build workspace peer: %v %s", err, output)
	}
	t.Setenv("FORMAL_GATES_WORKSPACE", filepath.Join(root, "ambient workspace"))
	command := `"` + peer + `"`
	state := &workflow.State{RunID: "run", NativeResources: map[string]workflow.NativeResource{}}
	app := &Application{stateDir: filepath.Join(root, "run")}
	for _, identity := range []string{"current", "other"} {
		workspace := filepath.Join(root, identity+" workspace")
		subdirectory := filepath.Join(workspace, "relative directory")
		if err := os.MkdirAll(subdirectory, 0755); err != nil {
			t.Fatal(err)
		}
		for path, content := range map[string]string{filepath.Join(workspace, "identity"): identity + " root\n", filepath.Join(subdirectory, "identity"): identity + " child\n"} {
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
		}
		state.NativeResources[identity] = workflow.NativeResource{ID: identity, Path: workspace, Owner: state.RunID, Status: "READY"}
	}
	caseRoots := map[string]string{}
	for _, identity := range []string{"current", "other"} {
		workspace := state.NativeResources[identity].Path
		for _, kind := range []string{"development", "qa-shell", "qa-argv"} {
			parameters := workflow.CheckParameters{WorkspaceID: identity, Check: plan.DevelopmentCheck{Command: command}}
			expectedArgv := []string{peer}
			expectedStdin := ""
			expectedCwd := workspace
			if kind != "development" {
				expectedArgv = commandfixture.Invocation(command)
				parameters.QA = &workflow.QACheckParameters{CaseID: "normal", Execution: qa.ExecutionBinding{ExpectedCaseIDs: []string{"invalid", "normal"}}, WorkspaceRoot: workspace, Directory: "relative directory", Operation: qa.Operation{Kind: qa.OperationShell, Command: command, Stdin: "stdin value\n"}}
				expectedStdin, expectedCwd = parameters.QA.Operation.Stdin, filepath.Join(workspace, parameters.QA.Directory)
				if kind == "qa-argv" {
					parameters.QA.Operation = qa.Operation{Kind: qa.OperationArgv, Argv: []string{peer, "argument identity", ""}, Stdin: expectedStdin}
					expectedArgv = parameters.QA.Operation.Argv
				}
			}
			request, err := app.checkRequest(state, workflow.HostActionIntent{PayloadDigest: "approved inputs"}, parameters)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(request.Argv, expectedArgv) || request.Stdin != expectedStdin || request.Cwd != expectedCwd {
				t.Fatal("approved argv, stdin or relative directory changed")
			}
			if parameters.QA != nil {
				environment := checkRequestDocument(t, request)["environment"].(map[string]any)
				base := filepath.Dir(environment["FORMAL_GATES_QA_WORK_DIR"].(string))
				if filepath.Dir(base) != filepath.Join(app.stateDir, qa.CaseScratch) {
					t.Fatal("case directories are not owned by the run", base)
				}
				if previous := caseRoots[identity]; previous != "" && previous != base {
					t.Fatal("case directory changed between operations", previous, base)
				}
				caseRoots[identity] = base
				for name, directory := range map[string]string{"FORMAL_GATES_QA_INPUT_DIR": "input", "FORMAL_GATES_QA_WORK_DIR": "work", "FORMAL_GATES_QA_OUTPUT_DIR": "output", "TMPDIR": "temp", "TMP": "temp", "TEMP": "temp"} {
					if environment[name] != filepath.Join(base, directory) {
						t.Fatal("case environment does not use the private directories owned by this run", name, environment[name])
					}
				}
			}
			fresh, err := app.checkRequest(state, workflow.HostActionIntent{PayloadDigest: "approved inputs"}, parameters)
			if err != nil || !reflect.DeepEqual(request, fresh) {
				t.Fatal("observation did not derive the same approved request")
			}
			invoke := func(binding string) string {
				argv := request.Argv
				child := exec.Command(argv[0], argv[1:]...)
				harness.ApplyNativeCommandLine(child)
				child.Dir = request.Cwd
				child.Stdin = strings.NewReader(request.Stdin)
				child.Env = append(os.Environ(), "FORMAL_GATES_WORKSPACE="+binding)
				out, err := child.CombinedOutput()
				if err != nil {
					t.Fatalf("approved child failed: %v %s", err, out)
				}
				return string(out)
			}
			expected := identity + " root\n" + identity + " child\n" + expectedStdin
			if kind == "qa-argv" {
				expected += "<>"
			}
			binding := checkRequestDocument(t, request)["environment"].(map[string]any)["FORMAL_GATES_WORKSPACE"].(string)
			if actual := invoke(binding); actual != expected {
				t.Fatalf("%s %s observed %q, want %q", identity, kind, actual, expected)
			}
			other := "other"
			if identity == other {
				other = "current"
			}
			if wrong := invoke(state.NativeResources[other].Path); wrong == expected {
				t.Fatal("different input workspace produced the same evidence")
			}
		}
	}
	if caseRoots["current"] == caseRoots["other"] {
		t.Fatal("the same case ID shared private state across workspace resources")
	}
	literal := commandfixture.Shell(`cd '/old approved workspace' && printf '%s' "unchanged"`, `Set-Location 'C:\old approved workspace'; [Console]::Write('unchanged')`)
	parameters := workflow.CheckParameters{WorkspaceID: "current", QA: &workflow.QACheckParameters{CaseID: "normal", Execution: qa.ExecutionBinding{ExpectedCaseIDs: []string{"normal"}}, WorkspaceRoot: state.NativeResources["current"].Path, Operation: qa.Operation{Kind: qa.OperationShell, Command: literal}}}
	request, err := app.checkRequest(state, workflow.HostActionIntent{}, parameters)
	if err != nil || !reflect.DeepEqual(request.Argv, commandfixture.Invocation(literal)) {
		t.Fatal("original fixed-path shell was silently rewritten")
	}
}
