package workflow

import (
	"fmt"
	"sort"

	"formal-gates/internal/engine/definition"
)

// Kind 是 NextResult 的六值封闭 Kind：同一
// canonical Plan 的 Kind 唯一，对应 payload 之外的 payload 必须为空。
type Kind string

const (
	// KindReady：向宿主整批搬运的 agent 派发集（含 spawn transport；
	// spawn 属于 Ready，不进 HostAction）。主代理不得挑子集。
	KindReady Kind = "READY"
	// KindHostAction：宿主 adapter 程序化动作（TERMINATE_AGENT | EXECUTE_ADAPTER_OPERATION 的封闭 typed union）。
	KindHostAction Kind = "HOST_ACTION"
	// KindAsk：用户拥有的决定（AskRequest 只承载用户决定）。
	KindAsk Kind = "ASK"
	// KindWait：无外部动作可推进（容量为零属 admission 层；本枚举只覆盖
	// Decide 可见的原因）。Ask 不得伪装成 Wait。
	KindWait Kind = "WAIT"
	// KindOperator：要求主代理核实证据/分类影响的语义判断（不替用户授权、
	// 不执行 adapter 动作）。
	KindOperator Kind = "OPERATOR"
	// KindComplete：run 结束，无后续外部动作。
	KindComplete Kind = "COMPLETE"
)

// Valid 报告 k 是否属于六值封闭集合。
func (k Kind) Valid() bool {
	switch k {
	case KindReady, KindHostAction, KindAsk, KindWait, KindOperator, KindComplete:
		return true
	}
	return false
}

// WaitReason 是 Wait 的封闭原因枚举（§6.4.2 的 Decide 可见子集）。
type WaitReason string

const (
	// WaitEngineInternal：eligible frontier 只剩 engine-internal 步骤
	// （LOCAL/DURABLE/PARALLEL）——由 Controller 机械执行，不产生外部
	// 边界；纯决策内核把它投影为带原因的 Wait，而非空结果。
	WaitEngineInternal WaitReason = "ENGINE_INTERNAL"
	// WaitTasksInFlight：frontier 含外部边界步骤，但全部已签发在途（或
	// 已终态待处置），无可签发项；receipt/result 到达后 submit 立即补位。
	WaitTasksInFlight WaitReason = "TASKS_IN_FLIGHT"
	// WaitCapacity reports exhausted admission capacity, including a declined
	// offer for an extra review round. No unanswered Ask is hidden by this reason.
	WaitCapacity WaitReason = "CAPACITY"
	// WaitDependencies reports an outstanding obligation held by its prerequisites.
	WaitDependencies WaitReason = "DEPENDENCIES_UNSATISFIED"
	// WaitConfigurationUnavailable reports a bound configuration that cannot be
	// resolved; Detail names the cause and new dispatch resumes once it resolves.
	WaitConfigurationUnavailable WaitReason = "CONFIGURATION_UNAVAILABLE"
)

// ReadyTask 是 Ready 集的单个待签发任务：薄指针（TaskKey + step），不携
// 输入数据与 actionID——actionID 由 SelectIssued 分配（§5.12）。
type ReadyTask struct {
	Task TaskKey           `json:"task"`
	Step definition.StepID `json:"step"`
}

// ReadyPayload 是 Ready 的 payload：完整可签发任务集（固定顺序）。
type ReadyPayload struct {
	Tasks []ReadyTask `json:"tasks"`
}

// HostActionPayload 是 HostAction 的 payload：待宿主执行的步骤引用。
type HostActionPayload struct {
	Steps []definition.StepID `json:"steps"`
}

// AskPayload 引用等待用户决定的运行时请求。
type AskPayload struct {
	Requests []string `json:"requests,omitempty"`
}

// WaitPayload 是 Wait 的 payload：封闭原因及其具体说明。
type WaitPayload struct {
	Reason WaitReason `json:"reason"`
	Detail string     `json:"detail,omitempty"`
}

// OperatorPayload 是 Operator 的 payload：待核实的事实集合。
type OperatorPayload struct {
	Facts []Fact `json:"facts"`
}

// CompletePayload 是 Complete 的 payload：无附加数据（终态摘要属
// state envelope）。
type CompletePayload struct{}

// NextResult 是六类外部边界的 tagged union。除本 Kind 对应的一个 payload
// 外，其余必须为 nil（Validate 强制）。
type NextResult struct {
	Kind       Kind               `json:"kind"`
	Ready      *ReadyPayload      `json:"ready,omitempty"`
	HostAction *HostActionPayload `json:"hostAction,omitempty"`
	Ask        *AskPayload        `json:"ask,omitempty"`
	Wait       *WaitPayload       `json:"wait,omitempty"`
	Operator   *OperatorPayload   `json:"operator,omitempty"`
	Complete   *CompletePayload   `json:"complete,omitempty"`
}

// Validate 校验 tagged union 不变量：Kind 属封闭集合，且恰好其对应
// payload 非 nil、其余全 nil。
func (n NextResult) Validate() error {
	if !n.Kind.Valid() {
		return fmt.Errorf("decision: next result kind %q invalid", n.Kind)
	}
	slots := []struct {
		kind     Kind
		set      bool
		mismatch string
	}{
		{KindReady, n.Ready != nil, "ready"},
		{KindHostAction, n.HostAction != nil, "hostAction"},
		{KindAsk, n.Ask != nil, "ask"},
		{KindWait, n.Wait != nil, "wait"},
		{KindOperator, n.Operator != nil, "operator"},
		{KindComplete, n.Complete != nil, "complete"},
	}
	for _, s := range slots {
		if s.set != (s.kind == n.Kind) {
			return fmt.Errorf("decision: next result kind %s with payload %s presence = %v (payloads outside the kind must be empty)", n.Kind, s.mismatch, s.set)
		}
	}
	return nil
}

// FrontierEntry 是 eligible frontier 的单个条目：依赖已满足且未完成的
// 步骤，按 compiled definition 的稳定 ordinal 排序（ordinal 由 compiler
// 以确定性 Kahn 拓扑序派生，全局唯一，与 assembly 顺序无关）。
type FrontierEntry struct {
	Step    definition.StepID   `json:"step"`
	Node    definition.NodeID   `json:"node"`
	Ordinal int                 `json:"ordinal"`
	Kind    definition.StepKind `json:"kind"`
}

// Plan 是 Decide 的产物：三类输入 digest 绑定 + 完整 eligible frontier +
// 唯一 Kind 的 NextResult。Plan 不含随机 actionID、当前时间或 map 遍历
// 序——相同 state+observation+definition 恒得相同 canonical 字节，
// PlanDigest 即该字节的 SHA-256（§5.9：PlanDigest 绑定给定
// state+observation 的决策结果）。
type Plan struct {
	DefinitionDigest  string          `json:"definitionDigest"`
	StateDigest       string          `json:"stateDigest"`
	ObservationDigest string          `json:"observationDigest"`
	Frontier          []FrontierEntry `json:"frontier"`
	Next              NextResult      `json:"next"`
}

// Decide 是纯函数决策：
//   - 版本绑定最后防线：state 的 definition 版本必须与定义精确一致；
//   - 输入一致性：completed 集合必须是定义内步骤、无重复、依赖闭包
//     完整（乱序/遗漏/重复的完成在 PlanningState.CompleteStep 拦截，此处对
//     手工构造的 state 复核）；
//   - frontier = 依赖已满足且未完成的全部步骤（完整性），按 ordinal
//     固定排序；
//   - Kind 判定优先级固定：Complete > Ready > HostAction > Ask > Wait。
//     agent 工作最慢，先派发以最大化并行；宿主机械动作次之；人工决定
//     随后（submit 接纳后立即重入 Decide，后续边界很快到达）。
//
// 决定性错误（版本不符、状态不一致、定义携带 MISSING_ENGINE_ADAPTER
// marker 等）返回 error，绝不产出静默空结果。
func Decide(state *PlanningState, obs Facts, cd *definition.CompiledDefinition) (*Plan, error) {
	if state == nil {
		return nil, fmt.Errorf("decision: decide: nil state")
	}
	if cd == nil {
		return nil, fmt.Errorf("decision: decide: nil definition")
	}
	if state.DefinitionVersion != cd.Version {
		return nil, fmt.Errorf("decision: decide: state definition version %q != definition %q", state.DefinitionVersion, cd.Version)
	}
	// definition digest 经 canonical 编码得出：携带 marker 的
	// diagnostic-only 定义在此被拒（不得进入 executable plan）。
	defBytes, err := definition.Encode(cd)
	if err != nil {
		return nil, fmt.Errorf("decision: decide: %w", err)
	}
	defDigest := definition.Digest(defBytes)

	completedSet := make(map[definition.StepID]bool, len(state.Completed))
	for _, id := range state.Completed {
		if completedSet[id] {
			return nil, fmt.Errorf("decision: decide: state completed step %q duplicated", id)
		}
		completedSet[id] = true
	}
	index := make(map[definition.StepID]*definition.CompiledStep, len(cd.Steps))
	for i := range cd.Steps {
		index[cd.Steps[i].Header.ID] = &cd.Steps[i]
	}
	for _, id := range state.Completed {
		cs, ok := index[id]
		if !ok {
			return nil, fmt.Errorf("decision: decide: state completed step %q not in definition", id)
		}
		for _, dep := range cs.Header.Dependencies {
			if !completedSet[dep] {
				return nil, fmt.Errorf("decision: decide: state completed step %q before dependency %q (out-of-order or skipped)", id, dep)
			}
		}
	}

	required := make(map[definition.StepID][]RequiredTask, len(state.RequiredTasks))
	requiredCount := 0
	for id, tasks := range state.RequiredTasks {
		step, exists := index[id]
		if !exists {
			return nil, fmt.Errorf("decision: required step %q is not in the definition", id)
		}
		for _, task := range tasks {
			key := task.Task
			if key.Step != id || step.Header.NodeID != key.Node || !key.Valid() {
				return nil, fmt.Errorf("decision: required task %s is not in the definition", key.String())
			}
		}
		required[id] = append([]RequiredTask{}, tasks...)
		sort.Slice(required[id], func(i, j int) bool { return required[id][i].Task.String() < required[id][j].Task.String() })
		requiredCount += len(tasks)
	}
	var frontier []*definition.CompiledStep
	for i := range cd.Steps {
		cs := &cd.Steps[i]
		if completedSet[cs.Header.ID] && len(required[cs.Header.ID]) == 0 {
			continue
		}
		ready := true
		for _, dep := range cs.Header.Dependencies {
			if !state.StepSatisfied(dep, cd) {
				ready = false
				break
			}
		}
		if ready {
			frontier = append(frontier, cs)
		}
	}
	// 稳定全序：compiled ordinal（compiler 确定性 Kahn 序，全局唯一）。
	sortByOrdinal(frontier)

	// 按 NextResult 边界分类：AGENT→Ready、HOST_ACTION→HostAction、
	// LOCAL 由 Controller 完成，用户决定由运行时 ControlRequests 投影。
	// 内部执行。已签发在途（或已终态待处置）的任务不再进入可签发集。
	externalPresent := false
	var blockedBy WaitReason
	var agentTasks []ReadyTask
	var hostSteps []definition.StepID
	for _, cs := range frontier {
		// 稳定键构造走 NewTaskKey 校验：绕过构造层的非法段字符（"/" 或
		// "\"）在此决定性失败，而非静默坍缩进 canonical 键形态。
		key, err := NewTaskKey(cs.Header.NodeID, cs.Header.ID, "")
		if err != nil {
			return nil, fmt.Errorf("decision: decide: %w", err)
		}
		queued := state.TaskStatusOf(key) == TaskQueued
		switch cs.Header.Kind {
		case definition.KindAgent:
			externalPresent = true
			if tasks, managed := required[cs.Header.ID]; managed {
				for _, task := range tasks {
					if task.BlockedBy != "" {
						if blockedBy == "" || task.BlockedBy == WaitCapacity {
							blockedBy = task.BlockedBy
						}
					} else if state.TaskStatusOf(task.Task) == TaskQueued {
						agentTasks = append(agentTasks, ReadyTask{Task: task.Task, Step: cs.Header.ID})
					}
				}
			} else if queued {
				agentTasks = append(agentTasks, ReadyTask{Task: key, Step: cs.Header.ID})
			}
		case definition.KindHostAction:
			externalPresent = true
			if tasks, managed := required[cs.Header.ID]; managed {
				queued = false
				for _, task := range tasks {
					if task.BlockedBy == "" {
						queued = true
					}
				}
			}
			if queued {
				hostSteps = append(hostSteps, cs.Header.ID)
			}
		}
	}

	var next NextResult
	switch {
	case state.Phase == PhaseTerminal:
		next = NextResult{Kind: KindComplete, Complete: &CompletePayload{}}
	case state.Suspended && len(state.ControlRequests) > 0:
		next = NextResult{Kind: KindAsk, Ask: &AskPayload{Requests: state.ControlRequests}}
	case state.Suspended && len(state.OperatorFacts) > 0:
		next = NextResult{Kind: KindOperator, Operator: &OperatorPayload{Facts: state.OperatorFacts}}
	case state.Suspended:
		next = NextResult{Kind: KindWait, Wait: &WaitPayload{Reason: WaitDependencies}}
	case len(state.Completed) == len(cd.Steps) && requiredCount == 0 && len(state.ControlRequests) == 0:
		next = NextResult{Kind: KindComplete, Complete: &CompletePayload{}}
	case len(agentTasks) > 0:
		next = NextResult{Kind: KindReady, Ready: &ReadyPayload{Tasks: agentTasks}}
	case len(hostSteps) > 0:
		next = NextResult{Kind: KindHostAction, HostAction: &HostActionPayload{Steps: hostSteps}}
	case len(state.ControlRequests) > 0:
		next = NextResult{Kind: KindAsk, Ask: &AskPayload{Requests: state.ControlRequests}}
	case len(state.OperatorFacts) > 0:
		next = NextResult{Kind: KindOperator, Operator: &OperatorPayload{Facts: state.OperatorFacts}}
	case blockedBy != "":
		next = NextResult{Kind: KindWait, Wait: &WaitPayload{Reason: blockedBy}}
	case externalPresent:
		next = NextResult{Kind: KindWait, Wait: &WaitPayload{Reason: WaitTasksInFlight}}
	default:
		next = NextResult{Kind: KindWait, Wait: &WaitPayload{Reason: WaitEngineInternal}}
	}
	if err := next.Validate(); err != nil {
		return nil, err
	}

	stateDigest, err := state.Digest()
	if err != nil {
		return nil, fmt.Errorf("decision: decide: %w", err)
	}
	obsDigest, err := obs.Digest()
	if err != nil {
		return nil, fmt.Errorf("decision: decide: %w", err)
	}
	entries := make([]FrontierEntry, 0, len(frontier))
	for _, cs := range frontier {
		entries = append(entries, FrontierEntry{
			Step: cs.Header.ID, Node: cs.Header.NodeID, Ordinal: cs.Header.Ordinal, Kind: cs.Header.Kind,
		})
	}
	return &Plan{
		DefinitionDigest:  defDigest,
		StateDigest:       stateDigest,
		ObservationDigest: obsDigest,
		Frontier:          entries,
		Next:              next,
	}, nil
}

// sortByOrdinal 按 compiled ordinal 升序排序 frontier 指针切片
// （ordinal 全局唯一，排序结果为稳定全序）。
func sortByOrdinal(steps []*definition.CompiledStep) {
	sort.Slice(steps, func(i, j int) bool { return steps[i].Header.Ordinal < steps[j].Header.Ordinal })
}

// CanonicalBytes encodes the plan with non-null collections and canonical task identities.
func (p *Plan) CanonicalBytes() ([]byte, error) {
	if err := p.Next.Validate(); err != nil {
		return nil, err
	}
	wire := *p
	wire.Frontier = append([]FrontierEntry{}, p.Frontier...)
	if payload := p.Next.Ready; payload != nil {
		wire.Next.Ready = &ReadyPayload{Tasks: append([]ReadyTask{}, payload.Tasks...)}
	}
	if payload := p.Next.HostAction; payload != nil {
		wire.Next.HostAction = &HostActionPayload{Steps: append([]definition.StepID{}, payload.Steps...)}
	}
	if payload := p.Next.Operator; payload != nil {
		wire.Next.Operator = &OperatorPayload{Facts: append([]Fact{}, payload.Facts...)}
	}
	return definition.CanonicalJSON(wire)
}

// Digest 返回 Plan canonical 字节的 SHA-256 摘要（sha256: 前缀），
// 即 §5.9 的 PlanDigest。
func (p *Plan) Digest() (string, error) {
	data, err := p.CanonicalBytes()
	if err != nil {
		return "", err
	}
	return definition.Digest(data), nil
}
