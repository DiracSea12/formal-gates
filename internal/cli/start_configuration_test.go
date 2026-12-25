package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"formal-gates/internal/settings"
)

// saveReviewOnlyConfiguration 保存一个仍启用 product-review 的非默认命名配置：
// 它通过启动校验，且带非空 FlowSelection 供确认面断言。
func saveReviewOnlyConfiguration(t *testing.T, root string) {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := settings.SaveConfiguration(root, home, "project", "仅评审", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.EditConfiguration(root, home, "project", "仅评审", nil, func(configuration *settings.Configuration) error {
		configuration.FlowSelection = &settings.FlowSelection{Disabled: []string{"start-readiness", "development", "qa", "gate", "repair"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := settings.UseConfiguration(root, home, "project", "仅评审", nil); err != nil {
		t.Fatal(err)
	}
}

// cliStartRepo records the project's native baseline.
func cliStartRepo(t *testing.T, root string) {
	t.Helper()
	commitWorkflowInputs(t, root)
}

func TestWorkflowStartRejectsPerRunNodeParameters(t *testing.T) {
	for _, flags := range [][]string{{"--approved", "true"}, {"--confirm"}, {"--nodes"}, {"--disable-node", "1"}, {"--precheck", "--disable-node", "1"}} {
		root := t.TempDir()
		var out, stderr bytes.Buffer
		args := append([]string{"workflow", "start", "--root", root}, flags...)
		if code := Run("formal-gates", args, IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &out, Stderr: &stderr}); code == 0 {
			t.Fatal("start accepted a per-run node override", flags)
		}
		if _, err := os.Stat(filepath.Join(root, ".gates")); !os.IsNotExist(err) {
			t.Fatal("removed parameter wrote state", err)
		}
	}
}

func TestStartRejectsUnsupportedNodeArgumentsBeforeExecution(t *testing.T) {
	called := false
	_, err := callConfirmationTool("select_intake", json.RawMessage(`{"intake":1,"disabledNodes":[1]}`), IO{Application: testDependencies(), Services: testExecutionServices()}, func(any) error { called = true; return nil }, "", "")
	if err == nil || called {
		t.Fatal("removed disabledNodes reached host confirmation", err)
	}
}
