package cli

import (
	"errors"
	"fmt"
	"os"
	"strconv"

	"formal-gates/internal/app"
	"formal-gates/internal/harness"
	"formal-gates/internal/settings"
)

// workflowConfigurationChoice is one change to a saved configuration, made
// through the settings writer with its scope and revision checks.
type workflowConfigurationChoice struct {
	Enabled       *bool    `json:"enabled,omitempty"`
	Root          string   `json:"root"`
	Scope         string   `json:"scope,omitempty"`
	Configuration string   `json:"configuration,omitempty"`
	FlowNode      string   `json:"flowNode,omitempty"`
	QAMode        string   `json:"qaMode,omitempty"`
	Gates         []string `json:"gates,omitempty"`
	AllGates      bool     `json:"allGates,omitempty"`
	NoGates       bool     `json:"noGates,omitempty"`
}

// runConfigurationChoice saves a choice the user made in chat. One that takes
// pending work away is saved only after the user accepts its effects in a
// native form, and only while those effects are unchanged.
func runConfigurationChoice(streams IO, choice workflowConfigurationChoice) (int, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return 1, err
	}
	scope := choice.Scope
	if scope == "" {
		scope = "project"
	}
	edit := settingsProfileEdit{root: choice.Root, home: home, command: "set", flowNode: choice.FlowNode, qaMode: choice.QAMode, gates: choice.Gates, allGates: choice.AllGates, noGates: choice.NoGates}
	if choice.Enabled != nil {
		edit.enabled = strconv.FormatBool(*choice.Enabled)
	}
	if (choice.FlowNode != "" || choice.QAMode != "") != (choice.Enabled != nil) {
		return 1, fmt.Errorf("node and QA selections require enabled")
	}
	var values settings.Values
	write := func(approve func(app.ConfigurationChange) error) error {
		check := streams.Application.ConfigurationWriteGuard(choice.Root, approve)
		_, err := settings.EditConfiguration(choice.Root, home, scope, choice.Configuration, nil, edit.apply, func(write settings.ConfigurationWrite, hold func(func())) error {
			values = write.Values
			return check(write, hold)
		})
		return err
	}
	const saved = "配置已修改并保存。"
	err = write(nil)
	var required *app.ConfigurationUserControlRequired
	if !errors.As(err, &required) {
		if err != nil {
			return 1, err
		}
		return printText(streams.Stdout, saved)
	}
	change := required.Change
	if streams.nativeForm == nil {
		return 1, fmt.Errorf("USER_CONTROL_REQUIRED: 当前宿主不支持表单，配置没有修改。请用户在配置面板中亲自选择并保存，或在支持表单的宿主中确认。\n%s", change.Preview())
	}
	item := workflowConfirmationItem{
		source:  map[string]string{"root": choice.Root, "configuration": choice.Configuration, "change": change.Digest},
		problem: "本次配置修改会减少待执行职责。",
		action:  "应用当前保存范围内对配置「" + change.Name + "」的改动。",
		effects: change.Preview(),
	}
	if err := requireWorkflowConfirmation(streams, workflowInlineRun{}, values, []workflowConfirmationItem{item}); err != nil {
		return 1, err
	}
	message, err := workflowConfirmationCard("确认配置修改", "关闭「"+change.Name+"」配置中的部分后续职责。")
	if err != nil {
		message, err = workflowConfirmationCard("确认配置修改", "关闭对话列出的后续职责，已领取的工作沿用原配置。")
	}
	if err != nil {
		return 1, err
	}
	form := harness.ConfirmationForm(message)
	action, note, err := workflowConfirmationAnswer(&form, workflowInteractionConfirmation(streams, streams.nativeForm)(&form))
	if err != nil {
		return 1, err
	}
	text := "用户没有同意这次修改，配置保持不变。"
	if action == "accept" {
		text = saved
		if err := write(func(current app.ConfigurationChange) error {
			if current.Digest != change.Digest {
				return fmt.Errorf("configuration effects changed after user confirmation; reload and retry")
			}
			return workflowInteractionContextError(streams)
		}); err != nil {
			return 1, err
		}
	}
	if note != "" {
		text += "\n用户说明：" + note
	}
	return printText(streams.Stdout, text)
}
