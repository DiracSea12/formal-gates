package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/facade"
	"formal-gates/internal/harness"
	"formal-gates/internal/settings"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIntakeSelectionPresentsCompleteSavedConfiguration(t *testing.T) {
	root, home := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("A current user interaction selects the complete saved configuration."))
	preview, err := facade.PrepareIntake(root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if err = facade.IdentifyIntake(&preview.IntakeCandidate); err != nil {
		t.Fatal(err)
	}
	candidate, _, err := facade.SaveOriginalPayload(workflowPayloadDirectory(root, "", "intake"), mustJSON(t, preview.IntakeCandidate))
	if err != nil {
		t.Fatal(err)
	}
	configuration := settings.DefaultConfiguration()
	configuration.RoundLimits = map[string]int{"product-review": 17}
	configuration.Execution = map[string]settings.ExecutionChoice{"development": {Provider: "codex", Model: "selection-detail-model", ReasoningEffort: "high", Options: map[string]string{"selection-profile": "selection-detail-option"}}}
	if _, err = settings.WriteConfiguration(root, home, "project", "SavedChoice", configuration, false, nil); err != nil {
		t.Fatal(err)
	}
	var shown []byte
	form := func(value any) error {
		f := value.(*harness.Form)
		shown, _ = json.Marshal(f)
		return acceptIntakeForm(f)
	}
	var output bytes.Buffer
	_, err = runWorkflowSelect([]string{"--root", root, "--intake-receipt", candidate, "--configuration", "SavedChoice"}, IO{Stdout: &output, nativeForm: form})
	if err != nil {
		t.Fatal(err)
	}
	selected, err := facade.CheckIntakeSelection(root, candidate, "SavedChoice")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("native form=%s", shown)
	t.Logf("accepted exact selection=%+v", selected)
	if _, err := os.Stat(filepath.Join(root, ".gates", "engine")); !os.IsNotExist(err) {
		t.Fatal("probe unexpectedly started workflow", err)
	}
	for _, value := range []string{"selection-detail-model", "selection-detail-option", "17"} {
		if !strings.Contains(string(shown), value) {
			t.Errorf("accepted configuration value %q is absent from the actual native form", value)
		}
	}
}
func TestIntakeSelectionShowsSavedExecutionChoicesForEveryResponsibility(t *testing.T) {
	configured := settings.DefaultConfiguration()
	configured.Execution = map[string]settings.ExecutionChoice{}
	configured.RoundLimits = map[string]int{}
	for _, node := range definition.ExecutionNodes() {
		configured.Execution[node.ID] = settings.ExecutionChoice{Provider: "codex", Model: "model-" + node.ID, ReasoningEffort: "effort-" + node.ID, Options: map[string]string{"z-option": "last-" + node.ID, "a-option": "first-" + node.ID}}
	}
	for i, node := range settings.RoundLimitNodes {
		configured.RoundLimits[node] = 17 + i
	}
	var message string
	if err := confirmIntakeSelection(IO{nativeForm: func(value any) error {
		form, ok := value.(*harness.Form)
		if !ok {
			t.Fatalf("expected native selection form, got %T", value)
		}
		message = form.Message
		return acceptIntakeForm(form)
	}}, facade.IntakeSelection{Configuration: "保存配置"}, configured); err != nil {
		t.Fatal(err)
	}
	for _, node := range definition.ExecutionNodes() {
		want := fmt.Sprintf("%s（%s）：平台=codex；模型=model-%s；推理强度=effort-%s；附加选项=a-option=first-%s；z-option=last-%s", node.Description, node.ID, node.ID, node.ID, node.ID, node.ID)
		if !strings.Contains(message, want) {
			t.Errorf("missing complete saved responsibility row %q in %s", want, message)
		}
	}
	for _, node := range settings.RoundLimitNodes {
		want := fmt.Sprintf("%s：%d 轮（已保存）", node, configured.RoundLimit(node))
		if !strings.Contains(message, want) {
			t.Errorf("missing saved round limit %q", want)
		}
	}
}

func TestIntakeSelectionExplainsUnspecifiedExecutionAndDefaultRounds(t *testing.T) {
	configured := settings.DefaultConfiguration()
	var message string
	show := func(value any) error {
		form, ok := value.(*harness.Form)
		if !ok {
			t.Fatalf("expected native form, got %T", value)
		}
		message = form.Message
		return acceptIntakeForm(form)
	}
	if err := confirmIntakeSelection(IO{nativeForm: show}, facade.IntakeSelection{Configuration: "继承配置"}, configured); err != nil {
		t.Fatal(err)
	}
	for _, node := range definition.ExecutionNodes() {
		want := node.Description + "（" + node.ID + "）：平台=未保存；模型=未保存；推理强度=未保存；附加选项=未保存"
		if !strings.Contains(message, want) {
			t.Errorf("unspecified saved choice is ambiguous: missing %q", want)
		}
	}
	for _, node := range settings.RoundLimitNodes {
		want := fmt.Sprintf("%s：%d 轮（默认）", node, configured.RoundLimit(node))
		if !strings.Contains(message, want) {
			t.Errorf("missing default round limit %q", want)
		}
	}
	for _, meaning := range []string{"未保存的平台继承运行平台", "同平台继承运行值", "跨平台使用原生默认值"} {
		if !strings.Contains(message, meaning) {
			t.Errorf("missing inheritance meaning %q", meaning)
		}
	}
	first := definition.ExecutionNodes()[0]
	configured.Execution = map[string]settings.ExecutionChoice{first.ID: {Provider: "codex"}}
	if err := confirmIntakeSelection(IO{nativeForm: show}, facade.IntakeSelection{Configuration: "部分保存配置"}, configured); err != nil {
		t.Fatal(err)
	}
	want := first.Description + "（" + first.ID + "）：平台=codex；模型=未保存；推理强度=未保存；附加选项=未保存"
	if !strings.Contains(message, want) {
		t.Errorf("partial saved choice lost its unspecified fields: missing %q", want)
	}
}
