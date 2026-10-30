package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/harness"
	"formal-gates/internal/panel"
	"formal-gates/internal/settings"
)

// selectWorkflowRun resolves a public reentry from existing engine authority.
// Multiple top-level runs require a displayed position; no run pointer is saved.
func selectWorkflowRun(root string, runID *string, position int, out io.Writer) (*facade.Facade, bool, error) {
	if position < 0 || position != 0 && strings.TrimSpace(*runID) != "" {
		return nil, true, fmt.Errorf("select a run number or an exact run-id, not both")
	}
	if strings.TrimSpace(*runID) != "" {
		f, _, err := openEngineIfPresent(root, *runID)
		return f, true, err
	}
	runs, err := workflowRunChoices(root)
	if err != nil {
		return nil, true, err
	}
	if position > len(runs) {
		return nil, true, fmt.Errorf("run number is not in the current choices")
	}
	if position == 0 && len(runs) > 1 {
		choices := make([]map[string]any, 0, len(runs))
		for index, run := range runs {
			run.view["run"] = index + 1
			choices = append(choices, run.view)
		}
		_, err := printJSON(out, map[string]any{"runs": choices, "action": "Select the target with --run and its displayed number"})
		return nil, false, err
	}
	if len(runs) == 0 {
		return nil, true, nil
	}
	if position == 0 {
		position = 1
	}
	selected := runs[position-1]
	*runID = selected.id
	return selected.facade, true, selected.openErr
}

// workflowRunChoice is one top-level run as users select it by number.
type workflowRunChoice struct {
	id      string
	view    map[string]any
	facade  *facade.Facade
	openErr error
}

// workflowRunChoices lists the top-level runs in their selection order. A run
// that cannot be opened stays a visible choice.
func workflowRunChoices(root string) ([]workflowRunChoice, error) {
	entries, err := os.ReadDir(filepath.Join(root, facade.EngineNamespace))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var runs []workflowRunChoice
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		directory := filepath.Join(root, facade.EngineNamespace, entry.Name())
		statePath := filepath.Join(directory, "state.json")
		if _, err := os.Stat(statePath); os.IsNotExist(err) {
			statePath = filepath.Join(directory, "terminal-summary.json")
			if _, err := os.Stat(statePath); os.IsNotExist(err) {
				continue
			} else if err != nil {
				return nil, err
			}
		} else if err != nil {
			return nil, err
		}
		f, _, openErr := openEngineIfPresent(root, entry.Name())
		err := openErr
		var run facade.Run
		if err == nil {
			run, err = f.Show()
		}
		choice := map[string]any{"runId": entry.Name()}
		if err != nil {
			// An unavailable run remains a visible choice. Its immutable request
			// identifies children; only raw Diagnose may inspect its old envelope.
			body, readErr := os.ReadFile(filepath.Join(directory, "request.json"))
			var request facade.StartRequest
			if readErr != nil || json.Unmarshal(body, &request) != nil {
				return nil, err
			}
			if request.MasterRunID != "" {
				continue
			}
			diagnostic, diagnosticErr := facade.Diagnose(statePath, "", "")
			if diagnosticErr != nil {
				return nil, err
			}
			choice["status"] = diagnostic.Summary["status"]
			choice["available"], choice["error"] = false, err.Error()
		} else {
			if run.MasterRunID != "" {
				continue
			}
			choice["status"] = run.Status
			if run.IntakeConfirmationReceipt != nil {
				choice["requirement"] = run.IntakeConfirmationReceipt.RequirementSource
			}
		}
		runs = append(runs, workflowRunChoice{id: entry.Name(), view: choice, facade: f, openErr: openErr})
	}
	return runs, nil
}

func runWorkflowSelect(args []string, streams IO) (int, error) {
	flags := newFlagSet("workflow select", streams)
	root := flags.String("root", ".", "project directory")
	intake := flags.Int("intake", 0, "original intake position")
	candidate := flags.String("intake-receipt", "", "exact original intake candidate file")
	configuration := flags.String("configuration", "", "explicit saved configuration choice")
	if code, err, done := parseFlagSet(flags, args, streams.Stdout); done {
		return code, err
	}
	if *intake < 0 || (*intake == 0 && *candidate == "") || (*intake != 0 && *candidate != "") {
		return 1, fmt.Errorf("select an original intake position")
	}
	absRoot, err := panel.CanonicalRoot(*root)
	if err != nil {
		return 1, err
	}
	*root = absRoot
	path := *candidate
	if path != "" {
		path, err = filepath.Abs(path)
		if err != nil {
			return 1, err
		}
	} else {
		var done bool
		path, done, err = selectOriginalPayload(workflowPayloadDirectory(*root, "", "intake"), *intake, streams.Stdout)
		if err != nil {
			return 1, err
		}
		if !done {
			return 1, fmt.Errorf("no saved intake candidate")
		}
	}
	ctx := streams.Context
	if ctx == nil {
		ctx = context.Background()
	}
	selection, err := facade.SelectIntake(ctx, *root, path, *configuration, func(choice facade.IntakeSelection, configured settings.Configuration) error {
		return confirmIntakeSelection(streams, choice, configured)
	}, nil, "")
	if err != nil {
		return 1, err
	}

	if err := panel.SelectOpenIntake(ctx, *root, path, selection.Configuration); err != nil {
		return 1, err
	}
	return printValue(streams.Stdout, selection, nil)
}

func confirmIntakeSelection(streams IO, choice facade.IntakeSelection, configured settings.Configuration) error {
	var nodes []string
	for _, node := range definition.MainFlowNodes() {
		if configured.FlowNodeEnabled(node.ID) {
			nodes = append(nodes, node.Description)
		}
	}
	gates := "全部已发现的普通门"
	if configured.Gates != nil {
		gates = strings.Join(*configured.Gates, "、")
		if gates == "" {
			gates = "无普通门"
		}
	}
	qaModes := strings.Join(configured.QAModes, "、")
	if qaModes == "" {
		qaModes = "未选择"
	}
	message := "为本次受理选择配置「" + choice.Configuration + "」。\n启用节点：" + strings.Join(nodes, "、") + "。\nQA：" + qaModes + "；质量门：" + gates + "。"
	message += "\n执行选择（以下为保存值；未保存的平台继承运行平台，未保存的模型、推理强度及附加选项在同平台继承运行值，跨平台使用原生默认值）："
	savedValue := func(value string) string {
		if value == "" {
			return "未保存"
		}
		return value
	}
	for _, node := range definition.ExecutionNodes() {
		execution := configured.Execution[node.ID]
		options := []string{}
		for name, value := range execution.Options {
			options = append(options, name+"="+value)
		}
		slices.Sort(options)
		message += fmt.Sprintf("\n%s（%s）：平台=%s；模型=%s；推理强度=%s；附加选项=%s", node.Description, node.ID,
			savedValue(execution.Provider), savedValue(execution.Model), savedValue(execution.ReasoningEffort), savedValue(strings.Join(options, "；")))
	}
	message += "\n自动轮数上限："
	for _, node := range settings.RoundLimitNodes {
		source := "默认"
		if _, saved := configured.RoundLimits[node]; saved {
			source = "已保存"
		}
		message += fmt.Sprintf("\n%s：%d 轮（%s）", node, configured.RoundLimit(node), source)
	}
	message += "\n这只完成配置选择，启动仍需之后在对话明确确认。"

	if streams.nativeForm == nil {
		if _, err := terminalControlInput(streams); err != nil {
			return err
		}
		return confirmTerminalChoice(streams, message)
	}
	form := harness.Form{Message: message, RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{
		"choice": workflowChoiceProperty("本次配置选择", []protocol.AskOption{{ID: "select", Label: "使用此配置"}, {ID: "cancel", Label: "取消"}}),
	}, "required": []string{"choice"}}}
	if err := workflowInteractionConfirmation(streams, streams.nativeForm)(&form); err != nil {
		return err
	}
	var answer struct {
		Choice string `json:"choice"`
	}
	if form.Action != "accept" {
		return errUserControlCancelled
	}
	if err := harness.StrictDecode(form.Content, &answer); err != nil {
		return err
	}
	if answer.Choice != "select" {
		return errUserControlCancelled
	}
	return workflowInteractionContextError(streams)
}
