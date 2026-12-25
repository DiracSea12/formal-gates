package cli

import (
	"maps"
	"slices"

	"formal-gates/internal/app"
)

func missingWorkflowSuggestion(item app.WorkItem, problem string) error {
	const message = "请在 reply.fix 补齐这条意见的具体改法，等收到完整正文再展示。"
	return &workflowControlFeedbackRequired{problem: message, show: &workflowWorkItem{Kind: item.Kind, Item: item.Item, Message: message, Text: problem}}
}

func workflowShowText(item app.WorkItem, text string) workflowWorkItem {
	return workflowWorkItem{Kind: item.Kind, Item: item.Item, Message: "请将下面的正文单独原样发给用户，发出后用 drive 交回 reply.item。", Text: text}
}

func (value *workflowConsumption) displayWork() []workflowWorkItem {
	work := value.Work
	for _, id := range slices.Sorted(maps.Keys(value.Children)) {
		child := value.Children[id]
		work = append(work, child.displayWork()...)
		child.Work = nil
		value.Children[id] = child
	}
	return work
}
