package cli

import (
	"encoding/json"
	"fmt"
	"strings"

	"formal-gates/internal/engine/encoder"
	"formal-gates/internal/engine/facade"
	"formal-gates/internal/engine/protocol"
)

func workflowControlFeedbackText(candidate facade.ControlCandidate, recovery bool) string {
	if candidate.FullTestInvocation != nil {
		text, _ := workflowFullTestMessage(*candidate.FullTestInvocation)
		return text
	}
	if workflowRequirementPackage(candidate) == nil && candidate.Run.PendingRequirementAsk == nil {
		return workflowControlDecisionText(candidate)
	}
	return workflowRequirementDecisionText(candidate, recovery)
}

func workflowRequirementDecisionText(candidate facade.ControlCandidate, recovery bool) string {
	pkg := workflowRequirementPackage(candidate)
	pending := candidate.Run.PendingRequirementAsk
	if pkg == nil && pending != nil {
		pkg = pending.Package
	}
	var text strings.Builder
	text.WriteString("需求修订\n\n")
	switch {
	case recovery:
		text.WriteString("问题：原修订材料证据不可得。\n\n改法：提供原保存文件恢复证据，或保留已确认需求。恢复证据后仍需单独决定是否采用修订。")
	case candidate.Event.Decide != nil:
		label := candidate.Input.Choice
		if pending != nil {
			for _, option := range pending.Options {
				if string(option.ID) == candidate.Input.Choice {
					label = option.Label
				}
			}
		}
		fmt.Fprintf(&text, "本次操作：%s。取消会保留当前待办。", label)
	case pending != nil:
		text.WriteString("本次需决定：是否采用已保存的修订；保留原需求则继续原流程，取消会保留待办。")
	default:
		text.WriteString("本次决定是否采用已保存的完整修订；采用后继续当前流程，取消会保留原流程。")
	}
	if pkg != nil && pkg.FindingDigest != "" {
		for _, action := range candidate.Run.Review.Actions {
			for _, report := range action.Candidates {
				for _, finding := range report.Findings {
					if finding.Digest == pkg.FindingDigest {
						fmt.Fprintf(&text, "\n\n问题：%s", finding.Evidence.Message)
					}
				}
			}
		}
	}
	if pkg != nil && pkg.Impact != nil {
		for _, item := range pkg.Impact.ChangedItems {
			fmt.Fprintf(&text, "\n\n改法：%s", item)
		}
		for _, item := range pkg.Impact.TransitiveImpacts {
			fmt.Fprintf(&text, "\n影响：%s", item)
		}
		var redo []string
		for _, step := range []struct {
			name string
			redo bool
		}{{"产品审", pkg.RedoProductReview}, {"技术审", pkg.RedoStartReadiness}, {"路线确认", pkg.RedoRoute}, {"拓扑确认", pkg.RedoTopology}} {
			if step.redo {
				redo = append(redo, step.name)
			}
		}
		if len(redo) != 0 {
			fmt.Fprintf(&text, "\n采用后重做：%s。", strings.Join(redo, "、"))
		}
	}
	if pkg != nil {
		for _, choice := range pkg.WorkDecisions {
			if choice.Disposition == protocol.RequirementWorkRedo {
				fmt.Fprintf(&text, "\n采用后重做工作：%s。", workflowRequirementWorkLabel(candidate.Run, choice.Work))
			}
		}
		for _, child := range pkg.Children {
			var redo []string
			if child.RouteDisposition == protocol.RequirementWorkRedo {
				redo = append(redo, "路线")
			}
			if child.CandidateDisposition == protocol.RequirementWorkRedo {
				redo = append(redo, "验证候选")
			}
			if child.ReceiptDisposition == protocol.RequirementWorkRedo {
				redo = append(redo, "交付结果")
			}
			for _, choice := range child.WorkDecisions {
				if choice.Disposition == protocol.RequirementWorkRedo {
					redo = append(redo, workflowRequirementWorkLabel(candidate.Run, choice.Work))
				}
			}
			if len(redo) != 0 {
				fmt.Fprintf(&text, "\n采用后重做分片 %s 的：%s。", child.SliceID, strings.Join(redo, "、"))
			}
		}
	}
	return strings.TrimSpace(text.String())
}

func workflowRequirementWorkLabel(run facade.Run, work protocol.RequirementWork) string {
	binding := run.DispatchBindings[work.ActionID]
	for _, node := range run.BusinessNodes {
		if node.Label != "" && (node.Task != nil && *node.Task == work.Task || binding.BatchID != "" && node.Batch == binding.BatchID) {
			return node.Label
		}
	}
	label := string(work.Task.Step)
	if work.Task.Scope != "" {
		label += "（" + work.Task.Scope + "）"
	}
	return label
}

// Source fields identify the original candidate; they are tool evidence, not
// conversation text or approval. The same package supplies restored previews.
func workflowControlFeedbackSource(candidate facade.ControlCandidate, recovery bool) map[string]string {
	if candidate.FullTestInvocation != nil {
		request := string(candidate.Event.ID)
		if candidate.Event.Decide != nil {
			request = string(candidate.Event.Decide.Request)
		}
		body, _ := json.Marshal(candidate.FullTestInvocation)
		return map[string]string{"root": candidate.Root, "runId": candidate.Run.RunID, "request": request, "revision": fmt.Sprint(candidate.Run.Revision), "operation": "full-test", "invocation": encoder.Digest(body)}
	}
	pkg := workflowRequirementPackage(candidate)
	if pkg == nil && candidate.Run.PendingRequirementAsk == nil {
		if ask, ok := workflowControlDecisionAsk(candidate); ok {
			source := map[string]string{"root": candidate.Root, "runId": candidate.Run.RunID, "request": ask.RequestID, "revision": fmt.Sprint(candidate.Run.Revision)}
			if candidate.Event.Decide != nil {
				source["event"] = string(candidate.Event.ID)
			}
			return source
		}
	}
	request, operation := string(candidate.Event.ID), "request"
	if pending := candidate.Run.PendingRequirementAsk; pending != nil {
		pkg, request, operation = pending.Package, pending.RequestID, "pending"
	}
	if candidate.Event.Decide != nil {
		request, operation = string(candidate.Event.Decide.Request), string(candidate.Event.ID)
	}
	if recovery {
		operation = "recover"
	}
	source := map[string]string{"root": candidate.Root, "runId": candidate.Run.RunID, "request": request, "operation": operation}
	if pkg != nil {
		source["revision"], source["deltaDigest"], source["impactDigest"] = pkg.CandidateRevision, pkg.DeltaDigest, pkg.ImpactDigest
		body, _ := json.Marshal(pkg)
		source["packageDigest"] = encoder.Digest(body)
	}
	return source
}
