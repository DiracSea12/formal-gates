package harness

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/prompts"
)

func TestDelegatedEditCheckBindsPhysicalStreamsAndEnvironment(t *testing.T) {
	directory := t.TempDir()
	request := map[string]any{"native_call_id": "original-native-edit", "source_digest": "original-source"}
	requestDigest, err := jsondoc.CanonicalDigest(request)
	if err != nil {
		t.Fatal(err)
	}
	streams := map[string]any{}
	for name, sample := range map[string][]byte{"stdout.log": []byte("original output"), "stderr.log": {0, 255, 128, 10}} {
		path := filepath.Join(directory, name)
		if err := os.WriteFile(path, sample, 0600); err != nil {
			t.Fatal(err)
		}
		streams[name], err = fileProofOf(path)
		if err != nil {
			t.Fatal(err)
		}
	}
	physicalPath := filepath.Join(directory, "process.json")
	if err := writeAtomicJSON(physicalPath, map[string]any{"environment_digest": "actual-environment", "streams": streams, "exit": map[string]any{"exitCode": 1}}); err != nil {
		t.Fatal(err)
	}
	physical, err := os.ReadFile(physicalPath)
	if err != nil {
		t.Fatal(err)
	}
	receipt := map[string]any{"exit_code": 130, "error": "CANCELLED", "request_digest": requestDigest, "source_digest": request["source_digest"],
		"environment_digest": "actual-environment", "dispatched": true, "native_process_digest": fmt.Sprintf("%x", sha256.Sum256(physical))}
	if verified, err := verifyEditCheckReceipt(directory, request, receipt, true); err != nil || verified["exit_code"] != 130 {
		t.Fatalf("original physical evidence did not accept the cancelled check: %+v %v", verified, err)
	}
	receipt["environment_digest"] = "different-environment"
	if _, err := verifyEditCheckReceipt(directory, request, receipt, true); err == nil || !strings.Contains(err.Error(), "environment differs") {
		t.Fatalf("another environment was accepted: %v", err)
	}
	receipt["environment_digest"] = "actual-environment"
	if err := os.WriteFile(filepath.Join(directory, "stderr.log"), []byte{0, 255, 128, 11}, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyEditCheckReceipt(directory, request, receipt, true); err == nil || !strings.Contains(err.Error(), "stderr.log") {
		t.Fatalf("changed original binary output was accepted: %v", err)
	}
}

func nativeEditFixtureCommand(command string) string {
	interpreter := "sh -c "
	if runtime.GOOS == "windows" {
		interpreter = "cmd.exe /D /S /C "
	}
	return interpreter + "'" + strings.ReplaceAll(command, "'", "'\\''") + "'"
}

func nativeEditCheckFixture(t *testing.T) (*nativeWorkspaceTools, string) {
	t.Helper()
	directory, workspace := nativeToolFixtureFor(t, definition.HandlerDevelopmentBatch)
	original, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	path := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(original, "engine"), "workerMaterial"), "path"))
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var material worker.Material
	if err := json.Unmarshal(body, &material); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = workspace
		body, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s %v", args, body, err)
		}
		return strings.TrimSpace(string(body))
	}
	git("init", "-q")
	git("-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-qm", "base")
	material.Input.VCS = "git"
	material.Input.Validation.Workspace.Source = git("rev-parse", "HEAD")
	material.Input.Validation.Development = &workflow.DevelopmentInput{Batch: plan.DevelopmentBatch{ID: "approved", Checks: []plan.DevelopmentCheck{{ID: "edit", Purpose: plan.CheckEdit, Command: "printf edit; printf diagnostic >&2; printf x >> \"$FORMAL_GATES_WORKSPACE/.gates/tmp/check-count\""}, {ID: "full", Purpose: plan.CheckFullTests, Command: "touch full-ran"}, {ID: "ordinary", Command: "touch ordinary-ran"}}}}
	if runtime.GOOS == "windows" {
		material.Input.Validation.Development.Batch.Checks[0].Command = `<nul set /p "=edit" & <nul set /p "=diagnostic" 1>&2 & <nul set /p "=x" >> "%FORMAL_GATES_WORKSPACE%\.gates\tmp\check-count" & exit /b 0`
		material.Input.Validation.Development.Batch.Checks[1].Command = `type nul > full-ran`
		material.Input.Validation.Development.Batch.Checks[2].Command = `type nul > ordinary-ran`
	}
	for i := range material.Input.Validation.Development.Batch.Checks {
		check := &material.Input.Validation.Development.Batch.Checks[i]
		check.Command = nativeEditFixtureCommand(check.Command)
	}
	if err := os.MkdirAll(filepath.Join(workspace, ".gates", "tmp"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(path, material); err != nil {
		t.Fatal(err)
	}
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	return tools, workspace
}

func TestNativeWorkspaceRunsDeclaredEditChecks(t *testing.T) {
	tools, workspace := nativeEditCheckFixture(t)
	first := callWorkspace(t, tools, `{"action":"create","name":"first.txt","content":"original"}`)
	checks := first["checks"].([]any)
	if len(checks) != 1 || !jsondoc.ValuesEqual(jsondoc.Get(checks[0], "exitCode"), 0) || jsondoc.Get(checks[0], "stdout") != "edit" || jsondoc.Get(checks[0], "stderr") != "diagnostic" || jsondoc.Get(checks[0], "directory") != nil || jsondoc.Get(checks[0], "requestDigest") != nil {
		t.Fatal(first)
	}
	callWorkspace(t, tools, `{"action":"create","name":"second.txt","content":"another source"}`)
	body, err := os.ReadFile(filepath.Join(workspace, ".gates", "tmp", "check-count"))
	if err != nil || string(body) != "xx" {
		t.Fatalf("edits check count %q %v", body, err)
	}
	for _, name := range []string{"full-ran", "ordinary-ran"} {
		if _, err := os.Stat(filepath.Join(workspace, name)); !os.IsNotExist(err) {
			t.Fatal("batch-boundary command ran after an edit", name, err)
		}
	}
	for number, fact := range tools.facts {
		if fact.Kind != "edit" {
			continue
		}
		directory := editCheckDirectory(fact, number+1, 0)
		stdout, _ := os.ReadFile(filepath.Join(directory, "stdout.log"))
		stderr, _ := os.ReadFile(filepath.Join(directory, "stderr.log"))
		if string(stdout) != "edit" || string(stderr) != "diagnostic" {
			t.Fatalf("actual check streams %q %q", stdout, stderr)
		}
		request, _ := readJSONFile(filepath.Join(directory, "request.json"))
		if jsondoc.Text(jsondoc.Get(request, "source_digest")) == "" || jsondoc.Text(jsondoc.Get(request, "environment_digest")) == "" {
			t.Fatal(request)
		}
	}
	resumed, err := newNativeWorkspaceTools(tools.directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	callWorkspace(t, resumed, `{"action":"list"}`)
	body, _ = os.ReadFile(filepath.Join(workspace, ".gates", "tmp", "check-count"))
	if string(body) != "xx" {
		t.Fatal("receipt recovery re-executed the check", string(body))
	}
}

func TestNativeWorkspacePreparesDeclaredEditCallsBeforeMutation(t *testing.T) {
	commands := []string{"printf checked; printf x >> \"$FORMAL_GATES_WORKSPACE/.gates/tmp/check-count\"", "printf failed >&2; exit 7"}
	if runtime.GOOS == "windows" {
		commands = []string{`<nul set /p "=checked" & <nul set /p "=x" >> "%FORMAL_GATES_WORKSPACE%\.gates\tmp\check-count" & exit /b 0`, `<nul set /p "=failed" 1>&2 & exit 7`}
	}
	for _, command := range commands {
		command = nativeEditFixtureCommand(command)
		tools, workspace := nativeEditCheckFixture(t)
		material := *tools.material
		input := material.Input
		input.InputCodec, input.OutputCodec, input.Provider = workflow.WorkerInputCodec, worker.OutputCodec, "codex"
		input.Pending.AttemptID = "original-attempt"
		input.RequirementDocument.Content = "Create the confirmed production file and check every edit"
		input.Validation.Development.Batch.Checks[0].Command = ""
		input.Validation.Development.Batch.Checks[0].Goal = "Run the declared deterministic source check after every edit"
		catalog := prompts.PromptCatalog{Actions: []prompts.PromptDefinition{{ID: "development-worker"}}}
		request, err := readJSONFile(filepath.Join(tools.directory, "native-request.json"))
		if err != nil {
			t.Fatal(err)
		}
		path := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "path"))
		publish := func(input workflow.WorkerInput) *nativeWorkspaceTools {
			t.Helper()
			material, err := worker.Render(input, catalog, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := writeAtomicJSON(path, material); err != nil {
				t.Fatal(err)
			}
			request.(map[string]any)["read_only"] = material.ReadOnly
			if err := writeAtomicJSON(filepath.Join(tools.directory, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			current, err := newNativeWorkspaceTools(tools.directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
			if err != nil {
				t.Fatal(err)
			}
			return current
		}
		tools = publish(input)
		if _, err := tools.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"create","name":"production.txt","content":"confirmed"}`)); err == nil {
			t.Fatal("production mutation ran before its declared edit call was prepared")
		}
		if _, err := os.Stat(filepath.Join(workspace, "production.txt")); !os.IsNotExist(err) {
			t.Fatal("preparation modified production", err)
		}
		raw, _ := json.Marshal(map[string]any{"summary": "Prepared the declared edit call", "remainingWork": "Create the confirmed production file", "commands": []string{command}})
		prepared, err := worker.DecodeResultWithFacts(input, "prepared", raw, "native-preparation-source", []string{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		input.Validation.Development.Result = &workflow.WorkerResult{WorkerResultPayload: workflow.WorkerResultPayload{ActionID: prepared.Result.ActionID, Outcome: prepared.Result.Outcome, Validation: prepared.Result.Validation}, Digest: "accepted-preparation"}
		tools = publish(input)
		if tools.readOnly || tools.material.Input.Pending.ActionID != prepared.Result.ActionID {
			t.Fatal("accepted preparation did not continue the original writable action")
		}
		result := callWorkspace(t, tools, `{"action":"create","name":"production.txt","content":"confirmed"}`)
		checks := result["checks"].([]any)
		wantExit := 0
		if strings.Contains(command, "exit 7") {
			wantExit = 7
		}
		if len(checks) != 1 || !jsondoc.ValuesEqual(jsondoc.Get(checks[0], "exitCode"), wantExit) {
			t.Fatal("prepared invocation did not preserve its actual exit", checks)
		}
		for number, fact := range tools.facts {
			if fact.Kind != "edit" {
				continue
			}
			checkRequest, err := readJSONFile(filepath.Join(editCheckDirectory(fact, number+1, 0), "request.json"))
			if err != nil || jsondoc.Get(jsondoc.Get(checkRequest, "check"), "command") != command || jsondoc.Get(jsondoc.Get(checkRequest, "check"), "goal") != nil {
				t.Fatal("native edit did not consume the accepted original command", err)
			}
		}
		recovered, err := newNativeWorkspaceTools(tools.directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
		if err != nil {
			t.Fatal(err)
		}
		callWorkspace(t, recovered, `{"action":"list"}`)
		if wantExit == 0 {
			count, err := os.ReadFile(filepath.Join(workspace, ".gates/tmp/check-count"))
			if err != nil || string(count) != "x" {
				t.Fatal("recovery repeated the prepared edit invocation", string(count), err)
			}
		}
	}
}

func TestNativeEditCheckResumesAnUnfinishedOriginalRequest(t *testing.T) {
	tools, workspace := nativeEditCheckFixture(t)
	number, err := publishEditFixture(t, tools, nativeToolFact{Kind: "edit", Content: []byte(`{"action":"create","name":"current.txt","content":"current"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "current.txt"), []byte("current"), 0600); err != nil {
		t.Fatal(err)
	}
	// The original mutation is durable; no check request or receipt exists yet.
	resumed, err := newNativeWorkspaceTools(tools.directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	callWorkspace(t, resumed, `{"action":"list"}`)
	directory := editCheckDirectory(resumed.facts[number-1], number, 0)
	request, err := readJSONFile(filepath.Join(directory, "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	expected, err := resumed.workspaceDigest()
	if err != nil {
		t.Fatal(err)
	}
	if jsondoc.Get(request, "source_digest") != expected {
		t.Fatal("recovered guard did not bind the complete original current workspace", request)
	}
	if _, err := editCheckReceipt(directory, jsondoc.Object(request)); err != nil {
		t.Fatal(err)
	}
	callWorkspace(t, resumed, `{"action":"list"}`)
	body, _ := os.ReadFile(filepath.Join(workspace, ".gates", "tmp", "check-count"))
	if string(body) != "x" {
		t.Fatalf("repeated recovery executed %q", body)
	}
}

func TestNativeEditChecksRejectReadOnlyAndInvalidMutations(t *testing.T) {
	tools, workspace := nativeEditCheckFixture(t)
	if _, err := tools.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"create","name":"../outside","content":"wrong"}`)); err == nil {
		t.Fatal("invalid mutation accepted")
	}
	tools.readOnly = true
	if _, err := tools.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"mkdir","name":"readonly"}`)); err == nil {
		t.Fatal("readonly mutation accepted")
	}
	if _, err := os.Stat(filepath.Join(workspace, ".gates", "tmp", "check-count")); !os.IsNotExist(err) {
		t.Fatal("rejected mutation executed a check", err)
	}
	for _, fact := range tools.facts {
		if fact.Kind == "edit" {
			t.Fatal("rejected mutation published an edit fact", fact)
		}
	}
}

func TestNativeEditChecksCoverEveryWorkspaceMutation(t *testing.T) {
	t.Parallel()
	tools, workspace := nativeEditCheckFixture(t)
	callWorkspace(t, tools, `{"action":"mkdir","name":"destination"}`)
	callWorkspace(t, tools, `{"action":"create","name":"source.txt","content":"first\nsecond\n"}`)
	selectEntry := func(name string) (int, int) {
		t.Helper()
		list := callWorkspace(t, tools, `{"action":"list"}`)
		for _, entry := range list["entries"].([]any) {
			if jsondoc.Get(entry, "name") == name {
				return list["listing"].(int), jsondoc.Get(entry, "entry").(int)
			}
		}
		t.Fatal("missing original listing entry", name)
		return 0, 0
	}
	listing, entry := selectEntry("source.txt")
	read := callWorkspace(t, tools, fmt.Sprintf(`{"action":"read","listing":%d,"entry":%d}`, listing, entry))
	callWorkspace(t, tools, fmt.Sprintf(`{"action":"replace","read":%d,"from":2,"to":2,"content":"replaced\n"}`, read["read"].(int)))
	listing, entry = selectEntry("source.txt")
	read = callWorkspace(t, tools, fmt.Sprintf(`{"action":"read","listing":%d,"entry":%d}`, listing, entry))
	callWorkspace(t, tools, fmt.Sprintf(`{"action":"copy-range","sourceRead":%d,"sourceFrom":1,"sourceTo":1,"read":%d,"from":3,"to":2}`, read["read"].(int), read["read"].(int)))
	listing, entry = selectEntry("source.txt")
	targetListing, targetEntry := selectEntry("destination")
	callWorkspace(t, tools, fmt.Sprintf(`{"action":"copy","listing":%d,"entry":%d,"targetListing":%d,"targetEntry":%d}`, listing, entry, targetListing, targetEntry))
	listing, entry = selectEntry("source.txt")
	callWorkspace(t, tools, fmt.Sprintf(`{"action":"move","listing":%d,"entry":%d,"name":"moved.txt"}`, listing, entry))
	listing, entry = selectEntry("moved.txt")
	callWorkspace(t, tools, fmt.Sprintf(`{"action":"remove","listing":%d,"entry":%d}`, listing, entry))
	body, err := os.ReadFile(filepath.Join(workspace, ".gates", "tmp", "check-count"))
	if err != nil || string(body) != "xxxxxxx" {
		t.Fatalf("one original execution per successful mutation: %q %v", body, err)
	}
	copied, err := os.ReadFile(filepath.Join(workspace, "destination", "source.txt"))
	if err != nil || string(copied) != "first\nreplaced\nfirst\n" {
		t.Fatalf("mutation original bytes %q %v", copied, err)
	}
}

func TestNativeEditCheckProcess(t *testing.T) {
	directory := os.Getenv("NATIVE_EDIT_CHECK_JOB")
	if directory == "" {
		return
	}
	request, err := readJSONFile(filepath.Join(directory, "request.json"))
	if err != nil {
		t.Fatal(err)
	}
	signalled, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if err := claimJob(directory, jsondoc.Object(request)); err != nil {
		t.Fatal(err)
	}
	if _, err := executeRequest(directory, jsondoc.Object(request), signalled.Done()); err != nil {
		t.Fatal(err)
	}
}

func TestNativeEditCheckObservesInterruptedOriginalProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGTERM observation")
	}
	tools, workspace := nativeEditCheckFixture(t)
	originalRequest, err := readJSONFile(filepath.Join(tools.directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	path := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(originalRequest, "engine"), "workerMaterial"), "path"))
	material := *tools.material
	material.Input.Validation.Development.Batch.Checks[0].Command = nativeEditFixtureCommand(`printf x >> "$FORMAL_GATES_WORKSPACE/.gates/tmp/check-count"; printf started > "$FORMAL_GATES_WORKSPACE/.gates/tmp/check-started"; while :; do sleep 1; done`)
	if err := writeAtomicJSON(path, material); err != nil {
		t.Fatal(err)
	}
	tools, err = newNativeWorkspaceTools(tools.directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	number, err := publishEditFixture(t, tools, nativeToolFact{Kind: "edit", Content: []byte(`{"action":"create","name":"current.txt","content":"current"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "current.txt"), []byte("current"), 0600); err != nil {
		t.Fatal(err)
	}
	fact := tools.facts[number-1]
	checks, original, err := editFactChecks(fact)
	if err != nil {
		t.Fatal(err)
	}
	directory := editCheckDirectory(fact, number, 0)
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NATIVE_EDIT_CHECK_JOB", directory)
	request, err := editCheckRequest(fact, checks[0], original)
	if err != nil {
		t.Fatal(err)
	}
	request["source_digest"], err = tools.workspaceDigest()
	if err != nil {
		t.Fatal(err)
	}
	request["environment_digest"], err = executionEnvironmentDigest(request)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "request.json"), request); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.timeout=0", "-test.run=^TestNativeEditCheckProcess$", "-test.v")
	var output strings.Builder
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(workspace, ".gates", "tmp", "check-started")); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	resumed, err := newNativeWorkspaceTools(tools.directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() {
		_, err := resumed.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"list"}`))
		finished <- err
	}()
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("original process: %v %s", err, &output)
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	receipt, err := editCheckReceipt(directory, request)
	if err != nil {
		t.Fatal(err)
	}
	if !jsondoc.ValuesEqual(receipt["exit_code"], 130) || receipt["error"] != "owned job was cancelled" {
		t.Fatal(receipt)
	}
	callWorkspace(t, resumed, `{"action":"list"}`)
	count, _ := os.ReadFile(filepath.Join(workspace, ".gates", "tmp", "check-count"))
	if string(count) != "x" {
		t.Fatalf("recovery re-executed original process: %q", count)
	}
}

func TestNativeEditCheckEvidenceBindsSemanticSubmission(t *testing.T) {
	tools, workspace := nativeEditCheckFixture(t)
	request, err := readJSONFile(filepath.Join(tools.directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	path := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "path"))
	material := *tools.material
	material.Input.InputCodec = workflow.WorkerInputCodec
	material.Input.OutputCodec = worker.OutputCodec
	material.Input.Provider = "dsh"
	if err := writeAtomicJSON(path, material); err != nil {
		t.Fatal(err)
	}
	request.(map[string]any)["provider"] = "dsh"
	if err := writeAtomicJSON(filepath.Join(tools.directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	metadata := openDSHTurn(t, tools.directory, "original-session")
	call := func(name string, arguments any) {
		t.Helper()
		wire, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": arguments, "_meta": metadata}})
		if err != nil {
			t.Fatal(err)
		}
		var out, errout bytes.Buffer
		if code := NativeTools(tools.directory, bytes.NewReader(wire), &out, &errout, ExecutionServices{AdmitWorkspace: nativeToolAdmission}); code != 0 {
			t.Fatalf("MCP: %d %s", code, &errout)
		}
		response, err := jsondoc.Decode(out.Bytes())
		if err != nil || jsondoc.Get(jsondoc.Get(response, "result"), "isError") != false {
			t.Fatalf("MCP %s: %s %v", name, &out, err)
		}
	}
	if err := claimJob(tools.directory, jsondoc.Object(request)); err != nil {
		t.Fatal(err)
	}
	call(nativeWorkspaceTool, map[string]any{"action": "create", "name": "created.txt", "content": "original"})
	value := map[string]any{"summary": "created the declared source", "completion": map[string]any{"dod": []any{}, "handoff": "complete"}}
	call(nativeSemanticTool, value)
	completeDSHTurn(t, tools.directory, "original-session")
	source, err := observeNative(tools.directory, "original-session", ExecutionServices{WorkspacePaths: fixtureWorkspacePaths})
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := NativeWorkerResultEvidence("dsh", tools.directory, source, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	paths, err := nativePathEvidence(tools.directory, string(evidence.Answer), false, ExecutionServices{})
	if err != nil {
		t.Fatal(err)
	}
	event, err := worker.DecodeResultWithFacts(material.Input, "result", evidence.Answer, evidence.Digest, paths.Paths, evidence.LocationFacts)
	if err != nil {
		t.Fatal(err)
	}
	if event.Result.ActionID != material.Input.Pending.ActionID || event.Result.Outcome != workflow.OutcomePass || event.Result.Validation.Development.Completion == nil {
		t.Fatal(event)
	}
	count, _ := os.ReadFile(filepath.Join(workspace, ".gates", "tmp", "check-count"))
	if string(count) != "x" {
		t.Fatalf("original check executions: %q", count)
	}
	facts, err := nativeToolFacts(tools.directory, readNativeRequest)
	if err != nil {
		t.Fatal(err)
	}
	for number, fact := range facts {
		if fact.Kind != "edit" {
			continue
		}
		if err := os.WriteFile(filepath.Join(editCheckDirectory(fact, number+1, 0), "stdout.log"), []byte("changed"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := NativeWorkerResultEvidence("dsh", tools.directory, source, ExecutionServices{}); err == nil {
			t.Fatal("changed original check proof admitted")
		}
		return
	}
	t.Fatal("original tool mutation fact missing")
}

func TestNativeEditCheckFailureDiagnosticsReachTheWorker(t *testing.T) {
	tools, _ := nativeEditCheckFixture(t)
	request, err := readJSONFile(filepath.Join(tools.directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	path := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "path"))
	material := *tools.material
	material.Input.Validation.Development.Batch.Checks[0].Command = "printf original-output; printf 'exact failure: source line 3' >&2; exit 7"
	if runtime.GOOS == "windows" {
		material.Input.Validation.Development.Batch.Checks[0].Command = `<nul set /p "=original-output" & <nul set /p "=exact failure: source line 3" 1>&2 & exit /b 7`
	}
	material.Input.Validation.Development.Batch.Checks[0].Command = nativeEditFixtureCommand(material.Input.Validation.Development.Batch.Checks[0].Command)
	if err := writeAtomicJSON(path, material); err != nil {
		t.Fatal(err)
	}
	call := func(arguments any) map[string]any {
		t.Helper()
		wire, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": nativeWorkspaceTool, "arguments": arguments}})
		if err != nil {
			t.Fatal(err)
		}
		var out, errout bytes.Buffer
		if code := NativeTools(tools.directory, bytes.NewReader(wire), &out, &errout, ExecutionServices{AdmitWorkspace: nativeToolAdmission}); code != 0 {
			t.Fatalf("MCP %d: %s", code, &errout)
		}
		response, err := jsondoc.Decode(out.Bytes())
		if err != nil || jsondoc.Get(jsondoc.Get(response, "result"), "isError") != false {
			t.Fatalf("MCP reply %s %v", &out, err)
		}
		content := jsondoc.List(jsondoc.Get(jsondoc.Get(response, "result"), "content"))
		value, err := jsondoc.Decode([]byte(jsondoc.Text(jsondoc.Get(content[0], "text"))))
		if err != nil {
			t.Fatal(err)
		}
		return jsondoc.Object(value)
	}
	first := call(map[string]any{"action": "create", "name": "source.txt", "content": "current"})
	recovered := call(map[string]any{"action": "list"})
	for _, reply := range []map[string]any{first} {
		checks := jsondoc.List(reply["checks"])
		if len(checks) != 1 || !jsondoc.ValuesEqual(jsondoc.Get(checks[0], "exitCode"), 7) || jsondoc.Get(checks[0], "stdout") != "original-output" || jsondoc.Get(checks[0], "stderr") != "exact failure: source line 3" || jsondoc.Get(checks[0], "directory") != nil || jsondoc.Get(checks[0], "requestDigest") != nil {
			t.Fatalf("worker diagnostic: %+v", reply)
		}
	}
	if recovered["checks"] != nil {
		t.Fatal("unrelated read repeats edit diagnostics", recovered)
	}
}

func TestNativeWorkspaceAuthorsExecutableFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("native Unix execution mode")
	}
	t.Parallel()
	tools, workspace := nativeEditCheckFixture(t)
	original := []byte("#!/bin/sh\nprintf 'hello\\n'\n")
	args, _ := json.Marshal(map[string]any{"action": "create", "name": "hello.sh", "content": string(original), "executable": true})
	if _, err := tools.invoke(nativeWorkspaceTool, args); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(workspace, "hello.sh")
	out, err := exec.Command(path).Output()
	if err != nil || string(out) != "hello\n" {
		t.Fatalf("actual public script %q %v", out, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0755 {
		t.Fatal(info, err)
	}
	changes, err := vcs.NewNative(workspace, "git", nil).WithRuntimeFiles(tools.runtimeFiles).CompareWorkingTree(tools.material.Input.Validation.Workspace.Source)
	if err != nil || len(changes) != 1 || changes[0].Path != "hello.sh" || changes[0].Mode != "100755" || !bytes.Equal(changes[0].Content, original) {
		t.Fatalf("native executable candidate facts: %+v %v", changes, err)
	}
	list := callWorkspace(t, tools, `{"action":"list"}`)
	entry := 0
	for _, value := range list["entries"].([]any) {
		if jsondoc.Get(value, "name") == "hello.sh" {
			entry = jsondoc.Get(value, "entry").(int)
		}
	}
	if entry == 0 {
		t.Fatal("new original script missing from listing")
	}
	read := callWorkspace(t, tools, fmt.Sprintf(`{"action":"read","listing":%d,"entry":%d}`, list["listing"], entry))
	callWorkspace(t, tools, fmt.Sprintf(`{"action":"executable","read":%d,"executable":false}`, read["read"]))
	info, _ = os.Stat(path)
	current, _ := os.ReadFile(path)
	if info.Mode().Perm() != 0644 || !bytes.Equal(current, original) {
		t.Fatal("mode change altered original non-execution bits/bytes", info.Mode(), current)
	}
	callWorkspace(t, tools, fmt.Sprintf(`{"action":"executable","read":%d,"executable":true}`, read["read"]))
	callWorkspace(t, tools, fmt.Sprintf(`{"action":"replace","read":%d,"from":2,"to":2,"content":"printf 'changed\\n'\n"}`, read["read"]))
	info, _ = os.Stat(path)
	if info.Mode().Perm() != 0755 {
		t.Fatal("replace lost execution bits")
	}
	if _, err := tools.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"executable","listing":1,"entry":1}`)); err == nil {
		t.Fatal("missing semantic executable value accepted")
	}
	tools.readOnly = true
	if _, err := tools.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"executable","listing":1,"entry":1,"executable":false}`)); err == nil {
		t.Fatal("readonly mode mutation accepted")
	}
}

func TestNativeWorkspaceDoesNotAttachPriorChecksToRead(t *testing.T) {
	tools, _ := nativeEditCheckFixture(t)
	edited := callWorkspace(t, tools, `{"action":"create","name":"saved.txt","content":"text"}`)
	if len(jsondoc.List(edited["checks"])) != 1 {
		t.Fatal(edited)
	}
	listed := callWorkspace(t, tools, `{"action":"list"}`)
	if _, exists := listed["checks"]; exists {
		t.Fatal("unrelated read repeats prior check output", listed)
	}
}

func TestNativeEditRecoveryRechecksAdmissionBeforeWorkspaceMutation(t *testing.T) {
	tools, workspace := nativeEditCheckFixture(t)
	number, err := publishEditFixture(t, tools, nativeToolFact{Kind: "edit", Content: []byte(`{"action":"create","name":"current.txt","content":"current"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "current.txt"), []byte("current"), 0600); err != nil {
		t.Fatal(err)
	}
	checkDirectory := editCheckDirectory(tools.facts[number-1], number, 0)
	admit := func(directory string, request map[string]any) (worker.WorkspaceAccess, error) {
		if _, err := os.Stat(filepath.Join(checkDirectory, "exit.json")); err == nil {
			return worker.WorkspaceAccess{}, fmt.Errorf("permission revoked after original check")
		}
		return nativeToolAdmission(directory, request)
	}
	resumed, err := newNativeWorkspaceTools(tools.directory, ExecutionServices{AdmitWorkspace: admit})
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		_, err := resumed.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"create","name":"unauthorized.txt","content":"wrong"}`))
		if err == nil || !strings.Contains(err.Error(), "permission revoked") {
			t.Fatalf("workspace operation ignored changed authorization: %v", err)
		}
		if _, err := os.Stat(filepath.Join(workspace, "unauthorized.txt")); !os.IsNotExist(err) {
			t.Fatalf("mutation ran after revoked authorization: %v", err)
		}
	}
}

func publishEditFixture(t *testing.T, tools *nativeWorkspaceTools, fact nativeToolFact) (int, error) {
	t.Helper()
	var err error
	fact.Checks, err = materialEditChecks(tools.material)
	if err != nil {
		return 0, err
	}
	return tools.publish(fact)
}
