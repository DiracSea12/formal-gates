package workflow

import (
	"fmt"
	"sort"
)

// RunPhase 是 run-level 阶段枚举。零值与任何其他字符串一律非法。
type RunPhase string

const (
	// PhasePreparing keeps a planned child locked until the master releases it.
	PhasePreparing RunPhase = "PREPARING"
	// PhaseIntakeRegistered：run 已创建，受理确认已登记（intake receipt）。
	PhaseIntakeRegistered RunPhase = "INTAKE_REGISTERED"
	// PhaseProductReview：产品审进行中。
	PhaseProductReview RunPhase = "PRODUCT_REVIEW"
	// PhaseTechnicalReview：技术审进行中。
	PhaseTechnicalReview RunPhase = "TECHNICAL_REVIEW"
	// PhaseStartReadiness：开发前就绪检查。
	PhaseStartReadiness RunPhase = "START_READINESS"
	// PhaseTopologyAndRoute：start-readiness PASS 后的拆分拓扑与路线确认
	// （唯一绑定点，总需求 §8.1.1）。
	PhaseTopologyAndRoute RunPhase = "TOPOLOGY_AND_ROUTE"
	// PhaseDevelopmentParallel：开发期并行组（开发 worker + 黑盒 QA 设计/
	// 审查；分片时各 child 开发 + 合并 QA 用例设计/审查）。
	PhaseDevelopmentParallel RunPhase = "DEVELOPMENT_PARALLEL"
	// PhaseSliceReady：child 可恢复 checkpoint（child 不独立 SEALED，
	// 总需求 §8.1.3）。
	PhaseSliceReady RunPhase = "SLICE_READY"
	// PhaseTerminal：统一 cleanup 完成后的终态（SEALED/ABORTED；无出边）。
	PhaseTerminal          RunPhase = "TERMINAL"
	PhaseFinalizingCleanup RunPhase = "FINALIZING_CLEANUP"
)

// phases 是全部合法 phase 值，顺序即建议图的主线顺序。枚举校验与终止
// 闭包都从本表派生，新增 phase 必须同步维护 pipelineEdges。
var phases = []RunPhase{
	PhasePreparing, PhaseIntakeRegistered, PhaseProductReview, PhaseTechnicalReview,
	PhaseStartReadiness, PhaseTopologyAndRoute, PhaseDevelopmentParallel,
	PhaseSliceReady, PhaseFinalizingCleanup, PhaseTerminal,
}

// Valid 报告 p 是否属于封闭 phase 集合。
func (p RunPhase) Valid() bool {
	for _, v := range phases {
		if p == v {
			return true
		}
	}
	return false
}

// PhaseEdge 是一条合法的 phase 迁移边。
type PhaseEdge struct {
	From RunPhase
	To   RunPhase
}

// pipelineEdges advances review and development. Child development enters
// SLICE_READY directly; ordinary and master runs finalize through cleanup.
var pipelineEdges = []PhaseEdge{
	{PhasePreparing, PhaseTopologyAndRoute},
	{PhaseIntakeRegistered, PhaseProductReview},
	{PhaseProductReview, PhaseTechnicalReview},
	{PhaseTechnicalReview, PhaseStartReadiness},
	{PhaseStartReadiness, PhaseTopologyAndRoute},
	{PhaseTopologyAndRoute, PhaseDevelopmentParallel},
	{PhaseDevelopmentParallel, PhaseSliceReady},
	{PhaseSliceReady, PhaseTerminal},
	{PhaseSliceReady, PhaseDevelopmentParallel},
}

// phaseTransitionTable 是合法迁移边全表：流水线边 ∪ 终止闭包。终止闭包
// 来自总需求 §6.3.10–11——任意 ACTIVE 非终态阶段都可经用户授权的
// reset/abort/破坏性级联进入统一 cleanup 终结路径；因此每个非 TERMINAL
// phase 都有指向 TERMINAL 的边。用户授权的业务节点继续（§6.3.12）
// 由 typed CONTINUE_NODE 请求与各业务 owner 的工作处置、对账和 frontier
// 接纳，不在本表展开为无条件点对点边。
var phaseEdges = buildPhaseTransitionTable()

// buildPhaseTransitionTable 组装全表并按 (From, To) 排序，使边表本身即
// 是稳定的 golden 形态。
func buildPhaseTransitionTable() []PhaseEdge {
	type edgeKey struct{ from, to RunPhase }
	seen := make(map[edgeKey]bool)
	var out []PhaseEdge
	add := func(e PhaseEdge) {
		k := edgeKey{e.From, e.To}
		if seen[k] {
			return
		}
		seen[k] = true
		out = append(out, e)
	}
	for _, e := range pipelineEdges {
		add(e)
	}
	for _, p := range phases {
		if p != PhaseTerminal {
			add(PhaseEdge{From: p, To: PhaseTerminal})
			if p != PhaseFinalizingCleanup {
				add(PhaseEdge{From: p, To: PhaseFinalizingCleanup})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].From != out[j].From {
			return out[i].From < out[j].From
		}
		return out[i].To < out[j].To
	})
	return out
}

// phaseAllowed 是全表的索引视图，供 O(1) 查询共用同一静态权威。
var phaseAllowed = func() map[PhaseEdge]bool {
	m := make(map[PhaseEdge]bool, len(phaseEdges))
	for _, e := range phaseEdges {
		m[e] = true
	}
	return m
}()

// phaseCanTransition 报告 from → to 是否为合法边。非法枚举值与未列出的
// 点对（回退、跳步、自环、TERMINAL 出边）一律 false。
func phaseCanTransition(from, to RunPhase) bool {
	return phaseAllowed[PhaseEdge{From: from, To: to}]
}

// PhaseTransition 校验迁移边；非法边返回错误。调用方在成功后
// 才可把 to 写入 state 投影。
func PhaseTransition(from, to RunPhase) error {
	if phaseCanTransition(from, to) {
		return nil
	}
	return fmt.Errorf("runtime: illegal phase transition %s -> %s", from, to)
}
