package cli

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
	"formal-gates/internal/harness"
	"formal-gates/internal/settings"
)

// Configuration choices are translated to the existing settings writer and
// checked against its scope-aware change preview before and after the form.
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
	Digest        string   `json:"digest,omitempty"`
}

func (choice workflowConfigurationChoice) settingsArgs() ([]string, error) {
	if choice.Root == "" || choice.Scope != "" && choice.Scope != "project" && choice.Scope != "user" {
		return nil, fmt.Errorf("configuration choice requires a project and a valid scope")
	}
	categories := 0
	for _, selected := range []bool{choice.FlowNode != "", choice.QAMode != "", len(choice.Gates) != 0 || choice.AllGates || choice.NoGates} {
		if selected {
			categories++
		}
	}
	if categories != 1 || choice.AllGates && (choice.NoGates || len(choice.Gates) != 0) || choice.NoGates && len(choice.Gates) != 0 || (choice.FlowNode != "" || choice.QAMode != "") != (choice.Enabled != nil) {
		return nil, fmt.Errorf("choose one workflow node, QA group or ordinary gate selection")
	}
	args := []string{"set", "--root", choice.Root}
	if choice.Scope != "" {
		args = append(args, "--scope", choice.Scope)
	}
	if choice.Configuration != "" {
		args = append(args, "--configuration", choice.Configuration)
	}
	if choice.FlowNode != "" {
		args = append(args, "--flow-node", choice.FlowNode, "--enabled", strconv.FormatBool(*choice.Enabled))
	} else if choice.QAMode != "" {
		args = append(args, "--qa-mode", choice.QAMode, "--enabled", strconv.FormatBool(*choice.Enabled))
	} else if choice.AllGates {
		args = append(args, "--all-gates")
	} else if choice.NoGates {
		args = append(args, "--no-gates")
	} else {
		for _, gate := range choice.Gates {
			args = append(args, "--gate", gate)
		}
	}
	return args, nil
}

var errConfigurationPreview = errors.New("configuration preview only")

func workflowConfigurationConversation(streams IO, choice workflowConfigurationChoice) (map[string]any, error) {
	args, err := choice.settingsArgs()
	if err != nil {
		return nil, err
	}
	var output, diagnostics bytes.Buffer
	streams.Stdout, streams.Stderr = &output, &diagnostics
	var required *facade.ConfigurationUserControlRequired
	// A first choice applies at once unless its effects need the user; the
	// write guard refuses those before anything is written.
	if choice.Digest == "" {
		_, err := runSettingsCommand(args, streams, nil, nil)
		if errors.As(err, &required) {
			return map[string]any{"status": "confirmation_required", "change": required.Change, "feedback": required.Change.Preview()}, nil
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"status": "applied"}, nil
	}
	// A choice confirmed earlier is previewed again without writing: its
	// effects must still be the ones the user saw.
	previewOnly := func(check settings.ConfigurationWriteGuard) settings.ConfigurationWriteGuard {
		return func(scope string, before, after []settings.ConfigurationOption) error {
			if err := check(scope, before, after); err != nil {
				return err
			}
			return errConfigurationPreview
		}
	}
	_, err = runSettingsCommand(args, streams, nil, previewOnly)
	if errors.Is(err, errConfigurationPreview) {
		return nil, fmt.Errorf("configuration effects changed; review the current choices")
	}
	if !errors.As(err, &required) {
		return nil, err
	}
	if choice.Digest != required.Change.Digest {
		return nil, fmt.Errorf("configuration effects changed; review the current choices")
	}
	if streams.nativeForm == nil {
		return nil, fmt.Errorf("USER_CONTROL_REQUIRED: current host cannot confirm this configuration change")
	}
	message := "配置「" + required.Change.Name + "」"
	if required.Change.Scope == "user" {
		message += "影响所有读取此共享用户配置的项目。"
	} else {
		message += "影响当前项目中绑定此配置的流程。"
	}
	var nodes, gates []string
	for _, effect := range required.Change.Effects {
		for _, node := range effect.Nodes {
			if !slices.Contains(nodes, node) {
				nodes = append(nodes, node)
			}
		}
		for _, gate := range effect.Gates {
			if !slices.Contains(gates, gate) {
				gates = append(gates, gate)
			}
		}
	}
	if len(nodes) != 0 {
		message += "跳过后续节点：" + strings.Join(nodes, "、") + "。"
	}
	if len(gates) != 0 {
		message += "移除后续普通门：" + strings.Join(gates, "、") + "。"
	}
	message += "已经领取的职责保留原执行配置。"
	form := harness.Form{Message: message, RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{
		"choice": workflowChoiceProperty("本次操作", []protocol.AskOption{{ID: "confirm", Label: "确认本次选择"}, {ID: "cancel", Label: "取消"}}),
	}, "required": []string{"choice"}}}
	if err := workflowInteractionConfirmation(streams, streams.nativeForm)(&form); err != nil {
		return nil, err
	}
	var answer struct {
		Choice string `json:"choice"`
	}
	if form.Action != "accept" || harness.StrictDecode(form.Content, &answer) != nil || answer.Choice != "confirm" {
		return map[string]any{"status": "cancelled"}, nil
	}
	approved := false
	confirm := func(change facade.ConfigurationChange) error {
		if change.Digest != choice.Digest {
			return fmt.Errorf("configuration effects changed after user confirmation; reload and retry")
		}
		approved = true
		return workflowInteractionContextError(streams)
	}
	ensureProtected := func(check settings.ConfigurationWriteGuard) settings.ConfigurationWriteGuard {
		return func(scope string, before, after []settings.ConfigurationOption) error {
			approved = false
			if err := check(scope, before, after); err != nil {
				return err
			}
			if !approved {
				return fmt.Errorf("configuration effects changed after user confirmation; reload and retry")
			}
			return nil
		}
	}
	if _, err := runSettingsCommand(args, streams, confirm, ensureProtected); err != nil {
		return nil, err
	}
	return map[string]any{"status": "applied"}, nil
}
