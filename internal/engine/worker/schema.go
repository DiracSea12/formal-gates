package worker

import (
	"maps"

	"formal-gates/internal/engine/definition"
	developmentplan "formal-gates/internal/engine/plan"
	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/requirement"
)

type fields = map[string]any

// ResultSchema is the one submission format of a duty. It names what the duty
// can submit and selects issued items by their published numbers, so neither
// the issued items nor the progress of the work changes it. submissionFields
// decides which part an invocation owes, and decoding checks each selection.
func ResultSchema(input workflow.WorkerInput) (map[string]any, error) {
	role, err := semanticRole(input)
	if err != nil {
		return nil, err
	}
	format := dutyFormat(input, role)
	properties := format["properties"].(fields)
	reason := "做不了时只填 interruptionReason 和 blockingFact，写明原始事实。"
	switch {
	case input.Handler == definition.HandlerQAReview:
		reason += "指出实际缺少的输入。没有执行工具不妨碍审查用例。"
	case designingCases(role):
		reason += "只用于已签发材料受污染或无法读取，或缺少某项已确认的决策。设计无需先实跑，没有执行工具或拿不准方法都不算做不了。"
	case requiresQACommandEvidence(input):
		reason += "只用于准备调用时材料不可用、缺少已确认的决策或必需工具不可用。对照结果时可在此补充未完成的情况，同时交已完成的 records 或 commandIssues。"
	}
	properties["interruptionReason"] = text(reason)
	properties["blockingFact"] = choice(interruptionBlockingFacts(input, role), "阻止完成的事实类别。"+hostPermissionDeniedDescription)
	return format, nil
}

func dutyFormat(input workflow.WorkerInput, role any) map[string]any {
	switch role.(type) {
	case *Review:
		properties := fields{"message": plain("总体说明。"), "findings": list(findingFormat(input), "没有意见时填 []。")}
		if proposesReviewPlan(input) {
			properties["granularityReview"] = planFormat(input)
		}
		return object(nil, properties)
	case *DevelopmentPlan:
		return object(nil, fields{"granularityReview": planFormat(input)})
	case *Development, *DevelopmentContinuation:
		return object(nil, fields{
			"summary": text("实际完成的工作。"), "completion": completionFormat(),
			"commands":      list(text(""), "按 context 的 calls 顺序逐项给出实际命令。没有 calls 时省略。"),
			"remainingWork": text("没有做完时填写自己还要继续做的工作，同时填 summary，不填 completion。"),
		}, "做完时填 summary 和 completion。")
	case *Repair:
		return object(nil, fields{
			"summary": text("实际完成的修复。"), "completion": completionFormat(), "granularityReview": planFormat(input),
			"requirements":  list(text(""), "没有开发单元的直接修复，按 context 的 repairPoints 顺序逐项给出完成依据。"),
			"affectedCases": list(position("context 的 caseChoices 中的 selection。"), "本次修复影响的用例。"),
			"remainingWork": text("没有做完时填写自己还要继续做的工作，同时只填 summary。"),
		}, "四种交法选一种：需要开发计划时只填 granularityReview；直接修完时填 summary 和 requirements；按已有开发单元修完时填 summary 和 completion；一次提出并修完唯一开发单元时填 summary、completion 和 granularityReview，该单元不填 artifacts 和 newArtifacts。")
	case *ConflictResolution:
		return object(nil, fields{"summary": plain("怎样解决了冲突。")})
	case *CommandBindings:
		if input.Handler == definition.HandlerQADesign {
			return object(nil, fields{"commands": commandsFormat(`给出 calls 中这条用例的全部操作，按最终顺序排列。沿用的操作用 {"reuse":1} 选 facts.operations 中的位置，只填要改的字段。未列出的操作即删除。不含共享准备。`)})
		}
		return executionFormat()
	case *ExecutionJudgments:
		return executionFormat()
	case *Design:
		return designFormat(input)
	case *CaseReview:
		kind := input.Validation.Manifest.Binding.ReviewKind
		return object(nil, fields{
			"sourceDecisions":     list(decisionFormat(qa.ReviewSource, kind), "逐项判断 context 的 sources，已沿用上次结论的不填。"),
			"pointDecisions":      list(decisionFormat(qa.ReviewPoint, kind), "逐项判断 context 的 coverage，已沿用上次结论的不填。"),
			"caseDecisions":       list(decisionFormat(qa.ReviewCase, kind), "逐条判断 context 的 cases，已沿用上次结论的不填。"),
			"sharedStepDecisions": list(decisionFormat(qa.ReviewSharedStep, kind), "逐条判断 context 的 sharedSteps，已沿用上次结论的不填。"),
		})
	case *ObservationJudgments:
		return object(nil, fields{
			"scopes": list(object([]string{"cases", "reason"}, fields{
				"cases": list(position("该项 approvedCases 中的 selection。"), ""), "reason": text(""),
			}), "按 context 的 scopes 顺序逐项判断。没有时省略。"),
			"gateImpacts": list(object([]string{"decision", "reason"}, fields{
				"decision": choice(workflow.ImpactDecisions(), ""), "reason": text(""),
			}), "按 context 的 gateImpacts 顺序逐项判断。没有时省略。"),
		})
	case *Execution:
		return object(nil, fields{"records": list(comparisonFormat(), "对照 context 的 facts，每条用例一项。")})
	default:
		return object(nil, fields{
			"findings": list(findingFormat(input), "没有意见时填 []。"),
			"requirements": list(object([]string{"status", "evidence"}, fields{
				"status": choice([]string{workflow.OutcomePass, workflow.OutcomeFail}, ""), "evidence": text("判断依据。"),
				"findings": list(position("本次 findings 中的位置。"), "FAIL 对应的意见。"),
			}), "按 context 的 points 顺序逐项判断。没有 points 时省略。"),
		})
	}
}

// submissionFields names the root fields that this submission owes and those it
// can add. The issued progress and the chosen kind of delivery decide them.
func submissionFields(input workflow.WorkerInput, role any, submitted map[string]any) (required, optional []string) {
	has := func(name string) bool { return !Blank(submitted[name]) }
	owe := func(name string, issued int) {
		if issued > 0 {
			required = append(required, name)
		}
	}
	pending, positions, commands := pendingDevelopmentCommands(input)
	if len(pending) > 0 && input.Handler == definition.HandlerDevelopmentBatch {
		optional = append(optional, "commands")
	}
	implements := input.Handler == definition.HandlerDevelopmentBatch || input.Handler == definition.HandlerRepair
	_, comparing := role.(*ExecutionJudgments)
	switch {
	case has("remainingWork") && implements:
		return []string{"summary", "remainingWork"}, optional
	case has("interruptionReason") && !comparing:
		return []string{"interruptionReason"}, []string{"blockingFact"}
	}
	switch role.(type) {
	case *Review:
		if proposesReviewPlan(input) {
			required = append(required, "granularityReview")
		}
		return append(required, "findings"), []string{"message"}
	case *DevelopmentPlan:
		return []string{"granularityReview"}, nil
	case *DevelopmentContinuation:
		return []string{"summary", "remainingWork"}, optional
	case *Development:
		required = append(required, "summary")
		if completionBatch(input) != nil {
			required = append(required, "completion")
		}
		for _, position := range positions {
			if commands[position] == "" {
				return append(required, "commands"), nil
			}
		}
		return required, optional
	case *Repair:
		if len(repairCaseIDs(input.Validation)) > 0 {
			optional = append(optional, "affectedCases")
		}
		switch {
		case completionBatch(input) != nil:
			return []string{"summary", "completion"}, optional
		case has("completion"):
			return []string{"summary", "completion", "granularityReview"}, optional
		case has("granularityReview"):
			return []string{"granularityReview"}, nil
		case len(standaloneRepairPoints(input)) > 0:
			return []string{"summary", "requirements"}, optional
		}
		return []string{"summary"}, optional
	case *ConflictResolution:
		return []string{"summary"}, nil
	case *CommandBindings:
		return []string{"commands"}, nil
	case *Design:
		optional = []string{"sharedSteps", "removeCases", "removeSharedSteps", "checkpoint"}
		if len(input.Validation.RevisionInstruction.Review().Findings()) != 0 {
			if submitted["checkpoint"] != true {
				required = []string{"answers"}
			}
			if optional = append(optional, "cases"); len(input.Validation.AffectedCases) == 0 {
				optional = append(optional, "coverage", "replace")
			}
			return required, optional
		}
		if len(input.Validation.AffectedCases) == 0 {
			return []string{"cases"}, append(optional, "coverage", "replace")
		}
		if has("removeCases") {
			return nil, append(optional, "cases")
		}
		return []string{"cases"}, optional
	case *CaseReview:
		for _, group := range qa.ReviewGroups() {
			field, _ := CaseReview{}.decisions(group)
			owe(field, len(owedDecisions(input.Validation, group)))
		}
		return required, nil
	case *ExecutionJudgments:
		optional = []string{"findings", "commandIssues", "interruptionReason"}
		if has("commandIssues") {
			return nil, append(optional, "records")
		}
		return []string{"records"}, optional
	case *ObservationJudgments:
		if o := input.Validation.Observation; o != nil {
			owe("scopes", len(o.Scopes))
			owe("gateImpacts", len(o.GateImpacts))
		}
		return required, nil
	case *Execution:
		return []string{"records"}, nil
	default:
		required = []string{"findings"}
		owe("requirements", len(input.RequirementPoints))
		return required, nil
	}
}

// proposesReviewPlan reports a technical review that prepares development.
func proposesReviewPlan(input workflow.WorkerInput) bool {
	return input.Review != nil && input.Review.Action == review.StartReadiness && !input.DevelopmentDisabled
}

func findingFormat(input workflow.WorkerInput) map[string]any {
	required := []string{"title", "severity", "actualError", "deferralImpact", "suggestedChange", "message"}
	category := plain("")
	if input.Review != nil && input.Review.Action == review.StartReadiness {
		required = append(required, "category")
		category = choice(review.TechnicalCategories(), "implementation-detail 最高为 P2。")
	}
	title := text("单行标题。")
	title["maxLength"] = FindingTitleLimit
	return object(required, fields{
		"title": title, "severity": choice(review.Severities(), ""), "severityRationale": plain(""), "category": category,
		"requirement": plain("违反的要求原文。"), "normalPath": plain("正常使用中怎样遇到。"),
		"actualError":     text("用一两句日常语言说明用户实际遇到的问题，不堆砌引文、编号或内部术语。"),
		"deferralImpact":  text("用一两句日常语言说明该问题影响什么正常使用或验收。"),
		"suggestedChange": text("用一两句日常语言说明具体建议改法。完整证据留在 message 中。"),
		"message":         plain("完整证据。"),
		"verification": object(nil, fields{
			"scope": plain(""), "severity": plain(""), "causality": plain(""), "reproduction": plain(""), "classification": plain(""),
		}),
		"locations": list(locationFormat("line", "requirementLine"), "问题所在的原文位置。"),
	})
}

func completionFormat() map[string]any {
	return object([]string{"dod", "handoff"}, fields{
		"dod":          list(text(""), "按本单元 dod 顺序逐项给出实际完成依据。"),
		"handoff":      text("交给后续单元的事实。"),
		"requirements": list(text(""), "本单元承担验收点时，按 context 的 points 顺序逐项给出完成依据。"),
	})
}

// planFormat covers new, carried and revised batches. Only a planning duty has a
// route draft to account for and declares verification goals; a repair writes commands.
func planFormat(input workflow.WorkerInput) map[string]any {
	planning := proposesVerificationGoals(input)
	item := func(name string) map[string]any {
		entry := object(nil, fields{"reuse": position("原单元中该项的位置，沿用时填写。"), "description": text("内容。新增时必填，沿用时省略表示不改。")})
		entry["anyOf"] = oneFrom([]string{"reuse"}, []string{"description"})
		items := list(entry, "按最终顺序给出完整的 "+name+"，未列出的原项即删除。")
		items["minItems"] = 1
		return items
	}
	capabilities := list(choice(append(developmentplan.DevelopmentExecutionCapabilities(), "INSTALL_CURRENT_CANDIDATE"), ""), "完成本单元需要的全部执行能力。原生命令由开发者按宿主许可执行，用户决定仍由用户作出。")
	capabilities["minItems"] = 1
	check := object(nil, fields{"reuse": position("context 的 checks 中已批准检查的位置，单独填写。"), "purpose": choice(developmentplan.DevelopmentCheckPurposes(), "")})
	invocation := "command"
	if planning {
		invocation = "goal"
		check["properties"].(fields)["goal"] = text("还没有命令的验证目标，由开发者准备命令。")
	} else {
		check["properties"].(fields)["command"] = text("新增的局部检查命令。")
	}
	check["anyOf"] = oneFrom([]string{"reuse"}, []string{invocation})
	batch := object(nil, fields{
		"reuse":                 position("沿用原计划中该位置的单元，只填要改的字段，省略的字段保留原值。原计划见 context 的 batches，没有时见 draft。"),
		"executionRequirements": capabilities, "owner": count("0 为主合并，正数为分片号。"),
		"dependsOn": list(position(""), "所依赖单元在本次 batches 中的位置。"),
		"subtasks":  item("subtasks"), "dod": item("dod"),
		"deliverable": plain(""), "publicEntry": plain(""), "interfaces": plain(""), "stateBoundary": plain(""), "risk": plain(""),
		"rollback": plain(""), "recovery": plain(""), "handoff": plain(""), "contextCost": plain(""),
		"artifacts":    list(locationFormat(), "要改的已有文件。artifacts 和 newArtifacts 至少给出一个文件。"),
		"newArtifacts": list(plain(""), "要新建的文件路径。"),
		"requirements": list(position(""), "本单元承担的验收点在 context 的 points 中的位置。有验收点时必填。"),
		"checks":       list(check, "沿用已批准的检查，或新增本单元的检查。"),
		"spike":        flag("先行验证的单元，只能放在第一位。"),
	})
	batch["anyOf"] = oneFrom([]string{"reuse"}, []string{"executionRequirements", "subtasks", "deliverable", "publicEntry", "interfaces", "stateBoundary", "risk", "dod", "rollback", "recovery", "handoff", "contextCost"})
	properties := fields{
		"reason":           plain("为什么这样分单元。"),
		"batches":          list(batch, "按最终顺序给出完整的单元列表，新单元和沿用的单元用同一套位置。"),
		"verificationTier": choice(developmentplan.GranularityVerificationTiers(), "CHECKPOINT 须同时填 checkpointGroups 和 checkpointReason。"),
		"checkpointGroups": list(list(position(""), ""), "每组所含单元在本次 batches 中的位置。"),
		"checkpointReason": plain(""),
	}
	if planning {
		added := batch["properties"].(fields)
		added["draft"] = position("本单元承接的路线草案单元，在 context 的 draft 中的位置。每个草案单元都要被承接，或在 removed 中说明。")
		added["reason"] = text("增量重做中改动沿用单元的原因，有改动时必填。")
		removal := object([]string{"reason"}, fields{"reuse": position("不再沿用的原计划单元。"), "draft": position("没有单元承接的草案单元。"), "reason": text("")})
		removal["anyOf"] = oneFrom([]string{"reuse"}, []string{"draft"})
		properties["removed"] = list(removal, "不再出现的原计划单元和没有承接的草案单元，逐项说明原因，合并到其他单元的也要列出。")
	}
	return object(nil, properties, "首次提出时填写 reason、batches 和 verificationTier。已有原计划或草案时，省略的字段保留原值。")
}

func executionFormat() map[string]any {
	return object(nil, fields{
		"commands": commandsFormat("只在 context 列出 calls 时填写，每个编号一项。还没有准备好的不写，程序会再次签发。"),
		"records":  list(comparisonFormat(), "没有 calls 时填写。对照 context 的 facts，每条用例一项。还没有完成的不写，程序会再次签发。"),
		"findings": list(findingFormat(workflow.WorkerInput{}), "对照时发现的其他问题。"),
		"commandIssues": list(object([]string{"case", "operation", "reason"}, fields{
			"case": position("facts 中的用例编号。"), "operation": position("该用例 operations 中的 entry。"), "reason": text("实际出现的全部相关问题。"),
		}), "程序准备的调用没有执行到已批准的步骤时，每条用例报一项，这条用例不写 records，其他用例照常对照。"),
	})
}

// commandsFormat takes the operations of issued calls, each under the approved
// number of its case or shared step.
func commandsFormat(description string) map[string]any {
	operations := list(operationFormat(), "按执行顺序给出实际操作。")
	operations["minItems"] = 1
	call := object([]string{"operations"}, fields{
		"case": position("calls 中的用例编号。"), "sharedStep": position("calls 中的共享步骤编号，准备共享步骤时代替 case。"), "operations": operations,
	})
	call["anyOf"] = oneFrom([]string{"case"}, []string{"sharedStep"})
	commands := list(call, description)
	commands["minItems"] = 1
	return commands
}

func comparisonFormat() map[string]any {
	return object([]string{"case", "comparison", "result"}, fields{
		"case":       position("facts 中的用例编号。"),
		"comparison": text("已批准的判据与原始执行事实的对照。"), "result": choice([]string{string(qa.ExecutedPass), string(qa.ExecutedFail)}, ""),
	})
}

func decisionFormat(group qa.ReviewGroup, kind qa.ReviewKind) map[string]any {
	properties := fields{
		"entry":           position("该项在 context 对应段中的编号。"),
		"status":          choice(qa.DecisionStatuses(), ""),
		"reason":          text("用日常语言说明判断理由。"),
		"basis":           plain("仅 FAIL 必填。原样摘取相关要求的原文，取自本项对应 coverage 或所属来源的需求正文，不能摘用例自己的 oracle。没有用例引用的共享步骤摘取自身的 procedure。"),
		"evidence":        plain("仅 FAIL 必填。写出具体的实现或输入，以及照做会得到的错误结论。"),
		"deferralImpact":  plain("仅 FAIL 必填。说明这个问题为什么影响验收。"),
		"suggestedChange": plain("仅 FAIL 必填。写判据须能区分什么。"),
	}
	if group == qa.ReviewCase || group == qa.ReviewSharedStep {
		properties["suggestedChange"] = plain("FAIL 必填，写判据须能区分什么。PASS 时有建议才填，写明具体改法。")
	}
	if guide := trialGuide(group, kind); guide != "" {
		properties["trial"] = position(guide)
	}
	return object([]string{"entry", "status", "reason"}, properties)
}

// designFormat covers a first design and every revision. An existing entry is
// selected by its published number and keeps the fields that are omitted.
func designFormat(input workflow.WorkerInput) map[string]any {
	operations := func() map[string]any {
		return list(operationFormat(), "按执行顺序给出完整的操作。省略时保留原操作，未列出的原操作即删除。")
	}
	files := list(locationFormat(), "这里用到的测试文件和测试数据，不列被测实现。省略时保留原关联，[] 为清空。")
	step := object(nil, fields{
		"step":      position("修改已有共享步骤时，它在 context 的 sharedSteps 中的编号。新增时省略。"),
		"procedure": plain("准备步骤。新增时必填。"), "operations": operations(), "files": files,
		"independent": flag("为每条用例单独准备。"),
		"artifacts":   list(stringFormat("沿用原列表中的位置。"), "共用准备产出的文件或目录，相对候选源目录，按最终顺序给出完整列表。independent 为 true 时不填。省略时保留原列表。"),
	})
	step["anyOf"] = oneFrom([]string{"step"}, []string{"procedure"})
	properties := fields{
		"case":     position("修改已有用例时，它在 context 的 cases 中的编号。新增时省略。"),
		"scenario": choice(qa.Scenarios(), "新增时必填。"), "oracle": plain("判据。新增时必填。"),
		"operations": operations(), "files": files,
		"sharedSteps": list(position(""), "引用的共享步骤。已有步骤用 context 的编号，本次新增的接着往后编号。"),
	}
	created := []string{"scenario", "oracle"}
	if input.Validation.Manifest.Binding.ReviewKind == qa.ReviewWhitebox {
		properties["test"] = object([]string{"read", "symbol"}, fields{"read": position("读取该测试文件时的 read。"), "symbol": position("该次读取列出的 testSymbols 编号。")},
			"精确 Go 测试引用，与 operations 只选一种。省略时保留原引用。")
	} else {
		properties["publicEntry"], properties["preconditions"], properties["steps"] = plain("公开入口。新增时必填。"), plain("前置条件。新增时必填。"), plain("执行步骤。新增时必填。")
		created = append(created, "publicEntry", "preconditions", "steps")
	}
	entry := object(nil, properties)
	entry["anyOf"] = oneFrom([]string{"case"}, created)
	kinds := []string{}
	for _, group := range qa.ReviewGroups() {
		kinds = append(kinds, string(group))
	}
	return object(nil, fields{
		"answers": list(object([]string{"kind", "entry", "accept", "reason"}, fields{
			"kind": choice(kinds, "该条意见的 kind。"), "entry": position("该条意见的 entry。"),
			"accept": flag("采纳填 true，并改好对应条目。不采纳填 false，条目保持原样。"), "reason": text("采纳或不采纳的理由。"),
		}), "revision.feedback 的每条意见各答一项。checkpoint 时省略，送审时一次答完。"),
		"cases": list(entry, "新增或修改的用例。修订时每条受影响的用例都要给出，或列入 removeCases。"), "sharedSteps": list(step, "新增或修改的共享步骤。"),
		"removeCases": list(position(""), "要删除的已有用例编号。"), "removeSharedSteps": list(position(""), "要删除的已有共享步骤编号。"),
		"replace": flag("首次设计中用本次内容整体替换已保存的草稿，不能与 removeCases、removeSharedSteps 同用。"),
		"coverage": list(map[string]any{"anyOf": []any{map[string]any{"type": "null"}, list(position("用例编号。已有用例用原编号，本次新增的接着往后编号。"), "")}},
			"首次设计时按 context 的 coverage 顺序逐个验收点给出验证它的用例，省略时全部沿用原关系。null 沿用该项原关系，[] 表示还没有设计。送审前每个验收点至少有一条 FAILURE、MISUSE 或 BOUNDARY 场景的用例。"),
		"checkpoint": flag("只完成一部分、还要继续时填 true。"),
	})
}

func operationFormat() map[string]any {
	operation := object(nil, fields{
		"reuse":   position("沿用原操作的位置，只填要改的字段，省略的字段保留原值。"),
		"kind":    choice(qa.OperationKinds(), "ARGV 原样传递 argv。SHELL 把 command 拆成参数，不隐式启动解释器，需要时写明 pwsh -NoProfile -Command 或 sh -c。沿用时改 kind 会清掉原来的 argv 或 command。"),
		"argv":    list(map[string]any{"anyOf": []any{map[string]any{"type": "string"}, object([]string{"reuse"}, fields{"reuse": position("沿用原 argv 的位置。")})}}, "完整的参数列表。"),
		"command": plain(""), "stdin": stringFormat(""),
	})
	operation["anyOf"] = oneFrom([]string{"reuse"}, []string{"kind"})
	return operation
}

// stringFormat authors text or selects original text without copying it. An
// item of an original list can also carry over another item.
func stringFormat(reuse string) map[string]any {
	selection := fields{
		"read": position("读取编号。"), "from": position("起始行。"), "to": position("结束行。"),
		"fromColumn": position("起始列，与 toColumn 同填。"), "toColumn": position("结束列，包含在内。"),
	}
	sources := [][]string{{"read", "from", "to"}}
	if reuse != "" {
		selection["reuse"] = position(reuse)
		sources = append(sources, []string{"reuse"})
	}
	part := object(nil, selection)
	part["anyOf"] = oneFrom(sources...)
	source := object(nil, maps.Clone(selection))
	source["properties"].(fields)["parts"] = list(map[string]any{"anyOf": []any{map[string]any{"type": "string"}, part}}, "按顺序拼接的文字和选取内容，单独填写。")
	source["anyOf"] = oneFrom(append(sources, []string{"parts"})...)
	return map[string]any{"anyOf": []any{map[string]any{"type": "string"}, source}, "description": "直接写文字，或选取已读到的原文。选取的内容按原字节使用，不裁剪也不改换行。"}
}

// locationFormat selects published source evidence. Lines apply only to findings.
func locationFormat(lines ...string) map[string]any {
	properties := fields{"read": position("读取编号。"), "listing": position("列表编号。"), "entry": position("列表中的条目，与 listing 同填。")}
	sources := [][]string{{"read"}, {"listing", "entry"}}
	for _, name := range lines {
		if name == "requirementLine" {
			properties[name] = position("需求全文的行号，单独填写。")
			sources = append(sources, []string{name})
		} else {
			properties[name] = position("该次读取中的行号。")
		}
	}
	location := object(nil, properties)
	location["anyOf"] = oneFrom(sources...)
	return location
}

func object(required []string, properties fields, description ...string) map[string]any {
	format := map[string]any{"type": "object", "additionalProperties": false, "properties": properties}
	if len(required) > 0 {
		format["required"] = required
	}
	for _, value := range description {
		format["description"] = value
	}
	return format
}

// oneFrom lets an object select or author its content by any one of these field sets.
func oneFrom(sets ...[]string) []any {
	choices := []any{}
	for _, set := range sets {
		choices = append(choices, map[string]any{"required": set})
	}
	return choices
}

func described(format map[string]any, description string) map[string]any {
	if description != "" {
		format["description"] = description
	}
	return format
}
func plain(description string) map[string]any {
	return described(map[string]any{"type": "string"}, description)
}
func text(description string) map[string]any {
	return described(map[string]any{"type": "string", "minLength": 1}, description)
}
func choice(values []string, description string) map[string]any {
	return described(map[string]any{"type": "string", "enum": values}, description)
}
func flag(description string) map[string]any {
	return described(map[string]any{"type": "boolean"}, description)
}
func count(description string) map[string]any {
	return described(map[string]any{"type": "integer", "minimum": 0}, description)
}
func position(description string) map[string]any {
	return described(map[string]any{"type": "integer", "minimum": 1}, description)
}
func list(item map[string]any, description string) map[string]any {
	return described(map[string]any{"type": "array", "items": item}, description)
}

// Completion keys come only from the issued member batch. Final-candidate
// verification and repair planning have different evidence duties.
func completionBatch(input workflow.WorkerInput) *developmentplan.DevelopmentBatch {
	if input.Validation == nil || input.Validation.Development == nil || input.Validation.Development.Batch.ID == "" || (input.Handler != definition.HandlerDevelopmentBatch && input.Handler != definition.HandlerRepair) {
		return nil
	}
	if input.Validation.Repair != nil && input.Validation.Repair.FinalCandidate != nil {
		return nil
	}
	return &input.Validation.Development.Batch
}

func standaloneRepairPoints(input workflow.WorkerInput) []requirement.Point {
	if input.Validation == nil || input.Validation.Repair == nil {
		return nil
	}
	return input.Validation.Repair.RequiredPoints
}
