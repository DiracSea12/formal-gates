package definition

import "maps"

// FlowNode names a selectable main-flow responsibility and its closed handlers.
// Dependencies and execution order remain owned by Workflow.
type FlowNode struct {
	ID          string      `json:"id"`
	Description string      `json:"description"`
	Handlers    []HandlerID `json:"handlers"`
	// FedBy lists the execution nodes this node receives its work from. It
	// has ended only once all of them have.
	FedBy []string `json:"fedBy,omitempty"`
	// Switchless marks a node without an enable switch of its own: it is
	// enabled whenever a node that feeds it is.
	Switchless bool `json:"switchless,omitempty"`
}

func MainFlowNodes() []FlowNode {
	verification := []string{"qa-blackbox", "qa-whitebox", "gate"}
	return []FlowNode{
		{ID: "product-review", Description: dutyNames["product-review"], Handlers: []HandlerID{HandlerReviewWorker}},
		{ID: "start-readiness", Description: dutyNames["start-readiness"], Handlers: []HandlerID{HandlerReadinessPlan}},
		{ID: "development", Description: "初始开发实现", Handlers: []HandlerID{HandlerDevelopmentPlan, HandlerDevelopmentBatch}},
		{ID: "qa", Description: "已选 QA 模式的整组设计、独立审查与执行", Handlers: []HandlerID{HandlerQADesign, HandlerQAReview, HandlerQAExecution}},
		{ID: "gate", Description: "已选普通门与合并门的质量审查", Handlers: []HandlerID{HandlerGate}},
		{ID: "repair", Description: "已成立问题的业务返修", Handlers: []HandlerID{HandlerRepair, HandlerRepairVerify}, FedBy: verification},
		{ID: "judgement", Description: "决定返修后哪些测试和门要重做", Handlers: []HandlerID{HandlerValidationObservation}, FedBy: verification, Switchless: true},
	}
}

// SwitchlessSources returns the nodes that enable a switchless node, and nil for
// a node with its own switch.
func SwitchlessSources(id string) []string {
	for _, node := range MainFlowNodes() {
		if node.ID == id && node.Switchless {
			return node.FedBy
		}
	}
	return nil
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

// dutyNames gives every business duty and program operation the one name the
// user sees in conversation, forms and the panel.
var dutyNames = map[string]string{
	"intake":               "需求受理",
	"product-review":       "产品审",
	"start-readiness":      "技术审",
	"topology":             "拆分拓扑",
	"route":                "路线确认",
	"development-plan":     "开发计划",
	"development":          "开发",
	"mainline-integration": "主线合并",
	"qa":                   "QA",
	"qa-blackbox":          "黑盒 QA",
	"qa-whitebox":          "白盒 QA",
	"qa-design":            "用例设计",
	"qa-review":            "用例审查",
	"qa-execution":         "用例执行",
	"gate":                 "质量门",
	"candidate":            "验证候选",
	"post-review":          "验证结果核实",
	"repair":               "返修",
	"judgement":            "验证取舍",
	"slice-ready":          "分片交付",
	"cleanup":              "清理收尾",
	"abort":                "终止流程",

	"op.workspace": "准备工作区",
	"op.candidate": "整理候选",
	"op.check":     "运行检查",
	"op.cleanup":   "清理工作区",
}

// DutyNames returns every duty's user-facing name by its ID.
func DutyNames() map[string]string {
	return maps.Clone(dutyNames)
}

// DutyName names a business duty, main-flow node or program operation.
func DutyName(id string) string {
	return dutyNames[id]
}

var handlerDuties = map[HandlerID]string{
	HandlerReviewWorker:          "product-review",
	HandlerReadinessPlan:         "start-readiness",
	HandlerDevelopmentPlan:       "development-plan",
	HandlerDevelopmentBatch:      "development",
	HandlerMergeResolve:          "mainline-integration",
	HandlerQADesign:              "qa-design",
	HandlerQAReview:              "qa-review",
	HandlerQAExecution:           "qa-execution",
	HandlerValidationObservation: "judgement",
	HandlerGate:                  "gate",
	HandlerRepair:                "repair",
	HandlerRepairVerify:          "repair",
}

// HandlerDuty returns the business duty a worker handler carries out.
func HandlerDuty(handler HandlerID) string {
	return handlerDuties[handler]
}
