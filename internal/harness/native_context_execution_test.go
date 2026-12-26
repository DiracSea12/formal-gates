package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
	"formal-gates/internal/prompts"
)

func TestNativeWorkspaceCallRetainsAdmissionAfterPeerDisconnect(t *testing.T) {
	directory, _ := nativeToolFixture(t)
	input, peer := io.Pipe()
	defer peer.Close()
	resume, finish := context.WithCancel(t.Context())
	defer finish()
	entered, released, recorded := make(chan struct{}), make(chan struct{}), make(chan struct{})
	services := ExecutionServices{
		AdmitWorkspace: func(string, map[string]any) (worker.WorkspaceAccess, error) {
			return worker.WorkspaceAccess{
				Release: func() { close(released) },
				Context: func() (worker.Material, *workflow.WorkerInput, error) {
					close(entered)
					<-resume.Done()
					return worker.Material{}, nil, errors.New("original context could not be loaded")
				},
			}, nil
		},
		EvidenceWindow: func(string, string, bool) (worker.WorkspaceAccess, error) {
			return worker.WorkspaceAccess{Release: func() {
				if resume.Err() != nil {
					close(recorded)
				}
			}}, nil
		},
	}
	output := immediateReplyWriter{write: func([]byte) (int, error) { return 0, io.ErrClosedPipe }}
	done := make(chan int, 1)
	go func() { done <- NativeTools(directory, input, output, io.Discard, services) }()
	if _, err := io.WriteString(peer, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"workspace","arguments":{"action":"context"}}}`+"\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("original workspace call did not enter its window")
	}
	if _, err := io.WriteString(peer, `{"jsonrpc":"2.0","id":2,"method":"ping"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code != 1 {
			t.Fatal("closed peer write did not fail the transport", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the closing transport blocked on the original call")
	}
	select {
	case <-released:
		t.Fatal("transport released the workspace while the original call still used it")
	default:
	}
	finish()
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("the original call did not release its window")
	}
	select {
	case <-recorded:
	case <-time.After(5 * time.Second):
		t.Fatal("the original call did not archive its result")
	}
	trace, err := os.ReadFile(filepath.Join(directory, worker.ToolCallsFile))
	if err != nil || !bytes.Contains(trace, []byte(`"id":1`)) || !bytes.Contains(trace, []byte(`"text":"original context could not be loaded"`)) {
		t.Fatal("the ended transport lost the original error", string(trace), err)
	}
}

func TestNativeManagedToolsUseAcceptedContinuationContext(t *testing.T) {
	fixture, workspace := nativeEditCheckFixture(t)
	request, err := readJSONFile(filepath.Join(fixture.directory, "native-request.json"))
	if err != nil {
		t.Fatal(err)
	}
	materialPath := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "path"))
	input := fixture.material.Input
	input.InputCodec, input.OutputCodec = workflow.WorkerInputCodec, worker.OutputCodec
	input.Provider, input.RunID, input.Pending.AttemptID = "codex", "original-run", "original-attempt"
	input.RequirementDocument.Content = "Create the confirmed production file and check every edit"
	command := input.Validation.Development.Batch.Checks[0].Command
	input.Validation.Development.Batch.Checks[0].Command = ""
	material, err := worker.Render(input, prompts.PromptCatalog{Actions: []prompts.PromptDefinition{{ID: "development-worker"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomicJSON(materialPath, material); err != nil {
		t.Fatal(err)
	}
	jsondoc.Object(request)["read_only"] = true
	if err := writeAtomicJSON(filepath.Join(fixture.directory, "native-request.json"), request); err != nil {
		t.Fatal(err)
	}
	originalMaterial := readBytes(t, materialPath)
	originalRequest := readBytes(t, filepath.Join(fixture.directory, "native-request.json"))
	window := false
	contextReads := 0
	services := ExecutionServices{
		AdmitWorkspace: func(directory string, request map[string]any) (worker.WorkspaceAccess, error) {
			if directory != fixture.directory || window {
				t.Fatal("execution window changed")
			}
			window = true
			return worker.WorkspaceAccess{
				Release: func() { window = false },
				Context: func() (worker.Material, *workflow.WorkerInput, error) {
					if !window {
						t.Fatal("tool context read outside the original execution window")
					}
					contextReads++
					return material, &input, nil
				},
				CheckSubmission: checkFixtureSubmission,
			}, nil
		},
	}
	tools, err := newNativeWorkspaceTools(fixture.directory, services)
	if err != nil {
		t.Fatal(err)
	}
	initialReadOnly := tools.readOnly
	contextRead := json.RawMessage(`{"action":"context","section":"development"}`)
	if result, err := tools.invoke(nativeWorkspaceTool, contextRead); err != nil || jsondoc.Get(result, "lines") == nil || contextReads != 1 {
		t.Fatal("workspace context did not reuse the admitted input", result, err, contextReads)
	}
	submission := mustJSON(t, map[string]any{"summary": "Prepared the original check", "remainingWork": "Create the production file", "commands": []string{command}})
	if result, err := tools.invoke(nativeSemanticTool, submission); err != nil || jsondoc.Get(result, "submitted") != true || contextReads != 2 {
		t.Fatal("semantic submission did not reuse the admitted input", result, err, contextReads)
	}
	create := json.RawMessage(`{"action":"create","name":"continued.txt","content":"accepted continuation"}`)
	if _, err := tools.invoke(nativeWorkspaceTool, create); err == nil {
		t.Fatal("preparation context wrote before acceptance")
	}
	if _, err := os.Stat(filepath.Join(workspace, "continued.txt")); !os.IsNotExist(err) {
		t.Fatal("refused preparation changed workspace", err)
	}
	input.Validation.Development.Result = &workflow.WorkerResult{WorkerResultPayload: workflow.WorkerResultPayload{Validation: &workflow.ValidationResult{Development: &workflow.DevelopmentEvidence{Commands: []string{command}}}}}
	if _, err := tools.invoke(nativeWorkspaceTool, create); err != nil {
		t.Fatal(err)
	}
	if body, err := os.ReadFile(filepath.Join(workspace, "continued.txt")); err != nil || string(body) != "accepted continuation" {
		t.Fatal("accepted continuation content", string(body), err)
	}
	if !initialReadOnly || tools.readOnly || window {
		t.Fatal("accepted current context was not projected or execution window leaked")
	}
	input.Validation.Development.Result.Validation.Development.Commands[0] = "later-command"
	if err := verifyEditCheckFacts(tools.facts); err != nil {
		t.Fatal("original edit checks depended on later context", err)
	}
	if body, err := os.ReadFile(filepath.Join(workspace, ".gates", "tmp", "check-count")); err != nil || string(body) != "x" {
		t.Fatal("original edit check did not execute exactly once", string(body), err)
	}
	if !bytes.Equal(originalMaterial, readBytes(t, materialPath)) || !bytes.Equal(originalRequest, readBytes(t, filepath.Join(fixture.directory, "native-request.json"))) {
		t.Fatal("current context changed immutable signed inputs")
	}
	var response, stderr bytes.Buffer
	beforeCall := contextReads
	requestBody := mustJSON(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": nativeWorkspaceTool, "arguments": contextRead}})
	code := NativeTools(fixture.directory, bytes.NewReader(requestBody), &response, &stderr, services)
	reply, err := jsondoc.Decode(response.Bytes())
	if code != 0 || err != nil || jsondoc.Get(jsondoc.Get(reply, "result"), "isError") != false || contextReads != beforeCall+1 {
		t.Fatal("standalone call refreshed discovery without tools/list", code, response.String(), stderr.String(), err, contextReads-beforeCall)
	}
}
