package cli

import (
	"fmt"
	"slices"
	"strings"

	"formal-gates/internal/engine/qa"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/harness"
)

func workflowQACaseName(number int) string {
	return fmt.Sprintf("第 %d 条用例", number)
}

var workflowRulingNames = map[string]string{
	workflow.FindingDismissed:   "意见不成立，这一处按通过处理",
	workflow.FindingNew:         "问题成立，换一种做法重写后再审",
	workflow.FindingDeferred:    "问题成立，本次不验证这一处，完成时会列明",
	workflow.FindingReassigned:  "改由%s用例验证",
	workflow.FindingRequirement: "需要先修改需求或方案，改好后请你确认",
	workflow.FindingReturned:    "用例写错了，已退回设计者修订，复审后重新验证",
}

var workflowWorkRulingNames = map[string]string{
	workflow.FindingNew:         "派回继续处理",
	workflow.FindingDeferred:    "改动前就有，本次不处理，完成时会列明",
	workflow.FindingReturned:    workflowRulingNames[workflow.FindingReturned],
	workflow.FindingRequirement: workflowRulingNames[workflow.FindingRequirement],
}

// workflowRulingsText tells the user what the main agent judged by itself.
func workflowRulingsText(rulings []workflow.RuledCase) string {
	lines := []string{"有几处没通过的地方，主代理裁决如下。流程继续，不用回复；不同意可以直接说。"}
	for _, ruled := range rulings {
		name, finding := workflowRulingNames[ruled.Ruling.Decision], ruled.Finding
		if ruled.Work {
			name = workflowWorkRulingNames[ruled.Ruling.Decision]
			finding, _ = harness.OriginalError(finding)
		}
		if ruled.Ruling.Decision == workflow.FindingReassigned {
			name = fmt.Sprintf(name, ruled.Verifier.Name())
		}
		lines = append(lines, fmt.Sprintf("%s\n问题：%s\n裁决：%s。\n理由：%s", ruled.Name, finding, name, ruled.Ruling.Reason))
	}
	return strings.Join(lines, "\n\n")
}

// workflowDisputeWork hands over the disputed places with the judgments open to
// each and only what the judgment needs.
func workflowDisputeWork(disputes []workflow.CaseDispute) (message, text string) {
	message = fmt.Sprintf("下面每处用例没通过审查、执行时跑不起来或没有通过，已达到次数上限，由你裁决。对照需求和方案核对意见、执行记录、答复和试跑，按下面的顺序从该处“可选”里选第一个符合的，共 %d 处，findings 恰好 %d 项。reason 用一两句日常语言写明依据，程序会原样告诉用户。", len(disputes), len(disputes))
	message += workflowChoicesText([][2]string{
		{workflow.FindingDismissed, "意见不成立，包括实现要刻意凑巧、或做了需求和方案没提的处理才会出错。没附命令由执行者按步骤写，不算问题。"},
		{workflow.FindingRequirement, "需求或方案的原文互相矛盾，或定不出要求的结果。用例写错、原文没提到的处理都不算。只有这一项会问用户。"},
		{workflow.FindingNew, "问题成立，这类用例换个做法就能验证。写明根源和新做法。"},
		{workflow.FindingReassigned, "问题成立，黑盒验证不了。白盒在开发后设计，能读实现、注入故障，写明交给它验证什么。"},
		{workflow.FindingDeferred, "问题成立，可选的都验证不了。写明缺口。"},
	}, func(decision string) bool {
		return slices.ContainsFunc(disputes, func(dispute workflow.CaseDispute) bool { return slices.Contains(dispute.Decisions, decision) })
	})
	var sections []string
	for index, dispute := range disputes {
		position := dispute.Position
		lines := []string{fmt.Sprintf("【第 %d 处】%s %s。可选：%s", index+1, dispute.Mode.Name(), workflowPlaceName(dispute), strings.Join(dispute.Decisions, "、"))}
		for _, item := range dispute.Manifest.Cases {
			if slices.Contains(dispute.Manifest.CasesOf(position.Group, position.ID), item.CaseID) {
				if position.Group == qa.ReviewCase || position.Group == qa.ReviewSharedStep {
					lines = append(lines, "前提："+item.Preconditions, "步骤："+item.Steps)
				}
				lines = append(lines, "判据："+item.Oracle)
			}
		}
		for round, exchange := range dispute.Exchange {
			if exchange.Executed {
				lines = append(lines, fmt.Sprintf("第 %d 轮：%s", round+1, exchange.Finding.Reason), "执行记录："+exchange.Finding.Trial)
			} else {
				lines = append(lines, fmt.Sprintf("第 %d 轮意见：%s", round+1, exchange.Finding.Reason), "依据："+exchange.Finding.Basis)
				if exchange.Finding.Trial != "" {
					lines = append(lines, "试跑："+exchange.Finding.Trial)
				}
			}
			if exchange.Ruling != nil {
				lines = append(lines, "此前裁决："+exchange.Ruling.Decision+"。"+exchange.Ruling.Reason)
			}
			if answer := exchange.Answer; answer != nil {
				taken := "不采纳"
				if answer.Accept {
					taken = "采纳"
				}
				lines = append(lines, "设计者答复："+taken+"。"+answer.Reason)
			}
		}
		sections = append(sections, strings.Join(lines, "\n"))
	}
	return message, strings.Join(sections, "\n\n")
}

// workflowChoicesText explains the judgments that are open to some place.
func workflowChoicesText(choices [][2]string, open func(decision string) bool) string {
	text := ""
	for _, choice := range choices {
		if open(choice[0]) {
			text += "\n- " + choice[0] + "：" + choice[1]
		}
	}
	return text
}

// workflowUnfinishedWork hands over work that cannot go on without a judgment.
func workflowUnfinishedWork(disputes []workflow.WorkDispute) (message, text string) {
	message = fmt.Sprintf("下面每份工作没有完成，裁决前不会再派，由你裁决。按顺序逐处填写 decision 和 reason，findings 恰好 %d 项。reason 用一两句日常语言写明依据，程序会原样交给接着做的执行者和用户。", len(disputes))
	message += workflowChoicesText([][2]string{
		{workflow.FindingNew, "派回继续做，写明怎么做，例如本次改坏了、命令没有先装依赖、或失败是偶发的要再跑一次。执行者说缺决策时，答案只能出自已确认的需求、方案或公开资料，并写明出处，不得带实现内容；没有出处就是新决策，不选这一项。"},
		{workflow.FindingReturned, "用例本身跑不了，要由用例设计者修订。写明要改什么。"},
		{workflow.FindingDeferred, "改动前就有的失败，与本次需求无关，本次不处理。" + workflowCompareStart + "完成时会列为不作保证。"},
		{workflow.FindingRequirement, "确实缺决策，或要先改需求、方案或计划里写定的检查命令。只有这一项会问用户。"},
	}, func(decision string) bool {
		return slices.ContainsFunc(disputes, func(dispute workflow.WorkDispute) bool { return slices.Contains(dispute.Decisions, decision) })
	})
	var sections []string
	for index, dispute := range disputes {
		state := fmt.Sprintf("已交回 %d 次", dispute.Returns)
		if stop := dispute.Stopped; stop != nil {
			state = workflowStoppedState(*stop)
		}
		lines := []string{fmt.Sprintf("【第 %d 处】%s，%s。可选：%s", index+1, dispute.Unit, state, strings.Join(dispute.Decisions, "、"))}
		if stop := dispute.Stopped; stop != nil {
			lines = append(lines, workflowStoppedOriginal(*stop))
		} else if dispute.Check == "" {
			lines = append(lines, "已完成："+dispute.Summary, "剩余工作："+dispute.RemainingWork,
				"这次交回后没有执行检查。只差既有失败时，选 NEW 并写明照常提交完成，程序会执行检查并对照改动前的结果。")
		} else {
			lines = append(lines, "开发者的说明："+dispute.Summary, "没通过的检查："+dispute.Check, "改动后：\n"+dispute.Failure, workflowAtStartText(*dispute.AtStart))
		}
		sections = append(sections, strings.Join(lines, "\n"))
	}
	return message, strings.Join(sections, "\n\n")
}

func workflowStoppedState(stop workflow.StoppedWork) string {
	if stop.BlockingFact != "" {
		return "执行者上报做不下去（" + stop.BlockingFact + "）"
	}
	return fmt.Sprintf("%d 次执行都没有交回可用的结果", stop.Failures)
}

// workflowStoppedOriginal quotes why the work stopped: the program's check of
// its result, or what its worker or host reported.
func workflowStoppedOriginal(stop workflow.StoppedWork) string {
	if stop.Status == "REJECTED_INVALID_RESULT" {
		message, _ := harness.OriginalError(stop.Reason)
		return "程序检查原文：" + message
	}
	return workflowOriginal(stop.Reason, stop.FailureClass, stop.BlockingFact)
}

const workflowCompareStart = "先对照两次输出，确认没有多出新的失败，也不是两边都因为环境没准备好才失败。"

func workflowAtStartText(run workflow.StartRun) string {
	if run.Passed {
		return "改动前：通过"
	}
	return "改动前：\n" + run.Run
}

func workflowPlaceName(dispute workflow.CaseDispute) string {
	switch dispute.Position.Group {
	case qa.ReviewCase:
		return workflowQACaseName(dispute.Number)
	case qa.ReviewSharedStep:
		return fmt.Sprintf("第 %d 个共享步骤", dispute.Number)
	}
	return dispute.Position.ID + " 的覆盖"
}
