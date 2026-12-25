package app

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/atomicfile"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

func TestProgressMeasuresTheVerifiedOriginalMaterialBytes(t *testing.T) {
	t.Parallel()
	f := &Application{stateDir: t.TempDir()}
	directory := filepath.Join(f.stateDir, "materials")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	original := []byte(`{
  "input":{"pending":{"actionId":"issued","attemptId":"attempt"}},
  "readOnly": true,
  "prompt": "\u539f文\n"
}` + "\n")
	digest := definition.Digest(original)
	path := filepath.Join(directory, strings.TrimPrefix(digest, "sha256:")+".json")
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	state := &workflow.State{DispatchIssueRevisions: map[string]uint64{"issued": 7}}
	materials, _, err := f.progressMaterials(state)
	if err != nil || len(materials) != 1 {
		t.Fatal("verified original material was not measured", materials, err)
	}
	view := materials[0]
	if view.Material != (workflow.WorkerMaterial{ActionID: "issued", AttemptID: "attempt", Path: path, Digest: digest, ReadOnly: true}) || view.FileBytes != int64(len(original)) || view.PromptBytes != int64(len("原文\n")) || view.ActionIssueRevision != 7 {
		t.Fatal("measurements lost original bytes or identity", view)
	}
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if views, _, err := f.progressMaterials(state); len(views) != 0 || err == nil || !strings.Contains(err.Error(), "worker material proof differs") {
		t.Fatal("damaged material was measured instead of reporting its failed proof", views, err)
	}
}

func TestProgressIgnoresPublishedReservationUntilClaim(t *testing.T) {
	requireEndToEnd(t)
	f, root, material := hostWorkerFacade(t, "11111111-1111-4111-8111-111111111111")
	observed, err := f.executionSamples(nil)
	if err != nil {
		t.Fatal(err)
	}
	ref, _, err := f.engine.ReserveExecution(material.ActionID, "11111111-1111-4111-8111-111111111111", observed)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	_, execution, err := snapshot.State.Execution(ref)
	if err != nil || execution.ClaimRevision != 0 || execution.Directory != "" || execution.RequestDigest != "" {
		t.Fatal("reservation already has a signed request", execution, err)
	}
	input, ok := snapshot.State.WorkerInput(material.ActionID, f.definition)
	if !ok {
		t.Fatal("reserved action lost its input")
	}
	value, err := readWorkerMaterial(material)
	if err != nil {
		t.Fatal(err)
	}
	value, err = value.Render(value.Context(input))
	if err != nil {
		t.Fatal(err)
	}
	choice, _ := snapshot.State.ActionExecutionChoice(material.ActionID)
	binding := nativeWorkerBinding{Root: root, RunID: f.runID, WorkerMaterial: &material, Execution: ref}
	workspace := materialWorkspace(root, value.Input)
	fields := map[string]any{"package_root": f.admission.Target, "sourceResult": execution.SourceResult, "engine": binding, "provider": installProvider(choice.Provider), "read_only": value.ReadOnly, "workspace": workspace, "model": choice.Model, "reasoning_effort": choice.ReasoningEffort, "options": choice.Options, "nativeCommands": worker.NativeCommands(input.Handler)}
	request, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	fields["prompt"] = fixturePrompt(t, workflow.ExecutionOperation{Request: request}, value)
	if request, err = json.Marshal(fields); err != nil {
		t.Fatal(err)
	}
	directory := ExecutionDirectory(material, ref)
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := atomicfile.Publish(filepath.Join(directory, "native-request.json"), request, 0600, false); err != nil {
		t.Fatal(err)
	}
	supervised, err := json.Marshal(f.workerSupervisorRequest(directory, workspace, binding))
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicfile.Publish(filepath.Join(directory, "request.json"), supervised, 0600, false); err != nil {
		t.Fatal(err)
	}
	reserved, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	progress, err := f.ProgressSince(0)
	if err != nil || len(progress.Invocations) != 0 || progress.NativeCalls != 0 {
		t.Fatalf("published reservation must remain readable without an invocation: %+v %v", progress, err)
	}
	after, err := f.engine.Load()
	if err != nil || !reflect.DeepEqual(after, reserved) {
		t.Fatal("progress changed the reservation", err)
	}
	operation := workflow.ExecutionOperation{Ref: ref, Kind: workflow.ExecutionStart, SourceResult: execution.SourceResult, RequestDigest: definition.Digest(request), Provider: choice.Provider, Parent: execution.Parent, Locator: execution.Locator, Directory: directory, Material: material, Choice: choice, Workspace: workspace, ReadOnly: value.ReadOnly, Request: request}
	for _, first := range []bool{true, false} {
		observed, err := f.executionSamples(nil, material.Path)
		if err != nil {
			t.Fatal(err)
		}
		claimed, _, err := f.engine.ClaimExecution(operation, observed)
		if err != nil || claimed != first {
			t.Fatal("claim did not retain its original identity", claimed, err)
		}
		_, staleInvocations, err := f.progressMaterials(reserved.State)
		if err != nil || len(staleInvocations) != 0 {
			t.Fatal("projection claimed an invocation outside its state snapshot", staleInvocations, err)
		}
		progress, err = f.ProgressSince(0)
		if err != nil || len(progress.Invocations) != 1 || progress.Invocations[0].Evidence != directory || progress.Invocations[0].ActionID != material.ActionID || progress.Invocations[0].RequestBytes != int64(len(request)) {
			t.Fatalf("claimed invocation was lost or recounted: %+v %v", progress, err)
		}
		f, err = f.dependencies.Open(root, f.runID)
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestProgressRetainsEndedAttemptsAndReplacementInvocations(t *testing.T) {
	requireEndToEnd(t)
	d := newValidationDriver(t, "blackbox")
	action, _ := d.action("engine.development.batch.v6")
	first, err := fixtureExecution(t, d.f, action)
	if err != nil {
		t.Fatal(err)
	}
	replacement := replaceFixtureExecution(t, d, action)
	d.submit(fixtureExecutionFact(t, d.f, replacement, workflow.ExecutionEnded, workflow.ExecutionCompleted, string(d.eventID())))
	d.drive()
	nextAction, _ := d.action("engine.development.batch.v6")
	next, err := fixtureExecution(t, d.f, nextAction)
	if err != nil {
		t.Fatal(err)
	}
	state := driverState(t, d)
	if !state.Attempts[first.Ref.AttemptID].Ended || next.Ref.AttemptID == first.Ref.AttemptID || next.Material.ActionID == first.Material.ActionID {
		t.Fatal("scenario did not retain an ended attempt and issue another", first.Ref, next.Ref)
	}
	progress, err := d.f.ProgressSince(0)
	if err != nil {
		t.Fatal(err)
	}
	for _, operation := range []workflow.ExecutionOperation{first, replacement, next} {
		count := 0
		for _, invocation := range progress.Invocations {
			if invocation.Evidence == operation.Directory && invocation.ActionID == operation.Material.ActionID && invocation.RequestBytes == int64(len(operation.Request)) {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("original invocation %s appears %d times", operation.Ref.ExecutionID, count)
		}
	}
	d.reopen()
	again, err := d.f.ProgressSince(progress.Revision)
	if err != nil || !reflect.DeepEqual(again.Invocations, progress.Invocations) {
		t.Fatal("reopened projection changed original invocation history", again.Invocations, err)
	}
}

func nativeToolDeclarations(t *testing.T, directory string, services harness.ExecutionServices) []map[string]any {
	t.Helper()
	const request = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	var out, diagnostic bytes.Buffer
	if code := harness.NativeTools(directory, strings.NewReader(request+"\n"), &out, &diagnostic, services); code != 0 {
		t.Fatal("list native tools", code, diagnostic.String())
	}
	var reply struct {
		ID     int
		Result struct{ Tools []map[string]any }
	}
	if err := json.Unmarshal(out.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	tools := reply.Result.Tools
	if reply.ID != 1 || len(tools) != 2 || tools[0]["name"] != "workspace" || tools[1]["name"] != "submit_semantics" {
		t.Fatal("unexpected native tool declarations", out.String())
	}
	return tools
}

func TestProgressMeasuresOriginalPayloadAcrossRepeatedReadsAndReopen(t *testing.T) {
	requireEndToEnd(t)
	f, root, material := hostWorkerFacade(t, "11111111-1111-4111-8111-111111111111")
	invocationRequestDirectory, err := fixtureExecution(t, f, material.ActionID)
	request, directory := fixtureNativeRequest(t, invocationRequestDirectory), invocationRequestDirectory.Directory
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(name string, value any) []byte {
		t.Helper()
		body, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, name), body, 0600); err != nil {
			t.Fatal(err)
		}
		return body
	}
	requestBody := readWorkerFile(t, filepath.Join(directory, "native-request.json"))
	prompt := request["prompt"].(string)
	tools := nativeToolDeclarations(t, directory, harness.ExecutionServices{})
	if prompt == "" {
		t.Fatal("native invocation lost its issued prompt")
	}
	turn := map[string]any{"threadId": "original-thread", "input": []any{map[string]any{"type": "text", "text": prompt}}}
	write("native-source.json", map[string]any{"thread_request": map[string]any{"dynamicTools": tools}, "turn_request": turn})
	write("native-process.json", map[string]any{"pid": os.Getpid()})
	write("process.json", map[string]any{"started_at": 1000})
	write("exit.json", map[string]any{"finished_at": 1003, "exit_code": 0})
	before, err := f.engine.Load()
	if err != nil {
		t.Fatal(err)
	}
	progress, err := f.ProgressSince(0)
	if err != nil {
		t.Fatal(err)
	}
	var found *MaterialProgress
	for i := range progress.Materials {
		if progress.Materials[i].Material == material {
			found = &progress.Materials[i]
		}
	}
	original, err := readWorkerMaterial(material)
	if err != nil {
		t.Fatal(err)
	}
	materialBody, err := os.ReadFile(material.Path)
	if err != nil {
		t.Fatal(err)
	}
	if found == nil || found.FileBytes != int64(len(materialBody)) || found.PromptBytes != int64(len(original.Prompt)) || found.ActionIssueRevision != before.State.DispatchIssueRevisions[material.ActionID] || !strings.Contains(found.Source, material.Path) {
		t.Fatalf("original payload measures=%+v", found)
	}
	toolBody, _ := json.Marshal(tools)
	turnBody, _ := json.Marshal(turn)
	if len(progress.Invocations) != 1 {
		t.Fatalf("invocations=%+v", progress.Invocations)
	}
	invocation := progress.Invocations[0]
	if invocation.Evidence != directory || invocation.RequestBytes != int64(len(requestBody)) || invocation.ToolSchemaBytes == nil || *invocation.ToolSchemaBytes != int64(len(toolBody)) || invocation.NativeTurnBytes == nil || *invocation.NativeTurnBytes != int64(len(turnBody)) || invocation.HostGuidanceBytes != nil || !strings.Contains(invocation.HostGuidanceSource, "unavailable") || progress.RecordedNativeMillis == nil || *progress.RecordedNativeMillis != 3000 {
		t.Fatalf("native evidence measures=%+v progress=%+v", invocation, progress)
	}
	for _, reopened := range []bool{false, true} {
		reader := f
		if reopened {
			reader, err = testDependencies().Open(root, f.runID)
			if err != nil {
				t.Fatal(err)
			}
		}
		again, err := reader.ProgressSince(progress.Revision)
		if err != nil || !reflect.DeepEqual(again.Materials, progress.Materials) || !reflect.DeepEqual(again.Invocations, progress.Invocations) || again.RecordedNativeMillis == nil || *again.RecordedNativeMillis != 3000 {
			t.Fatal("read or reopen recounted original facts", again, err)
		}
	}
	after, err := f.engine.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("cost projection wrote workflow state", err)
	}
	write("native-source.json", map[string]any{"thread_request": map[string]any{}})
	continued, err := f.ProgressSince(0)
	if err != nil || len(continued.Invocations) != 1 || continued.Invocations[0].ToolSchemaBytes == nil || *continued.Invocations[0].ToolSchemaBytes != 0 || continued.Invocations[0].NativeTurnBytes != nil {
		t.Fatal("recorded omitted declarations became unavailable or invented a turn payload", continued, err)
	}
	if err := os.Remove(filepath.Join(directory, "native-source.json")); err != nil {
		t.Fatal(err)
	}
	missing, err := f.ProgressSince(0)
	if err != nil || len(missing.Invocations) != 1 || missing.Invocations[0].ToolSchemaBytes != nil || !strings.Contains(missing.Invocations[0].ToolSchemaSource, "unavailable") {
		t.Fatal("missing source became a zero-size payload", missing, err)
	}
	request["prompt"] = "another payload"
	write("native-request.json", request)
	if _, err := f.ProgressSince(0); err == nil || err.Error() != "execution original input differs from its signed request" {
		t.Fatal("unbound replacement counted as original input", err)
	}
	if _, err := f.readNativeWorkerInvocation(directory); err == nil || err.Error() != "native worker invocation differs from its original execution request" {
		t.Fatal("worker invocation accepted a changed original request", err)
	}
}

func TestProgressIntervalUnionSeparatesUnknownFromOverlappingEvidence(t *testing.T) {
	if progressIntervalUnion(nil) != nil {
		t.Fatal("unknown intervals became zero elapsed")
	}
	intervals := []progressInterval{{20, 23}, {10, 14}, {12, 18}, {10, 14}, {18, 20}}
	if got := progressIntervalUnion(intervals); got == nil || *got != 13000 {
		t.Fatal("parallel, duplicate or adjacent intervals were summed", got)
	}
	if _, ok := progressRecordedInterval(map[string]any{"started_at": float64(100)}, map[string]any{"finished_at": float64(99)}, time.Unix(200, 0)); ok {
		t.Fatal("reversed source timestamps became elapsed time")
	}
	if _, ok := progressRecordedInterval(nil, nil, time.Unix(200, 0)); ok {
		t.Fatal("missing timestamps acquired observation time")
	}
}
