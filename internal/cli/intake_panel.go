package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"formal-gates/internal/app"
	"formal-gates/internal/atomicfile"
	"formal-gates/internal/coordination"
	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/panel"
)

// publishIntakePreview reuses only the current completed intake for unchanged
// materials that have not started a run. The original numbered receipt also
// identifies exact-save intakes.
func publishIntakePreview(root, exact string, preview *app.IntakePreview) (string, int, bool, error) {
	if exact != "" && preview.IntakeCandidate.ClarificationDigest == "" {
		if err := app.IdentifyIntake(&preview.IntakeCandidate); err != nil {
			return "", 0, false, err
		}
		return exact, 0, false, saveWorkflowCandidate(exact, preview.IntakeCandidate)
	}
	directory := workflowPayloadDirectory(root, "", "intake")
	unlock, err := coordination.AcquirePathWaiting(filepath.Join(directory, "precheck.lock"), "intake publication")
	if err != nil {
		return "", 0, false, err
	}
	defer unlock()
	paths, err := app.OriginalPayloadPaths(directory)
	if err != nil {
		return "", 0, false, err
	}
	position, reused := 0, false
	if len(paths) != 0 {
		body, err := atomicfile.ReadFile(paths[len(paths)-1])
		if err != nil {
			return "", 0, false, err
		}
		var current app.IntakeConfirmationReceipt
		if err := json.Unmarshal(body, &current); err != nil {
			return "", 0, false, err
		}
		digest, err := app.IntakeDigest(current)
		if err != nil {
			return "", 0, false, err
		}
		if current.IntakeID != "" && current.ClarificationDigest == digest && digest == preview.IntakeCandidate.Digest {
			runID, err := app.IntakeRun(root, current.IntakeID)
			if err != nil {
				return "", 0, false, err
			}
			reused = runID == ""
			if reused {
				preview.IntakeCandidate, position = current, len(paths)
			}
		}
	}
	if !reused {
		if err := app.IdentifyIntake(&preview.IntakeCandidate); err != nil {
			return "", 0, false, err
		}
	}
	body, err := json.MarshalIndent(preview.IntakeCandidate, "", "  ")
	if err != nil {
		return "", 0, false, err
	}
	body = append(body, '\n')
	if exact != "" {
		if err := app.WriteOriginalPayload(exact, body, false); err != nil {
			return "", 0, false, err
		}
	}
	savedPath := ""
	if reused {
		savedPath = paths[position-1]
	} else {
		savedPath, position, err = app.SaveOriginalPayload(directory, body)
		if err != nil {
			return "", 0, false, err
		}
	}
	if exact != "" {
		return exact, 0, reused, nil
	}
	return savedPath, position, reused, nil
}

func printRepeatedIntakePreview(streams IO, root, candidate string, preview app.IntakePreview, position int) (int, error) {
	next := ""
	selection, err := app.CheckIntakeSelection(root, candidate, "", "")
	switch {
	case err == nil:
		next = intakeSelectedText(streams, selection.Configuration, position)
	case errors.Is(err, os.ErrNotExist):
		next = intakeSelectText(streams, position)
	default:
		next = "原来的配置选择不能沿用：" + err.Error() + "\n" + intakeSelectText(streams, position)
	}
	return printText(streams.Stdout, intakePreviewText(preview, position)+"\n\n"+next)
}

// intakePreviewText shows how the program read the intake's material.
func intakePreviewText(preview app.IntakePreview, position int) string {
	receipt := preview.IntakeCandidate
	sources := "预检通过，已存为受理材料"
	if position != 0 {
		sources += fmt.Sprintf(" %d（intake）", position)
	}
	sources += "。\n需求：" + receipt.RequirementSource
	if preview.SolutionSource != receipt.RequirementSource {
		sources += "\n方案：" + preview.SolutionSource
	}
	sources += intakeBaselineText(receipt)
	var others []string
	for _, material := range preview.Materials {
		if material.Path != receipt.RequirementSource && material.Path != preview.SolutionSource {
			others = append(others, "- "+material.Path)
		}
	}
	parts := []string{sources, workflowNumberedText("一并冻结的材料", others)}
	parts = append(parts, requirementPointsText(preview.RequirementDocument), workflowPlanProgressText([]app.Run{{FlowProgress: preview.Flow}}))
	return strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), "\n\n")
}

// intakeBaselineText names the baseline the user chose for the run, if any.
func intakeBaselineText(receipt app.IntakeConfirmationReceipt) string {
	if receipt.BaseSnapshot == "" {
		return ""
	}
	return "\n起始版本：" + vcs.ShortRevision(receipt.BaseSnapshot)
}

func intakeSelectText(streams IO, position int) string {
	if streams.nativeTool != "" {
		return fmt.Sprintf("用 select_intake 请用户选择配置并启动，intake = %d。", position)
	}
	return "用 workflow select 请用户选择配置，" + intakeArgument(position) + "。"
}

func intakeSelectedText(streams IO, configuration string, position int) string {
	chosen := "用户已选择配置「" + configuration + "」，这也是启动决定。"
	if streams.nativeTool != "" {
		return chosen + fmt.Sprintf("用 select_intake 启动，intake = %d。", position)
	}
	return chosen + "用 workflow start 启动，" + intakeArgument(position) + "。"
}

// intakePanelText tells how an intake's panel ended and what to do next. A
// repeated precheck of unchanged material opens no panel, so an intake left
// unselected is selected in the conversation.
func intakePanelText(streams IO, result panel.Result, position int) string {
	if result.Status == "selected" {
		return intakeSelectedText(streams, result.Configuration, position)
	}
	next := intakeSelectText(streams, position)
	if result.Status == "superseded" {
		next = "这份受理材料已失效，请重新预检，再请用户选择配置。"
	}
	return fmt.Sprintf("配置选择面板没有产生选择：状态 %s，原因：%s。\n%s", result.Status, result.Reason, next)
}

// intakeArgument names an intake to a workflow command. One saved to a named
// file has no position.
func intakeArgument(position int) string {
	if position == 0 {
		return "加上 --intake-receipt 和保存的文件"
	}
	return fmt.Sprintf("加上 --intake %d", position)
}

// A ready intake opens its initial selection before publishing its receipt.
// A service owner retains all its original windows until they are resolved.
// Under the MCP service the window opens on the serving controller's panel
// service, which keeps it open while the call returns with the notice of where
// to select. Without it the call waits for the window and ends with its result.
func printInitialIntakePreview(streams IO, root, candidate string, preview app.IntakePreview, position int, complete bool, packageRoot string) (int, error) {
	checked := intakePreviewText(preview, position) + "\n\n"
	if !complete {
		return printText(streams.Stdout, checked+"需求澄清还没有标记完成。与用户核对完需求和方案后，标记澄清完成再预检一次。")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return 1, err
	}
	enabled, err := panelSelectionEnabled(root, home)
	if err != nil {
		return 1, err
	}
	if !enabled {
		return printText(streams.Stdout, checked+intakeSelectText(streams, position))
	}
	candidate, err = filepath.Abs(candidate)
	if err != nil {
		return 1, err
	}
	publish := func(_ panel.WindowDescriptor, openErr error) error {
		next := openPanelNotice
		if openErr != nil {
			next = intakePanelText(streams, panel.Result{Status: "unavailable", Reason: openErr.Error()}, position)
		} else if streams.nativeTool != "" {
			next += fmt.Sprintf("\n用 select_intake 等用户选择并启动，不填 configuration，intake = %d。", position)
		}
		_, err := printText(streams.Stdout, checked+next)
		return err
	}
	if streams.panelCtl != nil {
		canonical, err := panel.CanonicalRoot(root)
		if err != nil {
			return 1, err
		}
		_, window, openErr := streams.panelCtl.openWindow(streams.Context, canonical, candidate, "", packageRoot)
		if err := publish(window, openErr); err != nil {
			return 1, err
		}
		return 0, nil
	}
	result, err := openPanelWindowAndWait(streams, root, home, candidate, "", packageRoot, publish)
	if err != nil {
		return 1, err
	}
	if result == nil {
		return 0, nil
	}
	return printText(streams.Stdout, "\n"+intakePanelText(streams, *result, position))
}
