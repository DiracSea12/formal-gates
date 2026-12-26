package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/jsondoc"
)

func TestNativePermissionHooksCarryOriginalWriteInput(t *testing.T) {
	for _, provider := range []string{"codex", "cursor"} {
		t.Run(provider, func(t *testing.T) {
			directory, workspace := nativeToolFixture(t)
			request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
			if err != nil {
				t.Fatal(err)
			}
			jsondoc.Object(request)["provider"] = provider
			if err := writeAtomicJSON(filepath.Join(directory, "native-request.json"), request); err != nil {
				t.Fatal(err)
			}
			materialPath := jsondoc.Text(jsondoc.Get(jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial"), "path"))
			body, err := os.ReadFile(materialPath)
			if err != nil {
				t.Fatal(err)
			}
			var material worker.Material
			if err := json.Unmarshal(body, &material); err != nil {
				t.Fatal(err)
			}
			material.Input.Handler = definition.HandlerDevelopmentBatch
			if err := writeAtomicJSON(materialPath, material); err != nil {
				t.Fatal(err)
			}
			recorded := false
			services := ExecutionServices{AdmitWorkspace: nativeToolAdmission, RecordToolWrite: func(job string, original, payload map[string]any) error {
				if job != directory || original["provider"] != provider || payload["cwd"] != workspace || payload["tool_name"] != "Write" || jsondoc.Get(payload["tool_input"], "file_path") != "guide.csv" {
					t.Fatal("native permission hook lost original write input", payload)
				}
				recorded = true
				return nil
			}}
			event := "PreToolUse"
			if provider == "cursor" {
				event = "preToolUse"
			}
			payload, _ := json.Marshal(map[string]any{"hook_event_name": event, "tool_name": "Write", "tool_input": map[string]any{"file_path": "guide.csv"}, "cwd": workspace})
			var out, errout bytes.Buffer
			if code := RunCommand([]string{provider + "-tool-permission", directory}, bytes.NewReader(payload), &out, &errout, services); code != 0 || !recorded {
				t.Fatal("native permission hook omitted write observation", code, errout.String())
			}
		})
	}
}

func TestNativeWriteRequiresAdmissionBeforeRecordingOriginalInput(t *testing.T) {
	t.Parallel()
	directory, workspace := nativeToolFixture(t)
	admitted := false
	recorded := false
	payload := `{"tool_name":"Write","tool_input":{"file_path":"guide.csv"}}`
	services := ExecutionServices{
		AdmitWorkspace: func(job string, request map[string]any) (worker.WorkspaceAccess, error) {
			if job != directory || request["workspace"] != workspace {
				t.Fatal("write admission lost its original job")
			}
			admitted = true
			return worker.WorkspaceAccess{Release: func() { admitted = false }}, nil
		},
		RecordToolWrite: func(job string, request, value map[string]any) error {
			if !admitted || job != directory || request["workspace"] != workspace || value["tool_name"] != "Write" || jsondoc.Get(value["tool_input"], "file_path") != "guide.csv" {
				t.Fatal("write observer did not receive the admitted native input")
			}
			recorded = true
			return nil
		},
	}
	var out, errout bytes.Buffer
	if code := NativeWrite(directory, strings.NewReader(payload), &out, &errout, services); code != 0 || !recorded || admitted {
		t.Fatalf("native write: %d %s", code, &errout)
	}
	recorded = false
	services.AdmitWorkspace = func(string, map[string]any) (worker.WorkspaceAccess, error) {
		return worker.WorkspaceAccess{}, fmt.Errorf("original action was withdrawn")
	}
	if code := NativeWrite(directory, strings.NewReader(payload), &out, &errout, services); code == 0 || recorded {
		t.Fatal("withdrawn native action recorded writes")
	}
}

func TestManagedWorkspaceRecordsBothMoveTargetsBeforeMutation(t *testing.T) {
	t.Parallel()
	directory, workspace := nativeToolFixture(t)
	var observed [][]string
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission, RecordWrites: func(job string, request map[string]any, paths []string) error {
		if job != directory || request["workspace"] != workspace {
			t.Fatal("managed write lost its original job")
		}
		observed = append(observed, append([]string(nil), paths...))
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	callWorkspace(t, tools, `{"action":"create","name":"guide.csv","content":"authored"}`)
	list := callWorkspace(t, tools, `{"action":"list"}`)
	callWorkspace(t, tools, fmt.Sprintf(`{"action":"move","listing":%d,"entry":1,"name":"NOTES"}`, list["listing"]))
	list = callWorkspace(t, tools, `{"action":"list"}`)
	callWorkspace(t, tools, fmt.Sprintf(`{"action":"remove","listing":%d,"entry":1}`, list["listing"]))
	want := [][]string{{filepath.Join(workspace, "guide.csv")}, {filepath.Join(workspace, "guide.csv"), filepath.Join(workspace, "NOTES")}, {filepath.Join(workspace, "NOTES")}}
	if !reflect.DeepEqual(observed, want) {
		t.Fatalf("observed mutation paths = %v; want %v", observed, want)
	}
}
