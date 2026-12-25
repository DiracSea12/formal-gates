package settings

import (
	"path/filepath"
	"testing"
)

func TestProjectSettingsRuntimePathsAreExact(t *testing.T) {
	if !RuntimePath(".gates/gates/.edit.lock") || SettingsPath(".gates/gates/.edit.lock") {
		t.Fatal("gate coordination lock must have only untracked runtime ownership")
	}
	for _, path := range []string{".gates/config.json", ".gates/config.json.lock"} {
		if !RuntimePath(filepath.FromSlash(path)) {
			t.Fatal("tool-managed settings path not recognized", path)
		}
	}
	for _, path := range []string{".gates/panel-instance.json", ".gates/panel-instance.lock", ".gates/slices/a.json", ".gates/gates", ".gates/gates/project-docs.md", ".gates", ".gates/token-cap.json", ".gates/other-tool.json", ".gates/config.json.backup", ".gates/config.json.lock.backup", "config.json", "other/.gates/config.json", ".gates/config.json/child", ".gates/gates.md", "other/.gates/gates/project-docs.md"} {
		if RuntimePath(filepath.FromSlash(path)) {
			t.Fatal("non-settings path classified as runtime", path)
		}
	}
}
