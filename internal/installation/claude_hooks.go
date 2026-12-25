package installation

import "path/filepath"

var claudeHookFiles = map[string]func(installTarget) any{
	".claude-plugin/plugin.json": func(installTarget) any {
		return map[string]any{"name": "formal-gates", "version": "1.0.0", "description": "Formal workflow and managed native workers", "skills": []string{"./"}}
	},
	"hooks/hooks.json": func(installTarget) any {
		return map[string]any{"modules": []string{"./native_worker.js"}}
	},
	".mcp.json": func(target installTarget) any {
		return map[string]any{"mcpServers": map[string]any{"formal-gates": map[string]any{
			"command": filepath.ToSlash(targetLauncherPath(target)),
			"args":    []string{"workflow", "serve", "--package-root", "${CLAUDE_PLUGIN_ROOT}"},
		}}}
	},
}
