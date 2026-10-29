package definition

import "formal-gates/internal/engine/authoring"

// FlowNode names a selectable main-flow responsibility and its closed handlers.
// Dependencies and execution order remain owned by Workflow.
type FlowNode struct {
	ID          string                `json:"id"`
	Description string                `json:"description"`
	Handlers    []authoring.HandlerID `json:"handlers"`
}

func MainFlowNodes() []FlowNode {
	return []FlowNode{
		{ID: "product-review", Description: "产品审查", Handlers: []authoring.HandlerID{authoring.HandlerReviewWorker}},
		{ID: "start-readiness", Description: "开发前技术审查", Handlers: []authoring.HandlerID{authoring.HandlerReadinessPlan}},
		{ID: "development", Description: "初始开发实现", Handlers: []authoring.HandlerID{authoring.HandlerDevelopmentPlan, authoring.HandlerDevelopmentBatch}},
		{ID: "qa", Description: "已选 QA 模式的整组设计、独立审查与执行", Handlers: []authoring.HandlerID{authoring.HandlerQADesign, authoring.HandlerQAReview, authoring.HandlerQAExecution}},
		{ID: "gate", Description: "已选普通门与合并门的质量审查", Handlers: []authoring.HandlerID{authoring.HandlerGate}},
		{ID: "repair", Description: "已成立问题的业务返修", Handlers: []authoring.HandlerID{authoring.HandlerRepair, authoring.HandlerRepairVerify}},
	}
}

// ExecutionNodes derives selectable execution groups from the main-flow catalogue.
func ExecutionNodes() []FlowNode {
	var nodes []FlowNode
	for _, node := range MainFlowNodes() {
		if node.ID != "qa" {
			nodes = append(nodes, node)
			continue
		}
		node.ID, node.Description = "qa-blackbox", "黑盒 QA 的设计、独立审查与执行"
		nodes = append(nodes, node)
		node.ID, node.Description = "qa-whitebox", "白盒 QA 的设计、独立审查与执行"
		nodes = append(nodes, node)
	}
	return nodes
}
