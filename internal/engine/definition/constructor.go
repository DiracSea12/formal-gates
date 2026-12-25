package definition

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Constructor 是唯一的合法构造入口：全部必填项强制校验，非法组合返回 error
// （Go 无编译器穷举 sum type，这是可达的最强拦截层）。
//
// obligations（按变体）：
//   - 公共头：ID/NodeID/DefinitionVersion 非空（"未绑定 definition version"
//     的第一拦截层）；依赖去重排序、拒绝空 ID 与自引用；
//   - 可执行变体（local/host/agent）：typed input/output codec 必填
//     （"无类型 I/O"的第一拦截层）；predicate 引用非空；
//   - HostActionStep：三值封闭边界枚举 + operation 引用；timeout 0 表示无截止；
//   - AgentStep：三值封闭理由枚举 + postcondition predicate 引用；timeout 0 表示无截止；

// ValidKeySegment reports whether a task identity segment contains no separators.
func ValidKeySegment(value string) bool {
	return !strings.ContainsAny(value, `/\`)
}

// checkHeader 校验公共头必填项与字符约束：ID/NodeID 不得含 "/" 或 "\"——
// canonical task key 以 "/" 连接 node/step/scope 三段，段内分隔符会使不同键
// 坍缩为同一字符串形态（{n,a/b} 与 {n/a,b} 同为 n/a/b）；段内禁用字符集与
// runtime.NewTaskKey 两层对齐，"\" 一并拒绝。
func checkHeader(h Header) error {
	if h.ID == "" {
		return errors.New("step id is empty")
	}
	if !ValidKeySegment(string(h.ID)) {
		return fmt.Errorf("step %q: step id must not contain '/' or '\\' (canonical task keys join node/step/scope with '/')", h.ID)
	}
	if h.NodeID == "" {
		return fmt.Errorf("step %q: node id is empty", h.ID)
	}
	if !ValidKeySegment(string(h.NodeID)) {
		return fmt.Errorf("step %q: node id %q must not contain '/' or '\\' (canonical task keys join node/step/scope with '/')", h.ID, h.NodeID)
	}
	if h.DefinitionVersion == "" {
		return fmt.Errorf("step %q: definition version is empty", h.ID)
	}
	return nil
}

// normalizeStepIDs 去重、排序并拒绝空 ID 与自引用。返回新切片，不改写调用方入参；
// 编写顺序不得泄漏进制品。
func normalizeStepIDs(id StepID, what string, in []StepID) ([]StepID, error) {
	seen := make(map[StepID]bool, len(in))
	var out []StepID
	for _, d := range in {
		if d == "" {
			return nil, fmt.Errorf("step %q: empty %s id", id, what)
		}
		if d == id {
			return nil, fmt.Errorf("step %q: %s references the step itself", id, what)
		}
		if seen[d] {
			continue
		}
		seen[d] = true
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out, nil
}

// validate 校验共享 IO 段：typed codec 与 predicate 引用必填。
func (io IO) validate(id StepID) error {
	if io.InputCodec == "" {
		return fmt.Errorf("step %q: input codec id required (untyped IO)", id)
	}
	if io.OutputCodec == "" {
		return fmt.Errorf("step %q: output codec id required (untyped IO)", id)
	}
	for _, ref := range io.Preconditions {
		if ref.ID == "" {
			return fmt.Errorf("step %q: precondition predicate id required", id)
		}
	}
	for _, ref := range io.Postconditions {
		if ref.ID == "" {
			return fmt.Errorf("step %q: postcondition predicate id required", id)
		}
	}
	return nil
}

// checkOptionalRetry 校验可选重试策略指针。
func checkOptionalRetry(id StepID, r *RetryPolicy) error {
	if r == nil {
		return nil
	}
	return r.validate(id)
}

// validate 校验必填重试策略值。
func (r RetryPolicy) validate(id StepID) error {
	if r.MaxAttempts < 1 {
		return fmt.Errorf("step %q: retry maxAttempts must be >= 1", id)
	}
	if r.Backoff < 0 {
		return fmt.Errorf("step %q: retry backoff must be >= 0", id)
	}
	return nil
}

func headerWith(h Header, deps []StepID) Header {
	return Header{ID: h.ID, NodeID: h.NodeID, Dependencies: deps, DefinitionVersion: h.DefinitionVersion}
}

// LocalSpec 是 NewLocalStep 的 payload 必填/可选项。
type LocalSpec struct {
	Handler HandlerID
	Timeout time.Duration // 可选；0 表示不设超时，负值非法
	Retry   *RetryPolicy  // 可选
}

// Validate checks the Local payload contract.
func (spec LocalSpec) validate(id StepID) error {
	if spec.Handler == "" {
		return fmt.Errorf("local step %q: handler id required", id)
	}
	if err := checkOptionalRetry(id, spec.Retry); err != nil {
		return err
	}
	if spec.Timeout < 0 {
		return fmt.Errorf("local step %q: timeout must be >= 0", id)
	}
	return nil
}

func NewLocalStep(h Header, io IO, spec LocalSpec) (LocalStep, error) {
	if err := checkHeader(h); err != nil {
		return LocalStep{}, err
	}
	if err := io.validate(h.ID); err != nil {
		return LocalStep{}, err
	}
	if err := spec.validate(h.ID); err != nil {
		return LocalStep{}, err
	}
	deps, err := normalizeStepIDs(h.ID, "dependency", h.Dependencies)
	if err != nil {
		return LocalStep{}, err
	}
	return LocalStep{Header: headerWith(h, deps), IO: io,
		Handler: spec.Handler, Timeout: spec.Timeout, Retry: spec.Retry}, nil
}

// HostActionSpec 是 NewHostActionStep 的 payload 必填项。
type HostActionSpec struct {
	Handler   HandlerID
	Boundary  HostBoundaryReason
	Operation OperationID
	Schema    SchemaID
	Timeout   time.Duration // 0 表示不设超时，负值非法
}

// Validate checks the HostAction payload contract.
func (spec HostActionSpec) validate(id StepID) error {
	if spec.Handler == "" {
		return fmt.Errorf("host action step %q: handler id required", id)
	}
	if !spec.Boundary.Valid() {
		return fmt.Errorf("host action step %q: hostBoundaryReason required (EXTERNAL_CAPABILITY_BOUNDARY|USER_IO_TRANSPORT|AGENT_DISPATCH_API)", id)
	}
	if spec.Operation == "" {
		return fmt.Errorf("host action step %q: registered operation id required", id)
	}
	if spec.Timeout < 0 {
		return fmt.Errorf("host action step %q: timeout must be >= 0", id)
	}
	if spec.Schema == "" {
		return fmt.Errorf("host action step %q: operation schema id required", id)
	}
	return nil
}

func NewHostActionStep(h Header, io IO, spec HostActionSpec) (HostActionStep, error) {
	if err := checkHeader(h); err != nil {
		return HostActionStep{}, err
	}
	if err := io.validate(h.ID); err != nil {
		return HostActionStep{}, err
	}
	if err := spec.validate(h.ID); err != nil {
		return HostActionStep{}, err
	}
	deps, err := normalizeStepIDs(h.ID, "dependency", h.Dependencies)
	if err != nil {
		return HostActionStep{}, err
	}
	return HostActionStep{Header: headerWith(h, deps), IO: io,
		Handler: spec.Handler, Boundary: spec.Boundary, Operation: spec.Operation, Schema: spec.Schema,
		Timeout: spec.Timeout}, nil
}

// AgentSpec 是 NewAgentStep 的 payload 必填/可选项。postcondition predicate
// 引用由 IO.Postconditions 承载且至少一条（worker result 合同，§5.12）。
// ReviewSeries 必填于 INDEPENDENT_REVIEW 步：显式声明审查系列归属（封闭
// 三值——两条开发前系列或非开发前系列），且只在 Reason 为
// INDEPENDENT_REVIEW 时可携——非独立审查步骤不得声明审查系列身份。
type AgentSpec struct {
	Handler      HandlerID
	Reason       NonProgrammableReason
	ReviewSeries ReviewSeriesAction // INDEPENDENT_REVIEW 步必填：审查系列归属标记
	Timeout      time.Duration      // 0 表示不设超时，负值非法
}

// Validate checks the Agent payload contract.
func (spec AgentSpec) validate(id StepID, io IO) error {
	if spec.Handler == "" {
		return fmt.Errorf("agent step %q: handler id required", id)
	}
	if !spec.Reason.Valid() {
		return fmt.Errorf("agent step %q: nonProgrammableReason required (SEMANTIC_JUDGMENT|CREATIVE_IMPLEMENTATION|INDEPENDENT_REVIEW)", id)
	}
	switch {
	case spec.ReviewSeries == "":
		if spec.Reason == ReasonIndependentReview {
			return fmt.Errorf("agent step %q: an INDEPENDENT_REVIEW step must declare its review series (%s, %s, or %s)",
				id, ReviewSeriesProductReview, ReviewSeriesStartReadiness, ReviewSeriesUnaffiliated)
		}
	case !spec.ReviewSeries.Valid():
		return fmt.Errorf("agent step %q: review series %q invalid (closed set: %s, %s, %s)",
			id, spec.ReviewSeries, ReviewSeriesProductReview, ReviewSeriesStartReadiness, ReviewSeriesUnaffiliated)
	case spec.Reason != ReasonIndependentReview:
		return fmt.Errorf("agent step %q: a review-series mark (%s) requires the INDEPENDENT_REVIEW reason", id, spec.ReviewSeries)
	}
	if spec.Timeout < 0 {
		return fmt.Errorf("agent step %q: timeout must be >= 0", id)
	}
	if len(io.Postconditions) == 0 {
		return fmt.Errorf("agent step %q: postcondition predicate reference required (worker result contract)", id)
	}
	return nil
}

func NewAgentStep(h Header, io IO, spec AgentSpec) (AgentStep, error) {
	if err := checkHeader(h); err != nil {
		return AgentStep{}, err
	}
	if err := io.validate(h.ID); err != nil {
		return AgentStep{}, err
	}
	if err := spec.validate(h.ID, io); err != nil {
		return AgentStep{}, err
	}
	deps, err := normalizeStepIDs(h.ID, "dependency", h.Dependencies)
	if err != nil {
		return AgentStep{}, err
	}
	return AgentStep{Header: headerWith(h, deps), IO: io,
		Handler: spec.Handler, Reason: spec.Reason, ReviewSeries: spec.ReviewSeries,
		Timeout: spec.Timeout}, nil
}
