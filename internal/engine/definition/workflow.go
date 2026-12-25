// Package definition 持有工作流的静态步骤表、能力登记、图校验和规范编解码。
// Generate 从同一编译结果生成 canonical 制品及其版本和摘要常量。
package definition

import "fmt"

// Version 是 definition 版本信封。内容为完整拓扑
// （definitions/workflow.json）；changed bytes 必须 bump。identity_gen.go
// 的 WorkflowDefinitionVersion 与其同源。
const Version DefinitionVersion = "34"

// NativeOperationMaxAttempts bounds execution of one native operation responsibility.
const NativeOperationMaxAttempts = 2

// Development step identities are shared by the canonical graph and its protocol roles.
const (
	DevelopmentPlanStep   = "development.plan"
	DevelopmentRepairStep = "development.repair"
)

// entryNode 是定义的唯一入口节点（可达性校验的起点）。
const entryNode NodeID = "entry"

// Static work is carried by explicit handlers; dynamic obligations belong to
// protocol State and are projected as RequiredTasks.
var (
	workflowHandlers = []struct {
		id     HandlerID
		runner RunnerKind
	}{
		{"engine.entry.registered", RunnerEngineLocal},
		{"engine.children.prepare", RunnerEngineLocal},
		{"engine.children.publish", RunnerEngineLocal},
		{HandlerReviewWorker, RunnerAgentWorker},
		{HandlerReadinessPlan, RunnerAgentWorker},
		{HandlerDevelopmentPlan, RunnerAgentWorker},

		{HandlerDevelopmentBatch, RunnerAgentWorker},
		{HandlerQADesign, RunnerAgentWorker},
		{HandlerQAReview, RunnerAgentWorker},
		{HandlerQAExecution, RunnerAgentWorker},
		{HandlerValidationObservation, RunnerAgentWorker},
		{HandlerGate, RunnerAgentWorker},
		{HandlerRepair, RunnerAgentWorker},
		{HandlerRepairVerify, RunnerAgentWorker},
		{HandlerMergeResolve, RunnerAgentWorker},
		{"engine.candidate.review-range", RunnerHostAdapter},
		{"engine.workspace", RunnerHostAdapter},
		{"engine.cleanup", RunnerHostAdapter},
		{"engine.check", RunnerHostAdapter},
	}
	workflowCodecs     = []CodecID{"codec.any.in", "codec.any.out"}
	workflowPredicates = []PredicateID{"pred.review.post"}
	workflowSchemas    = []SchemaID{"schema.candidate.review-range", "schema.workspace", "schema.cleanup", "schema.check"}
	workflowOperations = []OperationID{"op.candidate", "op.workspace", "op.cleanup", "op.check"}
)

// WorkflowRegistry 返回工作流引用的全部封闭 ID；条目不携带实现。
func WorkflowRegistry() *Registry {
	reg := NewRegistry()
	for _, h := range workflowHandlers {
		must(h.id, reg.RegisterHandler(h.id, h.runner))
	}
	for _, id := range workflowCodecs {
		must(id, reg.RegisterCodec(id))
	}
	for _, id := range workflowPredicates {
		must(id, reg.RegisterPredicate(id))
	}
	for _, id := range workflowSchemas {
		must(id, reg.RegisterSchema(id))
	}
	for _, id := range workflowOperations {
		must(id, reg.RegisterOperation(id))
	}
	return reg
}

// Workflow 从静态步骤表构造一份新的工作流定义。
func Workflow() *Definition {
	registered, err := NewLocalStep(header("entry.registered", "entry"), typedIO(),
		LocalSpec{Handler: "engine.entry.registered"})
	must("entry.registered", err)
	review, err := NewAgentStep(header("review.worker", "review", "entry.registered"),
		reviewIO(), AgentSpec{
			Handler: HandlerReviewWorker, Reason: ReasonIndependentReview,
			ReviewSeries: ReviewSeriesProductReview, Timeout: 0,
		})
	must("review.worker", err)
	// Readiness includes the structured granularity proposal for route confirmation.
	readiness, err := NewAgentStep(header("review.readiness", "review", "review.worker"),
		reviewIO(), AgentSpec{
			Handler: HandlerReadinessPlan, Reason: ReasonIndependentReview,
			ReviewSeries: ReviewSeriesStartReadiness, Timeout: 0,
		})
	must("review.readiness", err)
	plan, err := NewAgentStep(header(DevelopmentPlanStep, "development", "review.readiness"), reviewIO(), AgentSpec{
		Handler: HandlerDevelopmentPlan, Reason: ReasonCreativeImplementation,
		Timeout: 0,
	})
	must(DevelopmentPlanStep, err)
	prepare, err := NewLocalStep(header("children.prepare", "children", DevelopmentPlanStep), typedIO(), LocalSpec{Handler: "engine.children.prepare"})
	must("children.prepare", err)
	workspace, err := NewHostActionStep(header("children.workspace", "children", "children.prepare"), typedIO(), HostActionSpec{Handler: "engine.workspace", Boundary: BoundaryExternalCapability, Operation: "op.workspace", Schema: "schema.workspace", Timeout: 0})
	must("children.workspace", err)
	publish, err := NewLocalStep(header("children.publish", "children", "children.workspace"), typedIO(), LocalSpec{Handler: "engine.children.publish"})
	must("children.publish", err)
	steps := []Step{registered, review, readiness, plan, prepare, workspace, publish}
	for _, spec := range []struct {
		id, handler string
		reason      NonProgrammableReason
	}{
		{"development.worker", HandlerDevelopmentBatch, ReasonCreativeImplementation},
		{"qa.design", HandlerQADesign, ReasonSemanticJudgment},
		{"qa.review", HandlerQAReview, ReasonIndependentReview},
		{"qa.execution", HandlerQAExecution, ReasonSemanticJudgment},
		{"validation.observation", HandlerValidationObservation, ReasonSemanticJudgment},
		{"validation.gate", HandlerGate, ReasonIndependentReview},
		{DevelopmentRepairStep, HandlerRepair, ReasonCreativeImplementation},
		{"repair.verification", HandlerRepairVerify, ReasonSemanticJudgment},
		{"merge.resolve", HandlerMergeResolve, ReasonCreativeImplementation},
	} {
		payload := AgentSpec{Handler: HandlerID(spec.handler), Reason: spec.reason, Timeout: 0}
		if spec.reason == ReasonIndependentReview {
			payload.ReviewSeries = ReviewSeriesUnaffiliated
		}
		step, err := NewAgentStep(header(spec.id, "validation", DevelopmentPlanStep), reviewIO(), payload)
		must(spec.id, err)
		steps = append(steps, step)
	}
	candidate, err := NewHostActionStep(header("candidate.materialize", "validation", DevelopmentPlanStep), typedIO(), HostActionSpec{Handler: "engine.candidate.review-range", Boundary: BoundaryExternalCapability, Operation: "op.candidate", Schema: "schema.candidate.review-range", Timeout: 0})
	must("candidate.materialize", err)
	steps = append(steps, candidate)
	for _, name := range []string{"workspace", "cleanup"} {
		step, err := NewHostActionStep(header(name+".materialize", "validation", DevelopmentPlanStep), typedIO(), HostActionSpec{Handler: HandlerID("engine." + name), Boundary: BoundaryExternalCapability, Operation: OperationID("op." + name), Schema: SchemaID("schema." + name), Timeout: 0})
		must(name, err)
		steps = append(steps, step)
	}
	check, err := NewHostActionStep(header("check.execute", "validation", DevelopmentPlanStep), typedIO(), HostActionSpec{Handler: "engine.check", Boundary: BoundaryExternalCapability, Operation: "op.check", Schema: "schema.check", Timeout: 0})
	must("check.execute", err)
	steps = append(steps, check)
	return &Definition{Version: Version, EntryNode: entryNode, Steps: steps}
}

// must 把定义表/注册表的构造错误转为 panic：表内容是编译期常量，失败即
// 本包自身缺陷，不应在正常路径上传播。
func must(id any, err error) {
	if err != nil {
		panic(fmt.Sprintf("definition: %v: %v", id, err))
	}
}

func header(id, node string, deps ...string) Header {
	ds := make([]StepID, 0, len(deps))
	for _, d := range deps {
		ds = append(ds, StepID(d))
	}
	return Header{
		ID:                StepID(id),
		NodeID:            NodeID(node),
		Dependencies:      ds,
		DefinitionVersion: Version,
	}
}

// typedIO 构造共享输入输出 codec 引用。
func typedIO() IO {
	return IO{InputCodec: "codec.any.in", OutputCodec: "codec.any.out"}
}

// reviewIO 构造 agent 步的 codec 与 worker result 后置谓词引用。
func reviewIO() IO {
	review := typedIO()
	review.Postconditions = []PredicateRef{{ID: "pred.review.post"}}
	return review
}
