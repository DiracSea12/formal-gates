package app

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

func (f *Application) workerContext(invocation nativeWorkerInvocation) (workflow.WorkerInput, error) {
	snapshot, err := f.currentOrTerminalState()
	if err != nil {
		return workflow.WorkerInput{}, err
	}
	input, _, err := f.workerContextFrom(snapshot.State, invocation)
	return input, err
}

func TestManagedWorkspaceReadsUseOneAdmissionPerCall(t *testing.T) {
	driver := newValidationDriver(t, "blackbox", "quality")
	action, _ := driver.action("engine.qa.design.v6")
	operation, err := fixtureExecution(t, driver.f, action)
	if err != nil {
		t.Fatal(err)
	}
	driver.receipt(action)
	if err := os.MkdirAll(operation.Directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(operation.Directory, "native-request.json"), operation.Request, 0600); err != nil {
		t.Fatal(err)
	}
	material, err := readWorkerMaterial(operation.Material)
	if err != nil {
		t.Fatal(err)
	}
	sections, err := worker.ContextSections(material.Input)
	if err != nil {
		t.Fatal(err)
	}
	sectionForID := func(id int) string {
		if id%2 == 0 {
			return "points"
		}
		return "coverage"
	}
	for _, name := range []string{"points", "coverage"} {
		if len(sections[name]) == 0 {
			t.Fatal("missing issued context section", name)
		}
	}
	before, err := driver.f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	dependencies := driver.f.dependencies
	resolve := dependencies.ResolveInstallation
	resolutions := 0
	dependencies.ResolveInstallation = func(original Admission) (Admission, vcs.RuntimeFiles, error) {
		resolutions++
		return resolve(original)
	}
	services := harness.ExecutionServices{
		AdmitWorkspace: dependencies.AdmitWorkspaceExecution,
		Context:        dependencies.ExecutionContext,
		EvidenceWindow: dependencies.WorkerEvidenceWindow,
	}
	requests, requestWriter := io.Pipe()
	responses, responseWriter := io.Pipe()
	defer responses.Close()
	defer requestWriter.Close()
	done := make(chan error, 1)
	go func() {
		var diagnostic bytes.Buffer
		code := harness.NativeTools(operation.Directory, requests, responseWriter, &diagnostic, services)
		_ = responseWriter.Close()
		_ = requests.Close()
		if code == 0 {
			done <- nil
		} else {
			done <- fmt.Errorf("native tools exited %d: %s", code, diagnostic.String())
		}
	}()
	const calls = 14
	var wire bytes.Buffer
	encoder := json.NewEncoder(&wire)
	for id := 1; id <= calls; id++ {
		arguments := map[string]any{"action": "context", "section": sectionForID(id), "entry": 1}
		if err := encoder.Encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": "workspace", "arguments": arguments}}); err != nil {
			t.Fatal(err)
		}
	}
	started := time.Now()
	go func() { _, _ = requestWriter.Write(wire.Bytes()) }()
	scan := bufio.NewScanner(responses)
	for id := 1; id <= calls; id++ {
		if !scan.Scan() {
			t.Fatal("original request had no response", id, scan.Err())
		}
		var response struct {
			ID     int `json:"id"`
			Result struct {
				IsError bool                    `json:"isError"`
				Content []struct{ Text string } `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(scan.Bytes(), &response); err != nil || response.ID != id || len(response.Result.Content) != 1 || response.Result.IsError {
			t.Fatal("unexpected reply to original request", id, scan.Text(), err)
		}
		var page map[string]any
		if err := json.Unmarshal([]byte(response.Result.Content[0].Text), &page); err != nil {
			t.Fatal(err)
		}
		section := sectionForID(id)
		var entry any
		if err := json.Unmarshal(contextBody(t, page, section, 1), &entry); err != nil || !jsonValuesEqual(entry, sections[section][0]) {
			t.Fatal("reply lost its original content", id, page, err)
		}
	}
	elapsed := time.Since(started)
	_ = requestWriter.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if after, err := driver.f.engine.Load(); err != nil || after.Revision != before.Revision {
		t.Fatal("material reads advanced the run", err)
	}
	t.Logf("%d original tool replies in %s, %d installation resolutions", calls, elapsed, resolutions)
	if resolutions != calls {
		t.Fatalf("%d installation resolutions for %d original tool calls", resolutions, calls)
	}
}
