package worker

import (
	"slices"

	"formal-gates/internal/engine/review"
	"formal-gates/internal/engine/workflow"
)

// The main agent answers a work item with one object. These checks hold it to
// the fields that the item needs, as CheckFormat does with a worker's result.

// CheckVerification checks the answer that verifies a review with this many findings.
func CheckVerification(findings int, submitted map[string]any) error {
	if !Blank(submitted["invalidReason"]) {
		return checkReply(submitted, fields{"invalidReason": text("整份审查无效时单独填写。")}, "invalidReason")
	}
	checks := []any{}
	for _, check := range review.RequiredVerificationChecks() {
		checks = append(checks, text(check+" 的核实依据。"))
	}
	required := []string{"verification"}
	if findings > 0 {
		required = append(required, "findings")
	}
	return checkReply(submitted, fields{
		"verification": entries(checks),
		"findings":     submittedEntries(submitted, findings, func(_ int, finding map[string]any) map[string]any { return verifiedFindingFormat(finding) }),
	}, required...)
}

func verifiedFindingFormat(submitted map[string]any) map[string]any {
	required, properties := []string{"valid", "reason"}, fields{
		"valid": flag("意见是否成立。"), "reason": text("核实依据。"),
		"severity": choice(append(review.Severities(), ""), "只在等级不准时填。"),
	}
	if !Blank(submitted["severity"]) {
		required = append(required, "severityRationale")
		properties["severityRationale"] = text("改定等级的依据。")
	}
	return object(required, properties)
}

// CheckJudgments checks the answer that judges every place shown for judgment.
func CheckJudgments(input *workflow.AdjudicationInput, submitted map[string]any) error {
	return checkReply(submitted, fields{"findings": submittedEntries(submitted, len(input.Findings)+len(input.Disputes)+len(input.Work), func(index int, judgment map[string]any) map[string]any {
		switch {
		case len(input.Disputes) != 0:
			return placeJudgmentFormat(input.Disputes[index].Decisions)
		case len(input.Work) != 0:
			return placeJudgmentFormat(input.Work[index].Decisions)
		}
		return findingJudgmentFormat(input, input.Findings[index], judgment)
	})}, "findings")
}

// placeJudgmentFormat is the judgment of a case or of unfinished work, with the
// decisions open to it.
func placeJudgmentFormat(decisions []string) map[string]any {
	return object([]string{"decision", "reason"}, fields{"decision": choice(decisions, ""), "reason": text("裁决依据。")})
}

// findingJudgmentFormat names what the submitted decision on a finding needs. An
// entry without a known decision is offered the fields of all of them.
func findingJudgmentFormat(input *workflow.AdjudicationInput, finding workflow.ObservationFinding, submitted map[string]any) map[string]any {
	decisions := []string{workflow.FindingNew, workflow.FindingSameAs, workflow.FindingDismissed, workflow.FindingDeferred}
	decision, _ := submitted["decision"].(string)
	required, properties := []string{"decision", "reason"}, fields{"decision": choice(decisions, ""), "reason": text("裁决和核实依据。")}
	owe := func(name string, format map[string]any, owing ...string) {
		if slices.Contains(owing, decision) {
			required = append(required, name)
		} else if slices.Contains(decisions, decision) {
			return
		}
		properties[name] = format
	}
	owe("rootCause", text("问题的原因，判为 NEW 或 DEFERRED 时填。"), workflow.FindingNew, workflow.FindingDeferred)
	owe("sameAs", position("所归并候选的编号，判为 SAME_AS 时填。"), workflow.FindingSameAs)
	switch failure := finding.Finding.ExecutionFailure; {
	case failure == nil:
		owe("severity", choice(review.Severities(), "核定的等级，判为 DISMISSED 时不填。"), workflow.FindingNew, workflow.FindingDeferred, workflow.FindingSameAs)
	case failure.Place == "" && len(input.CheckCases) != 0:
		owe("case", position("引起失败的白盒用例编号，判为 DISMISSED 时填。"), workflow.FindingDismissed)
	}
	return object(required, properties)
}

// CheckRevision checks the answer that carries out a revision. blocking tells
// for each correction whether it changes the meaning by rule; the development
// plan, where owed, is answered last.
func CheckRevision(blocking []bool, plan bool, submitted map[string]any) error {
	count := len(blocking)
	if plan {
		count++
	}
	return checkReply(submitted, fields{"findings": submittedEntries(submitted, count, func(index int, answer map[string]any) map[string]any {
		return revisionFormat(index == len(blocking), index < len(blocking) && blocking[index], answer)
	})}, "findings")
}

func revisionFormat(plan, blocking bool, submitted map[string]any) map[string]any {
	required, properties := []string{"change"}, fields{"change": text("改了哪里、改成什么。")}
	switch {
	case plan:
		properties["planChanged"] = flag("开发计划是否按意见或用户的说明改过。")
		if submitted["planChanged"] != true {
			properties["change"] = plain("改过计划时填，改了什么。")
			required = nil
		}
		required = append(required, "planChanged")
	case !blocking:
		required = append(required, "meaningChanged")
		properties["meaningChanged"] = flag("需求含义是否改变。")
		if submitted["meaningChanged"] == true {
			required = append(required, "meaning", "points")
			properties["meaning"] = text("需求含义怎么变。")
			points := list(text(""), "涉及的验收条件编号。")
			points["minItems"] = 1
			properties["points"] = points
		}
	}
	return object(required, properties)
}

func checkReply(submitted map[string]any, properties fields, required ...string) error {
	properties["item"] = text("工作项的 item，原样填写。")
	optional := slices.DeleteFunc(sortedKeys(properties), func(name string) bool { return slices.Contains(required, name) || name == "item" })
	return CheckFormat(object(nil, properties), submitted, append([]string{"item"}, required...), optional)
}

// submittedEntries is the format of reply.findings: one entry for each place in
// the order shown, in the format that what was submitted for it needs.
func submittedEntries(submitted map[string]any, count int, format func(index int, entry map[string]any) map[string]any) map[string]any {
	answers, _ := submitted["findings"].([]any)
	formats := []any{}
	for index := range count {
		entry := map[string]any{}
		if index < len(answers) {
			entry, _ = answers[index].(map[string]any)
		}
		formats = append(formats, format(index, entry))
	}
	return entries(formats)
}

func entries(formats []any) map[string]any {
	return map[string]any{"type": "array", "prefixItems": formats}
}
