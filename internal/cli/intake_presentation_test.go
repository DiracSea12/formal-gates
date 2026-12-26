package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"formal-gates/internal/app"
	"formal-gates/internal/engine/definition"
	"formal-gates/internal/harness"
	"formal-gates/internal/host"
	"formal-gates/internal/mcp"
	"formal-gates/internal/settings"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIntakeSelectionPresentsCompleteSavedConfiguration(t *testing.T) {
	root, home, codexHome := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	mustWriteCLI(t, settings.ProjectPath(root), string(mustJSON(t, map[string]string{"codexHome": codexHome})))
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("A current user interaction selects the complete saved configuration."))
	preview, err := app.PrepareIntake(root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if err = app.IdentifyIntake(&preview.IntakeCandidate); err != nil {
		t.Fatal(err)
	}
	candidate, _, err := app.SaveOriginalPayload(workflowPayloadDirectory(root, "", "intake"), mustJSON(t, preview.IntakeCandidate))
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
		f := value.(*mcp.Form)
		shown, _ = json.Marshal(f)
		if err := acceptIntakeForm(f); err != nil {
			return err
		}
		f.Content = json.RawMessage(`{"reason":"用这套"}`)
		return nil
	}
	var output bytes.Buffer
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: &output, nativeForm: form}
	streams.nativeCall = writeIntakeFixtureCaller(t, filepath.Join(codexHome, ".codex"))
	args := []string{"--root", root, "--intake-receipt", candidate, "--configuration", "SavedChoice"}
	_, err = runWorkflowSelect(args, streams)
	var feedback *workflowControlFeedbackRequired
	if !errors.As(err, &feedback) || !strings.Contains(feedback.feedback, "selection-detail-model") || len(shown) != 0 {
		t.Fatal("selection must show the saved configuration before opening its form", err, string(shown))
	}
	for _, text := range []string{
		"需求与方案：requirements.md。", "requirements.md", "配置「SavedChoice」", "直接启动",
	} {
		if strings.Count(feedback.feedback, text) != 1 {
			t.Errorf("expected one occurrence of %q in %s", text, feedback.feedback)
		}
	}
	recordConfirmationProof(t, app.Run{Settings: codexHomeSettings(t, root, home)}, *streams.nativeCall, "select_intake", preparedReply(feedback))
	configuration.RoundLimits["product-review"] = 18
	if _, err := settings.WriteConfiguration(root, home, "project", "SavedChoice", configuration, true, nil); err != nil {
		t.Fatal(err)
	}
	_, err = runWorkflowSelect(args, streams)
	var updated *workflowControlFeedbackRequired
	if !errors.As(err, &updated) || updated.sources[0]["selection"] == feedback.sources[0]["selection"] || len(shown) != 0 {
		t.Fatal("changed configuration reused an earlier display or opened a form", err, string(shown))
	}
	recordConfirmationProof(t, app.Run{Settings: codexHomeSettings(t, root, home)}, *streams.nativeCall, "select_intake", preparedReply(updated))
	_, err = runWorkflowSelect(args, streams)
	if err != nil {
		t.Fatal(err)
	}
	selected, err := app.CheckIntakeSelection(root, candidate, "SavedChoice", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("native form=%s", shown)
	t.Logf("accepted exact selection=%+v", selected)
	if _, err := os.Stat(filepath.Join(root, ".gates", "engine")); !os.IsNotExist(err) {
		t.Fatal("probe unexpectedly started workflow", err)
	}
	// The saved configuration is shown in chat; the window carries its title only.
	for _, value := range []string{"selection-detail-model", "selection-detail-option"} {
		if strings.Contains(string(shown), value) {
			t.Errorf("configuration detail %q belongs in chat, not the native form: %s", value, shown)
		}
	}
	if !strings.Contains(output.String(), "\n用户说明：用这套") {
		t.Errorf("the user's note is not returned: %s", output.String())
	}
}

func codexHomeSettings(t *testing.T, root, home string) *settings.Effective {
	t.Helper()
	set, err := settings.Load(root, home)
	if err != nil {
		t.Fatal(err)
	}
	return &set
}

func TestIntakeSelectionDeclineRecordsNothingAndKeepsNote(t *testing.T) {
	var form *mcp.Form
	root := t.TempDir()
	mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Choose the saved configuration."))
	preview, err := app.PrepareIntake(root, "requirements.md", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	choice := app.IntakeSelection{Configuration: "保存配置", Digest: "current-choice"}
	streams := IO{Application: testDependencies(), Services: testExecutionServices(), nativeForm: func(value any) error {
		form = value.(*mcp.Form)
		form.Action, form.UnacceptedContent = "decline", json.RawMessage(`{"reason":"换一套"}`)
		return fmt.Errorf("native confirmation decline; operation was not executed")
	}}
	result, err := presentIntakeSelection(t, func(streams IO) (any, error) {
		return confirmIntakeSelection(streams, choice, "", settings.Effective{Configuration: settings.DefaultConfiguration()}, preview)
	}, streams)
	note := result.(string)
	if !errors.Is(err, errUserControlCancelled) || !strings.Contains(err.Error(), "换一套") || note != "" {
		t.Fatalf("decline = %q, %v", note, err)
	}
	if !strings.Contains(form.Message, "采用「保存配置」") {
		t.Errorf("message = %q", form.Message)
	}
}
func TestIntakeSelectionKeepsSeparateMaterials(t *testing.T) {
	for _, sharedVersion := range []bool{false, true} {
		t.Run(fmt.Sprintf("same-version=%v", sharedVersion), func(t *testing.T) {
			root := t.TempDir()
			requirement := cliStructuredRequirement("Test materials are both bound to the selected route.")
			solution := "A distinct plan for the original requirements.\n"
			if sharedVersion {
				solution = requirement
			}
			mustWriteCLI(t, filepath.Join(root, "requirements.md"), requirement)
			mustWriteCLI(t, filepath.Join(root, "solution.md"), solution)
			preview, err := app.PrepareIntake(root, "requirements.md", "solution.md", nil, true)
			if err != nil {
				t.Fatal(err)
			}
			receipt := preview.IntakeCandidate
			if (receipt.RequirementRevision == receipt.SolutionRevision) != sharedVersion {
				t.Fatal("fixture did not create the expected material versions")
			}
			streams := IO{nativeCall: intakeFixtureCaller(t), nativeForm: func(any) error {
				t.Fatal("opening a form before publishing its material versions")
				return nil
			}}
			choice := app.IntakeSelection{Configuration: "保存配置", Digest: "selected-version"}
			_, err = confirmIntakeSelection(streams, choice, "", settings.Effective{Configuration: settings.DefaultConfiguration()}, preview)
			var feedback *workflowControlFeedbackRequired
			if !errors.As(err, &feedback) {
				t.Fatalf("material display required before confirmation: %v", err)
			}
			for _, text := range []string{
				"需求：requirements.md。", "方案：solution.md。",
			} {
				if strings.Count(feedback.feedback, text) != 1 {
					t.Errorf("missing or repeated material %q in %s", text, feedback.feedback)
				}
			}
		})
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
	message := workflowIntakeSelectionDetails(settings.Effective{Configuration: configured}, "")
	names := map[string]string{
		"product-review": "产品审", "start-readiness": "技术审", "development": "开发",
		"qa-blackbox": "黑盒 QA", "qa-whitebox": "白盒 QA", "gate": "质量门", "repair": "返修", "judgement": "验证取舍",
	}
	for _, node := range definition.ExecutionNodes() {
		want := fmt.Sprintf("\n%s：平台 codex，模型 model-%s，推理强度 effort-%s，附加选项 a-option=first-%s、z-option=last-%s。", names[node.ID], node.ID, node.ID, node.ID, node.ID)
		if strings.Count(message, want) != 1 {
			t.Errorf("missing complete saved responsibility row %q in %s", want, message)
		}
		if _, saved := configured.RoundLimits[settings.RoundLimitKey(node.ID)]; saved {
			want := fmt.Sprintf("%s %d 轮（已保存）", names[node.ID], configured.RoundLimit(node.ID))
			if strings.Count(message, want) != 1 {
				t.Errorf("missing saved round limit %q", want)
			}
		}
	}
	if strings.Contains(message, "省略") || strings.Contains(message, "未保存") || strings.Contains(message, "轮（默认）") ||
		strings.Count(message, "轮（已保存）") != len(settings.RoundLimitNodes) {
		t.Errorf("fully saved route showed extra defaults or omitted limits: %s", message)
	}
}

func TestIntakeSelectionExplainsUnspecifiedExecutionAndDefaultRounds(t *testing.T) {
	configured := settings.DefaultConfiguration()
	message := workflowIntakeSelectionDetails(settings.Effective{Configuration: configured}, "")
	const inheritance = "产品审、技术审、开发、质量门、返修、验证取舍：模型和推理强度沿用主会话。"
	for _, text := range []string{"启用节点：", "QA：未选择。质量门：全部已发现的普通门。", "自动轮数上限：产品审 3 轮（默认），技术审 3 轮（默认），黑盒 QA 2 轮（默认），白盒 QA 2 轮（默认），返修 3 轮（默认）。", inheritance} {
		if strings.Count(message, text) != 1 {
			t.Errorf("missing or repeated default route detail %q in %s", text, message)
		}
	}
	if strings.Contains(message, "未保存") || strings.Contains(message, "轮（已保存）") || strings.Count(message, "\n") != 3 {
		t.Errorf("default route included empty or misplaced rows: %s", message)
	}

	first := definition.ExecutionNodes()[0]
	configured.Execution = map[string]settings.ExecutionChoice{first.ID: {Provider: "codex"}}
	configured.RoundLimits = map[string]int{"tech-review": 17}
	configured.QAModes = []string{settings.BlackboxQAID, settings.WhiteboxQAID}
	configured.Gates = &[]string{"complexity", "implementation-quality"}
	message = workflowIntakeSelectionDetails(settings.Effective{Configuration: configured}, "")
	for _, text := range []string{
		"产品审：平台 codex，模型和推理强度用该平台的默认值。", "\n技术审、开发、黑盒 QA、白盒 QA、质量门、返修、验证取舍：模型和推理强度沿用主会话。",
		"自动轮数上限：产品审 3 轮（默认），技术审 17 轮（已保存），黑盒 QA 2 轮（默认），白盒 QA 2 轮（默认），返修 3 轮（默认）。",
		"QA：黑盒、白盒。质量门：complexity、implementation-quality。",
	} {
		if strings.Count(message, text) != 1 {
			t.Errorf("missing or repeated partial route detail %q in %s", text, message)
		}
	}
	if strings.Contains(message, "未保存") || strings.Count(message, "\n") != 4 {
		t.Errorf("partial route included empty or misplaced rows: %s", message)
	}
}

func TestIntakeSelectionNamesDutiesThatInheritTheControllerModel(t *testing.T) {
	small := settings.ExecutionChoice{Model: "small", ReasoningEffort: "low"}
	configured := settings.Effective{Configuration: settings.DefaultConfiguration()}
	configured.Configuration.QAModes = []string{settings.BlackboxQAID}
	configured.Configuration.Execution = map[string]settings.ExecutionChoice{
		"product-review": small, "start-readiness": small, "qa-blackbox": small, "gate": small,
		"development": {Model: "small"}, "repair": {Provider: host.Codex},
	}
	message := workflowIntakeSelectionDetails(configured, host.Claude)
	for _, text := range []string{
		"\n验证取舍：模型和推理强度沿用主会话。", "\n开发：模型 small，推理强度沿用主会话。", "\n返修：平台 codex，模型和推理强度用该平台的默认值。",
	} {
		if strings.Count(message, text) != 1 {
			t.Errorf("missing %q in %s", text, message)
		}
	}
	if strings.Contains(message, "白盒 QA：") {
		t.Errorf("a duty that does not run is listed as inheriting: %s", message)
	}

	configured.Values.Model = "large"
	message = workflowIntakeSelectionDetails(configured, host.Claude)
	if !strings.Contains(message, "\n验证取舍：模型用全局设置的 large，推理强度沿用主会话。") {
		t.Errorf("the known inherited model is not named: %s", message)
	}
}

// presentIntakeSelection consumes the program's original version display before
// the fixture answers its single actual selection form.
func presentIntakeSelection(t *testing.T, invoke func(IO) (any, error), streams IO) (any, error) {
	t.Helper()
	if streams.nativeCall == nil {
		streams.nativeCall = intakeFixtureCaller(t)
	}
	result, err := invoke(streams)
	var required *workflowControlFeedbackRequired
	var shown string
	if errors.As(err, &required) {
		shown = preparedReply(required)
	} else if reply, ok := result.(mcp.ToolResult); ok && quotedText(reply.Text) != "" {
		shown = reply.Text
	} else {
		return result, err
	}
	recordConfirmationProof(t, app.Run{}, *streams.nativeCall, "select_intake", shown)
	return invoke(streams)
}

func intakeFixtureCaller(t *testing.T) *host.Call {
	t.Helper()
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	return writeIntakeFixtureCaller(t, home)
}

func writeIntakeFixtureCaller(t *testing.T, configRoot string) *host.Call {
	t.Helper()
	const turn = "intake-turn"
	path := filepath.Join(configRoot, "sessions", "2026", "11", "27", "rollout-2026-11-27T10-00-00-"+feedbackParent+".jsonl")
	metadata := map[string]any{"type": "session_meta", "payload": map[string]string{"id": feedbackParent, "source": "vscode"}}
	start := map[string]any{"type": "event_msg", "payload": map[string]string{"type": "task_started", "turn_id": turn}}
	settings := map[string]any{"type": "turn_context", "payload": map[string]any{"turn_id": turn, "model": "controller-model", "effort": "high", "approval_policy": "never", "permission_profile": map[string]string{"type": "disabled"}}}
	mustWriteCLI(t, path, string(mustJSON(t, metadata))+"\n"+string(mustJSON(t, start))+"\n"+string(mustJSON(t, settings))+"\n")
	return &host.Call{Provider: host.Codex, Session: feedbackParent, Turn: turn}
}

func projectConfirmationFixture(t *testing.T, root string) (*host.Call, app.Run) {
	t.Helper()
	userDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	configured, err := settings.Load(root, userDir)
	if err != nil {
		t.Fatal(err)
	}
	nativeRoot, err := harness.NativeConfigRoot(host.Codex, configured.Values)
	if err != nil {
		t.Fatal(err)
	}
	return writeIntakeFixtureCaller(t, nativeRoot), app.Run{Settings: &configured}
}

func presentedIntakeArguments(t *testing.T, raw json.RawMessage, streams IO) json.RawMessage {
	t.Helper()
	var args map[string]any
	if err := json.Unmarshal(raw, &args); err != nil {
		t.Fatal(err)
	}
	args["presentation"] = streams.presentation
	return mustJSON(t, args)
}

func TestCancelledReselectionReportsWhetherOriginalChoiceHolds(t *testing.T) {
	const original, other = "原配置", "另一套"
	const kept = "用户已选择配置「" + original + "」，这也是启动决定。用 workflow start 启动，加上 --intake-receipt 和保存的文件。"
	for _, test := range []struct {
		name, note  string
		chosen      bool
		changed     bool
		wantMessage string
	}{
		{name: "original choice holds", chosen: true, wantMessage: errUserControlCancelled.Error() + "\n" + kept},
		{name: "no original choice", wantMessage: errUserControlCancelled.Error()},
		{name: "original configuration changed", chosen: true, changed: true, wantMessage: errUserControlCancelled.Error()},
		{name: "note is kept", chosen: true, note: "换一套", wantMessage: errUserControlCancelled.Error() + "\n用户说明：换一套\n" + kept},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, home := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			configuration := settings.DefaultConfiguration()
			for _, name := range []string{original, other} {
				if _, err := settings.WriteConfiguration(root, home, "project", name, configuration, false, nil); err != nil {
					t.Fatal(err)
				}
			}
			mustWriteCLI(t, filepath.Join(root, "requirements.md"), cliStructuredRequirement("Cancelling a reselection keeps the recorded choice."))
			preview, err := app.PrepareIntake(root, "requirements.md", "", nil, true)
			if err != nil {
				t.Fatal(err)
			}
			receipt := preview.IntakeCandidate
			if err := app.CompleteIntakeClarification(&receipt); err != nil {
				t.Fatal(err)
			}
			if err := app.IdentifyIntake(&receipt); err != nil {
				t.Fatal(err)
			}
			candidate := filepath.Join(root, ".gates", "tmp", "intake-material-"+receipt.IntakeID+".json")
			if test.chosen {
				chooseCLIIntake(t, root, &receipt, original)
			} else if err := os.MkdirAll(filepath.Dir(candidate), 0700); err != nil {
				t.Fatal(err)
			} else if err := saveWorkflowCandidate(candidate, receipt); err != nil {
				t.Fatal(err)
			}
			if test.changed {
				configuration.RoundLimits = map[string]int{"product-review": 7}
				if _, err := settings.WriteConfiguration(root, home, "project", original, configuration, true, nil); err != nil {
					t.Fatal(err)
				}
			}
			recordPath := filepath.Join(root, ".gates", "tmp", "intake-selection", receipt.IntakeID)
			before, beforeErr := os.ReadFile(recordPath)
			streams := IO{Application: testDependencies(), Services: testExecutionServices(), Stdout: io.Discard, nativeForm: func(value any) error {
				form := value.(*mcp.Form)
				form.Action = "decline"
				if test.note != "" {
					form.UnacceptedContent = json.RawMessage(`{"reason":"` + test.note + `"}`)
				}
				return fmt.Errorf("native confirmation decline; operation was not executed")
			}}
			_, err = presentIntakeSelection(t, func(streams IO) (any, error) {
				return runWorkflowSelect([]string{"--root", root, "--intake-receipt", candidate, "--configuration", other}, streams)
			}, streams)
			if !errors.Is(err, errUserControlCancelled) || err.Error() != test.wantMessage {
				t.Fatalf("cancelled reselection = %v, want %q", err, test.wantMessage)
			}
			after, afterErr := os.ReadFile(recordPath)
			if !bytes.Equal(before, after) || (beforeErr == nil) != (afterErr == nil) {
				t.Fatalf("cancelled reselection changed the recorded choice: %s -> %s (%v, %v)", before, after, beforeErr, afterErr)
			}
		})
	}
}
