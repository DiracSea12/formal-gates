package harness

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/jsondoc"
)

func TestWorkspaceActionDeclarationsUseOriginalRPC(t *testing.T) {
	for _, action := range []string{"list", "read", "search", "requirement", "context", "replace", "copy-range", "create", "mkdir", "remove", "copy", "move", "executable"} {
		t.Run(action, func(t *testing.T) {
			directory, workspace := nativeToolFixture(t)
			for name, body := range map[string]string{"source.txt": "alpha\nbeta\n", "target.txt": "zero\n"} {
				if err := os.WriteFile(filepath.Join(workspace, name), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			request, err := readJSONFile(filepath.Join(directory, "native-request.json"))
			if err != nil {
				t.Fatal(err)
			}
			ref := jsondoc.Get(jsondoc.Get(request, "engine"), "workerMaterial")
			materialPath := jsondoc.Text(jsondoc.Get(ref, "path"))
			material := worker.Material{Input: semanticAdmissionInput(definition.HandlerDevelopmentBatch)}
			material.Input.Pending.ActionID = jsondoc.Text(jsondoc.Get(ref, "actionId"))
			material.Input.Materials = []workflow.IntakeMaterial{
				{Path: "requirements.md", Content: "# Frozen\nalpha\n", Revision: "req-source"},
				{Path: "design.md", Content: "# Frozen design\nbeta\n", Revision: "design-source"},
			}
			material.Input.RequirementDocument.Path = "requirements.md"
			material.Input.RequirementDocument.Content = "# Frozen\nalpha\n"
			material.Input.RequirementDocument.ContentDigest = "req-source"
			if err := writeAtomicJSON(materialPath, material); err != nil {
				t.Fatal(err)
			}
			rpc := func(method string, args map[string]any) map[string]any {
				t.Helper()
				frame := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method}
				if method == "tools/call" {
					frame["params"] = map[string]any{"name": "workspace", "arguments": args}
				}
				body, _ := json.Marshal(frame)
				var out, errout bytes.Buffer
				if code := NativeTools(directory, bytes.NewReader(append(body, '\n')), &out, &errout, ExecutionServices{AdmitWorkspace: nativeToolAdmission}); code != 0 {
					t.Fatal(errout.String())
				}
				reply, err := jsondoc.Decode(out.Bytes())
				if err != nil {
					t.Fatal(err)
				}
				if failure := jsondoc.Get(reply, "error"); failure != nil {
					t.Fatalf("%s failed: %v", method, failure)
				}
				return jsondoc.Object(jsondoc.Get(reply, "result"))
			}
			listing := rpc("tools/call", map[string]any{"action": "list"})
			var roots map[string]any
			if err = json.Unmarshal([]byte(jsondoc.Text(jsondoc.Get(jsondoc.List(listing["content"])[0], "text"))), &roots); err != nil {
				t.Fatal(err)
			}
			entries := jsondoc.List(roots["entries"])
			selectEntry := func(name string) any {
				for _, entry := range entries {
					if jsondoc.Get(entry, "name") == name {
						return jsondoc.Get(entry, "entry")
					}
				}
				t.Fatal("original entry missing", name)
				return nil
			}
			read := func(name string) any {
				value := rpc("tools/call", map[string]any{"action": "read", "listing": roots["listing"], "entry": selectEntry(name)})
				var answer map[string]any
				if err = json.Unmarshal([]byte(jsondoc.Text(jsondoc.Get(jsondoc.List(value["content"])[0], "text"))), &answer); err != nil {
					t.Fatal(err)
				}
				return answer["read"]
			}
			args := map[string]any{"action": action}
			invalid := map[string]any{"action": action}
			switch action {
			case "list":
				invalid["listing"] = roots["listing"]
				invalid["entry"] = 999
			case "read":
				args["listing"] = roots["listing"]
				args["entry"] = selectEntry("source.txt")
			case "search":
				args["query"] = "alpha"
			case "requirement":
				args["material"] = 2
				invalid["material"] = 999
			case "context":
				args["section"] = "materials"
				args["entry"] = 2
				invalid["section"] = "input"
			case "replace":
				args["read"] = read("target.txt")
				args["content"] = "changed\n"
				args["from"], args["to"] = 1, 1
			case "copy-range":
				args["read"] = read("target.txt")
				args["sourceRead"] = read("source.txt")
				args["sourceFrom"] = 1
				args["sourceTo"] = 1
				args["from"] = 1
				args["to"] = 1
			case "create":
				args["name"] = "created.txt"
				args["content"] = "created bytes\n"
			case "mkdir":
				args["name"] = "created-directory"
			case "remove", "copy", "move":
				args["listing"] = roots["listing"]
				args["entry"] = selectEntry("source.txt")
				if action != "remove" {
					args["name"] = action + ".txt"
				}
			case "executable":
				args["read"] = read("source.txt")
				args["executable"] = true
			}
			declared := rpc("tools/list", nil)
			tools := jsondoc.List(declared["tools"])
			schema := jsondoc.Object(jsondoc.Get(tools[0], "inputSchema"))
			properties := jsondoc.Object(schema["properties"])
			if schema["additionalProperties"] != false || !slices.Contains(declaredWorkspaceActions(tools[0]), action) {
				t.Fatal("original action is not declared", action)
			}
			for field := range args {
				if properties[field] == nil {
					t.Fatal("original valid invocation uses an undeclared field", field)
				}
			}
			if value := rpc("tools/call", invalid); value["isError"] != true {
				t.Fatal("invalid original action arguments accepted", invalid, value)
			}
			applied := rpc("tools/call", args)
			if applied["isError"] != false {
				t.Fatal("declared original invocation rejected", args, applied)
			}
			switch action {
			case "replace", "copy-range":
				expected := "changed\n"
				if action == "copy-range" {
					expected = "alpha\n"
				}
				body, err := os.ReadFile(filepath.Join(workspace, "target.txt"))
				if err != nil || string(body) != expected {
					t.Fatal("original edited bytes", string(body), err)
				}
			case "create", "copy", "move":
				name := jsondoc.Text(args["name"])
				body, err := os.ReadFile(filepath.Join(workspace, name))
				expected := "alpha\nbeta\n"
				if action == "create" {
					expected = "created bytes\n"
				}
				if err != nil || string(body) != expected {
					t.Fatal("original created/transferred bytes", string(body), err)
				}
			case "remove":
				if _, err := os.Stat(filepath.Join(workspace, "source.txt")); !os.IsNotExist(err) {
					t.Fatal("original selection was not removed")
				}
			case "executable":
				info, err := os.Stat(filepath.Join(workspace, "source.txt"))
				expected := os.FileMode(0111)
				if runtime.GOOS == "windows" {
					expected = 0
				}
				if err != nil || info.Mode()&0111 != expected {
					t.Fatal("original executable bits", err)
				}
				var result map[string]any
				if err := json.Unmarshal([]byte(jsondoc.Text(jsondoc.Get(jsondoc.List(applied["content"])[0], "text"))), &result); err != nil || result["executable"] != true {
					t.Fatal("original executable declaration", result, err)
				}
				body, err := os.ReadFile(filepath.Join(workspace, "source.txt"))
				if err != nil || string(body) != "alpha\nbeta\n" {
					t.Fatal("executable action changed original file bytes", string(body), err)
				}
			}
		})
	}
}

func TestWorkspaceRefusalNamesEveryWrongFieldOfTheAction(t *testing.T) {
	directory, _ := nativeToolFixture(t)
	tools, err := newNativeWorkspaceTools(directory, ExecutionServices{AdmitWorkspace: nativeToolAdmission})
	if err != nil {
		t.Fatal(err)
	}
	for _, refused := range []struct {
		arguments string
		reasons   []string
	}{
		{`{"action":"open"}`, []string{"action 从 list、read、search"}},
		{`{"action":"read","path":"source.txt"}`, []string{"listing：缺少。", "entry：缺少。", "path：这里没有这个字段，请删除。", "可用字段：action、entry、from、listing、to"}},
		{`{"action":"replace","read":1,"from":0,"to":"end","query":"text"}`, []string{"content：缺少。", "from：不能填 0。", "to：类型不对。", "query：这里没有这个字段，请删除。"}},
		{`{"action":"list","listing":1}`, []string{"listing 和 entry 须同填"}},
	} {
		_, err := tools.invoke(nativeWorkspaceTool, json.RawMessage(refused.arguments))
		if err == nil {
			t.Fatal("a wrong call was carried out", refused.arguments)
		}
		for _, reason := range refused.reasons {
			if !strings.Contains(err.Error(), reason) {
				t.Errorf("%s: the refusal omits %q: %v", refused.arguments, reason, err)
			}
		}
	}
}
