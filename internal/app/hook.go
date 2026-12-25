package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"

	"formal-gates/internal/engine/vcs"
	"formal-gates/internal/engine/worker"
	"formal-gates/internal/engine/workflow"
	"formal-gates/internal/host"
)

func Hook(dependencies Dependencies, payload []byte, providers ...string) (host.HookDecision, error) {
	var decoded any
	if err := json.Unmarshal(trimJSONBOM(payload), &decoded); err != nil {
		return host.HookDecision{}, err
	}
	if hookToolName(decoded, providers...) == "" {
		return allowHook("command allowed"), nil
	}

	loaded := map[string]runScope{}
	material, caller, workerRoot, executionDirectory := boundHostWorkerMaterial(decoded, loaded, providers...)
	nativeDeveloper := material != nil && worker.NativeCommands(material.Input.Handler)
	managedWorker := material != nil && !nativeDeveloper
	if managedWorker && !managedHostWorkerTool(decoded) {
		if err := worker.RecordManagedToolRefusal(executionDirectory); err != nil {
			return host.HookDecision{}, err
		}
		return denyWrite(worker.ManagedToolRefusal(material.Input.Handler)), nil
	}

	decision := allowHook("command allowed")
	if managedWorker {
		decision = allowHook("issued host worker uses its managed tools")
	} else if nativeDeveloper {
		decision = allowHook("issued developer uses native tools under host permissions")
	}
	write, detected := hookWriteTargets(decoded, providers...)
	if !detected {
		return decision, nil
	}

	if commandDecision, matched := dependencies.controllerCommandWrite(decoded, write, loaded, providers...); matched {
		return commandDecision, nil
	}

	scopes := write.runScopes(write.cwd, loaded)
	if !managedWorker {
		for _, scope := range scopes {
			var developerRun string
			if nativeDeveloper && scope.root != "" && vcs.SamePath(scope.root, materialWorkspace(workerRoot, material.Input)) {
				developerRun = material.Input.RunID
			}
			decision = scope.decideWriteBlock(write, decoded, nativeDeveloper, developerRun)
			if decision.PermissionDecision == "deny" {
				return decision, nil
			}
		}
	}
	for _, scope := range scopes {
		if material != nil && !vcs.SamePath(scope.root, workerRoot) {
			continue
		}
		if err := recordHookWrites(dependencies, decoded, write, scope, material, caller); err != nil {
			var rejection *workflow.RejectedError
			if errors.As(err, &rejection) && rejection.Code == workflow.CodeChangeBarrierActive {
				return denyWrite(err.Error()), nil
			}
			return host.HookDecision{}, err
		}
	}
	return decision, nil
}

func trimJSONBOM(payload []byte) []byte {
	return bytes.TrimPrefix(payload, []byte{0xef, 0xbb, 0xbf})
}

func allowHook(reason string) host.HookDecision {
	return host.HookDecision{
		Decision:                 "approve",
		Reason:                   reason,
		Permission:               "allow",
		PermissionDecision:       "allow",
		PermissionDecisionReason: reason,
	}
}

func isFormalGatesExecutableToken(token string) bool {
	normalized := strings.ToLower(strings.ReplaceAll(token, "\\", "/"))
	normalized = strings.Trim(normalized, `"'`)
	parts := strings.Split(normalized, "/")
	base := parts[len(parts)-1]
	return base == "formal-gates" ||
		base == "formal-gates.exe"
}

func hookCommand(value any) string {
	switch typed := value.(type) {
	case map[string]any:
		if command, ok := typed["command"].(string); ok {
			return command
		}
		if command, ok := typed["cmd"].(string); ok {
			return command
		}
		if input, ok := typed["tool_input"]; ok {
			if command := hookCommand(input); command != "" {
				return command
			}
		}
		if input, ok := typed["shell_command"]; ok {
			if command := hookCommand(input); command != "" {
				return command
			}
		}
		if input, ok := typed["input"]; ok {
			if command := hookCommand(input); command != "" {
				return command
			}
		}
		if params, ok := typed["params"]; ok {
			if command := hookCommand(params); command != "" {
				return command
			}
		}
		if args, ok := typed["arguments"]; ok {
			if command := hookCommand(args); command != "" {
				return command
			}
		}
	case []any:
		for _, item := range typed {
			if command := hookCommand(item); command != "" {
				return command
			}
		}
	}
	return ""
}

func splitCommand(command string) []string {
	return splitCommandTokens(command, false)
}

func splitCommandTokens(command string, keepQuotes bool) []string {
	var tokens []string
	var current strings.Builder
	var quote rune

	for _, ch := range command {
		if quote != 0 {
			if ch == quote {
				quote = 0
				if keepQuotes {
					current.WriteRune(ch)
				}
				continue
			}
			current.WriteRune(ch)
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			if keepQuotes {
				current.WriteRune(ch)
			}
			continue
		}
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' {
			if current.Len() > 0 {
				tokens = append(tokens, current.String())
				current.Reset()
			}
			continue
		}
		current.WriteRune(ch)
	}
	if current.Len() > 0 {
		tokens = append(tokens, current.String())
	}
	return tokens
}
