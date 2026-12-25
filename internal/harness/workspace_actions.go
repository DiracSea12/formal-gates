package harness

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"formal-gates/internal/engine/definition"
	"formal-gates/internal/engine/worker"
)

// workspaceAction names one action of the workspace tool and every field that
// it reads. The declaration and the argument check both come from it.
type workspaceAction struct {
	name               string
	required, optional []string
	use                string
}

var workspaceFields = map[string]any{
	"listing": workspaceNumber("list 或 search 返回的列表编号。"), "entry": workspaceNumber("条目编号。"),
	"section": workspaceText("材料中的段名。"), "record": workspaceNumber("材料中给出的 record 编号。"),
	"material": workspaceNumber("附件编号。"), "query": workspaceText("要查找的原文。"),
	"read": workspaceNumber("读取编号。"), "from": workspaceNumber("起始编号。"),
	"to":         map[string]any{"type": "integer", "minimum": 0, "description": "结束编号，含该项。"},
	"sourceRead": workspaceNumber("来源的读取编号。"), "sourceFrom": workspaceNumber("来源起始行。"), "sourceTo": workspaceNumber("来源结束行。"),
	"name": workspaceText("文件名，不含目录。"), "content": map[string]any{"type": "string", "description": "写入的内容。"},
	"executable":    map[string]any{"type": "boolean", "description": "是否可执行。"},
	"trials":        worker.TrialRequests(),
	"targetListing": workspaceNumber("目标目录的列表编号。"), "targetEntry": workspaceNumber("目标目录的条目编号。"),
}

func workspaceNumber(description string) map[string]any {
	return map[string]any{"type": "integer", "minimum": 1, "description": description}
}

func workspaceText(description string) map[string]any {
	return map[string]any{"type": "string", "minLength": 1, "description": description}
}

// workspaceActions lists the actions of the issued duty. They stay the same
// while the duty continues; each write checks the current permission.
func (t *nativeWorkspaceTools) workspaceActions() []workspaceAction {
	selected := []string{"listing", "entry"}
	lines := []string{"from", "to"}
	actions := []workspaceAction{
		{"list", nil, []string{"listing", "entry", "from"}, "列出目录。不填 listing、entry 时列出工作区根目录。"},
		{"read", selected, lines, "读取列出的文件。返回的 read 编号供修改和引用位置使用，testSymbols 是其中 Go 测试的编号。"},
		{"search", []string{"query"}, selected, "逐行查找与 query 相同的文字，不支持正则。填 listing、entry 时只查所选目录或文件。"},
	}
	readOnly := t.readOnly
	if t.material != nil {
		input := t.material.Input
		readOnly = readOnly && input.Handler != definition.HandlerDevelopmentBatch
		actions = append(actions, workspaceAction{"context", nil, []string{"section", "entry", "record", "from", "to"},
			"读取本职责的材料。不填 section 时连续给出必读的全部内容，最后一页的 onDemand 列出按需读取的段。填 section 读一段，再填 entry 只读其中一项。材料写明 section、entry、record 时，照这三个编号读取原始文字。"})
		if input.RequirementDocument.Content != "" {
			actions = append(actions, workspaceAction{"requirement", nil, []string{"material", "from", "to"},
				"读取已确认的需求，填 material 时读取该编号的附件。lines 和原文行号不同时，sourceLines 给出原文行号。"})
		}
		if t.hostWorker {
			actions = append(actions,
				workspaceAction{"message", nil, []string{"entry", "read", "from", "to"}, "读取用户补充的消息。不填时给出目录，填 entry 读取原文，再只填返回的 read 确认收到。"},
				workspaceAction{"payload", []string{"read"}, lines, "读取消息所引用的已保存原文，read 填该消息返回的编号。"})
		}
		validation := input.Validation
		if validation != nil && validation.Observation != nil && len(validation.Observation.Scopes)+len(validation.Observation.GateImpacts) > 0 {
			actions = append(actions, workspaceAction{"comparison", []string{"section", "entry"}, []string{"from"},
				"查看已签发版本之间的变更。section 填 scopes 或 gateImpacts，entry 填该段的条目编号。"})
		} else if validation != nil && (validation.Gate != nil || validation.ReviewArtifact != nil) {
			actions = append(actions, workspaceAction{"comparison", nil, []string{"from"},
				"查看已签发版本之间的变更。changes 是完整范围，slices 是各分片的范围，changesSincePrevious 是上次通过之后的变更。"})
		}
	}
	if t.material != nil && t.material.Input.Handler == definition.HandlerQAReview {
		actions = append(actions, workspaceAction{"trial", []string{"trials"}, nil,
			"在用完即弃的源码副本里依次试跑多条用例，逐条编号，返回每步的退出码、输出和改动过的源文件。把要试的用例放在一次调用里。"})
	}
	if readOnly {
		return actions
	}
	transfer := []string{"name", "targetListing", "targetEntry"}
	return append(actions,
		workspaceAction{"replace", []string{"read", "from", "to", "content"}, nil, "用 content 替换 read 所指文件的 from 到 to 行。to 等于 from-1 时插入在 from 行之前。"},
		workspaceAction{"copy-range", []string{"read", "from", "to", "sourceRead", "sourceFrom", "sourceTo"}, nil, "用 sourceRead 的 sourceFrom 到 sourceTo 行替换 read 所指文件的 from 到 to 行。"},
		workspaceAction{"create", []string{"name", "content"}, []string{"listing", "entry", "executable"}, "在所选目录新建文件。不填 listing、entry 时建在根目录。"},
		workspaceAction{"mkdir", []string{"name"}, selected, "在所选目录新建目录。不填 listing、entry 时建在根目录。"},
		workspaceAction{"remove", selected, nil, "删除所选文件或空目录。"},
		workspaceAction{"copy", selected, transfer, "复制所选文件。不填 name 时沿用原名，不填 targetListing、targetEntry 时放在根目录。"},
		workspaceAction{"move", selected, transfer, "移动所选文件，填法同 copy。"},
		workspaceAction{"executable", []string{"executable"}, []string{"read", "listing", "entry"}, "设置文件的可执行权限。用 read，或用 listing 和 entry 选择文件。"},
	)
}

func (t *nativeWorkspaceTools) workspaceDeclaration() map[string]any {
	names, properties := []string{}, map[string]any{}
	description := "每次只做一个 action，只填该 action 列出的字段，编号从 1 起。listing 和 entry 须同填。结果带 next 时，用相同字段加上 next 里的 from、to 继续读。\n"
	for _, action := range t.workspaceActions() {
		names = append(names, action.name)
		for _, field := range slices.Concat(action.required, action.optional) {
			properties[field] = workspaceFields[field]
		}
		choices := []string{}
		if len(action.required) > 0 {
			choices = append(choices, "必填 "+strings.Join(action.required, "、"))
		}
		if len(action.optional) > 0 {
			choices = append(choices, "可填 "+strings.Join(action.optional, "、"))
		}
		description += fmt.Sprintf("- %s（%s）：%s\n", action.name, strings.Join(choices, "；"), action.use)
	}
	properties["action"] = map[string]any{"type": "string", "enum": names}
	return map[string]any{"name": nativeWorkspaceTool, "description": description,
		"inputSchema": map[string]any{"type": "object", "properties": properties, "required": []string{"action"}, "additionalProperties": false}}
}

func (t *nativeWorkspaceTools) workspaceArguments(raw json.RawMessage) (nativeWorkspaceArguments, error) {
	var arguments nativeWorkspaceArguments
	var submitted map[string]any
	if err := json.Unmarshal(raw, &submitted); err != nil {
		return arguments, err
	}
	actions := t.workspaceActions()
	index := slices.IndexFunc(actions, func(action workspaceAction) bool { return action.name == submitted["action"] })
	if index < 0 {
		names := []string{}
		for _, action := range actions {
			names = append(names, action.name)
		}
		return arguments, fmt.Errorf("action 从 %s 中选一个", strings.Join(names, "、"))
	}
	action := actions[index]
	schema := t.workspaceDeclaration()["inputSchema"].(map[string]any)
	if err := worker.CheckFormat(schema, submitted, append([]string{"action"}, action.required...), action.optional); err != nil {
		return arguments, err
	}
	if err := json.Unmarshal(raw, &arguments); err != nil {
		return arguments, err
	}
	if slices.Contains(action.optional, "listing") && (arguments.Listing == 0) != (arguments.Entry == 0) {
		return arguments, fmt.Errorf("listing 和 entry 须同填")
	}
	return arguments, nil
}
