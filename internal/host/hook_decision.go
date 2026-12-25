package host

type HookDecision struct {
	Decision                 string `json:"decision"`
	Reason                   string `json:"reason"`
	Permission               string `json:"permission"`
	PermissionDecision       string `json:"permissionDecision"`
	PermissionDecisionReason string `json:"permissionDecisionReason"`
}

type CodexHookDecision struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
}

type ZCodeHookDecision struct {
	HookSpecificOutput ZCodeHookSpecificOutput `json:"hookSpecificOutput"`
}

type ZCodeHookSpecificOutput struct {
	HookEventName            string `json:"hookEventName"`
	PermissionDecision       string `json:"permissionDecision"`
	PermissionDecisionReason string `json:"permissionDecisionReason,omitempty"`
}

type hookProtocolAdapter struct {
	response func(HookDecision) any
	exitCode func(HookDecision) int
}

var hookProtocolAdapters = map[HookProtocol]hookProtocolAdapter{
	ProtocolGeneric: {
		response: func(decision HookDecision) any { return decision },
		exitCode: genericHookExitCode,
	},
	ProtocolCodex: {
		response: codexHookResponse,
		exitCode: func(HookDecision) int { return 0 },
	},
	ProtocolZCode: {
		response: zcodeHookResponse,
		exitCode: genericHookExitCode,
	},
}

func HookResponse(provider string, decision HookDecision) any {
	return hookProtocolFor(provider).response(decision)
}

// HookExitCode returns the process status expected by the selected  Codex
// consumes its JSON block decision only when the hook process itself succeeds;
// ZCode also accepts the documented exit-2 blocking shortcut for denied calls.
func HookExitCode(provider string, decision HookDecision) int {
	return hookProtocolFor(provider).exitCode(decision)
}

// ContinueTurn is the reply that keeps an ending turn going with reason as its
// next instruction.
func ContinueTurn(reason string) map[string]any {
	return map[string]any{"decision": "block", "reason": reason}
}

func hookProtocolFor(provider string) hookProtocolAdapter {
	descriptor, err := Lookup(provider)
	if err == nil {
		if adapter, ok := hookProtocolAdapters[descriptor.Hook.Protocol]; ok {
			return adapter
		}
	}
	return hookProtocolAdapters[ProtocolGeneric]
}

func codexHookResponse(decision HookDecision) any {
	if decision.PermissionDecision != "deny" {
		return nil
	}
	return CodexHookDecision{Decision: "block", Reason: decision.Reason}
}

func zcodeHookResponse(decision HookDecision) any {
	if decision.PermissionDecision != "deny" {
		return nil
	}
	return ZCodeHookDecision{HookSpecificOutput: ZCodeHookSpecificOutput{
		HookEventName:            "PreToolUse",
		PermissionDecision:       "deny",
		PermissionDecisionReason: decision.Reason,
	}}
}

func genericHookExitCode(decision HookDecision) int {
	if decision.PermissionDecision == "deny" {
		return 2
	}
	return 0
}
