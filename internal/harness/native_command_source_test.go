package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	commandfixture "formal-gates/internal/engine/testkit/command"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
	"formal-gates/internal/jsondoc"
)

func TestControllerCommandRequiresCurrentImplementationDuty(t *testing.T) {
	launcher, log := lendTestSandbox(t)
	directory, _ := confinedToolFixture(t, host.Codex, launcher)
	services := semanticAdmissionHost(t, "design-turn")
	services.RecordToolWrite = func(string, map[string]any, map[string]any) error {
		t.Fatal("workspace write access granted a command to a design worker")
		return nil
	}
	tools, request, err := openNativeWorkspaceTools(directory, services)
	if err != nil {
		t.Fatal(err)
	}
	input := nativeSchemaRoleInputs()[string(qa.ReviewWhitebox)+"-design-affected"]
	input.Pending.ActionID = tools.action
	material := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "path"))
	if err := writeAtomicJSON(material, worker.Material{Input: input}); err != nil {
		t.Fatal(err)
	}
	tools.callID = "design-call"
	if _, err := tools.invokeNativeCommand(t.Context(), true, json.RawMessage(`{"command":"check"}`)); err == nil || len(launcherInvocations(t, log)) != 0 {
		t.Fatal("a design worker entered an implementation command", err)
	}
}

func TestCodexDynamicCommandEntersTheIssuedWorkerCall(t *testing.T) {
	directory := t.TempDir()
	const original = `{"kind":"foreground","exitCode":7,"stdout":{"text":"original"}}`
	var released bool
	tools := &nativeWorkspaceTools{
		controllerCommands: true, directory: directory,
		evidence: filepath.Join(directory, "tool-facts.jsonl"),
		access: worker.WorkspaceAccess{
			Release: func() { released = true },
			NativeCommand: func(call, command string) (func() (json.RawMessage, error), error) {
				if call != "original-native-call" || command != "original shell text" {
					t.Fatalf("source did not receive the exact native invocation: %s %q", call, command)
				}
				return func() (json.RawMessage, error) {
					if !released {
						t.Fatal("waiting for the source held the workspace window")
					}
					return json.RawMessage(original), nil
				}, nil
			},
		},
	}
	params := map[string]any{"threadId": "issued-worker", "turnId": "foreign-turn", "callId": "original-native-call", "tool": nativeCommandTool,
		"arguments": map[string]any{"command": "original shell text"}}
	if _, err := codexWorkspaceReply(t.Context(), tools, params, "issued-worker", "issued-turn"); err == nil || released {
		t.Fatalf("an unrelated turn reached the workspace: %v", err)
	}
	params["turnId"] = ""
	unboundTools := &nativeWorkspaceTools{controllerCommands: true, directory: directory, evidence: tools.evidence}
	unbound, err := codexWorkspaceReply(t.Context(), unboundTools, params, "issued-worker", "")
	if err != nil {
		t.Fatal(err)
	}
	unboundResult := jsondoc.Get(unbound.payload, "result")
	unboundContent := jsondoc.List(jsondoc.Get(unboundResult, "contentItems"))
	if jsondoc.Get(unboundResult, "success") != false || len(unboundContent) != 1 ||
		!strings.Contains(jsondoc.Text(jsondoc.Get(unboundContent[0], "text")), "requires the original native worker call") {
		t.Fatalf("a missing original turn did not reject the Codex command: %v %v", unbound, err)
	}
	params["turnId"] = "issued-turn"
	result, err := codexWorkspaceReply(t.Context(), tools, params, "issued-worker", "issued-turn")
	if err != nil || jsondoc.Get(jsondoc.Get(result.payload, "result"), "success") != true {
		t.Fatalf("the exact native call did not return its source result: %v", err)
	}
	content := jsondoc.List(jsondoc.Get(jsondoc.Get(result.payload, "result"), "contentItems"))
	if len(content) != 1 || jsondoc.Get(content[0], "text") != original {
		t.Fatalf("the host callback changed the original source result: %+v", content)
	}
}

// signTestHandoff signs a runner request's command handoff the way the
// program carries it in binding.execution_grant.
func signTestHandoff(request map[string]any, handoff map[string]any) {
	binding, _ := request["binding"].(map[string]any)
	if binding == nil {
		binding = map[string]any{}
		request["binding"] = binding
	}
	binding["execution_grant"] = map[string]any{"method": "handoff", "handoff": handoff,
		"controller": map[string]any{"write": "all", "read": "all", "network": "on", "escalation": "deny"}}
}

func TestDSHDelegatedCommandRequiresItsOriginalInboxClaim(t *testing.T) {
	directory, workspace := nativeToolFixtureFor(t, definition.HandlerDevelopmentBatch)
	requestPath := filepath.Join(directory, "native-request.json")
	value, err := readJSONFile(requestPath)
	if err != nil {
		t.Fatal(err)
	}
	request := jsondoc.Object(value)
	request["provider"] = "dsh"
	signTestHandoff(request, map[string]any{"provider": "codex", "parent": "original-controller"})
	if err := writeAtomicJSON(requestPath, request); err != nil {
		t.Fatal(err)
	}
	const call, command = "original-call", "echo original"
	issued := 0
	services := ExecutionServices{AdmitWorkspace: func(job string, input map[string]any) (worker.WorkspaceAccess, error) {
		if job != directory || input["workspace"] != workspace {
			t.Fatal("controlled command lost its issued workspace")
		}
		access, err := nativeToolAdmission(job, input)
		access.NativeCommand = func(id, shell string) (func() (json.RawMessage, error), error) {
			if id != call || shell != command {
				return nil, fmt.Errorf("different call: %s %q", id, shell)
			}
			issued++
			return func() (json.RawMessage, error) {
				return json.RawMessage(`{"exitCode":7,"stdout":"original controller result"}`), nil
			}, nil
		}
		return access, err
	}}
	arguments := map[string]any{"command": command}
	metadata := map[string]any{"formal-gates/native-call": call}
	try := func(expected string) {
		t.Helper()
		if reply := callManagedNativeMCP(t, directory, nativeCommandTool, arguments, metadata, services); !strings.Contains(reply, expected) {
			t.Fatalf("expected %q in original MCP response, got %s", expected, reply)
		}
	}
	try("requires the original native worker call")
	turn := map[string]any{"sessionId": "original-session", "inputId": "original-input", "turn": 1}
	source := map[string]any{"sessionId": turn["sessionId"], "inputId": turn["inputId"], "turn": turn["turn"], "content": "original prompt"}
	if err := writeAtomicJSON(filepath.Join(directory, "native-source.json"), source); err != nil {
		t.Fatal(err)
	}
	try("differs from its original inbox claim")
	metadata[nativeToolTurnMetadata] = turn
	delete(metadata, "formal-gates/native-call")
	try("requires the original native worker call")
	metadata["formal-gates/native-call"] = call
	try("original controller result")
	if issued != 1 {
		t.Fatalf("source issued %d commands; want one", issued)
	}
}

func commandSourceExecutable(t *testing.T, target, source string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "main.go")
	if err := os.WriteFile(file, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		target += ".exe"
	}
	if output, err := exec.Command("go", "build", "-o", target, file).CombinedOutput(); err != nil {
		t.Fatalf("build command fixture: %v %s", err, output)
	}
	return target
}

func commandSourcePrintf(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		return "/usr/bin/printf"
	}
	return commandSourceExecutable(t, filepath.Join(t.TempDir(), "printf"), `package main
import (
 "fmt"
 "io"
 "os"
)
func main() {
 if len(os.Args) < 2 || os.Args[1] != "%s" {
  os.Exit(2)
 }
 for _, argument := range os.Args[2:] {
  fmt.Print(argument)
 }
 if _, err := io.Copy(os.Stdout, os.Stdin); err != nil {
  panic(err)
 }
}`)
}

func TestNativeQAAuthorsCallsAndRetainsRequirementFragments(t *testing.T) {
	printf := commandSourcePrintf(t)
	for _, entrypoint := range []string{"design", "commands", "revision"} {
		t.Run(entrypoint, func(t *testing.T) {
			directory, workspace := nativeToolFixture(t)
			command, argument, stdin := commandfixture.Shell("printf '<片段>\\n'; cat", "[Console]::Write('<片段>'+[char]10); [Console]::Write([Console]::In.ReadToEnd())"), " 中文 'two words' ", " first🙂\r\nsecond尾"
			original := "命令🙂 [" + command + "] end\r\n参数 [" + argument + "] tail\r\n输入 [" + stdin + "] end\r\n程序 [" + printf + "]\r\n格式 [%s]"
			input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, RunID: "issued-run", Handler: "engine.qa.design.v6", Provider: "dsh", Pending: workflow.PendingAction{ActionID: "issued-action", AttemptID: "original-attempt"}, Validation: &workflow.ValidationInput{Manifest: qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: qa.ReviewBlackbox}}}}
			input.RequirementDocument.Path, input.RequirementDocument.Content = "requirements.md", original
			if entrypoint == "commands" {
				input.Handler, input.Validation.CommandCases = "engine.qa.execution.v4", []string{"approved-case"}
				input.Validation.Manifest.Cases = []qa.AcceptanceCase{{CaseID: "approved-case"}}
			} else if entrypoint == "revision" {
				input.Validation.Manifest.Cases = []qa.AcceptanceCase{{CaseID: "approved-case", Scenario: "SUCCESS", Oracle: "approved output", Operations: []qa.Operation{{Kind: qa.OperationShell, Command: "other invocation"}}}}
				input.Validation.AffectedCases = []string{"approved-case"}
			}
			materialPath := filepath.Join(directory, "material.json")
			if err := writeAtomicJSON(materialPath, worker.Material{Input: input}); err != nil {
				t.Fatal(err)
			}
			request := map[string]any{"provider": "dsh", "workspace": workspace, "read_only": false, "engine": map[string]any{"workerMaterial": map[string]any{"path": materialPath, "actionId": input.Pending.ActionID}}}
			if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			read, failed := workspaceMCP(t, directory, map[string]any{"action": "requirement"})
			if failed {
				t.Fatal(read)
			}
			number := intOf(read["read"])
			columns := func(line, first, last int) any {
				return map[string]any{"read": number, "from": line, "to": line, "fromColumn": first, "toColumn": last}
			}
			argumentFirst := utf8.RuneCountInString("参数 [") + 1
			argumentMiddle := argumentFirst + utf8.RuneCountInString(argument)/2
			argumentParts := map[string]any{"parts": []any{columns(2, argumentFirst, argumentMiddle-1), columns(2, argumentMiddle, argumentFirst+utf8.RuneCountInString(argument)-1)}}
			operations := []any{
				map[string]any{"kind": "SHELL", "command": command, "stdin": map[string]any{"read": number, "from": 3, "to": 4, "fromColumn": utf8.RuneCountInString("输入 [") + 1, "toColumn": utf8.RuneCountInString("second尾")}},
				map[string]any{"kind": "ARGV", "argv": []string{printf, "%s", "", argument}},
			}
			value := map[string]any{"cases": []any{map[string]any{"scenario": "SUCCESS", "publicEntry": "public command", "preconditions": "built command", "steps": "run the approved calls", "oracle": "approved output", "operations": operations}}, "sharedSteps": []any{map[string]any{"procedure": "original preparation", "artifacts": []any{argumentParts}, "operations": operations}}, "coverage": []any{}}
			if entrypoint == "commands" {
				value = map[string]any{"commands": []any{map[string]any{"case": 1, "operations": operations}}}
			} else if entrypoint == "revision" {
				value = map[string]any{"cases": []any{map[string]any{"case": 1, "operations": operations}}}
			}
			if result := nativeSchemaSemanticRequest(t, directory, value); jsondoc.Get(result, "isError") != false {
				t.Fatalf("issued QA semantic submission failed: %v", result)
			}
			facts, err := nativeToolFacts(directory, readNativeRequest)
			if err != nil || number != 1 || facts[number-1].Kind != "requirement" || len(facts[number-1].Paths) != 0 || string(facts[number-1].Content) != original {
				t.Fatal("original published source identity or bytes changed", number, err)
			}
			answer, err := submittedSemantics(directory, ExecutionServices{})
			if err != nil {
				t.Fatal(err)
			}
			event, err := worker.DecodeResultWithFacts(input, "result", answer, "original-output", nil, workerLocationFacts(facts))
			if err != nil {
				t.Fatal(err)
			}
			var actual []qa.Operation
			if entrypoint == "commands" {
				actual = event.Result.Validation.QACommands[0].Operations
			} else {
				actual = event.Result.Validation.Manifest.Cases[0].Operations
				if entrypoint == "design" && event.Result.Validation.Manifest.SharedSteps[0].Artifacts[0] != argument {
					t.Fatal("shared original fragments changed")
				}
			}
			want := []qa.Operation{{Kind: qa.OperationShell, Command: command, Stdin: stdin}, {Kind: qa.OperationArgv, Argv: []string{printf, "%s", "", argument}}}
			if !reflect.DeepEqual(actual, want) {
				t.Fatal("original fragments or empty argv changed", actual)
			}
			for _, operation := range actual {
				argv, expected := operation.Argv, argument
				if operation.Kind == qa.OperationShell {
					argv, expected = commandfixture.Invocation(operation.Command), "<片段>\n"+stdin
				}
				cmd := exec.Command(argv[0], argv[1:]...)
				ApplyNativeCommandLine(cmd)
				cmd.Dir, cmd.Stdin = workspace, strings.NewReader(operation.Stdin)
				output, err := cmd.CombinedOutput()
				if err != nil || string(output) != expected {
					t.Fatalf("actual fragment invocation: %q %v", output, err)
				}
			}
			resumed, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
			if err != nil {
				t.Fatal(err)
			}
			replayed, err := worker.DecodeResultWithFacts(input, "result", answer, "original-output", nil, workerLocationFacts(resumed.facts))
			if err != nil || !reflect.DeepEqual(event, replayed) {
				t.Fatal("restart changed original fragment assembly", err)
			}
			if _, failed := workspaceMCP(t, directory, map[string]any{"action": "replace", "read": number, "from": 1, "to": 1, "content": "changed"}); !failed {
				t.Fatal("semantic fragment source acquired physical mutation")
			}
			if _, err := worker.LocationPaths("locations", []worker.Location{{Read: number}}, workerLocationFacts(facts), input.RequirementDocument); err == nil {
				t.Fatal("semantic fragment source acquired physical location identity")
			}
			t.Logf("%s: authored calls, original stdin/artifact fragments and restart verified (read=%d)", entrypoint, number)
		})
	}
}

func TestNativeQAAuthorsCallsAndRetainsRequirementPayloads(t *testing.T) {
	printf := commandSourcePrintf(t)
	for _, entrypoint := range []string{"design", "commands", "revision"} {
		t.Run(entrypoint, func(t *testing.T) {
			directory, workspace := nativeToolFixture(t)
			command := commandfixture.Shell("printf '<原命令 \"quoted\">\\n'; cat", "[Console]::Write('<原命令 '+[char]34+'quoted'+[char]34+'>'+[char]10); [Console]::Write([Console]::In.ReadToEnd())") + "\n"
			stdin := " 中文 \"input\"\r\n\r\n"
			argument := " two words \"quoted\"\r\n"
			original := "Confirmed values:\n" + command + stdin + argument + printf
			input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, RunID: "issued-run", Handler: "engine.qa.design.v6", Provider: "dsh", Pending: workflow.PendingAction{ActionID: "issued-action", AttemptID: "original-attempt"}, Validation: &workflow.ValidationInput{Manifest: qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: qa.ReviewBlackbox}}}}
			input.RequirementDocument.Path = "requirements.md"
			input.RequirementDocument.Content = original
			input.RequirementDocument.ContentDigest = "confirmed-original"
			if entrypoint == "commands" {
				input.Handler = "engine.qa.execution.v4"
				input.Validation.CommandCases = []string{"approved-case"}
				input.Validation.Manifest.Cases = []qa.AcceptanceCase{{CaseID: "approved-case"}}
			} else if entrypoint == "revision" {
				input.Validation.Manifest.Cases = []qa.AcceptanceCase{{CaseID: "approved-case", Scenario: "SUCCESS", Oracle: "approved output", Operations: []qa.Operation{{Kind: qa.OperationShell, Command: "other invocation"}}}}
				input.Validation.AffectedCases = []string{"approved-case"}
			}
			materialPath := filepath.Join(directory, "material.json")
			if err := writeAtomicJSON(materialPath, worker.Material{Input: input}); err != nil {
				t.Fatal(err)
			}
			request := map[string]any{"provider": "dsh", "workspace": workspace, "read_only": false, "engine": map[string]any{"workerMaterial": map[string]any{"path": materialPath, "actionId": input.Pending.ActionID}}}
			if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(workspace, "requirements.md"), []byte("unconfirmed mutable bytes"), 0600); err != nil {
				t.Fatal(err)
			}
			call := func(name string, arguments any) map[string]any {
				t.Helper()
				wire, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": arguments}})
				if err != nil {
					t.Fatal(err)
				}
				var out, errout bytes.Buffer
				if code := NativeTools(directory, bytes.NewReader(wire), &out, &errout, ExecutionServices{AdmitWorkspace: nativeToolAdmission}); code != 0 {
					t.Fatalf("original MCP: %d %s", code, &errout)
				}
				reply, err := jsondoc.Decode(out.Bytes())
				if err != nil || jsondoc.Get(jsondoc.Get(reply, "result"), "isError") != false {
					t.Fatalf("original tool rejected: %s %v", &out, err)
				}
				content := jsondoc.List(jsondoc.Get(jsondoc.Get(reply, "result"), "content"))
				value, err := jsondoc.Decode([]byte(jsondoc.Text(jsondoc.Get(content[0], "text"))))
				if err != nil {
					t.Fatal(err)
				}
				return jsondoc.Object(value)
			}
			read := call(nativeWorkspaceTool, map[string]any{"action": "requirement", "from": 2, "to": 4})
			number := intOf(read["read"])
			if number < 1 {
				t.Fatalf("bound original requirement bytes have no selectable source: %v", read)
			}
			if intOf(read["from"]) != 2 || intOf(read["to"]) != 4 || read["contentDigest"] != "confirmed-original" {
				t.Fatal("requirement source changed its original line coordinates or identity", read)
			}
			repeated := call(nativeWorkspaceTool, map[string]any{"action": "requirement", "from": 6, "to": 6})
			if intOf(repeated["read"]) != number {
				t.Fatal("another page of the requirement lost its original source position")
			}
			selectLines := func(from, to int) any { return map[string]any{"read": number, "from": from, "to": to} }
			operations := []any{map[string]any{"kind": "SHELL", "command": command, "stdin": selectLines(3, 4)}, map[string]any{"kind": "ARGV", "argv": []string{printf, "%s", argument}}}
			value := map[string]any{"cases": []any{map[string]any{"scenario": "SUCCESS", "publicEntry": "public command", "preconditions": "built command", "steps": "run the approved calls", "oracle": "approved output", "operations": operations}}, "sharedSteps": []any{map[string]any{"procedure": "original preparation", "artifacts": []any{selectLines(5, 5)}, "operations": operations}}, "coverage": []any{}}
			if entrypoint == "commands" {
				value = map[string]any{"commands": []any{map[string]any{"case": 1, "operations": operations}}}
			} else if entrypoint == "revision" {
				value = map[string]any{"cases": []any{map[string]any{"case": 1, "operations": operations}}}
			}
			call(nativeSemanticTool, value)
			facts, err := nativeToolFacts(directory, readNativeRequest)
			if err != nil {
				t.Fatal("original published requirement evidence rejected", err)
			}
			if err := verifyEditCheckFacts(facts); err != nil {
				t.Fatal("original published requirement evidence rejected", err)
			}
			fact := facts[number-1]
			if fact.Kind != "requirement" || len(fact.Paths) != 0 || string(fact.Content) != original {
				t.Fatal("requirement source acquired physical file identity or lost original bytes", fact)
			}
			answer, err := submittedSemantics(directory, ExecutionServices{})
			if err != nil {
				t.Fatal(err)
			}
			event, err := worker.DecodeResultWithFacts(input, "result", answer, "original-output", nil, workerLocationFacts(facts))
			if err != nil {
				t.Fatal(err)
			}
			var actual []qa.Operation
			if entrypoint == "commands" {
				actual = event.Result.Validation.QACommands[0].Operations
			} else {
				actual = event.Result.Validation.Manifest.Cases[0].Operations
				if entrypoint == "design" && event.Result.Validation.Manifest.SharedSteps[0].Artifacts[0] != argument {
					t.Fatal("original artifact bytes changed")
				}
			}
			want := []qa.Operation{{Kind: qa.OperationShell, Command: command, Stdin: stdin}, {Kind: qa.OperationArgv, Argv: []string{printf, "%s", argument}}}
			if !reflect.DeepEqual(actual, want) {
				t.Fatal("original operation values changed", actual)
			}
			for _, operation := range actual {
				argv := operation.Argv
				wantOutput := argument
				if operation.Kind == qa.OperationShell {
					argv = commandfixture.Invocation(operation.Command)
					wantOutput = "<原命令 \"quoted\">\n" + stdin
				}
				cmd := exec.Command(argv[0], argv[1:]...)
				ApplyNativeCommandLine(cmd)
				cmd.Dir, cmd.Stdin = workspace, strings.NewReader(operation.Stdin)
				output, err := cmd.CombinedOutput()
				if err != nil || string(output) != wantOutput {
					t.Fatalf("selected original invocation output: %q %v", output, err)
				}
			}
			resumed, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
			if err != nil {
				t.Fatal(err)
			}
			replayed, err := worker.DecodeResultWithFacts(input, "result", answer, "original-output", nil, workerLocationFacts(resumed.facts))
			if err != nil || !reflect.DeepEqual(event, replayed) {
				t.Fatal("native restart changed original value assembly", err)
			}
			for _, args := range []string{fmt.Sprintf(`{"action":"replace","read":%d,"from":1,"to":1,"content":"changed"}`, number), fmt.Sprintf(`{"action":"executable","read":%d,"executable":true}`, number)} {
				if _, err := resumed.invoke(nativeWorkspaceTool, json.RawMessage(args)); err == nil {
					t.Fatal("bound requirement source admitted physical mutation")
				}
			}
			if _, err := worker.LocationPaths("locations", []worker.Location{{Read: number}}, workerLocationFacts(facts), input.RequirementDocument); err == nil {
				t.Fatal("bound requirement source acquired physical location capability")
			}
			if body, err := os.ReadFile(filepath.Join(workspace, "requirements.md")); err != nil || string(body) != "unconfirmed mutable bytes" {
				t.Fatal("bound requirement selection changed workspace content", err)
			}
			t.Logf("%s: authored calls, original stdin/artifact bytes, actual output and native restart verified (read=%d)", entrypoint, number)
		})
	}
}

func nativeProjectCallFixture(t *testing.T, input workflow.WorkerInput, semantic func(int, string) any) (workflow.Event, string, string) {
	t.Helper()
	directory, workspace := nativeToolFixture(t)
	command := "./checks/project-check --label \"原命令 two words\" ''\nprintf 'next-line\\n'\n"
	if err := os.Mkdir(filepath.Join(workspace, "checks"), 0755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		commandSourceExecutable(t, filepath.Join(workspace, "checks", "project-check"), `package main
import (
 "fmt"
 "os"
)
func main() {
 for _, argument := range os.Args[1:] {
  fmt.Printf("<%s>\n", argument)
 }
}
`)
		command = `checks\project-check.exe --label "原命令 two words" "" & powershell -NoProfile -NonInteractive -Command "[Console]::Write('next-line'+[char]10)"` + "\n"
	} else if err := os.WriteFile(filepath.Join(workspace, "checks", "project-check"), []byte("#!/bin/sh\nprintf '<%s>\\n' \"$@\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	// Verification calls bind this script through an explicit interpreter.
	interpreter := "sh -c "
	if runtime.GOOS == "windows" {
		interpreter = "cmd.exe /D /S /C "
	}
	command = interpreter + "'" + strings.ReplaceAll(command, "'", "'\\''") + "'"
	if err := os.WriteFile(filepath.Join(workspace, "README.md"), []byte("Project checks:\n"+command), 0600); err != nil {
		t.Fatal(err)
	}
	material := worker.Material{Input: input, ReadOnly: true}
	materialPath := filepath.Join(directory, "material.json")
	if err := writeAtomicJSON(materialPath, material); err != nil {
		t.Fatal(err)
	}
	request := map[string]any{"provider": "dsh", "workspace": workspace, "read_only": true, "engine": map[string]any{"workerMaterial": map[string]any{"path": materialPath, "actionId": input.Pending.ActionID, "attemptId": input.Pending.AttemptID}}}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	metadata := openDSHTurn(t, directory, "original-session")
	call := func(name string, arguments any) map[string]any {
		t.Helper()
		wire, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": arguments, "_meta": metadata}})
		if err != nil {
			t.Fatal(err)
		}
		var out, errout bytes.Buffer
		if code := NativeTools(directory, bytes.NewReader(wire), &out, &errout, ExecutionServices{AdmitWorkspace: nativeToolAdmission}); code != 0 {
			t.Fatalf("original MCP: %d %s", code, &errout)
		}
		reply, err := jsondoc.Decode(out.Bytes())
		if err != nil || jsondoc.Get(jsondoc.Get(reply, "result"), "isError") != false {
			t.Fatalf("original tool rejected: %s %v", &out, err)
		}
		content := jsondoc.List(jsondoc.Get(jsondoc.Get(reply, "result"), "content"))
		value, err := jsondoc.Decode([]byte(jsondoc.Text(jsondoc.Get(content[0], "text"))))
		if err != nil {
			t.Fatal(err)
		}
		return jsondoc.Object(value)
	}
	listing := call(nativeWorkspaceTool, map[string]any{"action": "list"})
	entry := 0
	for _, value := range jsondoc.List(listing["entries"]) {
		if jsondoc.Get(value, "name") == "README.md" {
			entry = intOf(jsondoc.Get(value, "entry"))
		}
	}
	if entry == 0 {
		t.Fatal("original project README not published")
	}
	read := call(nativeWorkspaceTool, map[string]any{"action": "read", "listing": intOf(listing["listing"]), "entry": entry})
	number := intOf(read["read"])
	value := semantic(number, command)
	call(nativeSemanticTool, value)
	completeDSHTurn(t, directory, "original-session")
	source, err := observeNative(directory, "original-session", ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := NativeWorkerResultEvidence("dsh", directory, source, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResultWithFacts(input, "result", evidence.Answer, evidence.Digest, nil, evidence.LocationFacts)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := observeNative(directory, "original-session", ExecutionServices{})
	if err != nil || !reflect.DeepEqual(source, recovered) {
		t.Fatal("native recovery changed source", err)
	}
	stored, _ := json.Marshal(evidence.LocationFacts)
	var facts []worker.LocationFact
	if err := json.Unmarshal(stored, &facts); err != nil {
		t.Fatal(err)
	}
	replayed, err := worker.DecodeResultWithFacts(input, "result", evidence.Answer, evidence.Digest, nil, facts)
	if err != nil || !reflect.DeepEqual(event, replayed) {
		t.Fatal("source-bound replay changed command", err)
	}
	if err := os.WriteFile(filepath.Join(directory, worker.ToolCallsFile), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := NativeWorkerResultEvidence("dsh", directory, source, ExecutionServices{}); err == nil {
		t.Fatal("lost original read/tool evidence admitted")
	}
	return event, workspace, command
}

func TestNativeDeveloperPreparesDeclaredProjectCheckCalls(t *testing.T) {
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.readiness.plan.v6", Provider: "dsh", Pending: workflow.PendingAction{ActionID: "original-action", AttemptID: "original-attempt"}, Review: &workflow.WorkerReviewInput{Action: review.StartReadiness, RequirementRevision: "confirmed"}}
	event, workspace, command := nativeProjectCallFixture(t, input, func(number int, command string) any {
		checks := []any{}
		for _, purpose := range []string{developmentplan.CheckEdit, developmentplan.CheckFullBuild, developmentplan.CheckFullTests} {
			checks = append(checks, map[string]any{"goal": "Verify the declared project check", "purpose": purpose})
		}
		batch := map[string]any{"executionRequirements": []string{"WORKSPACE", "NATIVE_COMMAND"}, "subtasks": []any{map[string]any{"description": "Deliver the public command"}}, "deliverable": "Public command", "publicEntry": "Project command", "artifacts": []any{map[string]any{"read": number}}, "interfaces": "Public arguments", "stateBoundary": "Project source", "risk": "Keep existing behavior", "dod": []any{map[string]any{"description": "Public behavior matches the oracle"}}, "checks": checks, "rollback": "Restore project source", "recovery": "Continue the original task", "handoff": "Original command checks are available", "contextCost": "One capability"}
		return map[string]any{"findings": []any{}, "granularityReview": map[string]any{"reason": "One independent capability", "verificationTier": "FINAL", "batches": []any{batch}}}
	})
	plan := event.Result.Review.GranularityReview
	if err := developmentplan.ValidateGranularity(plan); err != nil {
		t.Fatal(err)
	}
	for _, check := range plan.Batches[0].Checks {
		if check.Command != "" || check.Goal == "" {
			t.Fatal("reviewer authored a call or lost its declared goal")
		}
	}
	input.Handler, input.Review = "engine.development.batch.v6", nil
	input.Validation = &workflow.ValidationInput{Development: &workflow.DevelopmentInput{Batch: plan.Batches[0]}}
	raw, err := json.Marshal(map[string]any{"summary": "Prepared the declared project calls", "remainingWork": "Implement the confirmed command", "commands": []string{command, command, command}})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := worker.DecodeResultWithFacts(input, "prepared", raw, "prepared-output", []string{}, nil)
	if err != nil || prepared.Result.Validation.Status != "CONTINUE" {
		t.Fatal("developer could not prepare the declared calls without implementation completion", err)
	}
	checks, err := developmentplan.BindDevelopmentChecks(plan.Batches[0], prepared.Result.Validation.Development.Commands)
	if err != nil || checks[0].Command != command || checks[0].Goal != "" || checks[0].Purpose != developmentplan.CheckEdit {
		t.Fatal("accepted preparation lost the declared EDIT invocation", err)
	}
	operation, err := qa.CommandOperation(checks[0].Command)
	if err != nil {
		t.Fatal(err)
	}
	argv, err := operation.Invocation()
	if err != nil {
		t.Fatal(err)
	}
	actual := exec.Command(argv[0], argv[1:]...)
	ApplyNativeCommandLine(actual)
	actual.Dir = workspace
	out, err := actual.CombinedOutput()
	if err != nil || string(out) != "<--label>\n<原命令 two words>\n<>\nnext-line\n" {
		t.Fatalf("original approved invocation: %q %v", out, err)
	}
}

func TestNativeQAAuthorsProjectInvocations(t *testing.T) {
	for _, kind := range []string{"design", "commands"} {
		t.Run(kind, func(t *testing.T) {
			input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, RunID: "issued-run", Handler: "engine.qa.design.v6", Provider: "dsh", Pending: workflow.PendingAction{ActionID: "original-action", AttemptID: "original-attempt"}, Validation: &workflow.ValidationInput{Binding: workflow.WorkBinding{RequirementRevision: "confirmed", Generation: 7}, Manifest: qa.AcceptanceManifest{Binding: qa.ManifestBinding{SourceBinding: qa.SourceBinding{RunID: "issued-run", RequirementRevision: "confirmed", SolutionRevision: "solution"}, ReviewKind: qa.ReviewBlackbox}, Sources: []string{"source"}, Points: []qa.AcceptancePoint{{PointID: "point", ObservableBehavior: "the documented behavior", Oracle: "the documented output"}}}, SourcePoints: []workflow.SourcePoint{{SourceID: "source", PointID: "point"}}}}
			if kind == "commands" {
				input.Handler = "engine.qa.execution.v4"
				input.Validation.CommandCases = []string{"approved-case"}
				input.Validation.Manifest.Cases = []qa.AcceptanceCase{{CaseID: "approved-case"}}
			}
			event, workspace, original := nativeProjectCallFixture(t, input, func(read int, command string) any {
				operation := map[string]any{"kind": "SHELL", "command": command}
				if kind == "commands" {
					return map[string]any{"commands": []any{map[string]any{"case": 1, "operations": []any{operation}}}}
				}
				return map[string]any{"cases": []any{map[string]any{"scenario": "SUCCESS", "publicEntry": "project command", "preconditions": "original project", "steps": "run the project command", "oracle": "matches documented output", "operations": []any{operation}, "sharedSteps": []int{1}}}, "sharedSteps": []any{map[string]any{"procedure": "run the original preparation", "operations": []any{operation}}}, "coverage": [][]int{{1}}}
			})
			var operation qa.Operation
			if kind == "commands" {
				if !event.Result.Validation.Checkpoint || event.Result.Validation.QACommands[0].CaseID != "approved-case" {
					t.Fatal("original missing-invocation responsibility changed")
				}
				operation = event.Result.Validation.QACommands[0].Operations[0]
			} else {
				manifest := event.Result.Validation.Manifest
				operation = manifest.Cases[0].Operations[0]
				if manifest.SharedSteps[0].Operations[0].Command != original {
					t.Fatal("shared preparation original bytes changed")
				}
			}
			if operation.Command != original {
				t.Fatalf("original recipe bytes changed: %q", operation.Command)
			}
			argv := commandfixture.Invocation(operation.Command)
			actual := exec.Command(argv[0], argv[1:]...)
			ApplyNativeCommandLine(actual)
			actual.Dir = workspace
			out, err := actual.CombinedOutput()
			if err != nil || string(out) != "<--label>\n<原命令 two words>\n<>\nnext-line\n" {
				t.Fatalf("original QA invocation: %q %v", out, err)
			}
		})
	}
}
