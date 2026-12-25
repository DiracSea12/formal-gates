package definition

// 本文件承载 compiled IR 二次防线与 registry 完备解析。前者是 enforcement
// matrix 中 constructor 主拦项的 compiler 层复核（绕过 constructor 的零值/
// 非法枚举步骤在此拒绝），后者是锁步激活的编译期落实（ADR-001 决策 9）。

// validateStepIR 对单个 compiled 步骤做 payload 必填项与枚举合法性复核。
// 正常 authoring API 下这些非法状态不可构造（constructor 已拦）；本函数
// 拦截的是绕过 constructor 的直接结构体构造——"compiler 仍拒绝 nil、未知
// 变体与零值"（final-implementation-draft enforcement matrix）。
func validateStepIR(cs CompiledStep) error {
	h := cs.Header
	switch p := cs.Payload.(type) {
	case CompiledLocalStep:
		if err := cs.IO.validate(h.ID); err != nil {
			return invariantError("%s", err)
		}
		return wrapValidation((LocalSpec{Handler: p.Handler, Timeout: p.Timeout, Retry: p.Retry}).validate(h.ID))
	case CompiledHostActionStep:
		if err := cs.IO.validate(h.ID); err != nil {
			return invariantError("%s", err)
		}
		return wrapValidation((HostActionSpec{Handler: p.Handler, Boundary: p.Boundary, Operation: p.Operation, Schema: p.Schema, Timeout: p.Timeout}).validate(h.ID))
	case CompiledAgentStep:
		if err := cs.IO.validate(h.ID); err != nil {
			return invariantError("%s", err)
		}
		return wrapValidation((AgentSpec{Handler: p.Handler, Reason: p.Reason, ReviewSeries: p.ReviewSeries, Timeout: p.Timeout}).validate(h.ID, cs.IO))
	default:
		return invariantError(`step %q: unknown payload variant %s`, h.ID, payloadTypeName(cs.Payload))
	}
}

func wrapValidation(err error) error {
	if err != nil {
		return invariantError("%s", err)
	}
	return nil
}

// resolveCtx 承载 registry 解析阶段的模式路由：
//   - "未注册"（closed world not found）：diagnostic 模式记为
//     MISSING_ENGINE_ADAPTER 诊断并继续编译；正常模式路由为 BLOCKED_BUG；
//   - kind 不匹配与 handler runner 不匹配：ID 存在但被错用槽位/错绑执行
//     边界，是定义错误而非未实现，两种模式下都硬拒绝（INVARIANT_VIOLATION）。
type resolveCtx struct {
	reg        *Registry
	diagnostic bool
	diags      []Diagnostic
}

// resolveID 解析单个 registry ID 引用。诊断模式下未注册引用返回
// ("", nil)——调用方据此放行，marker 已记录。
func (c *resolveCtx) resolveID(step StepID, ref string, want EntryKind) (RunnerKind, error) {
	_, ok := c.reg.lookup(ref)
	if !ok {
		if c.diagnostic {
			c.diags = append(c.diags, Diagnostic{Step: step, Ref: ref, Want: want})
			return "", nil
		}
		return "", blockedBugError(`step %q: MISSING_ENGINE_ADAPTER: %s id %q not registered (closed world); use diagnostic compile for the technical-debt marker`, step, want, ref)
	}
	runner, err := c.reg.resolve(ref, want)
	if err != nil {
		return "", invariantError("step %q: %s", step, err)
	}
	return runner, nil
}

// resolveStepRefs 解析单个步骤引用的全部 registry ID（完备性检查：每个
// 引用逐一存在、kind 匹配；handler 另做 runner 与变体派生 runner 的匹配）。
func (c *resolveCtx) resolveStepRefs(cs *CompiledStep) error {
	h := cs.Header
	checkIORefs := func() error {
		if _, err := c.resolveID(h.ID, string(cs.IO.InputCodec), KindCodec); err != nil {
			return err
		}
		if _, err := c.resolveID(h.ID, string(cs.IO.OutputCodec), KindCodec); err != nil {
			return err
		}
		for _, ref := range cs.IO.Preconditions {
			if _, err := c.resolveID(h.ID, string(ref.ID), KindPredicate); err != nil {
				return err
			}
		}
		for _, ref := range cs.IO.Postconditions {
			if _, err := c.resolveID(h.ID, string(ref.ID), KindPredicate); err != nil {
				return err
			}
		}
		return nil
	}
	checkHandler := func(id HandlerID) error {
		runner, err := c.resolveID(h.ID, string(id), KindHandler)
		if err != nil || runner == "" {
			return err
		}
		if runner != h.Runner {
			return invariantError(`step %q: handler %q runner %s != variant runner %s (kind mismatch)`, h.ID, id, runner, h.Runner)
		}
		return nil
	}
	switch p := cs.Payload.(type) {
	case CompiledLocalStep:
		if err := checkIORefs(); err != nil {
			return err
		}
		return checkHandler(p.Handler)
	case CompiledHostActionStep:
		if err := checkIORefs(); err != nil {
			return err
		}
		if err := checkHandler(p.Handler); err != nil {
			return err
		}
		_, err := c.resolveID(h.ID, string(p.Operation), KindOperation)
		if err != nil {
			return err
		}
		_, err = c.resolveID(h.ID, string(p.Schema), KindSchema)
		return err
	case CompiledAgentStep:
		if err := checkIORefs(); err != nil {
			return err
		}
		if err := checkHandler(p.Handler); err != nil {
			return err
		}
		return nil
	default:
		return invariantError(`step %q: unknown payload variant %s`, h.ID, payloadTypeName(cs.Payload))
	}
}
