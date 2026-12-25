package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"formal-gates/internal/engine/testkit"
	"formal-gates/internal/host"
)

func dshTestRuntime(t *testing.T) string {
	t.Helper()
	runner := os.Getenv("FORMAL_GATES_DSH_RUNTIME")
	if runner == "" {
		var err error
		runner, err = exec.LookPath("node")
		if err != nil {
			t.Skip("node not installed")
		}
	}
	return runner
}

func TestWorkflowDSHWorkerResultUsesNativeSDK(t *testing.T) {
	if testkit.RunNativePackageTest(t) {
		return
	}
	sdk := os.Getenv("FORMAL_GATES_DSH_SDK_ROOT")
	if sdk == "" {
		t.Skip("installed DSH SDK root not supplied")
	}
	runner := dshTestRuntime(t)
	_, root, _, op, ref := workerBindingFixture(t, host.DeepSeek)
	home := os.Getenv("HOME")
	t.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	binary := filepath.Join(home, ".local", "bin", "formal-gates")
	if runtime.GOOS == "windows" {
		binary = filepath.Join(home, "AppData", "Local", "formal-gates", "bin", "formal-gates.exe")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(binary), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, body, 0700); err != nil {
		t.Fatal(err)
	}
	input := filepath.Join(home, "original-worker.json")
	mustWriteCLI(t, input, string(mustJSON(t, map[string]any{"root": root, "reference": ref})))
	command := exec.Command(runner, filepath.Join("..", "validate", "testdata", "dsh_worker_result_sdk.test.mjs"), sdk, input)
	command.Env = append(os.Environ(), "FORMAL_GATES_DSH_CONTROL_SERVICE=1", "FORMAL_GATES_TEST_DSH_LAUNCHER="+binary)
	output, err := command.CombinedOutput()
	t.Log(string(output))
	if err != nil {
		t.Fatalf("actual worker SDK result: %v\n%s", err, output)
	}
	body, err = os.ReadFile(filepath.Join(op.Directory, "native-tool-calls.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	if len(records) != 2 {
		t.Fatalf("original submit receipts = %d, want 2", len(records))
	}
	for _, record := range records {
		request := record["request"].(map[string]any)
		params := request["params"].(map[string]any)
		result := record["result"].(map[string]any)
		arguments, _ := json.Marshal(params["arguments"])
		if params["operation"] != "submit" || params["session"] != ref.Session || string(arguments) != `{"findings":[]}` || result["isError"] != false || result["value"].(map[string]any)["submitted"] != true {
			t.Fatal("original native submit receipt identity or outcome changed", record)
		}
	}
}
