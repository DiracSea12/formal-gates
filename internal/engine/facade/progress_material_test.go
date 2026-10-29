package facade

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"formal-gates/internal/harness"
)

func TestProgressMeasuresOriginalPayloadAcrossRepeatedReadsAndReopen(t *testing.T) {
	requireEndToEnd(t)
	f, root, material := hostWorkerFacade(t, "11111111-1111-4111-8111-111111111111")
	request, _, directory, _, err := f.WorkerExecutionRequest(material, "")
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
	requestBody := write("native-request.json", request)
	prompt, tools, err := harness.HostWorkerPromptAndToolSchemas(directory)
	if err != nil {
		t.Fatal(err)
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
	progress, err := f.ProgressSince(0, nil)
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
	schema, _ := json.Marshal(original.ResultSchema)
	if found == nil || found.FileBytes != int64(len(materialBody)) || found.PromptBytes != int64(len(prompt)) || found.ResultSchemaBytes != int64(len(schema)) || found.ActionIssueRevision != before.State.DispatchIssueRevisions[material.ActionID] || !strings.Contains(found.Source, material.Path) {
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
			reader, err = Open(root, f.runID)
			if err != nil {
				t.Fatal(err)
			}
		}
		again, err := reader.ProgressSince(progress.Revision, nil)
		if err != nil || !reflect.DeepEqual(again.Materials, progress.Materials) || !reflect.DeepEqual(again.Invocations, progress.Invocations) || again.RecordedNativeMillis == nil || *again.RecordedNativeMillis != 3000 {
			t.Fatal("read or reopen recounted original facts", again, err)
		}
	}
	after, err := f.engine.Load()
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("cost projection wrote workflow state", err)
	}
	write("native-source.json", map[string]any{"thread_request": map[string]any{}})
	continued, err := f.ProgressSince(0, nil)
	if err != nil || len(continued.Invocations) != 1 || continued.Invocations[0].ToolSchemaBytes == nil || *continued.Invocations[0].ToolSchemaBytes != 0 || continued.Invocations[0].NativeTurnBytes != nil {
		t.Fatal("recorded omitted declarations became unavailable or invented a turn payload", continued, err)
	}
	if err := os.Remove(filepath.Join(directory, "native-source.json")); err != nil {
		t.Fatal(err)
	}
	missing, err := f.ProgressSince(0, nil)
	if err != nil || len(missing.Invocations) != 1 || missing.Invocations[0].ToolSchemaBytes != nil || !strings.Contains(missing.Invocations[0].ToolSchemaSource, "unavailable") {
		t.Fatal("missing source became a zero-size payload", missing, err)
	}
	request["prompt"] = "another payload"
	write("native-request.json", request)
	if _, err := f.ProgressSince(0, nil); err == nil || !strings.Contains(err.Error(), "differs from its original") {
		t.Fatal("unbound replacement counted as original input", err)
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
