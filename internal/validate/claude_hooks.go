package validate

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// claudeHookPayload is the generated Claude plugin configuration. Its hook
// module is the candidate's Claude worker driver (claudeWorkerDriver).
func claudeHookPayload(target installTarget) map[string][]byte {
	manifest, _ := json.Marshal(map[string]any{"name": "formal-gates", "version": "1.0.0", "description": "Formal workflow and managed native workers", "skills": []string{"./"}})
	hooks, _ := json.Marshal(map[string]any{"modules": []string{"./native_worker.js"}})
	server, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"formal-gates": map[string]any{"command": filepath.ToSlash(targetLauncherPath(target)), "args": []string{"workflow", "serve", "--package-root", "${CLAUDE_PLUGIN_ROOT}"}}}})
	return map[string][]byte{".claude-plugin/plugin.json": manifest, "hooks/hooks.json": hooks, ".mcp.json": server}
}

func claudeHookPackageFiles(target installTarget) []PackageEntry {
	var files []PackageEntry
	for path, body := range claudeHookPayload(target) {
		files = append(files, hookPackageEntry(path, body))
	}
	return files
}

func configureClaudeHook(target installTarget) (bool, error) {
	for path, body := range claudeHookPayload(target) {
		destination := filepath.Join(target.targetPath, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
			return false, err
		}
		if err := os.WriteFile(destination, body, hostDriverFileMode); err != nil {
			return false, err
		}
	}
	return configureGenericInstallHook(target)
}
