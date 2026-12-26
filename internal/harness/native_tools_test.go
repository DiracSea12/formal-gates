package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/mcp"
)

func nativeToolFixture(t *testing.T) (string, string) {
	t.Helper()
	return nativeToolFixtureFor(t, "")
}

func nativeToolFixtureFor(t *testing.T, handler string) (string, string) {
	t.Helper()
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	if err := os.MkdirAll(workspace, 0755); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(root, "action", "call")
	if err := os.MkdirAll(directory, 0755); err != nil {
		t.Fatal(err)
	}
	materialPath := filepath.Join(root, "material.json")
	material := worker.Material{Input: workflow.WorkerInput{
		InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec,
		Handler: handler, Pending: workflow.PendingAction{ActionID: "issued-action"},
		Validation: &workflow.ValidationInput{Workspace: &workflow.NativeResource{Path: workspace}},
	}}
	request := map[string]any{"workspace": workspace,
		"engine": map[string]any{"workerMaterial": map[string]any{"path": materialPath, "actionId": material.Input.Pending.ActionID}}}
	if handler != "" {
		readOnly, err := worker.ReadOnly(material.Input)
		if err != nil {
			t.Fatal(err)
		}
		material.ReadOnly = readOnly
		request["nativeCommands"] = worker.NativeCommands(handler)
	}
	request["read_only"] = material.ReadOnly
	if err := writeAtomicJSON(materialPath, material); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	return directory, workspace
}

// addWorkspaceFile changes what the next listing of the workspace shows.
func addWorkspaceFile(t *testing.T, workspace, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(workspace, name), []byte(name+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

func callWorkspace(t *testing.T, tools *nativeWorkspaceTools, args string) map[string]any {
	t.Helper()
	value, err := tools.invoke(nativeWorkspaceTool, json.RawMessage(args))
	if err != nil {
		t.Fatal(err)
	}
	return value.(map[string]any)
}

func TestQARevisionReusesPublishedCommandInputAcrossCases(t *testing.T) {
	t.Parallel()
	operation := func(script string) qa.Operation {
		return qa.Operation{Kind: qa.OperationArgv, Argv: []string{"git", "hash-object", "--stdin"}, Stdin: script}
	}
	const script = "已接纳的脚本\r\n最后一行"
	const setup = "fixture\n"
	input := semanticAdmissionInput(definition.HandlerQADesign)
	input.Validation = &workflow.ValidationInput{
		AffectedCases: []string{"target"},
		Manifest: qa.AcceptanceManifest{
			Binding: qa.ManifestBinding{ReviewKind: qa.ReviewBlackbox},
			Cases: []qa.AcceptanceCase{
				{CaseID: "original", SharedSteps: []string{"prepare"}, Operations: []qa.Operation{operation("first"), operation(script)}},
				{CaseID: "target", Operations: []qa.Operation{operation("retained")}},
			},
			SharedSteps: []qa.SharedStep{{ID: "prepare", Procedure: "prepare the fixture", Operations: []qa.Operation{operation(setup)}}},
		},
	}
	directory := nativeSchemaToolFixture(t, "", input.Provider, input)
	index := nativeContextRPC(t, directory, map[string]any{"action": "context", "section": "approvedStdin", "entry": 1})
	original := nativeContextRPC(t, directory, map[string]any{"action": "context", "section": "approvedStdin", "entry": 1, "record": 2, "from": 2})
	shared := nativeContextRPC(t, directory, map[string]any{"action": "context", "section": "sharedStdin", "entry": 1, "record": 1})
	if index["stdin"] != nil || original["stdin"] == nil || shared["stdin"] == nil || !jsondoc.ValuesEqual(original["lines"], []any{"最后一行"}) {
		t.Fatalf("only original operation records should supply command input: %v, %v, %v", index, original, shared)
	}
	if _, failed := workspaceMCP(t, directory, map[string]any{"action": "context", "section": "approvedStdin", "entry": 2, "record": 2}); !failed {
		t.Fatal("a record from another case filled a missing input")
	}
	submit := func(source any) any {
		t.Helper()
		return nativeSchemaSemanticRequest(t, directory, map[string]any{"cases": []any{map[string]any{
			"case":       2,
			"operations": []any{map[string]int{"reuse": 1}, map[string]any{"reuse": 1, "stdin": shared["stdin"]}, map[string]any{"reuse": 1, "stdin": source}},
		}}})
	}
	if reply := submit(map[string]any{"read": 99, "from": 1, "to": 1}); jsondoc.Get(reply, "isError") != true || jsondoc.Get(jsondoc.Get(reply, "structuredContent"), "requirementRejected") != true {
		t.Fatal("an unpublished read did not return a correctable rejection", reply)
	}
	if reply := submit(original["stdin"]); jsondoc.Get(reply, "isError") != false {
		t.Fatal("original input could not be submitted", reply)
	}
	facts := semanticAdmissionFacts(t, directory)
	last := facts[len(facts)-1]
	if last.Kind != "semantics" {
		t.Fatal("missing published submission")
	}
	event, err := worker.DecodeResultWithFacts(input, "result", last.Content, "original-source", []string{}, workerLocationFacts(facts))
	if err != nil {
		t.Fatal(err)
	}
	got := event.Result.Validation.Manifest
	if !reflect.DeepEqual(got.Cases[0], input.Validation.Manifest.Cases[0]) || !reflect.DeepEqual(got.SharedSteps, input.Validation.Manifest.SharedSteps) ||
		!reflect.DeepEqual(got.Cases[1].Operations, []qa.Operation{operation("retained"), operation(setup), operation(script)}) {
		t.Fatal("recovery changed an original input or wrote outside the affected case", got)
	}
}

func TestNativeToolsWithoutEngineDoNotRequestWorkerEvidenceWindow(t *testing.T) {
	t.Parallel()
	directory, workspace := nativeToolFixture(t)
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), map[string]any{"workspace": workspace, "read_only": false}); err != nil {
		t.Fatal(err)
	}
	var out, errout bytes.Buffer
	call := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"workspace","arguments":{"action":"list"}}}` + "\n"
	services := ExecutionServices{EvidenceWindow: func(string, string, bool) (worker.WorkspaceAccess, error) {
		return worker.WorkspaceAccess{}, fmt.Errorf("unexpected worker evidence window")
	}}
	if code := NativeTools(directory, strings.NewReader(call), &out, &errout, services); code != 0 || strings.Contains(out.String(), `"isError":true`) {
		t.Fatalf("standalone native tools: %d %s %s", code, out.String(), errout.String())
	}
}

func TestNativeWorkspaceTransfersOriginalFileBytes(t *testing.T) {
	t.Parallel()
	directory, workspace := nativeToolFixture(t)
	body := []byte{0xff, 0, '\n', 0xfe}
	if err := os.WriteFile(filepath.Join(workspace, "original.bin"), body, 0640); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(workspace, "destination"), 0755); err != nil {
		t.Fatal(err)
	}
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	list := callWorkspace(t, tools, `{"action":"list"}`)
	if list["listing"] != 1 {
		t.Fatal(list)
	}
	copy := json.RawMessage(`{"action":"copy","listing":1,"entry":2,"targetListing":1,"targetEntry":1,"name":"copy.bin"}`)
	if _, err := tools.invoke(nativeWorkspaceTool, copy); err != nil {
		t.Fatal(err)
	}
	if copied, err := os.ReadFile(filepath.Join(workspace, "destination", "copy.bin")); err != nil || !bytes.Equal(copied, body) {
		t.Fatalf("copied original bytes: %x %v", copied, err)
	}
	if _, err := tools.invoke(nativeWorkspaceTool, copy); err == nil {
		t.Fatal("repeated copy overwrote its existing target")
	}
	continued := filepath.Join(filepath.Dir(directory), "continued")
	if err := os.Mkdir(continued, 0700); err != nil {
		t.Fatal(err)
	}
	request, err := os.ReadFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(continued, "native-request.json"), request, 0600); err != nil {
		t.Fatal(err)
	}
	resumed, err := newNativeWorkspaceTools(continued, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	callWorkspace(t, resumed, `{"action":"move","listing":1,"entry":2,"targetListing":1,"targetEntry":1,"name":"moved.bin"}`)
	if moved, err := os.ReadFile(filepath.Join(workspace, "destination", "moved.bin")); err != nil || !bytes.Equal(moved, body) {
		t.Fatalf("moved original bytes: %x %v", moved, err)
	}
	if _, err := os.Stat(filepath.Join(workspace, "original.bin")); !os.IsNotExist(err) {
		t.Fatal("move left its original source", err)
	}
	if _, err := resumed.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"copy","listing":1,"entry":1,"name":"directory-copy"}`)); err == nil {
		t.Fatal("file transfer recursively copied a directory")
	}
	if _, err := resumed.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"copy","listing":1,"entry":1,"name":"written.bin","content":"model bytes"}`)); err == nil {
		t.Fatal("file transfer accepted model-supplied bytes")
	}
}

func (t *nativeWorkspaceTools) invoke(name string, raw json.RawMessage, turn ...string) (any, error) {
	defer t.leaveExecutionWindow()
	return t.invokeCall(context.Background(), name, raw, turn...)
}

func nativeToolAdmission(directory string, request map[string]any) (worker.WorkspaceAccess, error) {
	if jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial") == nil {
		return worker.WorkspaceAccess{}, fmt.Errorf("missing original material reference")
	}
	if _, err := os.Stat(filepath.Join(directory, "withdrawn")); err == nil {
		return worker.WorkspaceAccess{}, fmt.Errorf("original action was withdrawn")
	}
	return worker.WorkspaceAccess{Release: func() {}, CheckSubmission: checkFixtureSubmission, Context: func() (worker.Material, *workflow.WorkerInput, error) {
		var material worker.Material
		path := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "path"))
		body, err := os.ReadFile(path)
		if err == nil {
			err = json.Unmarshal(body, &material)
		}
		return material, nil, err
	}}, nil
}

// checkFixtureSubmission applies the content rules of a duty that has no run.
func checkFixtureSubmission(input workflow.WorkerInput, body []byte, facts []worker.LocationFact) ([]string, error) {
	readOnly, err := worker.ReadOnly(input)
	if err != nil {
		return nil, err
	}
	var paths []string
	if !readOnly {
		paths = []string{}
	}
	if _, err := worker.DecodeSubmission(input, body, paths, facts); err != nil {
		return nil, worker.SubmissionRejection{Reason: err.Error()}
	}
	return paths, nil
}

func TestNativeWorkspacePublishedFactsSurviveContinuation(t *testing.T) {
	t.Parallel()
	directory, workspace := nativeToolFixture(t)
	if err := os.WriteFile(filepath.Join(workspace, "file.txt"), []byte("first\nsecond\n"), 0644); err != nil {
		t.Fatal(err)
	}
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	listing := callWorkspace(t, tools, `{"action":"list"}`)
	if listing["listing"] != 1 {
		t.Fatalf("first listing: %v", listing)
	}
	read := callWorkspace(t, tools, `{"action":"read","listing":1,"entry":1}`)
	if read["read"] != 2 {
		t.Fatalf("read identity: %v", read)
	}
	if err := os.WriteFile(filepath.Join(workspace, "earlier.txt"), []byte("different target"), 0644); err != nil {
		t.Fatal(err)
	}
	continued := filepath.Join(filepath.Dir(directory), "continued")
	if err := os.Mkdir(continued, 0755); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(continued, "native-request.json"), body, 0600); err != nil {
		t.Fatal(err)
	}
	recovered, err := newNativeWorkspaceTools(continued, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	callWorkspace(t, recovered, `{"action":"replace","read":2,"from":2,"to":2,"content":"updated\n"}`)
	got, err := os.ReadFile(filepath.Join(workspace, "file.txt"))
	if err != nil || string(got) != "first\nupdated\n" {
		t.Fatalf("original read target: %q %v", got, err)
	}
	got, err = os.ReadFile(filepath.Join(workspace, "earlier.txt"))
	if err != nil || string(got) != "different target" {
		t.Fatalf("new listing entry was rebound: %q %v", got, err)
	}
	listing = callWorkspace(t, recovered, `{"action":"list"}`)
	if listing["listing"] != 3 || len(recovered.facts[0].Paths) != 1 || recovered.facts[0].RequestDigest != tools.requestDigest {
		t.Fatalf("published facts overwritten: %v %+v", listing, recovered.facts)
	}
	if _, err := recovered.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"replace","read":2,"from":1,"to":1,"content":"stale"}`)); err == nil {
		t.Fatal("changed file reused stale read bytes")
	}
}

func TestNativeWorkspaceFactsRejectDifferentWorkspace(t *testing.T) {
	t.Parallel()
	directory, _ := nativeToolFixture(t)
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	callWorkspace(t, tools, `{"action":"list"}`)
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	jsondoc.Object(request)["workspace"] = other
	materialPath := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "path"))
	material := worker.Material{Input: workflow.WorkerInput{
		InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.gate.v3",
		Pending:    workflow.PendingAction{ActionID: "issued-action"},
		Validation: &workflow.ValidationInput{Workspace: &workflow.NativeResource{Path: other}},
	}}
	if err := writeAtomicJSON(materialPath, material); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	toolsList := jsondoc.List(jsondoc.Get(nativeSchemaToolRequest(t, directory, "tools/list", nil), "tools"))
	if len(toolsList) != 2 || jsondoc.Get(toolsList[0], "name") != nativeWorkspaceTool || jsondoc.Get(toolsList[1], "name") != nativeSemanticTool {
		t.Fatalf("discovery lost the issued tool contract: %v", toolsList)
	}
	reopened, _, err := openNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"list"}`)); err == nil || !strings.Contains(err.Error(), "another action/workspace") {
		t.Fatalf("workspace call reused foreign facts: %v", err)
	}
	if _, err := newNativeWorkspaceTools(directory, ExecutionServices{}); err == nil || !strings.Contains(err.Error(), "another action/workspace") {
		t.Fatalf("wrong workspace reused published facts: %v", err)
	}
}

func TestNativeWorkspaceMCPUsesOriginalAuthority(t *testing.T) {
	t.Parallel()
	directory, workspace := nativeToolFixture(t)
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	materialPath := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "path"))
	input := workflow.WorkerInput{
		InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: definition.HandlerDevelopmentBatch,
		Pending: workflow.PendingAction{ActionID: "issued-action"},
		Validation: &workflow.ValidationInput{
			Workspace: &workflow.NativeResource{Path: workspace}, Development: &workflow.DevelopmentInput{},
		},
	}
	if err := writeAtomicJSON(materialPath, worker.Material{Input: input}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "input.txt"), []byte("original\n"), 0644); err != nil {
		t.Fatal(err)
	}
	wire := "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{\"protocolVersion\":\"2024-11-05\"}}\n{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/list\"}\n{\"jsonrpc\":\"2.0\",\"id\":3,\"method\":\"tools/call\",\"params\":{\"name\":\"workspace\",\"arguments\":{\"action\":\"list\"}}}\n"
	decoder := json.NewDecoder(strings.NewReader(readNativeToolReplies(t, directory, wire, 3)))
	decoder.UseNumber()
	for _, id := range []int{1, 2, 3} {
		var reply map[string]any
		if err := decoder.Decode(&reply); err != nil {
			t.Fatal(err)
		}
		if intOf(reply["id"]) != id || reply["jsonrpc"] != "2.0" || reply["error"] != nil {
			t.Fatalf("original MCP response: %v", reply)
		}
		if id == 1 && jsondoc.Get(reply["result"], "protocolVersion") != "2024-11-05" {
			t.Fatalf("changed MCP protocol: %v", reply)
		}
		if id == 2 {
			declared := jsondoc.List(jsondoc.Get(reply["result"], "tools"))
			if len(declared) != 2 || jsondoc.Get(declared[0], "name") != nativeWorkspaceTool || jsondoc.Get(declared[1], "name") != nativeSemanticTool {
				t.Fatalf("tool surface: %v", reply)
			}
			for _, tool := range declared {
				schema := jsondoc.Object(jsondoc.Get(tool, "inputSchema"))
				if schema["type"] != "object" {
					t.Fatalf("tool has no valid object declaration: %v", tool)
				}
			}
			if !slices.Contains(declaredWorkspaceActions(declared[0]), "replace") {
				t.Fatal("writable workspace lost its original operation declaration")
			}
		}
	}
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.facts) != 1 || tools.facts[0].Workspace != resolveNativePath(workspace) || tools.facts[0].RequestDigest != tools.requestDigest {
		t.Fatalf("tool receipt lacks original authority: %+v", tools.facts)
	}
	readDirectory, readWorkspace := nativeToolFixture(t)
	request, err = readJSONFile(filepath.Join(readDirectory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	jsondoc.Object(request)["read_only"] = true
	materialPath = jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "path"))
	if err := writeAtomicJSON(materialPath, worker.Material{ReadOnly: true, Input: workflow.WorkerInput{Pending: workflow.PendingAction{ActionID: "issued-action"}, Validation: &workflow.ValidationInput{Workspace: &workflow.NativeResource{Path: readWorkspace}}}}); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(readDirectory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(readWorkspace, "input.txt"), []byte("original\n"), 0644); err != nil {
		t.Fatal(err)
	}
	readTools, err := newNativeWorkspaceTools(readDirectory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	callWorkspace(t, readTools, `{"action":"list"}`)
	if _, err := readTools.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"create","name":"extra.txt","content":"unauthorized"}`)); err == nil {
		t.Fatal("read-only action wrote a file")
	}
	for _, action := range []string{"copy", "move"} {
		if _, err := readTools.invoke(nativeWorkspaceTool, json.RawMessage(fmt.Sprintf(`{"action":%q,"listing":1,"entry":1,"name":"extra.txt"}`, action))); err == nil {
			t.Fatalf("read-only action allowed %s", action)
		}
	}
	if _, err := os.Stat(filepath.Join(readWorkspace, "extra.txt")); !os.IsNotExist(err) {
		t.Fatalf("read-only side effect: %v", err)
	}
	if err := os.WriteFile(filepath.Join(directory, "withdrawn"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := tools.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"create","name":"extra.txt","content":"late"}`)); err == nil || !strings.Contains(err.Error(), "withdrawn") {
		t.Fatalf("withdrawn action bypassed original admission: %v", err)
	}
	for _, action := range []string{"copy", "move"} {
		if _, err := tools.invoke(nativeWorkspaceTool, json.RawMessage(fmt.Sprintf(`{"action":%q,"listing":1,"entry":1,"name":"extra.txt"}`, action))); err == nil || !strings.Contains(err.Error(), "withdrawn") {
			t.Fatalf("withdrawn action allowed %s: %v", action, err)
		}
	}
	if _, err := os.Stat(filepath.Join(workspace, "extra.txt")); !os.IsNotExist(err) {
		t.Fatalf("withdrawn action side effect: %v", err)
	}
}

func readNativeToolReplies(t *testing.T, directory, frames string, lastID int) string {
	t.Helper()
	input, peer := io.Pipe()
	defer input.Close()
	defer peer.Close()
	var output testkit.OutputBuffer
	var diagnostics bytes.Buffer
	done := make(chan int, 1)
	go func() {
		defer input.Close()
		done <- RunCommand([]string{"native-tools", directory}, input, &output, &diagnostics, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	}()
	if _, err := io.WriteString(peer, frames); err != nil {
		t.Fatal(err)
	}
	testkit.WaitOutput(t, &output, fmt.Sprintf(`"id":%d,`, lastID))
	if err := peer.Close(); err != nil {
		t.Fatal(err)
	}
	if code := <-done; code != 0 {
		t.Fatalf("MCP code %d: %s", code, &diagnostics)
	}
	return output.String()
}

func TestNativeWorkspaceSourceRemainsValidAfterContinuationPublishesFacts(t *testing.T) {
	t.Parallel()
	directory, workspace := nativeToolFixture(t)
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	jsondoc.Object(request)["read_only"] = true
	materialPath := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "path"))
	if err := writeAtomicJSON(materialPath, worker.Material{ReadOnly: true, Input: workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, Handler: "engine.gate.v3", Provider: "claude", Pending: workflow.PendingAction{ActionID: "issued-action"}, Validation: &workflow.ValidationInput{Workspace: &workflow.NativeResource{Path: workspace}}}}); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	listWorkspace := func(directory string, listing int) {
		t.Helper()
		call := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"workspace","arguments":{"action":"list"},"_meta":{"original":"native-context"}}}` + "\n"
		var output, diagnostics bytes.Buffer
		if code := NativeTools(directory, strings.NewReader(call), &output, &diagnostics, ExecutionServices{AdmitWorkspace: nativeToolAdmission}); code != 0 {
			t.Fatalf("workspace list: %d %s", code, &diagnostics)
		}
		reply, err := jsondoc.Decode(output.Bytes())
		result := jsondoc.Get(reply, "result")
		content := jsondoc.List(jsondoc.Get(result, "content"))
		if err != nil || intOf(jsondoc.Get(reply, "id")) != 7 || jsondoc.Get(result, "isError") != false || len(content) != 1 {
			t.Fatalf("workspace list reply: %s (%v)", output.Bytes(), err)
		}
		value, err := jsondoc.Decode([]byte(jsondoc.Text(jsondoc.Get(content[0], "text"))))
		if err != nil || intOf(jsondoc.Get(value, "listing")) != listing {
			t.Fatalf("expected workspace listing %d: %s (%v)", listing, output.Bytes(), err)
		}
	}
	listWorkspace(directory, 1)
	result := nativeSchemaSemanticRequest(t, directory, map[string]any{"findings": []any{}})
	if jsondoc.Get(result, "isError") != false {
		t.Fatalf("original semantic submission failed: %v", result)
	}
	for _, name := range []string{"native-source.json", "native-events.jsonl"} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := writeSubmittedAnswer(directory, "", ExecutionServices{}); err != nil {
		t.Fatal(err)
	}
	if got := readTestFile(t, filepath.Join(directory, "answer.json")); got != `{"findings":[]}` {
		t.Fatalf("original semantic result changed: %q", got)
	}
	source, err := evidenceSource(directory, "fixture", "native-session", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifyNativeSource(directory, source, "fixture", ExecutionServices{}); err != nil {
		t.Fatal(err)
	}
	if jsondoc.Get(jsondoc.Get(source, "files"), worker.ToolCallsFile) == nil || jsondoc.Get(jsondoc.Get(source, "files"), nativeToolContextFile) == nil {
		t.Fatal("original source omitted tools proof", source)
	}
	recorded, err := os.ReadFile(filepath.Join(directory, worker.ToolCallsFile))
	if err != nil {
		t.Fatal(err)
	}
	var originalCall map[string]any
	callDecoder := json.NewDecoder(bytes.NewReader(recorded))
	callDecoder.UseNumber()
	if err := callDecoder.Decode(&originalCall); err != nil {
		t.Fatal(err)
	}
	if jsondoc.Get(jsondoc.Get(jsondoc.Get(originalCall, "request"), "params"), "_meta") == nil || intOf(jsondoc.Get(jsondoc.Get(originalCall, "request"), "id")) != 7 {
		t.Fatal("native call context was discarded", string(recorded))
	}
	continued := filepath.Join(filepath.Dir(directory), "resume")
	if err := os.Mkdir(continued, 0755); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(continued, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	addWorkspaceFile(t, workspace, "later.txt")
	listWorkspace(continued, 3)
	if _, err := verifyNativeSource(directory, source, "fixture", ExecutionServices{}); err != nil {
		t.Fatalf("later appended facts invalidated completed source: %v", err)
	}
	replayed, err := evidenceSource(directory, "fixture", "native-session", nil)
	if err != nil || !jsondoc.ValuesEqual(replayed, source) {
		t.Fatalf("lost response rebound tool facts: %v", err)
	}
	context, err := readJSONFile(filepath.Join(directory, nativeToolContextFile))
	if err != nil {
		t.Fatal(err)
	}
	jsondoc.Object(context)["workspace"] = t.TempDir()
	if err := writeAtomicJSON(filepath.Join(directory, nativeToolContextFile), context); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyNativeSource(directory, source, "fixture", ExecutionServices{}); err == nil {
		t.Fatal("source accepted changed tool authority")
	}
}

func TestNativeWorkspaceComparisonUsesIssuedSnapshots(t *testing.T) {
	t.Parallel()
	workspace, _ := nativePathsFixture(t)
	provider := vcs.New(workspace, nil)
	base, err := provider.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "left.txt"), []byte("candidate\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := provider.Track([]string{"left.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := provider.Commit("candidate source", "HEAD"); err != nil {
		t.Fatal(err)
	}
	head, err := provider.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	materialPath := filepath.Join(directory, "material.json")
	material := worker.Material{ReadOnly: true, Input: workflow.WorkerInput{VCS: "git", Pending: workflow.PendingAction{ActionID: "gate-action"}, Validation: &workflow.ValidationInput{Workspace: &workflow.NativeResource{Path: workspace}, Gate: &workflow.GateInput{BaseSnapshot: base, Candidate: qa.ValidationCandidate{Identity: head}}}}}
	if err := writeAtomicJSON(materialPath, material); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), map[string]any{"workspace": workspace, "read_only": true, "engine": map[string]any{"workerMaterial": map[string]any{"path": materialPath, "actionId": "gate-action"}}}); err != nil {
		t.Fatal(err)
	}
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "left.txt"), []byte("later workspace edit\n"), 0600); err != nil {
		t.Fatal(err)
	}
	comparison := callWorkspace(t, tools, `{"action":"comparison"}`)
	rows := comparison["changes"].([]any)
	if len(rows) != 1 {
		t.Fatalf("issued range: %v", rows)
	}
	row := rows[0].(map[string]any)
	if row["path"] != "left.txt" || comparedText(row, "before") != "initial\n" || comparedText(row, "after") != "candidate\n" {
		t.Fatalf("tool read a later workspace or wrong range: %v", row)
	}
	if row["entry"] != nil || row["baseText"] != nil || row["text"] != nil {
		t.Fatal("comparison duplicates file content", row)
	}
	if _, err := tools.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"comparison","base":"different"}`)); err == nil {
		t.Fatal("model supplied a mechanical snapshot reference")
	}
}

func TestNativeWorkspaceComparisonPreservesSliceAndMergedRanges(t *testing.T) {
	t.Parallel()
	workspace, _ := nativePathsFixture(t)
	provider := vcs.New(workspace, nil)
	git := func(args ...string) string {
		t.Helper()
		out, err := (vcs.ExecRunner{}).Run(workspace, "git", args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	commit := func(path, content string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(workspace, path), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if err := provider.Track([]string{path}); err != nil {
			t.Fatal(err)
		}
		if err := provider.Commit("Native comparison input", "HEAD"); err != nil {
			t.Fatal(err)
		}
		return git("rev-parse", "HEAD")
	}
	base := git("rev-parse", "HEAD")
	source := commit("shared.txt", "slice source\n")
	first := commit("left.txt", "first slice\n")
	git("reset", "--hard", source)
	second := commit("right.txt", "second slice\n")
	git("merge", "--no-ff", "--no-edit", first)
	merged := commit("integration.txt", "integration only\n")
	directory := t.TempDir()
	materialPath := filepath.Join(directory, "material.json")
	material := map[string]any{"readOnly": true, "input": map[string]any{"vcs": "git", "pending": map[string]any{"actionId": "merge-review"}, "validation": map[string]any{
		"workspace": map[string]any{"path": workspace}, "gate": map[string]any{"baseSnapshot": base, "candidate": map[string]any{"identity": merged}, "slices": []any{
			map[string]any{"slice": "left", "baseSnapshot": source, "snapshot": first},
			map[string]any{"slice": "right", "baseSnapshot": source, "snapshot": second},
		}},
	}}}
	if err := writeAtomicJSON(materialPath, material); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), map[string]any{"workspace": workspace, "read_only": true, "engine": map[string]any{"workerMaterial": map[string]any{"path": materialPath, "actionId": "merge-review"}}}); err != nil {
		t.Fatal(err)
	}
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "left.txt"), []byte("later workspace\n"), 0600); err != nil {
		t.Fatal(err)
	}
	comparison := callWorkspace(t, tools, `{"action":"comparison"}`)
	if len(comparison["changes"].([]any)) != 4 {
		t.Fatal("main comparison lost the integration-only change", comparison)
	}
	slices, ok := comparison["slices"].([]any)
	if !ok || len(slices) != 2 {
		t.Fatal("issued slices are missing from native comparison", comparison)
	}
	for i, expected := range []struct{ slice, path, content string }{{"left", "left.txt", "first slice\n"}, {"right", "right.txt", "second slice\n"}} {
		child := slices[i].(map[string]any)
		rows := child["changes"].([]any)
		if child["slice"] != expected.slice || len(rows) != 1 {
			t.Fatal("slice comparison reused another range", child)
		}
		row := rows[0].(map[string]any)
		if row["path"] != expected.path || comparedText(row, "before") != "initial\n" || comparedText(row, "after") != expected.content {
			t.Fatal("slice comparison used master base, merged source or live bytes", row)
		}
	}
}

func TestNativeWorkspaceParallelProcessesAllocateOriginalFactsInAdmissionWindow(t *testing.T) {
	t.Parallel()
	directory, workspace := nativeToolFixture(t)
	addWorkspaceFile(t, workspace, "source.txt")
	var window sync.Mutex
	admit := func(directory string, request map[string]any) (worker.WorkspaceAccess, error) {
		if _, err := nativeToolAdmission(directory, request); err != nil {
			return worker.WorkspaceAccess{}, err
		}
		window.Lock()
		return worker.WorkspaceAccess{Release: window.Unlock}, nil
	}
	first, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: admit})
	if err != nil {
		t.Fatal(err)
	}
	second, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: admit})
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan int, 2)
	errors := make(chan error, 2)
	for arguments, tools := range map[string]*nativeWorkspaceTools{`{"action":"list"}`: first, `{"action":"search","query":"absent"}`: second} {
		go func() {
			value, err := tools.invoke(nativeWorkspaceTool, json.RawMessage(arguments))
			if err != nil {
				errors <- err
				return
			}
			results <- value.(map[string]any)["listing"].(int)
		}()
	}
	seen := map[int]bool{}
	for range 2 {
		select {
		case value := <-results:
			seen[value] = true
		case err := <-errors:
			t.Fatal(err)
		}
	}
	if !seen[1] || !seen[2] {
		t.Fatalf("two original calls reused a published identity: %v", seen)
	}
	recovered, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: admit})
	if err != nil || len(recovered.facts) != 2 {
		t.Fatalf("actual published facts: %+v %v", recovered, err)
	}
}

func workspaceMCP(t *testing.T, directory string, args map[string]any) (map[string]any, bool) {
	t.Helper()
	frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "workspace", "arguments": args}})
	if err != nil {
		t.Fatal(err)
	}
	var output, errors bytes.Buffer
	if code := RunCommand([]string{"native-tools", directory}, bytes.NewReader(frame), &output, &errors, ExecutionServices{AdmitWorkspace: nativeToolAdmission}); code != 0 {
		t.Fatalf("public MCP: %d %s", code, &errors)
	}
	var reply map[string]any
	decoder := json.NewDecoder(&output)
	decoder.UseNumber()
	if err := decoder.Decode(&reply); err != nil {
		t.Fatal(err)
	}
	result := jsondoc.Object(reply["result"])
	content := jsondoc.List(result["content"])
	if len(content) != 1 {
		t.Fatalf("actual MCP reply: %v", reply)
	}
	if result["isError"] == true {
		return map[string]any{"error": jsondoc.Get(content[0], "text")}, true
	}
	var body map[string]any
	decoder = json.NewDecoder(strings.NewReader(jsondoc.Text(jsondoc.Get(content[0], "text"))))
	decoder.UseNumber()
	if err := decoder.Decode(&body); err != nil {
		t.Fatal(err)
	}
	return body, false
}

func TestNativeWorkspaceRemovePreservesSymlinkTargets(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"file", "directory", "dangling"} {
		t.Run(kind, func(t *testing.T) {
			directory, workspace := nativeToolFixture(t)
			target := filepath.Join(workspace, "target")
			if kind == "file" {
				if err := os.WriteFile(target, []byte("target bytes\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "directory" {
				if err := os.Mkdir(target, 0755); err != nil {
					t.Fatal(err)
				}
			}
			link := filepath.Join(workspace, "link")
			if err := os.Symlink("target", link); err != nil {
				t.Fatal(err)
			}
			listing, failed := workspaceMCP(t, directory, map[string]any{"action": "list"})
			if failed {
				t.Fatal(listing)
			}
			var entry any
			for _, choice := range jsondoc.List(listing["entries"]) {
				if jsondoc.Get(choice, "name") == "link" {
					entry = jsondoc.Get(choice, "entry")
				}
			}
			if entry == nil {
				t.Fatal("original listing omitted link", listing)
			}
			removed, failed := workspaceMCP(t, directory, map[string]any{"action": "remove", "listing": listing["listing"], "entry": entry})
			if failed || removed["removed"] != true {
				t.Fatalf("original link removal: %v %v", removed, failed)
			}
			if _, err := os.Lstat(link); !os.IsNotExist(err) {
				t.Fatalf("selected directory entry remains: %v", err)
			}
			if kind == "file" {
				body, err := os.ReadFile(target)
				if err != nil || string(body) != "target bytes\n" {
					t.Fatalf("removed target instead of link: %q %v", body, err)
				}
			}
			if kind == "directory" {
				info, err := os.Stat(target)
				if err != nil || !info.IsDir() {
					t.Fatalf("removed target directory: %v", err)
				}
			}
			if kind == "dangling" {
				if _, err := os.Stat(target); !os.IsNotExist(err) {
					t.Fatalf("dangling target was created: %v", err)
				}
			}
		})
	}
}

func TestNativeWorkspaceSymlinkReadAndReplaceUseOriginalTarget(t *testing.T) {
	t.Parallel()
	directory, workspace := nativeToolFixture(t)
	if err := os.WriteFile(filepath.Join(workspace, "target"), []byte("before\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target", filepath.Join(workspace, "link")); err != nil {
		t.Fatal(err)
	}
	listing, failed := workspaceMCP(t, directory, map[string]any{"action": "list"})
	if failed {
		t.Fatal(listing)
	}
	var entry any
	for _, choice := range jsondoc.List(listing["entries"]) {
		if jsondoc.Get(choice, "name") == "link" {
			entry = jsondoc.Get(choice, "entry")
		}
	}
	read, failed := workspaceMCP(t, directory, map[string]any{"action": "read", "listing": listing["listing"], "entry": entry})
	if failed || !jsondoc.ValuesEqual(read["lines"], []any{"before\n"}) {
		t.Fatalf("link target read: %v", read)
	}
	replaced, failed := workspaceMCP(t, directory, map[string]any{"action": "replace", "read": read["read"], "from": 1, "to": 1, "content": "after\n"})
	if failed || replaced["written"] != true {
		t.Fatalf("link target edit: %v", replaced)
	}
	body, err := os.ReadFile(filepath.Join(workspace, "target"))
	if err != nil || string(body) != "after\n" {
		t.Fatalf("original target edit: %q %v", body, err)
	}
	if link, err := os.Readlink(filepath.Join(workspace, "link")); err != nil || link != "target" {
		t.Fatalf("link entry was replaced: %q %v", link, err)
	}
}

func TestNativeGateToolsExcludeOwnedContentAcrossResume(t *testing.T) {
	t.Parallel()
	workspace, _ := nativePathsFixture(t)
	owned := "checks/recipe.md"
	files := map[string]string{owned: "QA case body before\n", "developer_test.txt": "ordinary developer test before\n"}
	for name, body := range files {
		path := filepath.Join(workspace, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	provider := vcs.New(workspace, nil)
	if err := provider.Track([]string{owned, "developer_test.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := provider.Commit("fixture base", "HEAD"); err != nil {
		t.Fatal(err)
	}
	base, err := provider.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte(strings.ReplaceAll(body, "before", "after")), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := provider.Track([]string{owned, "developer_test.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := provider.Commit("fixture candidate", "HEAD"); err != nil {
		t.Fatal(err)
	}
	head, err := provider.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(owned, filepath.Join(workspace, "alias")); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"engine.gate.v3", "engine.qa.review.rationale.v2"} {
		t.Run(role, func(t *testing.T) {
			owner := t.TempDir()
			directory := filepath.Join(owner, "call")
			if err := os.Mkdir(directory, 0700); err != nil {
				t.Fatal(err)
			}
			validation := &workflow.ValidationInput{Workspace: &workflow.NativeResource{Path: workspace}}
			if role == "engine.gate.v3" {
				validation.Gate = &workflow.GateInput{BaseSnapshot: base, Candidate: qa.ValidationCandidate{Identity: head}, TestOwnedPaths: []string{owned}}
			} else {
				validation.ReviewBase = base
				validation.ReviewArtifact = &workflow.CandidateEvidence{Identity: head}
			}
			materialPath := filepath.Join(owner, "material.json")
			material := worker.Material{ReadOnly: true, Input: workflow.WorkerInput{Handler: role, VCS: "git", Pending: workflow.PendingAction{ActionID: role}, Validation: validation}}
			if err := writeAtomicJSON(materialPath, material); err != nil {
				t.Fatal(err)
			}
			request := map[string]any{"workspace": workspace, "read_only": true, "engine": map[string]any{"workerMaterial": map[string]any{"path": materialPath, "actionId": role}}}
			if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			rpc := func(arguments map[string]any) (map[string]any, bool) {
				t.Helper()
				raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": "workspace", "arguments": arguments}})
				var out, errout bytes.Buffer
				if code := NativeTools(directory, bytes.NewReader(raw), &out, &errout, ExecutionServices{AdmitWorkspace: nativeToolAdmission}); code != 0 {
					t.Fatalf("RPC %d: %s", code, errout.String())
				}
				var response map[string]any
				if err := json.Unmarshal(out.Bytes(), &response); err != nil {
					t.Fatal(err)
				}
				result := jsondoc.Object(response["result"])
				if result["isError"] == true {
					return nil, true
				}
				var value map[string]any
				if err := json.Unmarshal([]byte(jsondoc.Text(jsondoc.Get(jsondoc.List(result["content"])[0], "text"))), &value); err != nil {
					t.Fatal(err)
				}
				return value, false
			}
			searched, failed := rpc(map[string]any{"action": "search", "query": "QA case"})
			if failed || (len(jsondoc.List(searched["matches"])) == 0) != (role == "engine.gate.v3") {
				t.Fatal("search violates the original test-owned role boundary", role, searched)
			}
			comparison, failed := rpc(map[string]any{"action": "comparison"})
			if failed {
				t.Fatal("issued comparison failed")
			}
			var ownedRow map[string]any
			for _, row := range jsondoc.List(comparison["changes"]) {
				if jsondoc.Get(row, "path") == owned {
					ownedRow = jsondoc.Object(row)
				}
				if jsondoc.Get(row, "path") == "developer_test.txt" && comparedText(row, "after") != "ordinary developer test after\n" {
					t.Fatal("ordinary test content hidden", row)
				}
			}
			if ownedRow == nil {
				t.Fatal("owned path identity disappeared", comparison)
			}
			if role == "engine.gate.v3" {
				if len(ownedRow) != 3 || ownedRow["testOwned"] != true {
					t.Fatalf("gate comparison leaks owned body or metadata: %v", ownedRow)
				}
			} else if comparedText(ownedRow, "after") != "QA case body after\n" {
				t.Fatal("QA reviewer lost owned body", ownedRow)
			}
			listing, failed := rpc(map[string]any{"action": "list"})
			if failed {
				t.Fatal("root listing failed")
			}
			entries := map[string]map[string]any{}
			for _, entry := range jsondoc.List(listing["entries"]) {
				entries[jsondoc.Text(jsondoc.Get(entry, "name"))] = jsondoc.Object(entry)
			}
			checks, failed := rpc(map[string]any{"action": "list", "listing": listing["listing"], "entry": entries["checks"]["entry"]})
			if failed {
				t.Fatal("owned parent directory hidden")
			}
			entry := jsondoc.Object(jsondoc.List(checks["entries"])[0])
			if role == "engine.gate.v3" && entry["testOwned"] != true {
				t.Fatal("listing lost exclusion ownership", entry)
			}
			_, failed = rpc(map[string]any{"action": "read", "listing": checks["listing"], "entry": entry["entry"]})
			if failed != (role == "engine.gate.v3") {
				t.Fatal("owned read violates role boundary", role, failed)
			}
			ordinary, failed := rpc(map[string]any{"action": "read", "listing": listing["listing"], "entry": entries["developer_test.txt"]["entry"]})
			if failed || !strings.Contains(fmt.Sprint(ordinary["lines"]), "ordinary developer test after") {
				t.Fatal("ordinary developer tests not readable", ordinary)
			}
			_, failed = rpc(map[string]any{"action": "read", "listing": listing["listing"], "entry": entries["alias"]["entry"]})
			if failed != (role == "engine.gate.v3") {
				t.Fatal("resolved owned alias violates role boundary", role)
			}
			tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
			if err != nil {
				t.Fatal(err)
			}
			_, directErr := tools.path(owned, true)
			if (directErr != nil) != (role == "engine.gate.v3") {
				t.Fatal("direct owned path violates role boundary")
			}
			facts := append([]nativeToolFact(nil), tools.facts...)
			continued := filepath.Join(owner, "continued")
			if err := os.Mkdir(continued, 0700); err != nil {
				t.Fatal(err)
			}
			if err := writeAtomicJSON(filepath.Join(continued, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			directory = continued
			_, failed = rpc(map[string]any{"action": "read", "listing": checks["listing"], "entry": entry["entry"]})
			if failed != (role == "engine.gate.v3") {
				t.Fatal("resumed owned read violates role boundary")
			}
			resumed, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
			if err != nil {
				t.Fatal(err)
			}
			for i, original := range facts {
				if !reflect.DeepEqual(resumed.facts[i], original) {
					t.Fatal("resume changed published fact identity")
				}
			}
			if role == "engine.gate.v3" {
				for _, fact := range resumed.facts {
					if bytes.Contains(fact.Content, []byte("QA case body")) {
						t.Fatal("gate location facts contain QA body")
					}
				}
				for _, job := range []string{filepath.Join(owner, "call"), continued} {
					for _, file := range []string{worker.ToolCallsFile, nativeToolContextFile} {
						body, err := os.ReadFile(filepath.Join(job, file))
						if err != nil {
							t.Fatal(err)
						}
						if bytes.Contains(body, []byte("QA case body")) {
							t.Fatal("gate original RPC receipt/context leaks QA body", file)
						}
					}
				}
			}
		})
	}
}

func TestNativeWorkspaceTestSymbolsBindOriginalReadAndRealExecution(t *testing.T) {
	t.Parallel()
	directory, workspace := nativeToolFixture(t)
	body := "package sample\nimport (\"testing\"; \"os\")\nfunc helper() {}\nfunc TestWrong(t *testing.T) { t.Fatal(\"wrong test executed\") }\nfunc TestChosen(t *testing.T) { if err := os.WriteFile(\"selected.txt\", []byte(\"chosen\"), 0600); err != nil { t.Fatal(err) } }\n"
	for name, value := range map[string]string{"sample_test.go": body, "go.mod": "module sample\ngo 1.22\n"} {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	listing := callWorkspace(t, tools, `{"action":"list"}`)
	entry := 0
	for _, row := range listing["entries"].([]any) {
		if jsondoc.Get(row, "name") == "sample_test.go" {
			entry = jsondoc.Get(row, "entry").(int)
		}
	}
	read := callWorkspace(t, tools, fmt.Sprintf(`{"action":"read","listing":%d,"entry":%d}`, listing["listing"].(int), entry))
	choices := read["testSymbols"].([]map[string]any)
	if len(choices) != 2 || choices[0]["name"] != "TestWrong" || choices[1]["name"] != "TestChosen" || choices[1]["symbol"] != 2 {
		t.Fatal("published symbol choices did not match full source declarations", choices)
	}
	originalRead := read["read"].(int)
	// A later read has different ordinal positions; the case selects its original read.
	body = strings.Replace(body, "func helper() {}\n", "func helper() {}\nfunc TestCreated(t *testing.T) {}\n", 1)
	if err := os.WriteFile(filepath.Join(workspace, "sample_test.go"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	created := callWorkspace(t, tools, fmt.Sprintf(`{"action":"read","listing":%d,"entry":%d}`, listing["listing"].(int), entry))
	if len(created["testSymbols"].([]map[string]any)) != 3 {
		t.Fatal("new code symbol was not published")
	}
	resumed, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	facts := make([]worker.LocationFact, 0, len(resumed.facts))
	for _, fact := range resumed.facts {
		facts = append(facts, worker.LocationFact{Kind: fact.Kind, Paths: fact.Paths, Content: fact.Content})
	}
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, RunID: "run", Handler: "engine.qa.design.v6", Provider: "host", Pending: workflow.PendingAction{ActionID: "action", AttemptID: "attempt"}, Validation: &workflow.ValidationInput{Manifest: qa.AcceptanceManifest{Binding: qa.ManifestBinding{ReviewKind: qa.ReviewWhitebox}}}}
	raw := []byte(fmt.Sprintf(`{"cases":[{"scenario":"SUCCESS","oracle":"selected.txt contains chosen","test":{"read":%d,"symbol":2}}],"coverage":[]}`, originalRead))
	event, err := worker.DecodeResultWithFacts(input, "result", raw, "original-output", []string{}, facts)
	if err != nil {
		t.Fatal(err)
	}
	newRaw := []byte(fmt.Sprintf(`{"cases":[{"scenario":"SUCCESS","oracle":"created test passes","test":{"read":%d,"symbol":1}}],"coverage":[]}`, created["read"].(int)))
	newEvent, err := worker.DecodeResultWithFacts(input, "created-result", newRaw, "created-output", []string{}, facts)
	if err != nil || newEvent.Result.Validation.Manifest.Cases[0].TestRef != "sample_test.go::TestCreated" {
		t.Fatal("created code lost its symbol selection", err)
	}
	qaCase := event.Result.Validation.Manifest.Cases[0]
	if qaCase.TestRef != "sample_test.go::TestChosen" {
		t.Fatal("result used another read's symbol table", qaCase.TestRef)
	}
	if err := validateSelectedGoTestSource(workspace, qaCase.TestRef); err != nil {
		t.Fatal("selected test declaration is invalid", err)
	}
	operation, err := qa.GoTestOperation(qaCase.TestRef)
	if err != nil {
		t.Fatal("selected test cannot execute", err)
	}
	cmd := exec.Command(operation.Operation.Argv[0], operation.Operation.Argv[1:]...)
	cmd.Dir = filepath.Join(workspace, operation.Directory)
	output, err := cmd.CombinedOutput()
	if err != nil || qa.GoTestExecutionResult(output, operation.GoTestName) != "pass" {
		t.Fatalf("original selected test did not actually pass: %v\n%s", err, output)
	}
	value, err := os.ReadFile(filepath.Join(workspace, "selected.txt"))
	if err != nil || string(value) != "chosen" {
		t.Fatal("actual selected test side effect differs", err)
	}
	t.Logf("read=%d symbol=2 original=%s actual Go event=pass persisted=%q", originalRead, qaCase.TestRef, value)
}

func TestNativeRequirementReaderReturnsBoundOriginalLinesAfterWorkspaceChanges(t *testing.T) {
	t.Parallel()
	directory, workspace := nativeToolFixture(t)
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	path := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "path"))
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var material worker.Material
	if err := json.Unmarshal(body, &material); err != nil {
		t.Fatal(err)
	}
	material.Input.RequirementDocument.Path = "requirements.md"
	material.Input.RequirementDocument.ContentDigest = "bound-original"
	material.Input.RequirementDocument.Content = "# Original\n完整确认正文。\n尾行。\n"
	material.Input.Scope = &workflow.WorkerScope{Owner: "slice-2", AcceptanceOwners: map[string]string{"AC-001": "slice-1", "AC-002": "slice-2", "AC-003": "master-merge"}}
	originalScope := material.Input.Scope
	os.WriteFile(filepath.Join(workspace, "requirements.md"), []byte("unconfirmed edits"), 0600)
	for _, handler := range []string{"engine.development.batch.v6", "engine.gate.v3", "engine.validation.observation.v3", "engine.repair.v7", "engine.repair.verify.v2"} {
		t.Run(handler, func(t *testing.T) {
			material.Input.Handler = handler
			if err := writeAtomicJSON(path, material); err != nil {
				t.Fatal(err)
			}
			tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(tools.material.Input.Scope, originalScope) {
				t.Fatal("bound child owner/sibling/merge responsibilities changed")
			}
			full := callWorkspace(t, tools, `{"action":"requirement"}`)
			if full["contentDigest"] != "bound-original" || strings.Join(full["lines"].([]string), "") != material.Input.RequirementDocument.Content {
				t.Fatalf("original material missing: %v", full)
			}
			partial := callWorkspace(t, tools, `{"action":"requirement","from":2,"to":2}`)
			if !reflect.DeepEqual(partial["lines"], []string{"完整确认正文。\n"}) || partial["total"] != 3 {
				t.Fatalf("wrong original line range: %v", partial)
			}
			if _, err := tools.invoke(nativeWorkspaceTool, json.RawMessage(`{"action":"requirement","from":2,"to":9}`)); err == nil {
				t.Fatal("out-of-range original read accepted")
			}
		})
	}
}

func TestNativeWorkspaceCopiesOriginalLineRangesAndBasenames(t *testing.T) {
	t.Parallel()
	directory, workspace := nativeToolFixture(t)
	original := "first\r\n中文 \"existing\"\r\nlast\r\n"
	if err := os.WriteFile(filepath.Join(workspace, "source.go"), []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "target.go"), []byte("prefix\nend\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(workspace, "destination"), 0700); err != nil {
		t.Fatal(err)
	}
	invoke := func(value any) map[string]any {
		t.Helper()
		wire, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": nativeWorkspaceTool, "arguments": value}})
		var out, errout bytes.Buffer
		if code := NativeTools(directory, bytes.NewReader(wire), &out, &errout, ExecutionServices{AdmitWorkspace: nativeToolAdmission}); code != 0 {
			t.Fatal(errout.String())
		}
		reply, err := jsondoc.Decode(out.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		result := jsondoc.Get(reply, "result")
		if jsondoc.Get(result, "isError") != false {
			t.Fatal(jsondoc.Text(result))
		}
		content := jsondoc.Text(jsondoc.Get(jsondoc.List(jsondoc.Get(result, "content"))[0], "text"))
		body, err := jsondoc.Decode([]byte(content))
		if err != nil {
			t.Fatal(err)
		}
		return jsondoc.Object(body)
	}
	list := invoke(map[string]any{"action": "list"})
	listing := list["listing"]
	entries := map[string]any{}
	for _, item := range jsondoc.List(list["entries"]) {
		entries[jsondoc.Text(jsondoc.Get(item, "name"))] = jsondoc.Get(item, "entry")
	}
	source := invoke(map[string]any{"action": "read", "listing": listing, "entry": entries["source.go"]})
	target := invoke(map[string]any{"action": "read", "listing": listing, "entry": entries["target.go"]})
	invoke(map[string]any{"action": "copy-range", "sourceRead": source["read"], "sourceFrom": 2, "sourceTo": 2, "read": target["read"], "from": 2, "to": 1})
	if body, err := os.ReadFile(filepath.Join(workspace, "target.go")); err != nil || string(body) != "prefix\n中文 \"existing\"\r\nend\n" {
		t.Fatalf("original range changed: %q %v", body, err)
	}
	invoke(map[string]any{"action": "copy", "listing": listing, "entry": entries["source.go"], "targetListing": listing, "targetEntry": entries["destination"]})
	if body, err := os.ReadFile(filepath.Join(workspace, "destination", "source.go")); err != nil || string(body) != original {
		t.Fatal("original basename or bytes changed", err)
	}
	if body, _ := os.ReadFile(filepath.Join(workspace, "source.go")); string(body) != original {
		t.Fatal("copy altered source bytes")
	}
}

// Program-owned fact paths are published with canonical separators: a nested
// file reached only by listing/read ordinals must assemble a test reference
// that coverage validation and the real go tool accept.
func TestNativeWorkspacePublishesCanonicalNestedTestPaths(t *testing.T) {
	t.Parallel()
	directory, workspace := nativeToolFixture(t)
	body := "package labelctl\nimport (\"testing\"; \"os\")\nfunc TestWrong(t *testing.T) { t.Fatal(\"wrong test executed\") }\nfunc TestChosen(t *testing.T) { if err := os.WriteFile(\"selected.txt\", []byte(\"chosen\"), 0600); err != nil { t.Fatal(err) } }\n"
	if err := os.MkdirAll(filepath.Join(workspace, "cmd", "labelctl"), 0755); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{filepath.Join("cmd", "labelctl", "main_test.go"): body, "go.mod": "module labelctl\ngo 1.22\n"} {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	entry := func(list map[string]any, name string) int {
		t.Helper()
		for _, row := range list["entries"].([]any) {
			if jsondoc.Get(row, "name") == name {
				return jsondoc.Get(row, "entry").(int)
			}
		}
		t.Fatalf("published listing lacks %s: %v", name, list)
		return 0
	}
	rootList := callWorkspace(t, tools, `{"action":"list"}`)
	cmdList := callWorkspace(t, tools, fmt.Sprintf(`{"action":"list","listing":%d,"entry":%d}`, rootList["listing"].(int), entry(rootList, "cmd")))
	nested := callWorkspace(t, tools, fmt.Sprintf(`{"action":"list","listing":%d,"entry":%d}`, cmdList["listing"].(int), entry(cmdList, "labelctl")))
	read := callWorkspace(t, tools, fmt.Sprintf(`{"action":"read","listing":%d,"entry":%d}`, nested["listing"].(int), entry(nested, "main_test.go")))
	choices := read["testSymbols"].([]map[string]any)
	if len(choices) != 2 || choices[0]["name"] != "TestWrong" || choices[1]["name"] != "TestChosen" || choices[1]["symbol"] != 2 {
		t.Fatal("published symbol choices did not match nested source declarations", choices)
	}
	originalRead := read["read"].(int)
	resumed, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	persisted := resumed.facts[originalRead-1]
	if persisted.Kind != "read" || len(persisted.Paths) != 1 || persisted.Paths[0] != "cmd/labelctl/main_test.go" {
		t.Fatal("persisted read fact lost the canonical nested path", persisted.Paths)
	}
	if nestedList := resumed.facts[nested["listing"].(int)-1]; !slices.Contains(nestedList.Paths, "cmd/labelctl/main_test.go") {
		t.Fatal("persisted listing fact lost the canonical nested path", nestedList.Paths)
	}
	facts := make([]worker.LocationFact, 0, len(resumed.facts))
	for _, fact := range resumed.facts {
		facts = append(facts, worker.LocationFact{Kind: fact.Kind, Paths: fact.Paths, Content: fact.Content})
	}
	binding := qa.SourceBinding{RunID: "run", RequirementRevision: "req", SolutionRevision: "sol"}
	input := workflow.WorkerInput{InputCodec: workflow.WorkerInputCodec, OutputCodec: worker.OutputCodec, RunID: "run", Handler: "engine.qa.design.v6", Provider: "host", Pending: workflow.PendingAction{ActionID: "action", AttemptID: "attempt"}, Validation: &workflow.ValidationInput{Manifest: qa.AcceptanceManifest{Binding: qa.ManifestBinding{SourceBinding: binding, ReviewKind: qa.ReviewWhitebox, RouteScope: "route-scope", TopologyScope: "master"}, Sources: []string{"REQ"}, Points: []qa.AcceptancePoint{{PointID: "P-1", ObservableBehavior: "chosen test runs", Oracle: "selected.txt contains chosen"}}}, SourcePoints: []workflow.SourcePoint{{SourceID: "REQ", PointID: "P-1"}}}}
	raw := []byte(fmt.Sprintf(`{"cases":[{"scenario":"SUCCESS","oracle":"selected.txt contains chosen","files":[{"read":%d}],"test":{"read":%d,"symbol":2}}],"coverage":[[1]]}`, originalRead, originalRead))
	event, err := worker.DecodeResultWithFacts(input, "result", raw, "original-output", []string{}, facts)
	if err != nil {
		t.Fatal(err)
	}
	qaCase := event.Result.Validation.Manifest.Cases[0]
	if !reflect.DeepEqual(qaCase.Files, []string{"cmd/labelctl/main_test.go"}) {
		t.Fatal("assembled case files are not the canonical nested path", qaCase.Files)
	}
	if qaCase.TestRef != "cmd/labelctl/main_test.go::TestChosen" {
		t.Fatal("assembled test reference is not canonical", qaCase.TestRef)
	}
	contract := qa.CoverageContract{RequiredSources: qa.RequiredSources{Binding: binding, Sources: []qa.RequiredSource{{SourceID: "REQ", Category: qa.ProductRequirement, Applicability: qa.QAApplicability}}}, Manifests: []qa.AcceptanceManifest{*event.Result.Validation.Manifest}, Candidate: &qa.ValidationCandidate{Identity: "candidate"}}
	if err := contract.Validate(); err != nil {
		t.Fatal("assembled manifest fails ordinary contract validation", err)
	}
	if err := validateSelectedGoTestSource(workspace, qaCase.TestRef); err != nil {
		t.Fatal("selected test declaration is invalid", err)
	}
	operation, err := qa.GoTestOperation(qaCase.TestRef)
	if err != nil {
		t.Fatal("selected test cannot execute", err)
	}
	cmd := exec.Command(operation.Operation.Argv[0], operation.Operation.Argv[1:]...)
	cmd.Dir = filepath.Join(workspace, operation.Directory)
	output, err := cmd.CombinedOutput()
	if err != nil || qa.GoTestExecutionResult(output, operation.GoTestName) != "pass" {
		t.Fatalf("selected nested test did not actually pass: %v\n%s", err, output)
	}
	value, err := os.ReadFile(filepath.Join(workspace, "cmd", "labelctl", "selected.txt"))
	if err != nil || string(value) != "chosen" {
		t.Fatal("actual selected test side effect differs", err)
	}
	t.Logf("read=%d symbol=2 ref=%s persisted=%q", originalRead, qaCase.TestRef, persisted.Paths)
}

// serveContextTools adapts synchronous test peers to the context-aware server.
func serveContextTools(in io.Reader, out, errout io.Writer, schemas []any, call func(string, json.RawMessage, func(any) error, json.RawMessage) (any, error), record func(json.RawMessage, any) error) int {
	return mcp.ServeToolsWithContext(context.Background(), in, out, errout, schemas, func(_ context.Context, name string, args json.RawMessage, confirm func(any) error, meta json.RawMessage) (any, error) {
		return call(name, args, confirm, meta)
	}, record, nil)
}

func TestNativeToolContextSnapshotSurvivesLaterFacts(t *testing.T) {
	directory, workspace := nativeToolFixture(t)
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	callWorkspace(t, tools, `{"action":"list"}`)
	if err := tools.recordCall(json.RawMessage(`{}`), map[string]any{}); err != nil {
		t.Fatal(err)
	}
	before, err := nativeToolFacts(directory, readNativeRequest)
	if err != nil || len(before) != 1 {
		t.Fatal(before, err)
	}
	addWorkspaceFile(t, workspace, "later.txt")
	callWorkspace(t, tools, `{"action":"list"}`)
	saved, err := nativeToolFacts(directory, readNativeRequest)
	if err != nil || len(saved) != len(before) {
		t.Fatal(saved, err)
	}
	reopened, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	if err := reopened.recordCall(json.RawMessage(`{}`), map[string]any{}); err != nil {
		t.Fatal(err)
	}
	after, err := nativeToolFacts(directory, readNativeRequest)
	if err != nil || len(after) != 2 {
		t.Fatal(after, err)
	}
	body, err := os.ReadFile(filepath.Join(directory, nativeToolContextFile))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(body, []byte(`"facts"`)) {
		t.Fatal("context duplicates full history", string(body))
	}
}

func TestSharedToolFactsBindEachJobToItsRequest(t *testing.T) {
	first, workspace := nativeToolFixture(t)
	list := map[string]any{"action": "list"}
	nativeContextRPC(t, first, list)
	addWorkspaceFile(t, workspace, "first.txt")
	nativeContextRPC(t, first, list)
	second := filepath.Join(filepath.Dir(first), "continued")
	if err := os.Mkdir(second, 0755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(first, "native-request.json")
	request, err := readJSONFile(path)
	if err != nil {
		t.Fatal(err)
	}
	jsondoc.Object(request)["prompt"] = "Continue the issued action."
	if err := writeAtomicJSON(filepath.Join(second, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	addWorkspaceFile(t, workspace, "second.txt")
	nativeContextRPC(t, second, list)
	facts, err := nativeToolFacts(second, readNativeRequest)
	if err != nil || len(facts) != 3 || facts[0].Job != first || facts[2].Job != second || facts[0].RequestDigest == facts[2].RequestDigest {
		t.Fatal("shared context lost the different original jobs", facts, err)
	}
	for _, change := range []string{"action", "request"} {
		other := facts[1]
		if change == "action" {
			other.Action = "another-action"
		} else {
			other.RequestDigest = facts[2].RequestDigest
		}
		owner := nativeToolContext{Action: facts[2].Action, Workspace: facts[2].Workspace}
		verified := map[string]string{}
		if err := owner.verifyFact(second, facts[0], verified); err != nil {
			t.Fatal(err)
		}
		if err := owner.verifyFact(second, other, verified); err == nil {
			t.Fatal("an earlier fact authorized a different", change)
		}
	}
	if err := writeAtomicJSON(path, request); err != nil {
		t.Fatal(err)
	}
	if _, err := nativeToolFacts(second, readNativeRequest); err == nil || !strings.Contains(err.Error(), "differ from their original request") {
		t.Fatal("recovery accepted a replaced earlier job request", err)
	}
}

func TestNativeSearchPublishesMatchesWithoutFullRead(t *testing.T) {
	directory, workspace := nativeToolFixture(t)
	if err := os.WriteFile(filepath.Join(workspace, "sample.txt"), []byte(strings.Repeat("large unrelated line\n", 10000)+"needle\n"), 0600); err != nil {
		t.Fatal(err)
	}
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	result := callWorkspace(t, tools, `{"action":"search","query":"needle"}`)
	matches := result["matches"].([]map[string]any)
	if len(matches) != 1 || jsondoc.Get(matches[0], "entry") == nil {
		t.Fatal(result)
	}
	for _, fact := range tools.facts {
		if fact.Kind == "read" {
			t.Fatal("search eagerly publishes full document")
		}
	}
}

func TestNativeToolFactsWithoutIssuedActionSurviveInterleavedRecording(t *testing.T) {
	directory, workspace := nativeToolFixture(t)
	request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	ref := jsondoc.Object(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"))
	ref["actionId"] = ""
	body, err := os.ReadFile(jsondoc.Text(ref["path"]))
	if err != nil {
		t.Fatal(err)
	}
	var material worker.Material
	if err := json.Unmarshal(body, &material); err != nil {
		t.Fatal(err)
	}
	material.Input.Pending.ActionID = ""
	if err := writeAtomicJSON(jsondoc.Text(ref["path"]), material); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	services := ExecutionServices{AdmitWorkspace: nativeToolAdmission}
	first, err := newNativeWorkspaceTools(directory, services)
	if err != nil {
		t.Fatal(err)
	}
	second, err := newNativeWorkspaceTools(directory, services)
	if err != nil {
		t.Fatal(err)
	}
	callWorkspace(t, first, `{"action":"list"}`)
	addWorkspaceFile(t, workspace, "second.txt")
	callWorkspace(t, second, `{"action":"list"}`)
	if err := second.recordCall(json.RawMessage(`{}`), nil); err != nil {
		t.Fatal(err)
	}
	if err := first.recordCall(json.RawMessage(`{}`), nil); err != nil {
		t.Fatal(err)
	}
	facts, err := nativeToolFacts(directory, readNativeRequest)
	if err != nil || len(facts) != 2 {
		t.Fatal(facts, err)
	}
	reopened, err := newNativeWorkspaceTools(directory, services)
	if err != nil {
		t.Fatal(err)
	}
	addWorkspaceFile(t, workspace, "reopened.txt")
	callWorkspace(t, reopened, `{"action":"list"}`)
	if err := reopened.recordCall(json.RawMessage(`{}`), nil); err != nil {
		t.Fatal(err)
	}
	facts, err = nativeToolFacts(directory, readNativeRequest)
	if err != nil || len(facts) != 3 {
		t.Fatal(facts, err)
	}
	for _, fact := range facts {
		if fact.Action != "" || fact.Job != directory || fact.Kind != "listing" {
			t.Fatal(fact)
		}
	}
}

func validateSelectedGoTestSource(workspace, ref string) error {
	file, _, _ := strings.Cut(ref, "::")
	filename := filepath.Join(workspace, file)
	data, err := os.ReadFile(filename)
	if err != nil {
		return err
	}
	return qa.ValidateGoTestSource(filename, ref, data)
}
